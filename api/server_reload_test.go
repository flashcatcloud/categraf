package api

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"flashcat.cloud/categraf/config"
)

func httpConfig(addr string) *config.ConfigType {
	return &config.ConfigType{HTTP: &config.HTTP{Enable: true, Address: addr, RunMode: "release"}}
}

func reload(t *testing.T, next *config.ConfigType) error {
	t.Helper()
	commit, _, err := Prepare(config.Config.Load(), next)
	if err != nil {
		return err
	}
	config.Config.Store(next)
	commit()
	return nil
}

func ping(addr string) error {
	cli := &http.Client{Timeout: time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	resp, err := cli.Get("http://" + addr + "/ping")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("status %d", resp.StatusCode)
	}
	return nil
}

func startAt(t *testing.T, addr string) {
	t.Helper()
	resetServer(t)
	config.Config.Store(httpConfig(addr))
	Start()
	t.Cleanup(func() { Shutdown(time.Second) })
	if err := ping(addr); err != nil {
		t.Fatal(err)
	}
}

// A request in progress on the old address completes after the switch, the
// new address serves, and the old address no longer listens.
func TestReloadMovesListenAddress(t *testing.T) {
	x, y := freeAddr(t), freeAddr(t)
	startAt(t, x)
	conn, err := net.Dial("tcp", x)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := io.WriteString(conn, "GET /ping HTTP/1.1\r\nHost: test\r\n"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond) // let the old server pick up the request
	switched := make(chan error, 1)
	go func() { switched <- reload(t, httpConfig(y)) }()
	deadline := time.Now().Add(time.Second)
	for ping(y) != nil && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := io.WriteString(conn, "Connection: close\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("request in progress lost during the switch: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if err := <-switched; err != nil {
		t.Fatal(err)
	}
	if err := ping(y); err != nil {
		t.Fatal(err)
	}
	if ping(x) == nil {
		t.Fatal("old address still listening")
	}
}

// A new address already in use fails the reload and keeps the old server.
func TestReloadAddressInUse(t *testing.T) {
	x := freeAddr(t)
	startAt(t, x)
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	prev := config.Config.Load()
	if err := reload(t, httpConfig(busy.Addr().String())); err == nil {
		t.Fatal("reload succeeded on an address in use")
	}
	if config.Config.Load() != prev {
		t.Fatal("failed preparation changed the configuration")
	}
	if err := ping(x); err != nil {
		t.Fatalf("old server stopped: %v", err)
	}
	for _, c := range []*config.HTTP{
		{Enable: true, Address: x, RunMode: "Release"},
		{Enable: true, Address: x, CertFile: "missing.crt", KeyFile: "missing.key"},
	} {
		if reload(t, &config.ConfigType{HTTP: c}) == nil {
			t.Fatalf("accepted invalid section %+v", c)
		}
	}
	if err := ping(x); err != nil {
		t.Fatalf("old server stopped: %v", err)
	}
}

func TestReloadEnableAndDisable(t *testing.T) {
	resetServer(t)
	t.Cleanup(func() { Shutdown(time.Second) })
	addr := freeAddr(t)
	off := &config.ConfigType{HTTP: &config.HTTP{Enable: false, Address: addr}}
	config.Config.Store(off)
	Start()
	if ping(addr) == nil {
		t.Fatal("disabled server listening")
	}
	if err := reload(t, httpConfig(addr)); err != nil {
		t.Fatal(err)
	}
	if err := ping(addr); err != nil {
		t.Fatal(err)
	}
	if err := reload(t, off); err != nil {
		t.Fatal(err)
	}
	if ping(addr) == nil {
		t.Fatal("server still listening after disable")
	}
	if err := reload(t, httpConfig(addr)); err != nil {
		t.Fatal(err)
	}
	if err := ping(addr); err != nil {
		t.Fatal(err)
	}
}

// Rebuilding on the same address keeps the socket: concurrent requests are
// never refused, and an unchanged section keeps the running server.
func TestReloadSameAddressKeepsListening(t *testing.T) {
	addr := freeAddr(t)
	startAt(t, addr)
	serverMu.Lock()
	first := server
	serverMu.Unlock()
	if err := reload(t, httpConfig(addr)); err != nil {
		t.Fatal(err)
	}
	serverMu.Lock()
	unchanged := server == first
	serverMu.Unlock()
	if !unchanged {
		t.Fatal("unchanged section rebuilt the server")
	}

	var stop atomic.Bool
	var failures, requests atomic.Int64
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !stop.Load() {
				requests.Add(1)
				if err := ping(addr); err != nil {
					if failures.Add(1) < 4 {
						t.Log(err)
					}
				}
			}
		}()
	}
	for i := 1; i <= 5; i++ {
		c := httpConfig(addr)
		c.HTTP.ReadTimeout, c.HTTP.PrintAccess = i, i%2 == 0
		if err := reload(t, c); err != nil {
			t.Fatal(err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	stop.Store(true)
	wg.Wait()
	if failures.Load() != 0 {
		t.Fatalf("%d of %d requests failed while rebuilding on the same address", failures.Load(), requests.Load())
	}
	serverMu.Lock()
	timeout := server.srv.ReadTimeout
	serverMu.Unlock()
	if timeout != 5*time.Second {
		t.Fatalf("read timeout %s, want 5s", timeout)
	}
}

func TestPrepareErrorKeepsAddressOnly(t *testing.T) {
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	resetServer(t)
	_, _, err = Prepare(nil, httpConfig(busy.Addr().String()))
	if err == nil || !strings.Contains(err.Error(), "http.address") {
		t.Fatalf("unexpected error %v", err)
	}
}

// A push accepted before [http] is removed completes with the settings of
// the server that accepted it, after the new snapshot has no [http].
func TestReloadRemovingSectionDrainsPush(t *testing.T) {
	addr := freeAddr(t)
	startAt(t, addr)
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	body := "drain_test{k=\"v\"} 1\n"
	if _, err := fmt.Fprintf(conn, "POST /api/push/pushgateway HTTP/1.1\r\nHost: test\r\nContent-Type: text/plain\r\nContent-Length: %d\r\n", len(body)); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	switched := make(chan error, 1)
	go func() { switched <- reload(t, &config.ConfigType{TestMode: true}) }()
	deadline := time.Now().Add(time.Second)
	for config.Config.Load().HTTP != nil && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := io.WriteString(conn, "Connection: close\r\n\r\n"+body); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("push lost while draining: %v", err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(out), "forwarding") {
		t.Fatalf("status %d: %s", resp.StatusCode, out)
	}
	if err := <-switched; err != nil {
		t.Fatal(err)
	}
	if ping(addr) == nil {
		t.Fatal("removed section still listening")
	}
}

func TestIncompleteCertificatePairUsesPlainHTTP(t *testing.T) {
	resetServer(t)
	addr := freeAddr(t)
	c := httpConfig(addr)
	c.HTTP.CertFile = "unused.crt"
	config.Config.Store(c)
	Start()
	t.Cleanup(func() { Shutdown(time.Second) })
	if err := ping(addr); err != nil {
		t.Fatal(err)
	}
	c = httpConfig(addr)
	c.HTTP.KeyFile = "unused.key"
	if err := reload(t, c); err != nil {
		t.Fatal(err)
	}
	if err := ping(addr); err != nil {
		t.Fatal(err)
	}
}
