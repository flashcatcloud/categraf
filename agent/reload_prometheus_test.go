//go:build !no_logs && !no_prometheus

package agent

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"flashcat.cloud/categraf/config"
	"flashcat.cloud/categraf/prometheus"
)

func busyAddr(t *testing.T) net.Listener {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	return l
}

func promServing(addr string) bool {
	resp, err := http.Get("http://" + addr + "/-/ready")
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

// An embedded Prometheus that failed at boot must not block reloads of
// other sections, nor turn a rejected [prometheus] change into a degraded
// rollback. An unchanged section is retried on every reload.
func TestReloadWithDeadPrometheus(t *testing.T) {
	f := newLogFixture(t)
	f.append("")
	scrape := filepath.Join(f.dir, "scrape.yaml")
	writeFile(t, scrape, "global: {}\n")
	busy := busyAddr(t)
	items := func(addr string) string {
		return fmt.Sprintf("[[logs.items]]\ntype='file'\npath=%q\n\n[prometheus]\nenable=true\nscrape_config_file=%q\nweb_address=%q\nwal_storage_path=%q\nlog_level='error'\n",
			filepath.Join(f.dir, "input.log"), scrape, addr, filepath.Join(f.dir, "wal"))
	}
	a := f.start(items(busy.Addr().String()))
	if !prometheus.Exited() {
		t.Fatal("prometheus started on an address in use")
	}

	f.configure("send_type='http'\nscan_period=7", items(busy.Addr().String()))
	if err := a.Reload(); err != nil {
		t.Fatalf("unrelated reload failed: %v", err)
	}
	if config.Config.Load().Logs.ScanPeriod != 7 || config.ReloadMetrics().Degraded != 0 {
		t.Fatalf("scan_period=%d degraded=%d", config.Config.Load().Logs.ScanPeriod, config.ReloadMetrics().Degraded)
	}

	// A changed section that also fails is rejected, and the rollback to the
	// section that was never running does not degrade the agent.
	other := busyAddr(t)
	before := config.Config.Load()
	f.configure("send_type='http'\nscan_period=8", items(other.Addr().String()))
	if a.Reload() == nil {
		t.Fatal("reload succeeded with prometheus on an address in use")
	}
	if config.Config.Load() != before || config.ReloadMetrics().Degraded != 0 {
		t.Fatalf("rollback did not restore the previous configuration, degraded=%d", config.ReloadMetrics().Degraded)
	}

	// Once the address is free, an unrelated reload brings Prometheus up.
	addr := busy.Addr().String()
	busy.Close()
	f.configure("send_type='http'\nscan_period=9", items(addr))
	if err := a.Reload(); err != nil {
		t.Fatalf("reload failed: %v", err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for !promServing(addr) {
		if time.Now().After(deadline) {
			t.Fatal("prometheus was not retried")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// Preparation errors name the module without exposing the configuration.
func TestReloadNamesFailedModule(t *testing.T) {
	f := newLogFixture(t)
	items := fmt.Sprintf("[[logs.items]]\ntype='file'\npath=%q\n", filepath.Join(f.dir, "input.log"))
	a := f.start(items)
	heartbeat := "\n[heartbeat]\nenable=true\nurl='https://user:secret@127.0.0.1:1/v1/n9e/heartbeat'\ntls_ca='/nonexistent/ca.pem'\n"
	f.configure("send_type='http'", items+heartbeat)
	err := a.Reload()
	if err == nil || !strings.HasPrefix(err.Error(), "heartbeat: cannot load tls settings") || !strings.Contains(err.Error(), "/nonexistent/ca.pem") || strings.Contains(err.Error(), "secret") {
		t.Fatalf("unexpected reason: %v", err)
	}
	f.configure("send_type='http'\nscan_period=-1", items)
	if err := a.Reload(); err == nil || err.Error() != "logs: invalid logs limits" {
		t.Fatalf("unexpected reason: %v", err)
	}
}

type replayingModule struct {
	trackedModule
	replay bool
}

func (m *replayingModule) replaying() bool { return m.replay }

// A reload that would restart a module still replaying its WAL is refused
// before any module is touched, instead of waiting for the replay.
func TestReloadRefusedDuringReplay(t *testing.T) {
	orig := modules
	defer func() { modules = orig }()
	prom := &replayingModule{replay: true}
	modules = []moduleSpec{{enabled: orig[prometheusModule].enabled, create: func() AgentModule { return prom }, rebuild: orig[prometheusModule].rebuild, retryDead: true}}
	base := &config.ConfigType{Prometheus: &config.Prometheus{Enable: true, LogLevel: "info"}}
	a := &Agent{agents: []AgentModule{prom}, applied: []*config.ConfigType{base}, unavailable: map[int]bool{}}

	labels := *base
	labels.Global.Labels = map[string]string{"region": "west"}
	if err := a.checkReplaying(base, &labels); err != nil {
		t.Fatalf("unrelated change refused: %v", err)
	}
	for _, p := range []*config.Prometheus{{Enable: true, LogLevel: "warn"}, {Enable: false}} {
		next := *base
		next.Prometheus = p
		err := a.checkReplaying(base, &next)
		var reason *config.PrepareError
		if !errors.As(err, &reason) || !strings.Contains(reason.Reason, "replaying") || prom.stops != 0 {
			t.Fatalf("restart during replay not refused: %v", err)
		}
	}
	prom.replay = false
	next := *base
	next.Prometheus = &config.Prometheus{Enable: true, LogLevel: "warn"}
	if err := a.checkReplaying(base, &next); err != nil {
		t.Fatal(err)
	}
}
