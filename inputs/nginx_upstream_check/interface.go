package nginx_upstream_check

import (
	"fmt"
	"net"

	"flashcat.cloud/categraf/pkg/netx"
)

// localAddress returns the source address of interfaceName for policy: an
// IPv4 address under ipv4, a global unicast IPv6 address under ipv6, and the
// interface's first address otherwise.
func localAddress(policy netx.FamilyPolicy, interfaceName string) (net.Addr, error) {
	if !policy.Fixed() {
		return netx.LocalAddressByInterfaceName(interfaceName)
	}
	i, err := net.InterfaceByName(interfaceName)
	if err != nil {
		return nil, err
	}
	addrs, err := i.Addrs()
	if err != nil {
		return nil, err
	}
	return pickLocalAddress(policy, interfaceName, addrs)
}

func pickLocalAddress(policy netx.FamilyPolicy, interfaceName string, addrs []net.Addr) (net.Addr, error) {
	for _, addr := range addrs {
		ipnet, ok := addr.(*net.IPNet)
		if !ok {
			continue
		}
		switch policy.Family() {
		case netx.FamilyIPv4:
			if ip := ipnet.IP.To4(); ip != nil {
				// leaving port set to zero to let kernel pick
				return &net.TCPAddr{IP: ip}, nil
			}
		case netx.FamilyIPv6:
			if ipnet.IP.To4() == nil && ipnet.IP.IsGlobalUnicast() {
				return &net.TCPAddr{IP: ipnet.IP}, nil
			}
		}
	}
	return nil, fmt.Errorf("interface %q has no address for ip_family %s", interfaceName, policy)
}
