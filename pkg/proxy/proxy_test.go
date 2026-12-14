package proxy

import (
	"bufio"
	"net"
	"net/http"
	"sync"
	"testing"
	"time"

	"flashcat.cloud/categraf/pkg/netx"
)

// connectProxy serves HTTP CONNECT on the IPv6 loopback and records the
// requested targets. It skips the test when IPv6 loopback is unavailable.
func connectProxy(t *testing.T) (string, func() []string) {
	t.Helper()
	l, err := net.Listen("tcp6", "[::1]:0")
	if err != nil {
		t.Skipf("IPv6 loopback unavailable: %v", err)
	}
	t.Cleanup(func() { l.Close() })
	var mu sync.Mutex
	var targets []string
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				req, err := http.ReadRequest(bufio.NewReader(c))
				if err != nil {
					return
				}
				mu.Lock()
				if req.Method == http.MethodConnect {
					targets = append(targets, req.Host)
				}
				mu.Unlock()
				_, _ = c.Write([]byte("HTTP/1.1 200 Connection established\r\n\r\n"))
			}(c)
		}
	}()
	return "http://" + l.Addr().String(), func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), targets...)
	}
}

func resolvePolicy(t *testing.T, value string) netx.FamilyPolicy {
	t.Helper()
	policy, err := netx.ResolveFamily(netx.EnvPolicy(), netx.FamilyScope{Source: netx.SourceInstance, Value: &value})
	if err != nil {
		t.Fatal(err)
	}
	return policy
}

// The policy applies to the first hop to the proxy. The target is resolved by
// the proxy, and an explicit auto shields PREFER_IPV4_STACK.
func TestTCPProxyWithPolicyConnectFirstHop(t *testing.T) {
	t.Setenv("PREFER_IPV4_STACK", "true")
	proxyURL, targets := connectProxy(t)
	const target = "target.invalid:443"
	p := &TCPProxy{UseProxy: true, ProxyURL: proxyURL}

	for _, tc := range []struct {
		name    string
		dialer  func() (*ProxiedDialer, error)
		wantErr bool
	}{
		{"PREFER_IPV4_STACK", p.Proxy, true},
		{"auto", func() (*ProxiedDialer, error) { return p.ProxyWithPolicy(resolvePolicy(t, "auto")) }, false},
		{"ipv6", func() (*ProxiedDialer, error) { return p.ProxyWithPolicy(resolvePolicy(t, "ipv6")) }, false},
		{"ipv4", func() (*ProxiedDialer, error) { return p.ProxyWithPolicy(resolvePolicy(t, "ipv4")) }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := len(targets())
			dialer, err := tc.dialer()
			if err != nil {
				t.Fatal(err)
			}
			conn, err := dialer.DialTimeout("tcp", target, time.Second)
			if conn != nil {
				conn.Close()
			}
			if tc.wantErr {
				if err == nil {
					t.Fatal("reached the IPv6 proxy")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := targets(); len(got) != before+1 || got[before] != target {
				t.Fatalf("CONNECT targets = %v, want %s", got, target)
			}
		})
	}
}
