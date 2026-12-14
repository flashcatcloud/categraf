package config

import (
	"fmt"
	"log"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path"
	"runtime"
	"strconv"
	"strings"
	"time"

	"flashcat.cloud/categraf/pkg/netx"

	"github.com/alecthomas/units"
	jsoniter "github.com/json-iterator/go"
	"github.com/toolkits/pkg/file"

	"flashcat.cloud/categraf/pkg/cfg"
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
	Hostname     string            `toml:"hostname"`
	OmitHostname bool              `toml:"omit_hostname"`
	Labels       map[string]string `toml:"labels"`
	Precision    string            `toml:"precision"`
	Interval     Duration          `toml:"interval"`
	Providers    []string          `toml:"providers"`
	Concurrency  int               `toml:"concurrency"`

	// IPFamily selects the address family of outbound connections: auto,
	// ipv4 or ipv6. nil means unset, so PREFER_IPV4_STACK and the original
	// behavior still apply. See docs/ip-family-plan.md.
	IPFamily *string `toml:"ip_family" json:"ip_family,omitempty"`
	// IPFamilyStrict defaults to true: a global fixed family rejects
	// components that cannot apply it instead of only warning.
	IPFamilyStrict *bool `toml:"ip_family_strict" json:"ip_family_strict,omitempty"`
	// NetworkOverrides sets ip_family for standalone modules such as
	// agent.writer or logs.kafka. Unknown module names are rejected.
	NetworkOverrides map[string]string `toml:"network_overrides" json:"network_overrides,omitempty"`
}

type Log struct {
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

var Config *ConfigType

func InitConfig(configDir string, debugLevel int, debugMode, testMode bool, interval int64, inputFilters string) error {
	configFile := path.Join(configDir, "config.toml")
	if !file.IsExist(configFile) {
		return fmt.Errorf("configuration file(%s) not found", configFile)
	}

	Config = &ConfigType{
		ConfigDir:    configDir,
		DebugMode:    debugMode,
		DebugLevel:   debugLevel,
		TestMode:     testMode,
		InputFilters: inputFilters,
	}

	if err := cfg.LoadConfigByDir(configDir, Config); err != nil {
		return fmt.Errorf("failed to load configs of dir: %s err:%s", configDir, err)
	}

	if err := Config.Logs.Validate(); err != nil {
		return fmt.Errorf("invalid logs config: %w", err)
	}

	if interval > 0 {
		Config.Global.Interval = Duration(time.Duration(interval) * time.Second)
	}

	if Config.Global.Precision == "" {
		Config.Global.Precision = "ms"
	}

	if Config.WriterOpt.ChanSize <= 0 {
		Config.WriterOpt.ChanSize = 1000000
	}

	if Config.WriterOpt.Batch <= 0 {
		Config.WriterOpt.Batch = 1000
	}

	if err := Config.WriterOpt.Persist.normalize(); err != nil {
		return err
	}

	Config.Global.Hostname = strings.TrimSpace(Config.Global.Hostname)

	// Capture PREFER_IPV4_STACK and the global address-family settings before
	// host identity probing or any client creation.
	if err := FreezeNetworkFamily(Config.Global); err != nil {
		return err
	}
	LogNetworkFamilies()

	if err := InitHostInfo(); err != nil {
		return err
	}

	if Config.Global.PrintConfigs {
		json := jsoniter.ConfigCompatibleWithStandardLibrary
		bs, err := json.MarshalIndent(Config, "", "    ")
		if err != nil {
			fmt.Println(err)
		} else {
			fmt.Println(string(bs))
		}
	}

	// If using test mode, the logs are output to standard output for easy viewing
	if testMode {
		Config.Log.FileName = "stdout"
	}

	return nil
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

func GetInterval() time.Duration {
	if Config.Global.Interval <= 0 {
		return time.Second * 15
	}

	return time.Duration(Config.Global.Interval)
}

func GetConcurrency() int {
	if Config.Global.Concurrency <= 0 {
		return runtime.NumCPU() * 10
	}
	return Config.Global.Concurrency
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
				log.Println("W! iface address error", err)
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
func outboundProbeAddr(policy netx.FamilyPolicy) string {
	addr := defaultProbeAddr
	if policy.Family() == netx.FamilyIPv6 {
		addr = defaultProbeAddrIPv6
	}
	if len(Config.Writers) == 0 {
		log.Printf("E! writers is not configured, use %s as default probe address", addr)
	}
	for _, v := range Config.Writers {
		if len(v.Url) == 0 {
			continue
		}
		u, err := url.Parse(v.Url)
		if err != nil {
			log.Printf("W! parse writers url %s error %s", v.Url, err)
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
	policy := MustModuleFamily(ModuleAgentWriter)
	addr := outboundProbeAddr(policy)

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

func GlobalLabels() map[string]string {
	ret := make(map[string]string)
	for k, v := range Config.Global.Labels {
		ret[k] = Expand(v)
	}
	return ret
}

func Expand(nv string) string {
	nv = strings.Replace(nv, "$hostname", Config.GetHostname(), -1)
	nv = strings.Replace(nv, "$ip", Config.GetHostIP(), -1)
	nv = strings.Replace(nv, "$sn", Config.GetHostSN(), -1)
	nv = os.Expand(nv, GetEnv)
	return nv
}
