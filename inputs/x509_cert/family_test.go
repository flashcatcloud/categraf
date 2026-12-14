package x509_cert

import (
	"net"
	"strings"
	"testing"
	"time"

	"flashcat.cloud/categraf/internal/nettest"
	"flashcat.cloud/categraf/pkg/netx"
)

func TestConfiguredFamilyConflicts(t *testing.T) {
	ipv4 := netx.NewFamilyPolicy(netx.FamilyIPv4, netx.SourceInstance)
	for _, tc := range []struct {
		policy netx.FamilyPolicy
		target string
		err    bool
	}{
		{ipv4, "tcp6://example.com:443", true},
		{ipv4, "udp6://example.com:443", true},
		{ipv4, "https://[::1]:443", true},
		{netx.NewFamilyPolicy(netx.FamilyIPv6, netx.SourcePlugin), "smtp://127.0.0.1:25", true},
		{ipv4, "tcp4://example.com:443", false},
		{ipv4, "https://127.0.0.1", false},
		{netx.NewFamilyPolicy(netx.FamilyIPv4, netx.SourceEnv), "tcp6://[::1]:443", false},
		{netx.FamilyPolicy{}, "tcp6://[::1]:443", false},
	} {
		ins := &Instance{Targets: []string{tc.target}}
		ins.SetFamilyPolicy(tc.policy)
		err := ins.Init()
		if tc.err != (err != nil) || (err != nil && !strings.Contains(err.Error(), "conflicts with ip_family")) {
			t.Fatalf("%v %s: err=%v", tc.policy, tc.target, err)
		}
	}
}

func TestTCPDialerFollowsFamily(t *testing.T) {
	t.Setenv("PREFER_IPV4_STACK", "true")
	l, err := net.Listen("tcp6", "[::1]:0")
	if err != nil {
		t.Skipf("IPv6 loopback unavailable: %v", err)
	}
	defer l.Close()
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	_, port, _ := net.SplitHostPort(l.Addr().String())
	counts := nettest.ObserveDNS(t, "example.com.", net.IPv4(127, 0, 0, 1), net.IPv6loopback)
	ins := &Instance{Targets: []string{"tcp://example.com.:" + port}}
	ins.SetFamilyPolicy(netx.NewFamilyPolicy(netx.FamilyIPv6, netx.SourceInstance))
	if err := ins.Init(); err != nil {
		t.Fatal(err)
	}
	dial, err := ins.tcpDialer(ins.policy)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := dial("tcp", "example.com.:"+port, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	conn.Close()
	if a, aaaa := counts(); a != 0 || aaaa == 0 {
		t.Fatalf("A=%d AAAA=%d", a, aaaa)
	}
}
