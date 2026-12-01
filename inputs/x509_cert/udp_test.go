package x509_cert

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/url"
	"runtime"
	"syscall"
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
		{"udp_ipv6", "udp", "udp6", "::1", "false"},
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

func TestGetCertUDPClosedPort(t *testing.T) {
	// ICMP error delivery differs across platforms. Linux and macOS report
	// ECONNREFUSED for a connected UDP socket targeting a closed local port.
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("requires Linux or macOS connected UDP error semantics")
	}
	server, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP("127.0.0.1")})
	if err != nil {
		t.Fatal(err)
	}
	addr := server.LocalAddr().String()
	if err := server.Close(); err != nil {
		t.Fatal(err)
	}
	ins := &Instance{tlsCfg: &tls.Config{}}
	certs, _, err := ins.getCert(&url.URL{Scheme: "udp4", Host: addr}, 3*time.Second)
	if !errors.Is(err, syscall.ECONNREFUSED) {
		t.Fatalf("got %v, want connection refused before the handshake deadline", err)
	}
	if len(certs) != 0 {
		t.Fatal("returned certificates from a closed port")
	}
}

func TestConnectedUDPConnPeerFiltering(t *testing.T) {
	listen := func() *net.UDPConn {
		t.Helper()
		conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP("127.0.0.1")})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		if err := conn.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
			t.Fatal(err)
		}
		return conn
	}
	peer, other := listen(), listen()
	client, err := net.DialUDP("udp", nil, peer.LocalAddr().(*net.UDPAddr))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	conn := connectedUDPConn{client}
	if err := conn.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.WriteTo([]byte("request"), peer.LocalAddr()); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 128)
	n, clientAddr, err := peer.ReadFrom(buf)
	if err != nil || string(buf[:n]) != "request" {
		t.Fatalf("peer received %q, error %v", buf[:n], err)
	}
	if _, err := other.WriteTo([]byte("unexpected source"), clientAddr); err != nil {
		t.Fatal(err)
	}
	if err := conn.SetReadDeadline(time.Now().Add(100 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	_, _, err = conn.ReadFrom(buf)
	var netErr net.Error
	if !errors.As(err, &netErr) || !netErr.Timeout() {
		t.Fatalf("got %v, want timeout after filtering a non-peer datagram", err)
	}
	if err := conn.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := peer.WriteTo([]byte("response"), clientAddr); err != nil {
		t.Fatal(err)
	}
	n, addr, err := conn.ReadFrom(buf)
	if err != nil {
		t.Fatal(err)
	}
	if string(buf[:n]) != "response" || addr.String() != peer.LocalAddr().String() {
		t.Fatalf("received %q from %v, want response from %v", buf[:n], addr, peer.LocalAddr())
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
