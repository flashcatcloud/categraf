package config

import (
	"context"
	"errors"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"flashcat.cloud/categraf/internal/nettest"
)

// gateFirstDNSDial blocks the first DNS dial, which a host IP probe makes
// after it has read the active snapshot and family policy, until release is
// closed. entered is closed when the dial is reached.
func gateFirstDNSDial(t *testing.T) (entered, release chan struct{}) {
	inner := net.DefaultResolver // installed by nettest.ObserveDNS
	entered, release = make(chan struct{}), make(chan struct{})
	var n atomic.Int32
	net.DefaultResolver = &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if n.Add(1) == 1 {
				close(entered)
				<-release
			}
			return inner.Dial(ctx, network, addr)
		},
	}
	t.Cleanup(func() { net.DefaultResolver = inner })
	return entered, release
}

const writerProbe = "\n[[writers]]\nurl='http://probe.invalid.:18080/write'\n"

// setupHostIPRace starts on ip_family=ipv4 with the host IP 127.0.0.1. The
// writer host resolves to 127.0.0.1 and ::1, so the probed IP tells which
// policy the probe used.
func setupHostIPRace(t *testing.T) func(string) {
	prev := HostInfo
	t.Cleanup(func() { HostInfo = prev })
	resetNetworkFamily(t)
	t.Setenv("PREFER_IPV4_STACK", "")
	t.Setenv("HOSTIP", "")
	nettest.ObserveDNS(t, "probe.invalid.", net.IPv4(127, 0, 0, 1), net.IPv6loopback)
	write := setupReload(t, "[global]\nip_family='ipv4'"+writerProbe)
	if err := FreezeNetworkFamily(Config.Load().Global); err != nil {
		t.Fatal(err)
	}
	HostInfo = &HostInfoCache{ip: "127.0.0.1"}
	return write
}

func wait(t *testing.T, what string, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

// A refresh that probed under the previous policy must not overwrite the IP
// a reload to a new policy stored.
func TestHostIPRefreshDoesNotOverwriteReload(t *testing.T) {
	write := setupHostIPRace(t)
	entered, release := gateFirstDNSDial(t)
	refreshed := make(chan struct{})
	go func() { defer close(refreshed); HostInfo.refreshIP() }()
	wait(t, "refresh probe", entered) // refresh is probing under ipv4

	write("[global]\nip_family='ipv6'" + writerProbe)
	reloaded := make(chan struct{})
	var reloadErr error
	go func() { defer close(reloaded); reloadErr = Reload("SIGHUP", prepareNoop) }()
	select {
	case <-reloaded:
		t.Error("reload completed while a refresh was probing under the previous policy")
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	wait(t, "refresh", refreshed)
	wait(t, "reload", reloaded)
	if reloadErr != nil {
		t.Fatal(reloadErr)
	}
	if policy, ip := *Config.Load().Global.IPFamily, HostInfo.GetIP(); policy != "ipv6" || ip != "::1" {
		t.Fatalf("policy=%s host ip=%s, want ipv6 and ::1", policy, ip)
	}
}

// A refresh that starts while a reload is applying must not overwrite the IP
// its rollback restored with one probed under the rejected policy.
func TestHostIPRefreshDoesNotOverwriteRollback(t *testing.T) {
	write := setupHostIPRace(t)
	write("[global]\nip_family='ipv6'" + writerProbe)
	var release chan struct{}
	refreshed := make(chan struct{})
	calls := 0
	err := Reload("SIGHUP", func(*ConfigType, *ConfigType) (func() error, error) {
		return func() error {
			if calls++; calls > 1 {
				return nil // the rollback applies
			}
			// Gate after the reload's own probe, so only the refresh waits.
			var entered chan struct{}
			entered, release = gateFirstDNSDial(t)
			go func() { defer close(refreshed); HostInfo.refreshIP() }()
			select {
			case <-entered:
				t.Error("refresh probed while a reload was applying")
			case <-time.After(100 * time.Millisecond):
			}
			return errors.New("apply failed")
		}, nil
	})
	if err == nil {
		t.Fatal("apply failure accepted")
	}
	close(release)
	wait(t, "refresh", refreshed)
	if policy, ip := *Config.Load().Global.IPFamily, HostInfo.GetIP(); policy != "ipv4" || ip != "127.0.0.1" {
		t.Fatalf("policy=%s host ip=%s, want ipv4 and 127.0.0.1", policy, ip)
	}
}
