//go:build !no_prometheus

package prometheus

import (
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	coreconfig "flashcat.cloud/categraf/config"
)

func freeAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().String()
}

func waitReady(addr string) error {
	deadline := time.Now().Add(10 * time.Second)
	for {
		resp, err := http.Get("http://" + addr + "/-/ready")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
			err = fmt.Errorf("status %d", resp.StatusCode)
		}
		if time.Now().After(deadline) {
			return err
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// The embedded agent stops, restarts with new settings and reports a set-up
// failure instead of exiting the process.
func TestRestartWithNewSettings(t *testing.T) {
	dir := t.TempDir()
	scrape := filepath.Join(dir, "scrape.yaml")
	if err := os.WriteFile(scrape, []byte("global:\n  scrape_interval: 15s\n"), 0600); err != nil {
		t.Fatal(err)
	}
	prev := coreconfig.Config.Load()
	t.Cleanup(func() { Stop(); coreconfig.Config.Store(prev) })
	use := func(addr string) {
		coreconfig.Config.Store(&coreconfig.ConfigType{Prometheus: &coreconfig.Prometheus{
			Enable: true, LogLevel: "error", ScrapeConfigFile: scrape, WebAddress: addr, StoragePath: filepath.Join(dir, "wal"),
		}})
	}

	first := freeAddr(t)
	use(first)
	output := log.Writer()
	if err := Start(); err != nil {
		t.Fatal(err)
	}
	if log.Writer() != output {
		t.Fatal("embedded prometheus took over the process log")
	}
	// Start returns once ready, so no polling is needed.
	resp, err := http.Get("http://" + first + "/-/ready")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("start returned before ready: status %d", resp.StatusCode)
	}
	Stop()
	if _, err := http.Get("http://" + first + "/-/ready"); err == nil {
		t.Fatal("stopped agent still serving")
	}

	second := freeAddr(t)
	use(second)
	if err := Start(); err != nil {
		t.Fatalf("restart failed: %v", err)
	}
	if err := waitReady(second); err != nil {
		t.Fatalf("restart not ready: %v", err)
	}
	Stop()

	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	use(busy.Addr().String())
	if Start() == nil {
		t.Fatal("started on an address in use")
	}
	missing := freeAddr(t)
	coreconfig.Config.Store(&coreconfig.ConfigType{Prometheus: &coreconfig.Prometheus{
		Enable: true, LogLevel: "error", ScrapeConfigFile: filepath.Join(dir, "missing.yaml"), WebAddress: missing, StoragePath: filepath.Join(dir, "wal"),
	}})
	if Start() == nil {
		t.Fatal("started without a scrape configuration")
	}
	if _, err := http.Get("http://" + missing + "/-/ready"); err == nil {
		t.Fatal("failed start left the agent serving")
	}
	use(second)
	if err := Start(); err != nil {
		t.Fatalf("start after a failed start: %v", err)
	}
	if err := waitReady(second); err != nil {
		t.Fatal(err)
	}
}
