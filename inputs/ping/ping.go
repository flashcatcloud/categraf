package ping

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"time"

	ping "github.com/prometheus-community/pro-bing"

	"flashcat.cloud/categraf/config"
	"flashcat.cloud/categraf/inputs"
	"flashcat.cloud/categraf/pkg/cmdx"
	"flashcat.cloud/categraf/pkg/netx"
	"flashcat.cloud/categraf/types"
)

const (
	inputName                = "ping"
	defaultPingDataBytesSize = 56
)

type HostPinger func(binary string, timeout float64, args ...string) (string, error)

type Instance struct {
	config.InstanceConfig

	Targets      []string `toml:"targets"`
	Count        int      `toml:"count"`         // ping -c <COUNT>
	PingInterval float64  `toml:"ping_interval"` // ping -i <INTERVAL>
	Timeout      float64  `toml:"timeout"`       // ping -W <TIMEOUT>
	Interface    string   `toml:"interface"`     // ping -I/-S <INTERFACE/SRC_ADDR>
	IPv6         bool     `toml:"ipv6"`          // Whether to resolve addresses using ipv6 or not.
	Size         *int     `toml:"size"`          // Packet size
	Conc         int      `toml:"concurrency"`   // max concurrency coroutine
	Method       string   `toml:"method"`        // Method defines how to ping (native or exec)
	Binary       string   `toml:"binary"`        // Ping executable binary

	// policy is the address-family policy captured at Init.
	policy netx.FamilyPolicy
	// ipv4Only and ipv6Only restrict probes to one family; ipv6Only is set
	// only by a configured ip_family, explicit ipv6 = true uses IPv6 below.
	ipv4Only      bool
	ipv6Only      bool
	calcInterval  time.Duration
	calcTimeout   time.Duration
	sourceAddress string

	// host ping function
	pingHost HostPinger

	Deadline int // Ping deadline, in seconds. 0 means no deadline. (ping -w <DEADLINE>)
}

// pingFamily selects the probe family. A configured ip_family conflicts with
// an explicit ipv6 = true of the other family; the PREFER_IPV4_STACK
// compatibility source keeps explicit IPv6 probes.
func pingFamily(policy netx.FamilyPolicy, ipv6 bool) (ipv4Only, ipv6Only bool, err error) {
	if policy.Fixed() && !policy.Compatibility() {
		if policy.Family() == netx.FamilyIPv6 {
			return false, true, nil
		}
		if ipv6 {
			return false, false, fmt.Errorf("ipv6 = true conflicts with ip_family %s", policy)
		}
		return true, false, nil
	}
	return policy.Family() == netx.FamilyIPv4 && !ipv6, false, nil
}

// strictFamily reports whether a configured ip_family restricts the probes.
func (ins *Instance) strictFamily() bool {
	return ins.policy.Fixed() && !ins.policy.Compatibility()
}

// network returns the ICMP network of native probes: ip4, ip6 or "" (any).
func (ins *Instance) network() string {
	switch {
	case ins.IPv6 || ins.ipv6Only:
		return "ip6"
	case ins.ipv4Only:
		return "ip4"
	}
	return ""
}

func (ins *Instance) Init() error {
	ins.policy = ins.FamilyPolicy()
	var err error
	if ins.ipv4Only, ins.ipv6Only, err = pingFamily(ins.policy, ins.IPv6); err != nil {
		return err
	}
	if len(ins.Targets) == 0 {
		return types.ErrInstancesEmpty
	}

	if ins.Count < 1 {
		ins.Count = 1
	}

	if ins.Conc == 0 {
		ins.Conc = 10
	}

	if ins.PingInterval < 0.2 {
		ins.calcInterval = time.Duration(0.2 * float64(time.Second))
	} else {
		ins.calcInterval = time.Duration(ins.PingInterval * float64(time.Second))
	}

	if ins.Timeout == 0 {
		ins.calcTimeout = time.Duration(3) * time.Second
	} else {
		ins.calcTimeout = time.Duration(ins.Timeout * float64(time.Second))
	}

	if ins.Interface != "" {
		if addr := net.ParseIP(ins.Interface); addr != nil {
			if ins.strictFamily() && !ins.policy.AllowsIP(addr) {
				return fmt.Errorf("interface address %s conflicts with ip_family %s", ins.Interface, ins.policy)
			}
			ins.sourceAddress = ins.Interface
		} else {
			i, err := net.InterfaceByName(ins.Interface)
			if err != nil {
				return fmt.Errorf("failed to get interface: %v", err)
			}

			addrs, err := i.Addrs()
			if err != nil {
				return fmt.Errorf("failed to get the address of interface: %v", err)
			}

			ins.sourceAddress, err = ins.sourceIP(addrs)
			if err != nil {
				return fmt.Errorf("interface %s: %w", ins.Interface, err)
			}
		}
	}

	if ins.Method == "" {
		ins.Method = "native"
	}

	if ins.Method == "exec" && ins.Binary == "" {
		ins.Binary = "ping"
	}

	ins.pingHost = hostPinger
	return nil
}

type Ping struct {
	config.PluginConfig
	Instances []*Instance `toml:"instances"`
}

func init() {
	inputs.Add(inputName, func() inputs.Input {
		return &Ping{}
	})
}

func (p *Ping) Clone() inputs.Input {
	return &Ping{}
}

func (p *Ping) Name() string {
	return inputName
}

func (p *Ping) GetInstances() []inputs.Instance {
	ret := make([]inputs.Instance, len(p.Instances))
	for i := 0; i < len(p.Instances); i++ {
		ret[i] = p.Instances[i]
	}
	return ret
}

func (ins *Instance) Gather(slist *types.SampleList) {
	if len(ins.Targets) == 0 {
		return
	}

	if ins.DebugMod {
		log.Println("D! ping method", ins.Method)
	}
	wg := new(sync.WaitGroup)
	ch := make(chan struct{}, ins.Conc)
	for _, target := range ins.Targets {
		ch <- struct{}{}
		wg.Add(1)
		go func(target string) {
			defer wg.Done()
			switch ins.Method {
			case "exec":
				ins.execGather(slist, target)
			default:
				ins.nativeGather(slist, target)
			}
			<-ch
		}(target)
	}
	wg.Wait()
}

func (ins *Instance) nativeGather(slist *types.SampleList, target string) {
	if ins.DebugMod {
		log.Println("D! ping...", target)
	}

	labels := map[string]string{"target": target}

	fields := map[string]interface{}{}

	defer func() {
		for field, value := range fields {
			slist.PushFront(types.NewSample(inputName, field, value, labels))
		}
	}()

	stats, err := ins.ping(target)
	if err != nil {
		log.Println("E! failed to ping:", target, "error:", err)
		if strings.Contains(err.Error(), "unknown") {
			fields["result_code"] = 1
		} else {
			fields["result_code"] = 2
		}
		return
	}

	fields["result_code"] = 0

	if stats.PacketsSent == 0 {
		if ins.DebugMod {
			log.Println("D! no packets sent, target:", target)
		}
		fields["result_code"] = 2
		return
	}

	if stats.PacketsRecv == 0 {
		if ins.DebugMod {
			log.Println("D! no packets received, target:", target)
		}
		fields["result_code"] = 1
		fields["minimum_response_ms"] = float64(-1)
		fields["average_response_ms"] = float64(-1)
		fields["maximum_response_ms"] = float64(-1)
		fields["percent_packet_loss"] = float64(100)
		return
	}

	// Set TTL only on supported platform. See golang.org/x/net/ipv4/payload_cmsg.go
	switch runtime.GOOS {
	case "aix", "darwin", "dragonfly", "freebsd", "linux", "netbsd", "openbsd", "solaris":
		fields["ttl"] = stats.ttl
	}

	//nolint:unconvert // Conversion may be needed for float64 https://github.com/mdempsky/unconvert/issues/40
	fields["percent_packet_loss"] = float64(stats.PacketLoss)
	fields["minimum_response_ms"] = float64(stats.MinRtt) / float64(time.Millisecond)
	fields["average_response_ms"] = float64(stats.AvgRtt) / float64(time.Millisecond)
	fields["maximum_response_ms"] = float64(stats.MaxRtt) / float64(time.Millisecond)
	fields["standard_deviation_ms"] = float64(stats.StdDevRtt) / float64(time.Millisecond)
}

type pingStats struct {
	ping.Statistics
	ttl int
}

func (ins *Instance) ping(destination string) (*pingStats, error) {
	ps := &pingStats{}

	pinger, err := ins.resolvePinger(destination)
	if err != nil {
		return nil, err
	}
	pinger.SetPrivileged(true)

	pinger.Size = defaultPingDataBytesSize
	if ins.Size != nil {
		pinger.Size = *ins.Size
	}

	pinger.Source = ins.sourceAddress
	pinger.Interval = ins.calcInterval
	pinger.Timeout = ins.calcTimeout

	// Get Time to live (TTL) of first response, matching original implementation
	once := &sync.Once{}
	pinger.OnRecv = func(pkt *ping.Packet) {
		once.Do(func() {
			ps.ttl = pkt.TTL
		})
	}

	pinger.Count = ins.Count
	err = pinger.Run()
	if err != nil {
		if strings.Contains(err.Error(), "operation not permitted") {
			if runtime.GOOS == "linux" {
				return nil, fmt.Errorf("permission changes required, enable CAP_NET_RAW capabilities (refer to the ping plugin's README.md for more info)")
			}

			return nil, fmt.Errorf("permission changes required, refer to the ping plugin's README.md for more info")
		}
		return nil, fmt.Errorf("%w", err)
	}

	ps.Statistics = *pinger.Statistics()

	return ps, nil
}

func hostPinger(binary string, timeout float64, args ...string) (string, error) {
	bin, err := exec.LookPath(binary)
	if err != nil {
		return "", err
	}

	var stdout bytes.Buffer
	var stderr bytes.Buffer
	cmd := exec.Command(bin, args...)
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err, to := cmdx.RunTimeout(cmd, time.Second*time.Duration(timeout+5))
	if to {
		log.Printf("E! run command: %s timeout", strings.Join(cmd.Args, " "))
		return stderr.String(), errors.New("run command timeout")
	}
	return stdout.String(), err
}

// sourceIP picks the source address of an interface. A configured ip_family
// selects the first address of that family; otherwise the first address is
// used as before.
func (ins *Instance) sourceIP(addrs []net.Addr) (string, error) {
	for _, addr := range addrs {
		ipnet, ok := addr.(*net.IPNet)
		if !ok {
			continue
		}
		if !ins.strictFamily() || ins.policy.AllowsIP(ipnet.IP) {
			return ipnet.IP.String(), nil
		}
	}
	if ins.strictFamily() {
		return "", fmt.Errorf("no address matching ip_family %s", ins.policy)
	}
	return "", errors.New("no IP address")
}

// execTarget resolves the target before running the ping binary when an
// ip_family is configured, querying only A or AAAA records, so binaries
// without -4/-6 flags still probe the selected family.
func (ins *Instance) execTarget(target string) (string, error) {
	if !ins.strictFamily() {
		return target, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), ins.calcTimeout+time.Second)
	defer cancel()
	addrs, err := ins.policy.LookupIPAddr(ctx, net.DefaultResolver, target)
	if err != nil {
		return "", fmt.Errorf("failed to resolve ping target: %w", err)
	}
	if len(addrs) == 0 {
		return "", fmt.Errorf("failed to resolve ping target: no address matching ip_family %s", ins.policy)
	}
	return addrs[0].String(), nil
}

// Resolve before opening an ICMP socket so the family policy applies to the
// library's first lookup; explicit IPv6 probes retain their requested family.
func (ins *Instance) resolvePinger(destination string) (*ping.Pinger, error) {
	pinger := ping.New(destination)
	if network := ins.network(); network != "" {
		pinger.SetNetwork(network)
	}
	if err := pinger.Resolve(); err != nil {
		return nil, fmt.Errorf("failed to resolve ping target: %w", err)
	}
	return pinger, nil
}
