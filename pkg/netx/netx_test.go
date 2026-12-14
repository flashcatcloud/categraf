package netx

import (
	"net"
	"testing"
)

func TestPickLocalAddress(t *testing.T) {
	addrs := []net.Addr{
		&net.IPNet{IP: net.ParseIP("fe80::1"), Mask: net.CIDRMask(64, 128)},
		&net.IPNet{IP: net.ParseIP("192.168.1.10").To4(), Mask: net.CIDRMask(24, 32)},
		&net.IPNet{IP: net.ParseIP("2001:db8::10"), Mask: net.CIDRMask(64, 128)},
	}
	for _, tc := range []struct {
		family Family
		want   string
	}{
		{FamilyIPv4, "192.168.1.10"},
		{FamilyIPv6, "2001:db8::10"},
	} {
		addr, err := NewFamilyPolicy(tc.family, SourceInstance).pickLocalAddress("eth0", addrs)
		if err != nil {
			t.Fatal(err)
		}
		if got := addr.(*net.TCPAddr).IP.String(); got != tc.want {
			t.Fatalf("%s: got %s, want %s", tc.family, got, tc.want)
		}
	}
	if _, err := NewFamilyPolicy(FamilyIPv6, SourceInstance).pickLocalAddress("eth0", addrs[:2]); err == nil {
		t.Fatal("link-local only interface accepted for ipv6")
	}
}
