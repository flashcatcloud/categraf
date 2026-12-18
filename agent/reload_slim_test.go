//go:build no_ibex && !no_prometheus

package agent

import (
	"fmt"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"flashcat.cloud/categraf/config"
)

func slimFreeAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().String()
}

func slimServing(addr string) bool {
	c := http.Client{Timeout: time.Second}
	resp, err := c.Get("http://" + addr + "/-/ready")
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

func slimWaitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// In a build without ibex, a reload that changes [prometheus] and enables
// [ibex] is refused before the running Prometheus is touched.
func TestSlimReloadEnablingIbexKeepsPrometheus(t *testing.T) {
	dir := t.TempDir()
	scrape := filepath.Join(dir, "scrape.yaml")
	writeFile(t, scrape, "global: {}\n")
	addr := slimFreeAddr(t)
	write := func(level string, ibex bool) {
		body := fmt.Sprintf("[global]\nproviders=['local']\n\n[prometheus]\nenable=true\nscrape_config_file=%q\nweb_address=%q\nwal_storage_path=%q\nlog_level=%q\n",
			scrape, addr, filepath.Join(dir, "wal"), level)
		if ibex {
			body += "\n[ibex]\nenable=true\nservers=['127.0.0.1:1']\n"
		}
		writeFile(t, filepath.Join(dir, "config.toml"), body)
	}
	write("error", false)
	a := startAgent(t, dir, "mem")
	slimWaitFor(t, "prometheus ready", func() bool { return slimServing(addr) })
	before, running := config.Config.Load(), a.agents[prometheusModule]

	write("warn", true)
	err := a.Reload()
	if err == nil || !strings.HasPrefix(err.Error(), "ibex: not included in this build") {
		t.Fatalf("unexpected result: %v", err)
	}
	if config.Config.Load() != before || a.agents[prometheusModule] != running || config.ReloadMetrics().Degraded != 0 {
		t.Fatal("refused reload touched the running configuration")
	}
	if !slimServing(addr) {
		t.Fatal("prometheus stopped serving")
	}

	// The [prometheus] change alone applies.
	write("warn", false)
	if err := a.Reload(); err != nil {
		t.Fatal(err)
	}
	slimWaitFor(t, "prometheus ready after restart", func() bool { return slimServing(addr) })
}
