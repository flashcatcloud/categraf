package mtail

import (
	"net"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"flashcat.cloud/categraf/inputs"
)

func progDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "lines.mtail"), []byte("counter lines\n/$/ {\n  lines++\n}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func freeAddr(t *testing.T, network string) string {
	t.Helper()
	if network == "udp" {
		c, err := net.ListenPacket("udp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		return c.LocalAddr().String()
	}
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().String()
}

func canBind(network, addr string) bool {
	if network == "udp" {
		c, err := net.ListenPacket("udp4", addr)
		if err != nil {
			return false
		}
		c.Close()
		return true
	}
	l, err := net.Listen("tcp4", addr)
	if err != nil {
		return false
	}
	l.Close()
	return true
}

func initInput(t *testing.T, logs ...string) (*MTail, error) {
	t.Helper()
	m := &MTail{Instances: []*Instance{{Progs: progDir(t), Logs: logs}}}
	err := m.Instances[0].Init()
	if err == nil {
		m.Instances[0].SetInitialized()
	}
	return m, err
}

// Drop must release socket sources before it returns, including a TCP
// listener that never accepted a connection, so a replacement can bind them.
func TestDropReleasesSockets(t *testing.T) {
	for _, network := range []string{"udp", "tcp"} {
		t.Run(network, func(t *testing.T) {
			addr := freeAddr(t, network)
			m, err := initInput(t, network+"://"+addr)
			if err != nil {
				t.Fatal(err)
			}
			if !inputs.IsExclusive(m) {
				t.Fatal("socket source must stop before its replacement starts")
			}
			if canBind(network, addr) {
				t.Fatal("socket not bound")
			}
			inputs.MayDrop(m)
			if !canBind(network, addr) {
				t.Fatal("socket still bound after Drop")
			}
			inputs.MayDrop(m) // a second drop is harmless
		})
	}
}

// An Init that fails on a later source releases the sources already opened.
func TestFailedInitReleasesSockets(t *testing.T) {
	addr := freeAddr(t, "udp")
	busy, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	if _, err := initInput(t, "udp://"+addr, "udp://"+busy.LocalAddr().String()); err == nil {
		t.Fatal("busy socket accepted")
	}
	if !canBind("udp", addr) {
		t.Fatal("first socket still bound after failed Init")
	}
}

func TestDropStopsFileTailer(t *testing.T) {
	logFile := filepath.Join(t.TempDir(), "app.log")
	if err := os.WriteFile(logFile, []byte("a\n"), 0600); err != nil {
		t.Fatal(err)
	}
	before := runtime.NumGoroutine()
	for i := 0; i < 3; i++ {
		m, err := initInput(t, logFile)
		if err != nil {
			t.Fatal(err)
		}
		if inputs.IsExclusive(m) {
			t.Fatal("file sources need no exclusive replacement")
		}
		inputs.MayDrop(m)
	}
	deadline := time.Now().Add(5 * time.Second)
	for runtime.NumGoroutine() > before+2 {
		if time.Now().After(deadline) {
			t.Fatalf("goroutines leaked: %d before, %d after", before, runtime.NumGoroutine())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// Only instances that Init started are dropped.
func TestDropSkipsUninitialized(t *testing.T) {
	m := &MTail{Instances: []*Instance{{}}}
	inputs.MayDrop(m)
}
