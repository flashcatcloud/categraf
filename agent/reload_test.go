package agent

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"flashcat.cloud/categraf/config"
)

func TestReloadLocalInputsAndFlags(t *testing.T) {
	dir := t.TempDir()
	write := func(body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("[global]\ninterval=10")
	t.Setenv("HOSTIP", "127.0.0.1")
	prev, host := config.Config.Load(), config.HostInfo
	t.Cleanup(func() { config.Config.Store(prev); config.HostInfo = host })
	if err := config.InitConfig(dir, 3, true, true, 7, "mem"); err != nil {
		t.Fatal(err)
	}
	a, err := NewAgent()
	if err != nil {
		t.Fatal(err)
	}
	a.Start()
	defer func() { a.Stop(); a.WaitStopped(time.Second) }()
	ma := a.agents[0].(*MetricsAgent)
	for _, name := range []string{"mem", "cpu"} {
		path := filepath.Join(dir, "input."+name)
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(path, "config.toml"), []byte("interval=60"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := a.Reload(); err != nil {
		t.Fatal(err)
	}
	readers, ok := ma.InputReaders.GetInput("local.mem")
	if !ok || len(readers) != 1 || a.agents[0] != ma {
		t.Fatal("unchanged main config should rescan local inputs in place")
	}
	if _, ok := ma.InputReaders.GetInput("local.cpu"); ok {
		t.Fatal("input filter lost")
	}
	write("[global]\nproviders=['unsupported']")
	if a.Reload() == nil {
		t.Fatal("invalid config accepted")
	}
	after, _ := ma.InputReaders.GetInput("local.mem")
	if after["default"] != readers["default"] {
		t.Fatal("rejected reload restarted plugin")
	}
	write("[global]\ninterval=12\nhostname='next'")
	if err := a.Reload(); err != nil {
		t.Fatal(err)
	}
	c := config.Config.Load()
	if c.Interval() != 7*time.Second || !c.DebugMode || c.DebugLevel != 3 || !c.TestMode || c.ConfigDir != dir || c.InputFilters != "mem" || c.GetHostname() != "next" {
		t.Fatal("lost command-line settings")
	}
}

type trackedModule struct{ starts, stops int }

func (m *trackedModule) Start() error { m.starts++; return nil }
func (m *trackedModule) Stop() error  { m.stops++; return nil }

func TestModuleLifecycle(t *testing.T) {
	orig := modules
	defer func() { modules = orig }()
	persistent, optional := new(trackedModule), new(trackedModule)
	modules = []moduleSpec{
		{enabled: func(*config.ConfigType) bool { return true }, create: func() AgentModule { return persistent }},
		{enabled: func(c *config.ConfigType) bool { return c.Ibex != nil && c.Ibex.Enable }, create: func() AgentModule { return optional }},
	}
	a := &Agent{agents: []AgentModule{persistent, nil}}
	off := new(config.ConfigType)
	on := &config.ConfigType{Ibex: &config.IbexConfig{Enable: true}}
	for _, pair := range [][2]*config.ConfigType{{off, on}, {on, on}, {on, off}} {
		apply, err := a.prepare(pair[0], pair[1], false)
		if err != nil {
			t.Fatal(err)
		}
		if err := apply(); err != nil {
			t.Fatal(err)
		}
	}
	if optional.starts != 1 || optional.stops != 1 || persistent.starts != 0 || persistent.stops != 0 {
		t.Fatal("unexpected module restart")
	}
}

func TestReloadProviderRollback(t *testing.T) {
	var unavailable atomic.Bool
	var requests atomic.Int32
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if q := r.URL.Query(); q.Get("agent_hostname") != "http-node" || q.Get("Region") != "http-region" {
			t.Error("provider did not receive the candidate hostname and labels")
		}
		if unavailable.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, `{"error":"unavailable"}`)
			return
		}
		_, _ = io.WriteString(w, `{"version":"1","configs":{"input.mem":{"v1":{"format":"toml","config":"interval=60"}}}}`)
	}))
	defer remote.Close()
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "input.mem"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "input.mem", "mem.toml"), []byte("interval=60"), 0600); err != nil {
		t.Fatal(err)
	}
	write := func(provider string) {
		body := fmt.Sprintf(`[global]
providers=[%[1]q]
hostname="%[1]s-node"
[global.labels]
Region="%[1]s-region"
[http_provider]
remote_url=%[2]q
`, provider, remote.URL)
		if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("local")
	prev, host := config.Config.Load(), config.HostInfo
	t.Cleanup(func() { config.Config.Store(prev); config.HostInfo = host })
	t.Setenv("HOSTIP", "127.0.0.1")
	if err := config.InitConfig(dir, 0, false, true, 0, ""); err != nil {
		t.Fatal(err)
	}
	a, err := NewAgent()
	if err != nil {
		t.Fatal(err)
	}
	a.Start()
	defer func() { a.Stop(); a.WaitStopped(time.Second) }()
	old, before := config.Config.Load(), config.ReloadMetrics()
	local := a.agents[0].(*MetricsAgent)
	readers, _ := local.InputReaders.GetInput("local.mem")
	if readers["default"] == nil {
		t.Fatal("local input not started")
	}
	write("http")
	unavailable.Store(true)
	if err := a.Reload(); err == nil {
		t.Fatal("unavailable provider accepted")
	}
	if after := config.ReloadMetrics(); after.Failure != before.Failure+1 || after.Success != before.Success || after.Degraded != 0 {
		t.Fatalf("unexpected counters after 503: %+v", after)
	}
	current, _ := local.InputReaders.GetInput("local.mem")
	if config.Config.Load() != old || a.agents[0] != local || current["default"] != readers["default"] {
		t.Fatal("failed provider switch interrupted local collection")
	}
	unavailable.Store(false)
	if err := a.Reload(); err != nil {
		t.Fatal(err)
	}
	httpReaders, _ := a.agents[0].(*MetricsAgent).InputReaders.GetInput("http.mem")
	if httpReaders["v1"] == nil || requests.Load() != 2 || config.Config.Load().GetHostname() != "http-node" {
		t.Fatal("successful switch should use the first response without refetching")
	}
	write("local")
	if err := a.Reload(); err != nil {
		t.Fatal(err)
	}
}

func TestWatchHeartbeatReload(t *testing.T) {
	got := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got <- struct{}{}
		_, _ = io.WriteString(w, "{}")
	}))
	t.Cleanup(srv.Close)
	const main = "[global]\nwatch_configs=true\n"
	e := newWatchEnv(t, main)
	next := main + fmt.Sprintf("[heartbeat]\nenable=true\ninterval=60\nurl=%q\n", srv.URL)
	prev := config.Config.Load()
	failures := config.ReloadMetrics().Failure
	e.replace("config.toml", next+"http_proxy='://invalid'")
	e.settle(1)
	if config.Config.Load() != prev || config.ReloadMetrics().Failure != failures+1 {
		t.Fatal("file watch bypassed heartbeat validation")
	}
	e.replace("config.toml", next)
	e.settle(2)
	select {
	case <-got:
	case <-time.After(9 * time.Second):
		t.Fatal("file watch did not start the new heartbeat")
	}
}

func TestHeartbeatReload(t *testing.T) {
	dir := t.TempDir()
	got := make(chan string, 10)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, pass, _ := r.BasicAuth()
		got <- r.URL.Path + ":" + pass
		_, _ = io.WriteString(w, "{}")
	}))
	defer srv.Close()
	write := func(name string, enable bool, interval int, extra string) {
		body := fmt.Sprintf(`[heartbeat]
enable=%t
interval=%d
url=%q
basic_auth_user="agent"
basic_auth_pass=%q
%s
`, enable, interval, srv.URL+"/"+name, name, extra)
		if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	wait := func(name string) {
		t.Helper()
		select {
		case v := <-got:
			if v != "/"+name+":"+name {
				t.Fatalf("unexpected heartbeat %q", v)
			}
		case <-time.After(9 * time.Second):
			t.Fatal("missing heartbeat")
		}
	}
	prev, host := config.Config.Load(), config.HostInfo
	t.Cleanup(func() { config.Config.Store(prev); config.HostInfo = host })
	t.Setenv("HOSTIP", "127.0.0.1")
	write("first", true, 60, "")
	if err := config.InitConfig(dir, 0, false, true, 0, "mem"); err != nil {
		t.Fatal(err)
	}
	a, err := NewAgent()
	if err != nil {
		t.Fatal(err)
	}
	a.Start()
	defer a.Stop()
	wait("first")
	first := a.heartbeat
	write("second", true, 4, "http_proxy='://invalid'")
	if a.Reload() == nil || a.heartbeat != first {
		t.Fatal("accepted invalid proxy")
	}
	write("second", true, 4, "")
	if err := a.Reload(); err != nil {
		t.Fatal(err)
	}
	wait("second")
	write("second", false, 4, "")
	if err := a.Reload(); err != nil || a.heartbeat != nil {
		t.Fatal("failed to disable heartbeat")
	}
	write("third", true, 4, "")
	if err := a.Reload(); err != nil {
		t.Fatal(err)
	}
	wait("third")
}
