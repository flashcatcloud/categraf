//go:build !no_ibex

package client

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"flashcat.cloud/categraf/pkg/netx"
)

// A caller waiting for a server gives up once its context ends or ibex has
// stopped, instead of retrying in the background forever.
func TestCallStopsWaiting(t *testing.T) {
	t.Cleanup(func() { Configure(nil) })
	Configure(&Settings{Servers: []string{"127.0.0.1:1"}})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- CallContext(ctx, "Server.Report", nil, new(string)) }()
	time.Sleep(100 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("call ignored its context")
	}
	Configure(nil)
	if err := Call("Server.Report", nil, new(string)); !errors.Is(err, ErrDisabled) {
		t.Fatalf("err = %v, want ErrDisabled", err)
	}
}

// A server that accepts but never answers Ping neither holds the connection
// lock past cancellation nor keeps CloseCli waiting.
func TestCancelDuringPing(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	accepted := make(chan net.Conn, 4)
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			accepted <- c
		}
	}()
	t.Cleanup(func() { Configure(nil) })
	Configure(&Settings{Servers: []string{l.Addr().String()}, Family: netx.FamilyPolicy{}})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- CallContext(ctx, "Server.Report", nil, new(string)) }()
	select {
	case c := <-accepted:
		defer c.Close()
	case <-time.After(5 * time.Second):
		t.Fatal("no connection")
	}
	cancel()
	closed := make(chan struct{})
	go func() { CloseCli(); close(closed) }()
	select {
	case <-closed:
	case <-time.After(time.Second):
		t.Fatal("CloseCli waited for a cancelled handshake")
	}
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
}
