package haproxy

import (
	"io"
	"net"
	"testing"
	"time"

	"flashcat.cloud/categraf/internal/nettest"
	"flashcat.cloud/categraf/pkg/netx"
)

// TestStatsSocketIPv6 checks the tcp:// stats socket path: an ipv6 policy
// resolves only AAAA and dials the IPv6 address, even with PREFER_IPV4_STACK.
func TestStatsSocketIPv6(t *testing.T) {
	t.Setenv("PREFER_IPV4_STACK", "true")
	listener, err := net.Listen("tcp6", "[::1]:0")
	if err != nil {
		t.Skipf("IPv6 loopback unavailable: %v", err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			c, err := listener.Accept()
			if err != nil {
				return
			}
			_, _ = io.ReadAll(io.LimitReader(c, int64(len(showStatCmd))))
			_, _ = c.Write([]byte("# pxname,svname\n"))
			_ = c.Close()
		}
	}()
	t.Cleanup(func() { listener.Close(); <-done })
	counts := nettest.ObserveDNS(t, "example.com.", net.IPv4(127, 0, 0, 1), net.IPv6loopback)
	_, port, _ := net.SplitHostPort(listener.Addr().String())

	policy := netx.NewFamilyPolicy(netx.FamilyIPv6, netx.SourceInstance)
	e, err := NewExporter("tcp://example.com.:"+port, true, false, nil, "", 2*time.Second, policy)
	if err != nil {
		t.Fatal(err)
	}
	r, err := e.fetchStat()
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(r)
	_ = r.Close()
	if a, aaaa := counts(); a != 0 || aaaa == 0 {
		t.Fatalf("DNS queries: A=%d AAAA=%d", a, aaaa)
	}
}
