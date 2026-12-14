package redis

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"flashcat.cloud/categraf/internal/nettest"
	"flashcat.cloud/categraf/pkg/netx"
)

// TestRedisInstanceFamilyPolicy creates an IPv6 and an IPv4 instance before
// either connects, then checks each one queries and dials only its own family
// across pool reconnects, independent of PREFER_IPV4_STACK.
func TestRedisInstanceFamilyPolicy(t *testing.T) {
	t.Setenv("PREFER_IPV4_STACK", "true")
	counts := nettest.ObserveDNS(t, "example.com.", net.IPv4(127, 0, 0, 1), net.IPv6loopback)
	addr6 := redisServer6(t)
	addr4 := nettest.RedisServer(t, nil)
	_, port6, _ := net.SplitHostPort(addr6)
	_, port4, _ := net.SplitHostPort(addr4)

	ins6 := &Instance{Address: net.JoinHostPort("example.com.", port6)}
	ins6.SetFamilyPolicy(netx.NewFamilyPolicy(netx.FamilyIPv6, netx.SourceInstance))
	ins4 := &Instance{Address: net.JoinHostPort("example.com.", port4)}
	ins4.SetFamilyPolicy(netx.NewFamilyPolicy(netx.FamilyIPv4, netx.SourceInstance))
	for _, ins := range []*Instance{ins6, ins4} {
		if err := ins.Init(); err != nil {
			t.Fatal(err)
		}
		defer ins.client.Close()
	}
	// The policy is captured at Init; the environment no longer matters.
	t.Setenv("PREFER_IPV4_STACK", "false")

	ping := func(ins *Instance) {
		t.Helper()
		for i := 0; i < 2; i++ { // The fixture closes after PING: each Ping redials.
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			err := ins.client.Ping(ctx).Err()
			cancel()
			if err != nil {
				t.Fatalf("%s Ping: %v", ins.FamilyPolicy(), err)
			}
		}
	}
	ping(ins6)
	a6, aaaa6 := counts()
	if a6 != 0 || aaaa6 < 2 {
		t.Fatalf("ipv6 instance: A=%d AAAA=%d", a6, aaaa6)
	}
	ping(ins4)
	if a, aaaa := counts(); a < 2 || aaaa != aaaa6 {
		t.Fatalf("ipv4 instance: A=%d AAAA=%d (before: AAAA=%d)", a, aaaa, aaaa6)
	}
}

// redisServer6 answers PING on [::1] and closes the connection afterwards.
func redisServer6(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp6", "[::1]:0")
	if err != nil {
		t.Skipf("IPv6 loopback unavailable: %v", err)
	}
	var wg sync.WaitGroup
	t.Cleanup(func() {
		_ = listener.Close()
		wg.Wait()
	})
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer conn.Close()
				_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
				command, err := readRESPCommand(bufio.NewReader(conn))
				if err != nil || len(command) == 0 || !strings.EqualFold(command[0], "PING") {
					t.Errorf("unexpected Redis command %v: %v", command, err)
					return
				}
				_, _ = fmt.Fprint(conn, "+PONG\r\n")
			}()
		}
	}()
	return listener.Addr().String()
}

func readRESPCommand(reader *bufio.Reader) ([]string, error) {
	line, err := reader.ReadString('\n')
	if err != nil {
		return nil, err
	}
	if !strings.HasPrefix(line, "*") {
		return nil, fmt.Errorf("RESP array: %q", line)
	}
	n, err := strconv.Atoi(strings.TrimSpace(line[1:]))
	if err != nil || n < 0 {
		return nil, fmt.Errorf("RESP array length: %q", line)
	}
	command := make([]string, n)
	for i := range command {
		length, err := reader.ReadString('\n')
		if err != nil {
			return nil, err
		}
		size, err := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(length, "$")))
		if err != nil || size < 0 {
			return nil, fmt.Errorf("RESP bulk length: %q", length)
		}
		payload := make([]byte, size+2)
		if _, err := io.ReadFull(reader, payload); err != nil {
			return nil, err
		}
		command[i] = string(payload[:size])
	}
	return command, nil
}
