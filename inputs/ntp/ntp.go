package ntp

import (
	"fmt"
	"net"
	"net/netip"
	"strings"
	"time"

	"flashcat.cloud/categraf/config"
	"flashcat.cloud/categraf/inputs"
	"flashcat.cloud/categraf/pkg/logx"
	"flashcat.cloud/categraf/pkg/netx"
	"flashcat.cloud/categraf/types"
	"github.com/beevik/ntp"
)

const inputName = "ntp"

type NTPStat struct {
	config.PluginConfig
	NTPServers []string `toml:"ntp_servers"`
	TimeOut    int64    `toml:"timeout"`
	server     string

	// policy is the address-family policy captured at Init.
	policy netx.FamilyPolicy
}

func init() {
	inputs.Add(inputName, func() inputs.Input {
		return &NTPStat{
			// default timeout is 5 seconds
			TimeOut: 5,
		}
	})
}

func (n *NTPStat) Clone() inputs.Input {
	return &NTPStat{}
}

func (n *NTPStat) Name() string {
	return inputName
}

func (n *NTPStat) Init() error {
	if len(n.NTPServers) == 0 {
		return types.ErrInstancesEmpty
	}
	n.policy = n.FamilyPolicy()
	if n.policy.Fixed() && !n.policy.Compatibility() {
		for _, server := range n.NTPServers {
			if ip := serverIP(server); ip != nil && !n.policy.AllowsIP(ip) {
				return fmt.Errorf("ntp server %s conflicts with ip_family %s", server, n.policy)
			}
		}
	}
	return nil
}

// serverIP returns the IP literal of an NTP server address written as
// accepted by beevik/ntp: host, host:port, IPv6, [IPv6] or [IPv6]:port.
func serverIP(address string) net.IP {
	host := address
	if strings.HasPrefix(address, "[") {
		if end := strings.IndexByte(address, ']'); end > 0 {
			host = address[1:end]
		}
	} else if strings.Count(address, ":") == 1 {
		host, _, _ = net.SplitHostPort(address)
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return nil
	}
	return net.IP(addr.Unmap().AsSlice())
}

// dialer returns the UDP dialer of beevik/ntp following the family policy,
// or nil to keep the library's default dialer. Under the PREFER_IPV4_STACK
// compatibility source an IP literal keeps its own family.
func (n *NTPStat) dialer() func(localAddress, remoteAddress string) (net.Conn, error) {
	if !n.policy.Fixed() {
		return nil
	}
	policy := n.policy
	return func(localAddress, remoteAddress string) (net.Conn, error) {
		network := policy.Network("udp")
		if policy.Compatibility() && serverIP(remoteAddress) != nil {
			network = "udp"
		}
		var laddr *net.UDPAddr
		if localAddress != "" {
			var err error
			laddr, err = net.ResolveUDPAddr(network, net.JoinHostPort(localAddress, "0"))
			if err != nil {
				return nil, err
			}
		}
		raddr, err := net.ResolveUDPAddr(network, remoteAddress)
		if err != nil {
			return nil, err
		}
		return net.DialUDP(network, laddr, raddr)
	}
}

func (n *NTPStat) Gather(slist *types.SampleList) {
	for _, server := range n.NTPServers {
		if n.server == "" {
			n.server = server
		}

		resp, err := ntp.QueryWithOptions(n.server, ntp.QueryOptions{
			Timeout: time.Duration(n.TimeOut) * time.Second,
			Version: 4,
			Dialer:  n.dialer(),
		})

		if err != nil {
			logx.Errorf("failed to connect ntp server: %v error: %v", n.server, err)
			n.server = ""
			continue
		}

		// offset in ms
		delta := resp.ClockOffset.Seconds() * 1000
		slist.PushFront(types.NewSample(inputName, "offset_ms", delta).SetTime(resp.Time))
		break
	}
}
