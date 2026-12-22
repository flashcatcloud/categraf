package config

import (
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"flashcat.cloud/categraf/pkg/netx"

	"github.com/alecthomas/units"
	jsoniter "github.com/json-iterator/go"
	"github.com/toolkits/pkg/file"

	"flashcat.cloud/categraf/pkg/cfg"
	"flashcat.cloud/categraf/pkg/logx"
	"flashcat.cloud/categraf/pkg/tls"
)

const (
	defaultProbeAddr     = "223.5.5.5:80"
	defaultProbeAddrIPv6 = "[2400:3200::1]:80"
)

var envVarEscaper = strings.NewReplacer(
	`"`, `\"`,
	`\`, `\\`,
)

type Global struct {
	PrintConfigs bool              `toml:"print_configs"`
	WatchConfigs bool              `toml:"watch_configs" json:"watch_configs,omitempty"` // reload when configuration files change
	Hostname     string            `toml:"hostname"`
	OmitHostname bool              `toml:"omit_hostname"`
	Labels       map[string]string `toml:"labels"`
	Precision    string            `toml:"precision"`
	Interval     Duration          `toml:"interval"`
	Providers    []string          `toml:"providers"`
	Concurrency  int               `toml:"concurrency"`

	// IPFamily selects the address family of outbound connections: auto,
	// ipv4 or ipv6. nil means unset, so PREFER_IPV4_STACK and the original
	// behavior still apply. See docs/ip-family.md.
	IPFamily *string `toml:"ip_family" json:"ip_family,omitempty"`
	// IPFamilyStrict defaults to true: a global fixed family rejects
	// components that cannot apply it instead of only warning.
	IPFamilyStrict *bool `toml:"ip_family_strict" json:"ip_family_strict,omitempty"`
	// NetworkOverrides sets ip_family for standalone modules such as
	// agent.writer or logs.kafka. Unknown module names are rejected.
	NetworkOverrides map[string]string `toml:"network_overrides" json:"network_overrides,omitempty"`
}

type Log struct {
	// Level is the lowest level written: debug, info, warn or error. Empty
	// means info; --debug overrides it with debug.
	Level      string `toml:"level"`
	FileName   string `toml:"file_name"`
	MaxSize    int    `toml:"max_size"`
	MaxAge     int    `toml:"max_age"`
	MaxBackups int    `toml:"max_backups"`
	LocalTime  bool   `toml:"local_time"`
	Compress   bool   `toml:"compress"`
}

type WriterOpt struct {
	Batch    int           `toml:"batch"`
	ChanSize int           `toml:"chan_size"`
	Persist  WriterPersist `toml:"persist"`
}

const (
	DefaultPersistDataDir           = "./data/writer-queue"
	DefaultPersistMaxDiskPerWriter  = "5GiB"
	DefaultPersistMaxInmemoryBlocks = 100
	DefaultPersistFlushInterval     = time.Second
)

// WriterPersist configures the on-disk queue of metric writers. When Enable
// is false, writers behave exactly as before and nothing is written to disk.
type WriterPersist struct {
	Enable bool `toml:"enable"`
	// DataDir holds one sub directory per writer.
	DataDir string `toml:"data_dir"`
	// MaxDiskUsagePerWriter limits the queue size of each writer, e.g. "5GiB".
	// The oldest data is dropped when the limit is reached.
	MaxDiskUsagePerWriter string `toml:"max_disk_usage_per_writer"`
	// MaxInmemoryBlocks is the number of newest blocks (each up to
	// writer_opt.batch series) kept in memory before spilling to disk.
	MaxInmemoryBlocks *int `toml:"max_inmemory_blocks"`
	// FlushInterval is the longest time series wait before being packed into
	// a block when fewer than writer_opt.batch series arrive.
	FlushInterval Duration `toml:"flush_interval"`

	MaxDiskUsageBytes int64 `toml:"-" json:"-"`
}

// ParseByteSize parses sizes such as "5GiB", "100MiB" or "1048576".
func ParseByteSize(s string) (int64, error) {
	s = strings.TrimSpace(s)
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		if n <= 0 {
			return 0, fmt.Errorf("size must be positive: %q", s)
		}
		return n, nil
	}
	b, err := units.ParseBase2Bytes(s)
	if err != nil {
		return 0, fmt.Errorf("invalid size %q: %w", s, err)
	}
	if b <= 0 {
		return 0, fmt.Errorf("size must be positive: %q", s)
	}
	return int64(b), nil
}

func (p *WriterPersist) normalize() error {
	if !p.Enable {
		return nil
	}
	if strings.TrimSpace(p.DataDir) == "" {
		p.DataDir = DefaultPersistDataDir
	}
	if strings.TrimSpace(p.MaxDiskUsagePerWriter) == "" {
		p.MaxDiskUsagePerWriter = DefaultPersistMaxDiskPerWriter
	}
	n, err := ParseByteSize(p.MaxDiskUsagePerWriter)
	if err != nil {
		return fmt.Errorf("writer_opt.persist.max_disk_usage_per_writer: %w", err)
	}
	p.MaxDiskUsageBytes = n
	if p.MaxInmemoryBlocks == nil {
		v := DefaultPersistMaxInmemoryBlocks
		p.MaxInmemoryBlocks = &v
	} else if *p.MaxInmemoryBlocks < 0 {
		return fmt.Errorf("writer_opt.persist.max_inmemory_blocks must not be negative")
	}
	if p.FlushInterval <= 0 {
		p.FlushInterval = Duration(DefaultPersistFlushInterval)
	}
	return nil
}

type WriterOption struct {
	Url           string   `toml:"url"`
	BasicAuthUser string   `toml:"basic_auth_user"`
	BasicAuthPass string   `toml:"basic_auth_pass"`
	Headers       []string `toml:"headers"`

	Timeout             int64 `toml:"timeout"`
	DialTimeout         int64 `toml:"dial_timeout"`
	MaxIdleConnsPerHost int   `toml:"max_idle_conns_per_host"`

	// PersistMaxDiskUsage overrides writer_opt.persist.max_disk_usage_per_writer
	// for this writer.
	PersistMaxDiskUsage string `toml:"persist_max_disk_usage"`
	// PersistQueueID names this writer's queue directory explicitly instead
	// of deriving it from the URL, basic auth and headers. Use it to keep or
	// adopt a backlog when those settings change.
	PersistQueueID string `toml:"persist_queue_id"`

	tls.ClientConfig
}

type HTTP struct {
	Enable         bool   `toml:"enable"`
	Address        string `toml:"address"`
	PrintAccess    bool   `toml:"print_access"`
	RunMode        string `toml:"run_mode"`
	IgnoreHostname bool   `toml:"ignore_hostname"`
	// The tag used to name the agent host
	AgentHostTag       string `toml:"agent_host_tag"`
	IgnoreGlobalLabels bool   `toml:"ignore_global_labels"`
	CertFile           string `toml:"cert_file"`
	KeyFile            string `toml:"key_file"`
	ReadTimeout        int    `toml:"read_timeout"`
	WriteTimeout       int    `toml:"write_timeout"`
	IdleTimeout        int    `toml:"idle_timeout"`
}

type IbexConfig struct {
	Enable     bool
	Interval   Duration `toml:"interval"`
	DrainGrace Duration `toml:"drain_grace"`
	MetaDir    string   `toml:"meta_dir"`
	Servers    []string `toml:"servers"`
}

type HeartbeatConfig struct {
	Enable              bool     `toml:"enable"`
	Url                 string   `toml:"url"`
	Interval            int64    `toml:"interval"`
	BasicAuthUser       string   `toml:"basic_auth_user"`
	BasicAuthPass       string   `toml:"basic_auth_pass"`
	Headers             []string `toml:"headers"`
	Timeout             int64    `toml:"timeout"`
	DialTimeout         int64    `toml:"dial_timeout"`
	MaxIdleConnsPerHost int      `toml:"max_idle_conns_per_host"`

	HTTPProxy
	tls.ClientConfig
}

type ConfigType struct {
	// from console args
	ConfigDir    string
	DebugMode    bool
	DebugLevel   int
	TestMode     bool
	InputFilters string

	// from config.toml
	Global     Global           `toml:"global"`
	WriterOpt  WriterOpt        `toml:"writer_opt"`
	Writers    []WriterOption   `toml:"writers"`
	Logs       Logs             `toml:"logs"`
	HTTP       *HTTP            `toml:"http"`
	Prometheus *Prometheus      `toml:"prometheus"`
	Ibex       *IbexConfig      `toml:"ibex"`
	Heartbeat  *HeartbeatConfig `toml:"heartbeat"`
	Log        Log              `toml:"log"`

	HTTPProviderConfig *HTTPProviderConfig `toml:"http_provider"`
}

// Config points to an immutable snapshot. Load once for each request or gather.
var Config atomic.Pointer[ConfigType]

type options struct {
	emptyMeansLocal bool
	dir             string
	debugLevel      int
	debug, test     bool
	interval        int64
	filters         string
}

var startup options

func InitConfig(configDir string, debugLevel int, debugMode, testMode bool, interval int64, inputFilters string) error {
	opts := options{dir: configDir, debugLevel: debugLevel, debug: debugMode, test: testMode, interval: interval, filters: inputFilters}
	c, err := opts.read()
	if err != nil {
		return err
	}
	// An explicitly empty provider list historically also meant local at startup.
	if len(c.Global.Providers) == 0 {
		c.Global.Providers = []string{"local"}
		opts.emptyMeansLocal = true
	}
	if err = c.validate(); err != nil {
		return err
	}
	if !c.WriterOpt.Persist.Enable {
		// Only warns: persistence is off, so the limits are not used.
		_ = c.checkPersistLimits(false)
	}
	if err = FreezeNetworkFamily(c.Global); err != nil {
		return err
	}
	LogNetworkFamilies()
	startup = opts
	Config.Store(c)
	if err = InitHostInfo(); err != nil {
		return err
	}
	if c.Global.PrintConfigs {
		json := jsoniter.ConfigCompatibleWithStandardLibrary
		bs, err := json.MarshalIndent(c, "", "    ")
		if err != nil {
			fmt.Println(err)
		} else {
			fmt.Println(string(bs))
		}
	}
	return nil
}

func (o options) read() (*ConfigType, error) { return o.readMain(false) }

func (o options) readMain(rejectEmpty bool) (*ConfigType, error) {
	configFile := path.Join(o.dir, "config.toml")
	if !file.IsExist(configFile) {
		return nil, fmt.Errorf("%w: configuration file(%s) not found", ErrFileRead, configFile)
	}
	c := new(ConfigType)
	if err := cfg.LoadMain(o.dir, c, rejectEmpty); err != nil {
		return nil, fmt.Errorf("failed to load configs of dir: %s err:%w", o.dir, err)
	}
	c.ConfigDir, c.DebugLevel, c.DebugMode, c.TestMode, c.InputFilters = o.dir, o.debugLevel, o.debug, o.test, o.filters
	if o.interval > 0 {
		c.Global.Interval = Duration(time.Duration(o.interval) * time.Second)
	}
	if o.test {
		c.Log.FileName = "stdout"
	}
	// Startup and reload share this fallback, so a configuration accepted at
	// startup is never rejected by a later reload of the same file.
	switch c.Global.Precision {
	case "ms", "m", "s":
	case "":
		c.Global.Precision = "ms"
	default:
		logx.Warn("unrecognized global.precision, using ms")
		c.Global.Precision = "ms"
	}
	c.Global.Hostname = strings.TrimSpace(c.Global.Hostname)
	if c.Global.Providers == nil || (len(c.Global.Providers) == 0 && o.emptyMeansLocal) {
		c.Global.Providers = []string{"local"}
	}
	if c.WriterOpt.ChanSize <= 0 {
		c.WriterOpt.ChanSize = 1000000
	}
	if c.WriterOpt.Batch <= 0 {
		c.WriterOpt.Batch = 1000
	}
	if ib := c.Ibex; ib != nil && ib.Enable {
		if ib.MetaDir == "" {
			ib.MetaDir = "tasks.d"
		}
		if ib.DrainGrace <= 0 {
			ib.DrainGrace = Duration(5 * time.Second)
		}
	}
	if h := c.Heartbeat; h != nil && h.Enable && strings.HasPrefix(h.Url, "https:") {
		h.UseTLS = true
	}
	c.Logs.defaults()
	return c, nil
}

func validEndpoint(raw string, headers []string) bool {
	u, err := url.Parse(raw)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Hostname() != "" && len(headers)%2 == 0
}

// Validation has no effects on running modules or the frozen network policy.
func (c *ConfigType) validate() error {
	if _, err := logx.ParseLevel(c.Log.Level); err != nil {
		return fmt.Errorf("invalid log.level %q, valid values are debug, info, warn, error", c.Log.Level)
	}
	if err := c.Logs.Validate(); err != nil {
		return fmt.Errorf("invalid logs.file_close_timeout")
	}
	if err := c.WriterOpt.Persist.normalize(); err != nil {
		return fmt.Errorf("invalid writer_opt.persist limits")
	}
	if _, err := networkSettings(c.Global); err != nil {
		return fmt.Errorf("invalid global.ip_family or global.network_overrides")
	}
	if c.Global.Interval < 0 {
		return fmt.Errorf("invalid global.interval")
	}
	if err := c.validateProviders(); err != nil {
		return err
	}
	for _, w := range c.Writers {
		if !validEndpoint(w.Url, w.Headers) {
			return fmt.Errorf("invalid writers.url or headers")
		}
	}
	if h := c.Heartbeat; h != nil && h.Enable && !validEndpoint(h.Url, h.Headers) {
		return fmt.Errorf("invalid heartbeat.url or headers")
	}
	if h := c.HTTP; h != nil && h.Enable && h.Address == "" {
		return fmt.Errorf("invalid http.address")
	}
	if p := c.Prometheus; p != nil && p.Enable && p.RetentionSize != "" {
		if _, err := units.ParseBase2Bytes(p.RetentionSize); err != nil {
			return fmt.Errorf("invalid prometheus.retention_size")
		}
	}
	return nil
}

// LogLevel returns the level of the process log: debug with --debug,
// otherwise log.level.
func (c *ConfigType) LogLevel() slog.Level {
	if c.DebugMode {
		return slog.LevelDebug
	}
	l, _ := logx.ParseLevel(c.Log.Level)
	return l
}

func (c *ConfigType) GetHostname() string {
	ret := c.Global.Hostname

	name := HostInfo.GetHostname()
	if ret == "" {
		return name
	}

	ret = strings.Replace(ret, "$hostname", name, -1)
	ret = strings.Replace(ret, "$ip", c.GetHostIP(), -1)
	ret = strings.Replace(ret, "$sn", c.GetHostSN(), -1)
	ret = os.Expand(ret, GetEnv)

	return ret
}
func (c *ConfigType) GetHostIP() string {
	if ip, ok := c.candidateHostIP(); ok {
		return ip
	}
	ret := HostInfo.GetIP()
	if ret == "" {
		return c.GetHostname()
	}

	return ret
}
func (c *ConfigType) GetHostSN() string {
	ret := HostInfo.GetSN()
	return ret
}
func GetEnv(key string) string {
	v := os.Getenv(key)
	return envVarEscaper.Replace(v)
}

func GetInterval() time.Duration { return Config.Load().Interval() }
func (c *ConfigType) Interval() time.Duration {
	if c.Global.Interval <= 0 {
		return time.Second * 15
	}

	return time.Duration(c.Global.Interval)
}

func GetConcurrency() int { return Config.Load().Concurrency() }
func (c *ConfigType) Concurrency() int {
	if c.Global.Concurrency <= 0 {
		return runtime.NumCPU() * 10
	}
	return c.Global.Concurrency
}

// getLocalIP returns a local interface address of the policy's family:
// the first global unicast IPv6 address for ipv6, otherwise the first
// non-loopback, non-link-local IPv4 address as before.
func getLocalIP(policy netx.FamilyPolicy) (net.IP, error) {
	ifs, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	return pickLocalIP(policy, func(yield func(net.Addr) bool) {
		for _, iface := range ifs {
			if (iface.Flags & net.FlagUp) == 0 {
				continue
			}
			addrs, err := iface.Addrs()
			if err != nil {
				logx.Warnf("iface address error %v", err)
				continue
			}
			for _, addr := range addrs {
				if !yield(addr) {
					return
				}
			}
		}
	})
}

func pickLocalIP(policy netx.FamilyPolicy, addrs func(func(net.Addr) bool)) (net.IP, error) {
	ipv6 := policy.Family() == netx.FamilyIPv6
	var found net.IP
	addrs(func(addr net.Addr) bool {
		ipnet, ok := addr.(*net.IPNet)
		if !ok || ipnet.IP.IsLoopback() || ipnet.IP.IsLinkLocalUnicast() {
			return true
		}
		if ip4 := ipnet.IP.To4(); ip4 != nil {
			if !ipv6 {
				found = ip4
				return false
			}
			return true
		}
		if ipv6 && ipnet.IP.IsGlobalUnicast() {
			found = ipnet.IP
			return false
		}
		return true
	})
	if found == nil {
		if ipv6 {
			return nil, fmt.Errorf("no global unicast ipv6 address found")
		}
		return nil, fmt.Errorf("no local ip found")
	}
	return found, nil
}

// outboundProbeAddr returns the first usable writer address, or a public
// resolver address of the policy's family when no writer is configured.
func outboundProbeAddr(writers []WriterOption, policy netx.FamilyPolicy) string {
	addr := defaultProbeAddr
	if policy.Family() == netx.FamilyIPv6 {
		addr = defaultProbeAddrIPv6
	}
	if len(writers) == 0 {
		logx.Errorf("writers is not configured, use %s as default probe address", addr)
	}
	for _, v := range writers {
		if len(v.Url) == 0 {
			continue
		}
		u, err := url.Parse(v.Url)
		if err != nil {
			logx.Warnf("parse writers url %s error %s", v.Url, err)
			continue
		}
		if strings.Contains(u.Host, "localhost") || strings.Contains(u.Host, "127.0.0.1") || u.Hostname() == "::1" {
			continue
		}
		if len(u.Port()) == 0 {
			if u.Scheme == "http" {
				u.Host = u.Host + ":80"
			}
			if u.Scheme == "https" {
				u.Host = u.Host + ":443"
			}
		}
		return u.Host
	}
	return addr
}

// GetOutboundIP returns the preferred outbound IP of this machine. It probes
// with the effective agent.writer address family and, on failure, falls back
// to a local interface address of the same family without retrying over the
// other family or a dual-stack lookup.
func GetOutboundIP() (net.IP, error) {
	c := Config.Load()
	if c == nil {
		return nil, fmt.Errorf("no active configuration")
	}
	return outboundIP(c.Writers, MustModuleFamily(ModuleAgentWriter))
}

func outboundIP(writers []WriterOption, policy netx.FamilyPolicy) (net.IP, error) {
	addr := outboundProbeAddr(writers, policy)

	conn, err := policy.Dialer(&net.Dialer{}).Dial("udp", addr)
	if err != nil {
		ip, err := getLocalIP(policy)
		if err != nil {
			return nil, fmt.Errorf("failed to get local ip: %v", err)
		}
		return ip, nil
	}
	defer conn.Close()

	localAddr := conn.LocalAddr().(*net.UDPAddr)

	return localAddr.IP, nil
}

func GetBiosSn() (string, error) {
	var sn string
	switch runtime.GOOS {
	case "windows":
		out, err := exec.Command("cmd", "/C", "wmic bios get serialnumber").Output()
		if err != nil {
			return "", fmt.Errorf("failed to get bios sn: %v", err)
		}
		str := string(out)
		lines := strings.Split(str, "\r\n")
		if len(lines) > 2 {
			// 获取第二行
			sn = strings.TrimSpace(lines[1])
		}
	case "darwin":
		out, err := exec.Command("system_profiler", "SPHardwareDataType").Output()
		if err != nil {
			return "", fmt.Errorf("failed to get bios sn: %v", err)
		}
		lines := strings.Split(string(out), "\n")
		for _, line := range lines {
			if strings.Contains(line, "Serial Number (system)") {
				parts := strings.Split(line, ":")
				if len(parts) > 1 {
					sn = strings.TrimSpace(parts[1])
					break
				}
			}
		}
	case "linux":
		out, err := exec.Command("dmidecode", "-s", "system-serial-number").Output()
		if err != nil {
			return "", fmt.Errorf("failed to get bios sn: %v", err)
		}
		lines := strings.Split(string(out), "\n")
		for _, line := range lines {
			if strings.HasPrefix(line, "#") {
				continue
			}
			if len(line) > 0 {
				sn = strings.TrimSpace(line)
				break
			}
		}
	default:
		return "", fmt.Errorf("not support os to get sn")
	}
	return sn, nil
}

func GlobalLabels() map[string]string { return Config.Load().GlobalLabels() }
func (c *ConfigType) GlobalLabels() map[string]string {
	ret := make(map[string]string)
	for k, v := range c.Global.Labels {
		ret[k] = c.Expand(v)
	}
	return ret
}

func Expand(nv string) string { return Config.Load().Expand(nv) }
func (c *ConfigType) Expand(nv string) string {
	nv = strings.ReplaceAll(nv, "$hostname", c.GetHostname())
	nv = strings.ReplaceAll(nv, "$ip", c.GetHostIP())
	nv = strings.ReplaceAll(nv, "$sn", c.GetHostSN())
	nv = os.Expand(nv, GetEnv)
	return nv
}

func (c *ConfigType) validateProviders() error {
	for _, p := range c.Global.Providers {
		switch strings.ToLower(p) {
		case "local":
		case "http":
			h := c.HTTPProviderConfig
			if h == nil || !validEndpoint(h.RemoteUrl, h.Headers) {
				return fmt.Errorf("invalid http_provider.remote_url or headers")
			}
		default:
			return fmt.Errorf("unsupported global.providers")
		}
	}
	return nil
}
