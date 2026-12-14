package ping

import (
	"net"
	"strings"
	"testing"

	"flashcat.cloud/categraf/internal/nettest"
	"flashcat.cloud/categraf/pkg/netx"
)

func TestPingFamilySelection(t *testing.T) {
	cases := []struct {
		name     string
		policy   netx.FamilyPolicy
		ipv6     bool
		network  string
		ipv6Only bool
		err      bool
	}{
		{name: "unset", network: ""},
		{name: "unset explicit ipv6", ipv6: true, network: "ip6"},
		{name: "auto", policy: netx.NewFamilyPolicy(netx.FamilyAuto, netx.SourceInstance), network: ""},
		{name: "compat", policy: netx.NewFamilyPolicy(netx.FamilyIPv4, netx.SourceEnv), network: "ip4"},
		{name: "compat explicit ipv6", policy: netx.NewFamilyPolicy(netx.FamilyIPv4, netx.SourceEnv), ipv6: true, network: "ip6"},
		{name: "ipv4", policy: netx.NewFamilyPolicy(netx.FamilyIPv4, netx.SourceInstance), network: "ip4"},
		{name: "ipv4 explicit ipv6", policy: netx.NewFamilyPolicy(netx.FamilyIPv4, netx.SourceInstance), ipv6: true, err: true},
		{name: "global ipv4 explicit ipv6", policy: netx.NewFamilyPolicy(netx.FamilyIPv4, netx.SourceGlobal), ipv6: true, err: true},
		{name: "ipv6", policy: netx.NewFamilyPolicy(netx.FamilyIPv6, netx.SourcePlugin), network: "ip6", ipv6Only: true},
		{name: "ipv6 explicit ipv6", policy: netx.NewFamilyPolicy(netx.FamilyIPv6, netx.SourceInstance), ipv6: true, network: "ip6", ipv6Only: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("PREFER_IPV4_STACK", "false")
			ins := &Instance{Targets: []string{"example.com."}, IPv6: tc.ipv6}
			ins.SetFamilyPolicy(tc.policy)
			err := ins.Init()
			if tc.err {
				if err == nil || !strings.Contains(err.Error(), "conflicts with ip_family") {
					t.Fatalf("expected conflict, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := ins.network(); got != tc.network || ins.ipv6Only != tc.ipv6Only {
				t.Fatalf("network=%q ipv6Only=%t", got, ins.ipv6Only)
			}
		})
	}
}

func TestNativeResolverConfiguredFamily(t *testing.T) {
	for _, family := range []netx.Family{netx.FamilyIPv4, netx.FamilyIPv6} {
		t.Run(family.String(), func(t *testing.T) {
			t.Setenv("PREFER_IPV4_STACK", "true")
			counts := nettest.ObserveDNS(t, "example.com.", net.IPv4(127, 0, 0, 1), net.IPv6loopback)
			ins := &Instance{Targets: []string{"example.com."}}
			ins.SetFamilyPolicy(netx.NewFamilyPolicy(family, netx.SourceInstance))
			if err := ins.Init(); err != nil {
				t.Fatal(err)
			}
			pinger, err := ins.resolvePinger("example.com.")
			if err != nil {
				t.Fatal(err)
			}
			a, aaaa := counts()
			isIPv4 := pinger.IPAddr().IP.To4() != nil
			if family == netx.FamilyIPv6 && (a != 0 || aaaa == 0 || isIPv4) {
				t.Fatalf("ipv6 A=%d AAAA=%d ip=%v", a, aaaa, pinger.IPAddr())
			}
			if family == netx.FamilyIPv4 && (a == 0 || aaaa != 0 || !isIPv4) {
				t.Fatalf("ipv4 A=%d AAAA=%d ip=%v", a, aaaa, pinger.IPAddr())
			}
		})
	}
}

func TestNativeResolverRejectsOtherFamilyLiteral(t *testing.T) {
	ins := &Instance{Targets: []string{"127.0.0.1"}}
	ins.SetFamilyPolicy(netx.NewFamilyPolicy(netx.FamilyIPv6, netx.SourceInstance))
	if err := ins.Init(); err != nil {
		t.Fatal(err)
	}
	if _, err := ins.resolvePinger("127.0.0.1"); err == nil {
		t.Fatal("IPv4 literal accepted under ip_family ipv6")
	}
}

func TestExecTargetFamily(t *testing.T) {
	counts := nettest.ObserveDNS(t, "example.com.", net.IPv4(127, 0, 0, 1), net.IPv6loopback)
	ins := &Instance{Targets: []string{"example.com."}, Method: "exec"}
	ins.SetFamilyPolicy(netx.NewFamilyPolicy(netx.FamilyIPv6, netx.SourceInstance))
	if err := ins.Init(); err != nil {
		t.Fatal(err)
	}
	dest, err := ins.execTarget("example.com.")
	if err != nil || dest != "::1" {
		t.Fatalf("dest=%q err=%v", dest, err)
	}
	if a, aaaa := counts(); a != 0 || aaaa == 0 {
		t.Fatalf("A=%d AAAA=%d", a, aaaa)
	}
	if _, err := ins.execTarget("127.0.0.1"); err == nil {
		t.Fatal("IPv4 literal accepted under ip_family ipv6")
	}

	// Without a configured family the binary resolves the target itself.
	plain := &Instance{Targets: []string{"example.com."}, Method: "exec"}
	plain.SetFamilyPolicy(netx.NewFamilyPolicy(netx.FamilyIPv4, netx.SourceEnv))
	if err := plain.Init(); err != nil {
		t.Fatal(err)
	}
	if dest, err := plain.execTarget("example.com."); err != nil || dest != "example.com." {
		t.Fatalf("compat dest=%q err=%v", dest, err)
	}
}

func TestSourceIPFamily(t *testing.T) {
	addrs := []net.Addr{
		&net.IPNet{IP: net.IPv4(192, 0, 2, 1), Mask: net.CIDRMask(24, 32)},
		&net.IPNet{IP: net.ParseIP("2001:db8::1"), Mask: net.CIDRMask(64, 128)},
	}
	for _, tc := range []struct {
		policy netx.FamilyPolicy
		want   string
	}{
		{netx.FamilyPolicy{}, "192.0.2.1"},
		{netx.NewFamilyPolicy(netx.FamilyIPv4, netx.SourceInstance), "192.0.2.1"},
		{netx.NewFamilyPolicy(netx.FamilyIPv6, netx.SourceInstance), "2001:db8::1"},
	} {
		ins := &Instance{policy: tc.policy}
		if got, err := ins.sourceIP(addrs); err != nil || got != tc.want {
			t.Fatalf("%v: got %q err=%v", tc.policy, got, err)
		}
	}
	ins := &Instance{policy: netx.NewFamilyPolicy(netx.FamilyIPv6, netx.SourceInstance)}
	if _, err := ins.sourceIP(addrs[:1]); err == nil {
		t.Fatal("IPv4-only interface accepted under ip_family ipv6")
	}

	conflict := &Instance{Targets: []string{"example.com."}, Interface: "192.0.2.1"}
	conflict.SetFamilyPolicy(netx.NewFamilyPolicy(netx.FamilyIPv6, netx.SourceInstance))
	if err := conflict.Init(); err == nil {
		t.Fatal("IPv4 interface address accepted under ip_family ipv6")
	}
}
