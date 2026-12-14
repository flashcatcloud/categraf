package collector

import (
	"net"
	"sync/atomic"

	"flashcat.cloud/categraf/pkg/netx"
)

// familyPolicy is the node_exporter plugin ip_family, visible only while
// NewNodeCollector runs the collector factories. Factories called directly,
// as in unit tests, capture PREFER_IPV4_STACK instead.
var familyPolicy atomic.Pointer[netx.FamilyPolicy]

func currentFamilyPolicy() netx.FamilyPolicy {
	if p := familyPolicy.Load(); p != nil {
		return *p
	}
	return netx.EnvPolicy()
}

// ntpDialer is the default beevik/ntp dialer restricted to the policy family:
// a fixed policy resolves only its own record type and dials only that family.
func ntpDialer(policy netx.FamilyPolicy) func(localAddress, remoteAddress string) (net.Conn, error) {
	network := policy.Network("udp")
	return func(localAddress, remoteAddress string) (net.Conn, error) {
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
