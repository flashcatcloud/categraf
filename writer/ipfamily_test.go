package writer

import (
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"flashcat.cloud/categraf/config"
	"flashcat.cloud/categraf/internal/nettest"
)

// A fixed writer family queries only its record type and connects over it,
// even when the target is dual-stack and PREFER_IPV4_STACK is set.
func TestWriterFollowsModuleFamily(t *testing.T) {
	ipv4, ipv6 := "ipv4", "ipv6"
	for _, tc := range []struct {
		name    string
		global  config.Global
		env     string
		a, aaaa int64
		remote  string
	}{
		{"global-ipv4", config.Global{IPFamily: &ipv4}, "", 2, 0, "127.0.0.1"},
		{"global-ipv6-over-env", config.Global{IPFamily: &ipv6}, "true", 0, 2, "::1"},
		{"module-ipv6", config.Global{IPFamily: &ipv4, NetworkOverrides: map[string]string{config.ModuleAgentWriter: ipv6}}, "", 0, 2, "::1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("PREFER_IPV4_STACK", tc.env)
			if err := config.FreezeNetworkFamily(tc.global); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(config.ResetNetworkFamily)
			l4, err := net.Listen("tcp4", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			port := l4.Addr().(*net.TCPAddr).Port
			l6, err := net.Listen("tcp6", net.JoinHostPort("::1", strconv.Itoa(port)))
			if err != nil {
				l4.Close()
				t.Skipf("IPv6 loopback unavailable: %v", err)
			}
			remotes := make(chan string, 4)
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				// Close every connection so the second send re-resolves and redials.
				w.Header().Set("Connection", "close")
				host, _, _ := net.SplitHostPort(r.RemoteAddr)
				remotes <- host
			})
			for _, l := range []net.Listener{l4, l6} {
				s := httptest.NewUnstartedServer(handler)
				s.Listener.Close()
				s.Listener = l
				s.Start()
				t.Cleanup(s.Close)
			}
			counts := nettest.ObserveDNS(t, "writer.invalid.", net.IPv4(127, 0, 0, 1), net.IPv6loopback)
			send := newTestWriter(t, "http://"+net.JoinHostPort("writer.invalid.", strconv.Itoa(port))+"/write", "")
			for i := 0; i < 2; i++ {
				if err := send(); err != nil {
					t.Fatal(err)
				}
				if got := <-remotes; got != tc.remote {
					t.Fatalf("connected from %s, want %s", got, tc.remote)
				}
				// The redial must keep the policy captured when the writer was
				// created, not re-read the environment.
				config.ResetNetworkFamily()
			}
			if a, aaaa := counts(); a != tc.a || aaaa != tc.aaaa {
				t.Fatalf("A=%d AAAA=%d, want A=%d AAAA=%d", a, aaaa, tc.a, tc.aaaa)
			}
		})
	}
}
