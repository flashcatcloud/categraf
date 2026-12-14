package ntp

import (
	"net"
	"strings"
	"testing"

	"flashcat.cloud/categraf/internal/nettest"
	"flashcat.cloud/categraf/pkg/netx"
)

func TestDialerFollowsFamily(t *testing.T) {
	for _, family := range []netx.Family{netx.FamilyIPv4, netx.FamilyIPv6} {
		t.Run(family.String(), func(t *testing.T) {
			t.Setenv("PREFER_IPV4_STACK", "true")
			counts := nettest.ObserveDNS(t, "ntp.example.com.", net.IPv4(127, 0, 0, 1), net.IPv6loopback)
			n := &NTPStat{NTPServers: []string{"ntp.example.com."}}
			n.SetFamilyPolicy(netx.NewFamilyPolicy(family, netx.SourcePlugin))
			if err := n.Init(); err != nil {
				t.Fatal(err)
			}
			conn, err := n.dialer()("", "ntp.example.com.:123")
			if err != nil {
				t.Skipf("loopback unavailable: %v", err)
			}
			defer conn.Close()
			isIPv4 := conn.RemoteAddr().(*net.UDPAddr).IP.To4() != nil
			a, aaaa := counts()
			if family == netx.FamilyIPv6 && (a != 0 || aaaa == 0 || isIPv4) {
				t.Fatalf("ipv6 A=%d AAAA=%d remote=%v", a, aaaa, conn.RemoteAddr())
			}
			if family == netx.FamilyIPv4 && (a == 0 || aaaa != 0 || !isIPv4) {
				t.Fatalf("ipv4 A=%d AAAA=%d remote=%v", a, aaaa, conn.RemoteAddr())
			}
		})
	}
}

func TestDialerDefault(t *testing.T) {
	n := &NTPStat{NTPServers: []string{"ntp.example.com"}}
	n.SetFamilyPolicy(netx.FamilyPolicy{})
	if err := n.Init(); err != nil || n.dialer() != nil {
		t.Fatalf("unset policy must keep the library dialer, err=%v", err)
	}
}

func TestConfiguredFamilyConflicts(t *testing.T) {
	ipv4 := netx.NewFamilyPolicy(netx.FamilyIPv4, netx.SourcePlugin)
	for _, tc := range []struct {
		policy netx.FamilyPolicy
		server string
		err    bool
	}{
		{ipv4, "2001:db8::123", true},
		{ipv4, "[2001:db8::123]:123", true},
		{netx.NewFamilyPolicy(netx.FamilyIPv6, netx.SourcePlugin), "192.0.2.1:123", true},
		{ipv4, "192.0.2.1", false},
		{ipv4, "ntp.example.com:123", false},
		{netx.NewFamilyPolicy(netx.FamilyIPv4, netx.SourceEnv), "2001:db8::123", false},
	} {
		n := &NTPStat{NTPServers: []string{tc.server}}
		n.SetFamilyPolicy(tc.policy)
		err := n.Init()
		if tc.err != (err != nil) || (err != nil && !strings.Contains(err.Error(), "conflicts with ip_family")) {
			t.Fatalf("%v %s: err=%v", tc.policy, tc.server, err)
		}
	}
}
