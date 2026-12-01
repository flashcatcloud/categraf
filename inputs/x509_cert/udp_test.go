package x509_cert

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/url"
	"testing"
	"time"

	"github.com/pion/dtls/v3"

	"flashcat.cloud/categraf/internal/nettest"
)

func TestGetCertUDP(t *testing.T) {
	tlsConfig, _ := nettest.TLSFixture(t)
	for _, tc := range []struct {
		name    string
		scheme  string
		network string
		host    string
		ipv4    string
	}{
		{"udp", "udp", "udp4", "127.0.0.1", "false"},
		{"udp_prefer_ipv4", "udp", "udp4", "127.0.0.1", "true"},
		{"udp4", "udp4", "udp4", "127.0.0.1", "false"},
		{"udp6", "udp6", "udp6", "::1", "true"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("PREFER_IPV4_STACK", tc.ipv4)
			addr, result := startDTLSServer(t, tc.network, tc.host, &dtls.Config{
				Certificates: tlsConfig.Certificates,
			})
			ins := &Instance{tlsCfg: &tls.Config{}}
			certs, ocsp, err := ins.getCert(&url.URL{Scheme: tc.scheme, Host: addr}, 3*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			if len(certs) != 1 {
				t.Fatalf("got %d certificates, want 1", len(certs))
			}
			if !bytes.Equal(certs[0].Raw, tlsConfig.Certificates[0].Certificate[0]) {
				t.Fatal("returned certificate does not match the DTLS server certificate")
			}
			if ocsp != nil {
				t.Fatal("unexpected OCSP response for DTLS")
			}
			if err := <-result; err != nil {
				t.Fatalf("server handshake: %v", err)
			}
		})
	}
}

func TestGetCertUDPHandshakeTimeout(t *testing.T) {
	// Keep the UDP port open but never answer the client's handshake.
	server, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP("127.0.0.1")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = server.Close() })
	ins := &Instance{tlsCfg: &tls.Config{}}
	start := time.Now()
	certs, _, err := ins.getCert(&url.URL{Scheme: "udp4", Host: server.LocalAddr().String()}, 100*time.Millisecond)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %v, want handshake deadline exceeded", err)
	}
	if len(certs) != 0 {
		t.Fatal("returned certificates after a failed handshake")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("handshake exceeded configured timeout: %v", elapsed)
	}
}

func TestGetCertUDPHandshakeRejected(t *testing.T) {
	tlsConfig, _ := nettest.TLSFixture(t)
	addr, _ := startDTLSServer(t, "udp4", "127.0.0.1", &dtls.Config{
		Certificates: tlsConfig.Certificates,
		ClientAuth:   dtls.RequireAnyClientCert,
	})
	ins := &Instance{tlsCfg: &tls.Config{}}
	certs, _, err := ins.getCert(&url.URL{Scheme: "udp4", Host: addr}, 3*time.Second)
	if err == nil || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %v, want handshake rejection", err)
	}
	if len(certs) != 0 {
		t.Fatal("returned certificates after a rejected handshake")
	}
}

func startDTLSServer(t *testing.T, network, host string, config *dtls.Config) (string, <-chan error) {
	t.Helper()
	listener, err := dtls.Listen(network, &net.UDPAddr{IP: net.ParseIP(host)}, config)
	if err != nil {
		if network == "udp6" {
			t.Skipf("IPv6 loopback unavailable: %v", err)
		}
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	result := make(chan error, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		conn, err := listener.Accept()
		if err != nil {
			result <- err
			return
		}
		defer conn.Close()
		result <- conn.(*dtls.Conn).HandshakeContext(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		_ = listener.Close()
		<-done
	})
	return listener.Addr().String(), result
}
