package netx_test

import (
	"context"
	"net"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"flashcat.cloud/categraf/internal/nettest"
	"flashcat.cloud/categraf/pkg/netx"
)

func ptr(s string) *string { return &s }

func TestParseFamily(t *testing.T) {
	for value, want := range map[string]netx.Family{"auto": netx.FamilyAuto, "ipv4": netx.FamilyIPv4, "ipv6": netx.FamilyIPv6} {
		got, err := netx.ParseFamily(value)
		if err != nil || got != want {
			t.Fatalf("ParseFamily(%q) = %v, %v", value, got, err)
		}
	}
	for _, value := range []string{"", "IPv4", "AUTO", "v4", " ipv6", "tcp4"} {
		if _, err := netx.ParseFamily(value); err == nil {
			t.Fatalf("ParseFamily(%q) succeeded", value)
		}
	}
}

func TestResolveFamilyPrecedence(t *testing.T) {
	env := netx.IPv4Policy()
	none := netx.FamilyPolicy{}
	cases := []struct {
		name       string
		env        netx.FamilyPolicy
		scopes     []netx.FamilyScope
		family     netx.Family
		source     netx.Source
		shieldsEnv bool
	}{
		{"unset", none, []netx.FamilyScope{{netx.SourceInstance, nil}, {netx.SourceGlobal, nil}}, netx.FamilyUnset, netx.SourceNone, false},
		{"env only", env, []netx.FamilyScope{{netx.SourceInstance, nil}}, netx.FamilyIPv4, netx.SourceEnv, false},
		{"global over env", env, []netx.FamilyScope{{netx.SourceGlobal, ptr("ipv6")}}, netx.FamilyIPv6, netx.SourceGlobal, false},
		{"instance first", none, []netx.FamilyScope{{netx.SourceInstance, ptr("ipv6")}, {netx.SourcePlugin, ptr("ipv4")}, {netx.SourceGlobal, ptr("ipv4")}}, netx.FamilyIPv6, netx.SourceInstance, false},
		{"plugin inherits", none, []netx.FamilyScope{{netx.SourceInstance, nil}, {netx.SourcePlugin, ptr("ipv4")}, {netx.SourceGlobal, ptr("ipv6")}}, netx.FamilyIPv4, netx.SourcePlugin, false},
		{"auto stops inheritance", none, []netx.FamilyScope{{netx.SourceInstance, ptr("auto")}, {netx.SourceGlobal, ptr("ipv4")}}, netx.FamilyAuto, netx.SourceInstance, false},
		{"auto shields env", env, []netx.FamilyScope{{netx.SourceModule, ptr("auto")}}, netx.FamilyAuto, netx.SourceModule, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p, err := netx.ResolveFamily(tc.env, tc.scopes...)
			if err != nil {
				t.Fatal(err)
			}
			if p.Family() != tc.family || p.Source() != tc.source || p.ShieldsEnv() != tc.shieldsEnv {
				t.Fatalf("got %v source=%v shields=%v", p.Family(), p.Source(), p.ShieldsEnv())
			}
		})
	}
	for _, bad := range []string{"", "IPV4", "dual"} {
		_, err := netx.ResolveFamily(none, netx.FamilyScope{Source: netx.SourcePlugin, Value: ptr(bad)}, netx.FamilyScope{Source: netx.SourceGlobal, Value: ptr("ipv4")})
		if err == nil || !strings.Contains(err.Error(), "plugin ip_family") {
			t.Fatalf("value %q: err = %v", bad, err)
		}
	}
}

func TestEnvPolicyValues(t *testing.T) {
	for value, fixed := range map[string]bool{"": false, "false": false, "TRUE": false, "1": false, " true": false, "true": true} {
		t.Setenv("PREFER_IPV4_STACK", value)
		p := netx.EnvPolicy()
		if p.Fixed() != fixed || (fixed && (!p.Compatibility() || p.Family() != netx.FamilyIPv4)) {
			t.Fatalf("env %q: %v", value, p)
		}
	}
}

func TestPolicyNetwork(t *testing.T) {
	v4 := netx.NewFamilyPolicy(netx.FamilyIPv4, netx.SourceGlobal)
	v6 := netx.NewFamilyPolicy(netx.FamilyIPv6, netx.SourceInstance)
	env := netx.IPv4Policy()
	auto := netx.NewFamilyPolicy(netx.FamilyAuto, netx.SourcePlugin)
	for _, tc := range []struct {
		policy  netx.FamilyPolicy
		in, out string
	}{
		{v4, "tcp", "tcp4"}, {v4, "udp", "udp4"}, {v4, "ip", "ip4"}, {v4, "unix", "unix"},
		{v6, "tcp", "tcp6"}, {v6, "udp", "udp6"}, {v6, "ip", "ip6"}, {v6, "unixgram", "unixgram"},
		{env, "tcp", "tcp4"}, {env, "tcp6", "tcp6"},
		{auto, "tcp", "tcp"}, {netx.FamilyPolicy{}, "udp", "udp"},
	} {
		if got := tc.policy.Network(tc.in); got != tc.out {
			t.Fatalf("%v Network(%q) = %q, want %q", tc.policy, tc.in, got, tc.out)
		}
	}
	for _, tc := range []struct {
		policy   netx.FamilyPolicy
		network  string
		conflict bool
	}{
		{v4, "tcp6", true}, {v4, "udp6", true}, {v4, "ip6:icmp", true}, {v4, "tcp4", false}, {v4, "tcp", false}, {v4, "unix", false},
		{v6, "tcp4", true}, {v6, "ip4:1", true}, {v6, "ip6:ipv6-icmp", false},
		{env, "tcp6", false}, {auto, "tcp6", false},
	} {
		err := tc.policy.CheckNetwork(tc.network)
		if (err != nil) != tc.conflict {
			t.Fatalf("%v CheckNetwork(%q) = %v", tc.policy, tc.network, err)
		}
	}
	if v4.LookupNetwork() != "ip4" || v6.LookupNetwork() != "ip6" || auto.LookupNetwork() != "ip" {
		t.Fatal("unexpected lookup networks")
	}
	if !v4.AllowsIP(net.IPv4(10, 0, 0, 1)) || v4.AllowsIP(net.IPv6loopback) || v6.AllowsIP(net.IPv4(10, 0, 0, 1)) || !v6.AllowsIP(net.IPv6loopback) {
		t.Fatal("unexpected AllowsIP")
	}
}

func TestPolicyUnsupported(t *testing.T) {
	envAuto, _ := netx.ResolveFamily(netx.IPv4Policy(), netx.FamilyScope{Source: netx.SourceGlobal, Value: ptr("auto")})
	for _, tc := range []struct {
		name   string
		policy netx.FamilyPolicy
		strict bool
		want   netx.UnsupportedAction
	}{
		{"default", netx.FamilyPolicy{}, true, netx.UnsupportedAllow},
		{"env", netx.IPv4Policy(), true, netx.UnsupportedWarn},
		{"global strict", netx.NewFamilyPolicy(netx.FamilyIPv6, netx.SourceGlobal), true, netx.UnsupportedReject},
		{"global relaxed", netx.NewFamilyPolicy(netx.FamilyIPv4, netx.SourceGlobal), false, netx.UnsupportedWarn},
		{"module ignores relaxed", netx.NewFamilyPolicy(netx.FamilyIPv4, netx.SourceModule), false, netx.UnsupportedReject},
		{"instance ignores relaxed", netx.NewFamilyPolicy(netx.FamilyIPv6, netx.SourceInstance), false, netx.UnsupportedReject},
		{"auto without env", netx.NewFamilyPolicy(netx.FamilyAuto, netx.SourcePlugin), true, netx.UnsupportedAllow},
		{"global auto shields env", envAuto, false, netx.UnsupportedWarn},
		{"global auto shields env strict", envAuto, true, netx.UnsupportedReject},
	} {
		if got := tc.policy.Unsupported(tc.strict); got != tc.want {
			t.Fatalf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}

func dualStackTarget(t *testing.T) (string, func() (int64, int64), *net.TCPListener, *net.TCPListener) {
	t.Helper()
	l4, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l4.Close() })
	port := l4.Addr().(*net.TCPAddr).Port
	l6, err := net.ListenTCP("tcp6", &net.TCPAddr{IP: net.IPv6loopback, Port: port})
	if err != nil {
		t.Skipf("IPv6 loopback unavailable on port %d: %v", port, err)
	}
	t.Cleanup(func() { l6.Close() })
	counts := nettest.ObserveDNS(t, "dual.example.", net.IPv4(127, 0, 0, 1), net.IPv6loopback)
	return net.JoinHostPort("dual.example.", strconv.Itoa(port)), counts, l4, l6
}

func TestPolicyDialQueriesOnlySelectedFamily(t *testing.T) {
	t.Setenv("PREFER_IPV4_STACK", "")
	for _, tc := range []struct {
		policy  netx.FamilyPolicy
		a, aaaa int64
		ipv6    bool
	}{
		{netx.NewFamilyPolicy(netx.FamilyIPv4, netx.SourceInstance), 3, 0, false},
		{netx.NewFamilyPolicy(netx.FamilyIPv6, netx.SourceInstance), 0, 3, true},
	} {
		t.Run(tc.policy.Family().String(), func(t *testing.T) {
			addr, counts, _, _ := dualStackTarget(t)
			dial := tc.policy.DialContext(&net.Dialer{Timeout: time.Second})
			for i := 0; i < 3; i++ {
				conn, err := dial(context.Background(), "tcp", addr)
				if err != nil {
					t.Fatal(err)
				}
				isV6 := conn.RemoteAddr().(*net.TCPAddr).IP.To4() == nil
				conn.Close()
				if isV6 != tc.ipv6 {
					t.Fatalf("connected over wrong family: %v", conn.RemoteAddr())
				}
			}
			if a, aaaa := counts(); a != tc.a || aaaa != tc.aaaa {
				t.Fatalf("A=%d AAAA=%d, want A=%d AAAA=%d", a, aaaa, tc.a, tc.aaaa)
			}
		})
	}
}

func TestPolicyDialRejectsOtherFamily(t *testing.T) {
	v4 := netx.NewFamilyPolicy(netx.FamilyIPv4, netx.SourceInstance)
	v6 := netx.NewFamilyPolicy(netx.FamilyIPv6, netx.SourceInstance)
	if _, err := v4.DialContext(&net.Dialer{Timeout: time.Second})(context.Background(), "tcp", "[::1]:1"); err == nil {
		t.Fatal("IPv4 policy dialed an IPv6 literal")
	}
	if _, err := v6.DialContext(&net.Dialer{Timeout: time.Second})(context.Background(), "tcp", "127.0.0.1:1"); err == nil {
		t.Fatal("IPv6 policy dialed an IPv4 literal")
	}
	if _, err := v4.DialContext(&net.Dialer{Timeout: time.Second})(context.Background(), "tcp6", "[::1]:1"); err == nil || !strings.Contains(err.Error(), "conflicts") {
		t.Fatalf("explicit tcp6 under IPv4 policy: %v", err)
	}
}

func TestPolicyLookupIPAddr(t *testing.T) {
	counts := nettest.ObserveDNS(t, "dual.example.", net.IPv4(192, 0, 2, 1), net.ParseIP("2001:db8::1"))
	v6 := netx.NewFamilyPolicy(netx.FamilyIPv6, netx.SourceModule)
	addrs, err := v6.LookupIPAddr(context.Background(), nil, "dual.example.")
	if err != nil || len(addrs) != 1 || addrs[0].IP.String() != "2001:db8::1" {
		t.Fatalf("addrs=%v err=%v", addrs, err)
	}
	hosts, err := netx.NewFamilyPolicy(netx.FamilyIPv4, netx.SourceModule).LookupHost(nil)(context.Background(), "dual.example.")
	if err != nil || len(hosts) != 1 || hosts[0] != "192.0.2.1" {
		t.Fatalf("hosts=%v err=%v", hosts, err)
	}
	if a, aaaa := counts(); a != 1 || aaaa != 1 {
		t.Fatalf("A=%d AAAA=%d, want one of each", a, aaaa)
	}
}

func TestPolicyHTTPClient(t *testing.T) {
	t.Setenv("PREFER_IPV4_STACK", "")
	addr, counts, l4, _ := dualStackTarget(t)
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}), ReadHeaderTimeout: time.Second}
	go srv.Serve(l4)
	t.Cleanup(func() { srv.Close() })
	client := netx.NewFamilyPolicy(netx.FamilyIPv4, netx.SourcePlugin).HTTPClient(&http.Client{Timeout: 3 * time.Second})
	defer client.CloseIdleConnections()
	resp, err := client.Get("http://" + addr + "/")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if a, aaaa := counts(); a != 1 || aaaa != 0 {
		t.Fatalf("A=%d AAAA=%d", a, aaaa)
	}
	if netx.NewFamilyPolicy(netx.FamilyAuto, netx.SourcePlugin).HTTPClient(client) != client {
		t.Fatal("auto policy must keep the client")
	}
}

func TestPolicyLookupLiterals(t *testing.T) {
	v4 := netx.NewFamilyPolicy(netx.FamilyIPv4, netx.SourceGlobal)
	v6 := netx.NewFamilyPolicy(netx.FamilyIPv6, netx.SourceGlobal)
	if _, err := v4.LookupIPAddr(context.Background(), nil, "::1"); err == nil || !strings.Contains(err.Error(), "ip_family ipv4") {
		t.Fatalf("IPv6 literal under IPv4: %v", err)
	}
	if _, err := v6.LookupIPAddr(context.Background(), nil, "192.0.2.1"); err == nil {
		t.Fatal("IPv4 literal accepted under IPv6")
	}
	addrs, err := v6.LookupIPAddr(context.Background(), nil, "fe80::1%eth0")
	if err != nil || len(addrs) != 1 || addrs[0].Zone != "eth0" {
		t.Fatalf("zone lost: %v %v", addrs, err)
	}
	addrs, err = v4.LookupIPAddr(context.Background(), nil, "::ffff:192.0.2.1")
	if err != nil || len(addrs) != 1 || addrs[0].IP.String() != "192.0.2.1" {
		t.Fatalf("mapped literal: %v %v", addrs, err)
	}
}
