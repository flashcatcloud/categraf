package dns_query

import (
	"net"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/miekg/dns"

	"flashcat.cloud/categraf/internal/nettest"
	"flashcat.cloud/categraf/pkg/netx"
)

// probeServer runs a DNS server on one family's loopback which answers every
// A question and records the question types it receives.
func probeServer(t *testing.T, family netx.Family) (int, *atomic.Int64, *atomic.Int64) {
	t.Helper()
	network, address := "udp4", "127.0.0.1:0"
	if family == netx.FamilyIPv6 {
		network, address = "udp6", "[::1]:0"
	}
	pc, err := net.ListenPacket(network, address)
	if err != nil {
		t.Skipf("%s loopback unavailable: %v", network, err)
	}
	var a, aaaa atomic.Int64
	ready := make(chan struct{})
	server := &dns.Server{
		PacketConn:        pc,
		NotifyStartedFunc: func() { close(ready) },
		Handler: dns.HandlerFunc(func(w dns.ResponseWriter, req *dns.Msg) {
			reply := new(dns.Msg)
			reply.SetReply(req)
			for _, q := range req.Question {
				switch q.Qtype {
				case dns.TypeA:
					a.Add(1)
					reply.Answer = append(reply.Answer, &dns.A{Hdr: dns.RR_Header{Name: q.Name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 60}, A: net.IPv4(192, 0, 2, 1)})
				case dns.TypeAAAA:
					aaaa.Add(1)
				}
			}
			_ = w.WriteMsg(reply)
		}),
	}
	done := make(chan error, 1)
	go func() { done <- server.ActivateAndServe() }()
	<-ready
	t.Cleanup(func() { _ = server.Shutdown(); <-done })
	return pc.LocalAddr().(*net.UDPAddr).Port, &a, &aaaa
}

func TestServerTransportFollowsFamily(t *testing.T) {
	for _, family := range []netx.Family{netx.FamilyIPv4, netx.FamilyIPv6} {
		t.Run(family.String(), func(t *testing.T) {
			t.Setenv("PREFER_IPV4_STACK", "true")
			port, probeA, probeAAAA := probeServer(t, family)
			// The server name has both records; only the policy family is queried.
			counts := nettest.ObserveDNS(t, "dns.example.com.", net.IPv4(127, 0, 0, 1), net.IPv6loopback)
			ins := &Instance{Servers: []string{"dns.example.com."}, Domains: []string{"probe.example."}, RecordType: "A", Port: port}
			ins.SetFamilyPolicy(netx.NewFamilyPolicy(family, netx.SourceInstance))
			if err := ins.Init(); err != nil {
				t.Fatal(err)
			}
			_, rcode, ips, err := ins.getDNSQueryTime("probe.example.", "dns.example.com.")
			if err != nil || rcode != dns.RcodeSuccess || len(ips) != 1 || ips[0] != "192.0.2.1" {
				t.Fatalf("rcode=%d ips=%v err=%v", rcode, ips, err)
			}
			a, aaaa := counts()
			if family == netx.FamilyIPv6 && (a != 0 || aaaa == 0) {
				t.Fatalf("server name lookup A=%d AAAA=%d", a, aaaa)
			}
			if family == netx.FamilyIPv4 && (a == 0 || aaaa != 0) {
				t.Fatalf("server name lookup A=%d AAAA=%d", a, aaaa)
			}
			// The probe keeps the configured record type whatever the family.
			if probeA.Load() != 1 || probeAAAA.Load() != 0 {
				t.Fatalf("probe A=%d AAAA=%d", probeA.Load(), probeAAAA.Load())
			}
		})
	}
}

func TestServerTransportNoCrossFamilyFallback(t *testing.T) {
	t.Setenv("PREFER_IPV4_STACK", "false")
	port, probeA, _ := probeServer(t, netx.FamilyIPv4)
	// Only an A record exists; ip_family ipv6 must fail rather than use it.
	counts := nettest.ObserveDNS(t, "dns.example.com.", net.IPv4(127, 0, 0, 1), nil)
	ins := &Instance{Servers: []string{"dns.example.com."}, RecordType: "A", Domains: []string{"probe.example."}, Port: port}
	ins.SetFamilyPolicy(netx.NewFamilyPolicy(netx.FamilyIPv6, netx.SourceInstance))
	if err := ins.Init(); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := ins.getDNSQueryTime("probe.example.", "dns.example.com."); err == nil {
		t.Fatal("query succeeded over IPv4 under ip_family ipv6")
	}
	if a, aaaa := counts(); a != 0 || aaaa == 0 {
		t.Fatalf("A=%d AAAA=%d", a, aaaa)
	}
	if probeA.Load() != 0 {
		t.Fatalf("IPv4 server reached: %d", probeA.Load())
	}
}

func TestServerNetwork(t *testing.T) {
	compat := netx.NewFamilyPolicy(netx.FamilyIPv4, netx.SourceEnv)
	ipv6 := netx.NewFamilyPolicy(netx.FamilyIPv6, netx.SourceInstance)
	cases := []struct {
		policy  netx.FamilyPolicy
		network string
		server  string
		want    string
	}{
		{netx.FamilyPolicy{}, "udp", "dns.example.com", "udp"},
		{netx.NewFamilyPolicy(netx.FamilyAuto, netx.SourcePlugin), "tcp", "dns.example.com", "tcp"},
		{ipv6, "udp", "dns.example.com", "udp6"},
		{ipv6, "tcp", "::1", "tcp6"},
		{ipv6, "tcp-tls", "dns.example.com", "tcp6-tls"},
		{compat, "udp", "dns.example.com", "udp4"},
		{compat, "udp", "::1", "udp"},
		{compat, "udp6", "dns.example.com", "udp6"},
	}
	for _, tc := range cases {
		ins := &Instance{Network: tc.network, policy: tc.policy}
		if got := ins.serverNetwork(tc.server); got != tc.want {
			t.Fatalf("%v %s %s: got %s, want %s", tc.policy, tc.network, tc.server, got, tc.want)
		}
	}
}

func TestConfiguredFamilyConflicts(t *testing.T) {
	ipv4 := netx.NewFamilyPolicy(netx.FamilyIPv4, netx.SourceInstance)
	cases := []struct {
		name    string
		policy  netx.FamilyPolicy
		network string
		server  string
		err     bool
	}{
		{"ipv4 with udp6", ipv4, "udp6", "dns.example.com", true},
		{"ipv4 with tcp6-tls", ipv4, "tcp6-tls", "dns.example.com", true},
		{"ipv4 with ipv6 server", ipv4, "udp", "2001:db8::53", true},
		{"ipv6 with ipv4 server", netx.NewFamilyPolicy(netx.FamilyIPv6, netx.SourceGlobal), "udp", "192.0.2.53", true},
		{"ipv4 with udp4", ipv4, "udp4", "192.0.2.53", false},
		{"compat keeps udp6", netx.NewFamilyPolicy(netx.FamilyIPv4, netx.SourceEnv), "udp6", "2001:db8::53", false},
		{"unset", netx.FamilyPolicy{}, "udp6", "2001:db8::53", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ins := &Instance{Servers: []string{tc.server}, Network: tc.network, Port: 53}
			ins.SetFamilyPolicy(tc.policy)
			err := ins.Init()
			if tc.err != (err != nil) || (err != nil && !strings.Contains(err.Error(), "conflicts with ip_family")) {
				t.Fatalf("err=%v", err)
			}
		})
	}
}
