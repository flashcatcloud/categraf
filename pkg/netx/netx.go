package netx

import (
	"fmt"
	"net"
)

func LocalAddressByInterfaceName(interfaceName string) (net.Addr, error) {
	i, err := net.InterfaceByName(interfaceName)
	if err != nil {
		return nil, err
	}

	addrs, err := i.Addrs()
	if err != nil {
		return nil, err
	}

	for _, addr := range addrs {
		if naddr, ok := addr.(*net.IPNet); ok {
			// leaving port set to zero to let kernel pick
			return &net.TCPAddr{IP: naddr.IP}, nil
		}
	}

	return nil, fmt.Errorf("cannot create local address for interface %q", interfaceName)
}

// LocalAddressByInterfaceName returns the source address of an interface for
// the policy: an IPv4 address under ipv4, a global unicast IPv6 address under
// ipv6, and the interface's first address otherwise.
func (p FamilyPolicy) LocalAddressByInterfaceName(interfaceName string) (net.Addr, error) {
	if !p.Fixed() {
		return LocalAddressByInterfaceName(interfaceName)
	}
	i, err := net.InterfaceByName(interfaceName)
	if err != nil {
		return nil, err
	}
	addrs, err := i.Addrs()
	if err != nil {
		return nil, err
	}
	return p.pickLocalAddress(interfaceName, addrs)
}

func (p FamilyPolicy) pickLocalAddress(interfaceName string, addrs []net.Addr) (net.Addr, error) {
	for _, addr := range addrs {
		ipnet, ok := addr.(*net.IPNet)
		if !ok {
			continue
		}
		switch p.Family() {
		case FamilyIPv4:
			if ip := ipnet.IP.To4(); ip != nil {
				// leaving port set to zero to let kernel pick
				return &net.TCPAddr{IP: ip}, nil
			}
		case FamilyIPv6:
			if ipnet.IP.To4() == nil && ipnet.IP.IsGlobalUnicast() {
				return &net.TCPAddr{IP: ipnet.IP}, nil
			}
		}
	}
	return nil, fmt.Errorf("interface %q has no address for ip_family %s", interfaceName, p)
}
