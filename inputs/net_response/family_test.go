package net_response

import (
	"net"
	"strings"
	"testing"
	"time"

	"flashcat.cloud/categraf/config"
	"flashcat.cloud/categraf/internal/nettest"
	"flashcat.cloud/categraf/pkg/netx"
)

// familyServer answers "fixture" on the loopback address of one family.
func familyServer(t *testing.T, protocol string, family netx.Family) string {
	t.Helper()
	host := "127.0.0.1"
	if family == netx.FamilyIPv6 {
		host = "::1"
	}
	network := protocol + map[netx.Family]string{netx.FamilyIPv4: "4", netx.FamilyIPv6: "6"}[family]
	address := net.JoinHostPort(host, "0")
	if protocol == "tcp" {
		l, err := net.Listen(network, address)
		if err != nil {
			t.Skipf("%s loopback unavailable: %v", network, err)
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			for {
				c, err := l.Accept()
				if err != nil {
					return
				}
				_, _ = c.Write([]byte("fixture\n"))
				_ = c.Close()
			}
		}()
		t.Cleanup(func() { l.Close(); <-done })
		return l.Addr().String()
	}
	pc, err := net.ListenPacket(network, address)
	if err != nil {
		t.Skipf("%s loopback unavailable: %v", network, err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		data := make([]byte, 1024)
		for {
			_, peer, err := pc.ReadFrom(data)
			if err != nil {
				return
			}
			_, _ = pc.WriteTo([]byte("fixture"), peer)
		}
	}()
	t.Cleanup(func() { pc.Close(); <-done })
	return pc.LocalAddr().String()
}

func TestConfiguredFamily(t *testing.T) {
	for _, family := range []netx.Family{netx.FamilyIPv4, netx.FamilyIPv6} {
		for _, protocol := range []string{"tcp", "udp"} {
			t.Run(family.String()+"/"+protocol, func(t *testing.T) {
				// A configured family overrides PREFER_IPV4_STACK.
				t.Setenv("PREFER_IPV4_STACK", "true")
				counts := nettest.ObserveDNS(t, "example.com.", net.IPv4(127, 0, 0, 1), net.IPv6loopback)
				_, port, _ := net.SplitHostPort(familyServer(t, protocol, family))
				ins := &Instance{
					Targets:     []string{"example.com.:" + port},
					Protocol:    protocol,
					Timeout:     config.Duration(time.Second),
					ReadTimeout: config.Duration(time.Second),
					Send:        "probe",
					Expect:      "fixture",
				}
				ins.SetFamilyPolicy(netx.NewFamilyPolicy(family, netx.SourceInstance))
				if err := ins.Init(); err != nil {
					t.Fatal(err)
				}
				var fields map[string]interface{}
				var err error
				if protocol == "tcp" {
					_, fields, err = ins.TCPGather(ins.Targets[0])
				} else {
					_, fields, err = ins.UDPGather(ins.Targets[0])
				}
				if err != nil || fields["result_code"] != Success {
					t.Fatalf("result=%v err=%v", fields, err)
				}
				a, aaaa := counts()
				if family == netx.FamilyIPv6 && (a != 0 || aaaa == 0) {
					t.Fatalf("ipv6 A=%d AAAA=%d", a, aaaa)
				}
				if family == netx.FamilyIPv4 && (a == 0 || aaaa != 0) {
					t.Fatalf("ipv4 A=%d AAAA=%d", a, aaaa)
				}
			})
		}
	}
}

func TestConfiguredFamilyNoCrossFamilyFallback(t *testing.T) {
	t.Setenv("PREFER_IPV4_STACK", "false")
	// The name only has an A record; ip_family ipv6 must not fall back to it.
	counts := nettest.ObserveDNS(t, "example.com.", net.IPv4(127, 0, 0, 1), nil)
	_, port, _ := net.SplitHostPort(familyServer(t, "tcp", netx.FamilyIPv4))
	ins := &Instance{Targets: []string{"example.com.:" + port}, Timeout: config.Duration(time.Second)}
	ins.SetFamilyPolicy(netx.NewFamilyPolicy(netx.FamilyIPv6, netx.SourceInstance))
	if err := ins.Init(); err != nil {
		t.Fatal(err)
	}
	_, fields, err := ins.TCPGather(ins.Targets[0])
	if err != nil || fields["result_code"] != ConnectionFailed {
		t.Fatalf("result=%v err=%v", fields, err)
	}
	if a, aaaa := counts(); a != 0 || aaaa == 0 {
		t.Fatalf("A=%d AAAA=%d", a, aaaa)
	}
}

func TestConfiguredFamilyConflicts(t *testing.T) {
	ipv4 := netx.NewFamilyPolicy(netx.FamilyIPv4, netx.SourceInstance)
	cases := []struct {
		name   string
		policy netx.FamilyPolicy
		target string
		err    bool
	}{
		{"ipv4 with ipv6 literal", ipv4, "[::1]:80", true},
		{"ipv6 with ipv4 literal", netx.NewFamilyPolicy(netx.FamilyIPv6, netx.SourcePlugin), "127.0.0.1:80", true},
		{"ipv4 with ipv4 literal", ipv4, "127.0.0.1:80", false},
		{"ipv4 with name", ipv4, "example.com:80", false},
		{"compat keeps ipv6 literal", netx.NewFamilyPolicy(netx.FamilyIPv4, netx.SourceEnv), "[::1]:80", false},
		{"unset keeps ipv6 literal", netx.FamilyPolicy{}, "[::1]:80", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ins := &Instance{Targets: []string{tc.target}}
			ins.SetFamilyPolicy(tc.policy)
			err := ins.Init()
			if tc.err != (err != nil) || (err != nil && !strings.Contains(err.Error(), "conflicts with ip_family")) {
				t.Fatalf("err=%v", err)
			}
		})
	}
}
