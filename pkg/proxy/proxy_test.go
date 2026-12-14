package proxy

import (
	"net"
	"testing"
	"time"

	"flashcat.cloud/categraf/pkg/netx"
)

// An explicit auto shields PREFER_IPV4_STACK; Proxy keeps the environment.
func TestTCPProxyWithPolicyAutoShieldsEnvironment(t *testing.T) {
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

	auto := "auto"
	policy, err := netx.ResolveFamily(netx.EnvPolicy(), netx.FamilyScope{Source: netx.SourceInstance, Value: &auto})
	if err != nil {
		t.Fatal(err)
	}
	p := &TCPProxy{}
	dialer, err := p.ProxyWithPolicy(policy)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := dialer.DialTimeout("tcp", l.Addr().String(), time.Second)
	if err != nil {
		t.Fatalf("auto policy: %v", err)
	}
	conn.Close()

	env, err := p.Proxy()
	if err != nil {
		t.Fatal(err)
	}
	if conn, err := env.DialTimeout("tcp", l.Addr().String(), time.Second); err == nil {
		conn.Close()
		t.Fatal("PREFER_IPV4_STACK dialer reached an IPv6 literal")
	}
}
