package api

import (
	"net"
	"net/http"
	"testing"
	"time"

	"flashcat.cloud/categraf/config"
)

func resetServer(t *testing.T) {
	t.Helper()
	prev, prevHost := config.Config.Load(), config.HostInfo
	if config.HostInfo == nil {
		config.HostInfo = &config.HostInfoCache{}
	}
	serverMu.Lock()
	server, serverDown = nil, false
	serverMu.Unlock()
	t.Cleanup(func() {
		config.Config.Store(prev)
		config.HostInfo = prevHost
		serverMu.Lock()
		server, serverDown = nil, false
		serverMu.Unlock()
	})
}

func freeAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	return addr
}

// After Shutdown the push API no longer accepts requests.
func TestShutdownStopsIntake(t *testing.T) {
	resetServer(t)
	addr := freeAddr(t)
	config.Config.Store(&config.ConfigType{HTTP: &config.HTTP{Enable: true, Address: addr, RunMode: "release"}})
	done := make(chan struct{})
	go func() {
		defer close(done)
		Start()
	}()
	url := "http://" + addr + "/ping"
	deadline := time.Now().Add(5 * time.Second)
	for {
		resp, err := http.Get(url)
		if err == nil {
			resp.Body.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("server did not start: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}

	Shutdown(time.Second)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Start did not return after Shutdown")
	}
	cli := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	if resp, err := cli.Get(url); err == nil {
		resp.Body.Close()
		t.Fatal("request accepted after Shutdown")
	}
}

// Shutdown before Start keeps the server from starting at all.
func TestShutdownBeforeStart(t *testing.T) {
	resetServer(t)
	addr := freeAddr(t)
	config.Config.Store(&config.ConfigType{HTTP: &config.HTTP{Enable: true, Address: addr, RunMode: "release"}})
	Shutdown(time.Second)
	done := make(chan struct{})
	go func() {
		defer close(done)
		Start()
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Start served after Shutdown")
	}
}
