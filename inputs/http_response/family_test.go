package http_response

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"flashcat.cloud/categraf/internal/nettest"
	"flashcat.cloud/categraf/pkg/netx"
)

// familyHTTPServer serves on the loopback address of one family and returns its port.
func familyHTTPServer(t *testing.T, family netx.Family) string {
	t.Helper()
	network, address := "tcp4", "127.0.0.1:0"
	if family == netx.FamilyIPv6 {
		network, address = "tcp6", "[::1]:0"
	}
	listener, err := net.Listen(network, address)
	if err != nil {
		t.Skipf("%s loopback unavailable: %v", network, err)
	}
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	server.Listener.Close()
	server.Listener = listener
	server.Start()
	t.Cleanup(server.Close)
	_, port, _ := net.SplitHostPort(listener.Addr().String())
	return port
}

func TestConfiguredFamily(t *testing.T) {
	for _, family := range []netx.Family{netx.FamilyIPv4, netx.FamilyIPv6} {
		t.Run(family.String(), func(t *testing.T) {
			// A configured family overrides PREFER_IPV4_STACK.
			t.Setenv("PREFER_IPV4_STACK", "true")
			counts := nettest.ObserveDNS(t, "example.com.", net.IPv4(127, 0, 0, 1), net.IPv6loopback)
			target := "http://example.com.:" + familyHTTPServer(t, family) + "/"
			ins := &Instance{Targets: []string{target}}
			ins.SetFamilyPolicy(netx.NewFamilyPolicy(family, netx.SourceInstance))
			if err := ins.Init(); err != nil {
				t.Fatal(err)
			}
			// The policy is captured by Init and kept on reconnects.
			t.Setenv("PREFER_IPV4_STACK", "false")
			for i := 0; i < 2; i++ {
				ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
				if err != nil {
					cancel()
					t.Fatal(err)
				}
				resp, err := ins.client.Do(req)
				if err != nil {
					cancel()
					t.Fatal(err)
				}
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
				cancel()
			}
			a, aaaa := counts()
			if family == netx.FamilyIPv6 && (a != 0 || aaaa == 0) {
				t.Fatalf("ipv6 DNS queries: A=%d AAAA=%d", a, aaaa)
			}
			if family == netx.FamilyIPv4 && (a == 0 || aaaa != 0) {
				t.Fatalf("ipv4 DNS queries: A=%d AAAA=%d", a, aaaa)
			}
		})
	}
}

func TestPickLocalAddress(t *testing.T) {
	addrs := []net.Addr{
		&net.IPNet{IP: net.ParseIP("fe80::1"), Mask: net.CIDRMask(64, 128)},
		&net.IPNet{IP: net.ParseIP("192.168.1.10").To4(), Mask: net.CIDRMask(24, 32)},
		&net.IPNet{IP: net.ParseIP("2001:db8::10"), Mask: net.CIDRMask(64, 128)},
	}
	for _, tc := range []struct {
		family netx.Family
		want   string
	}{
		{netx.FamilyIPv4, "192.168.1.10"},
		{netx.FamilyIPv6, "2001:db8::10"},
	} {
		addr, err := pickLocalAddress(netx.NewFamilyPolicy(tc.family, netx.SourceInstance), "eth0", addrs)
		if err != nil {
			t.Fatal(err)
		}
		if got := addr.(*net.TCPAddr).IP.String(); got != tc.want {
			t.Fatalf("%s: got %s, want %s", tc.family, got, tc.want)
		}
	}
	if _, err := pickLocalAddress(netx.NewFamilyPolicy(netx.FamilyIPv6, netx.SourceInstance), "eth0", addrs[:2]); err == nil {
		t.Fatal("link-local only interface accepted for ipv6")
	}
}
