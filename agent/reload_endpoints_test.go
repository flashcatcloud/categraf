package agent

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"flashcat.cloud/categraf/config"
	"flashcat.cloud/categraf/inputs"
)

type reconfiguredModule struct {
	trackedModule
	reconfigured int
}

func (m *reconfiguredModule) Reconfigure(*config.ConfigType, *config.ConfigType) { m.reconfigured++ }

// A changed section restarts a module that has no in-place handler, while a
// reconfigurable module keeps running and an unrelated change restarts nothing.
func TestModuleRebuildAndReconfigure(t *testing.T) {
	orig := modules
	defer func() { modules = orig }()
	persistent, ibexModule := new(trackedModule), new(reconfiguredModule)
	var created []*trackedModule
	modules = []moduleSpec{
		{enabled: func(*config.ConfigType) bool { return true }, create: func() AgentModule { return persistent }},
		{
			enabled: func(c *config.ConfigType) bool { return c.Prometheus != nil && c.Prometheus.Enable },
			create: func() AgentModule {
				m := new(trackedModule)
				created = append(created, m)
				return m
			},
			rebuild: modules[2].rebuild,
		},
		{enabled: func(c *config.ConfigType) bool { return c.Ibex != nil && c.Ibex.Enable }, create: func() AgentModule { return ibexModule }},
	}
	base := &config.ConfigType{Prometheus: &config.Prometheus{Enable: true, LogLevel: "info"}, Ibex: &config.IbexConfig{Enable: true, Servers: []string{"a:1"}}}
	initial := modules[1].create()
	a := &Agent{agents: []AgentModule{persistent, initial, ibexModule}, unavailable: map[int]bool{}}
	step := func(old, next *config.ConfigType) {
		t.Helper()
		apply, err := a.prepare(old, next, false)
		if err != nil {
			t.Fatal(err)
		}
		if err := apply(); err != nil {
			t.Fatal(err)
		}
	}
	labels := *base
	labels.Global.Labels = map[string]string{"Region": "west"}
	step(base, &labels)
	if len(created) != 1 || created[0].stops != 0 || ibexModule.stops != 0 {
		t.Fatal("unrelated change restarted a module")
	}
	servers := labels
	servers.Ibex = &config.IbexConfig{Enable: true, Servers: []string{"b:1"}}
	step(&labels, &servers)
	if ibexModule.stops != 0 || ibexModule.reconfigured != 2 {
		t.Fatalf("ibex restarted or not reconfigured: %+v", ibexModule)
	}
	scrape := servers
	scrape.Prometheus = &config.Prometheus{Enable: true, LogLevel: "warn"}
	step(&servers, &scrape)
	if len(created) != 2 || created[0].stops != 1 || created[1].starts != 1 || persistent.stops != 0 {
		t.Fatal("changed [prometheus] did not restart the embedded agent")
	}
	off := scrape
	off.Prometheus = &config.Prometheus{Enable: false}
	off.Ibex = &config.IbexConfig{Enable: false}
	step(&scrape, &off)
	if created[1].stops != 1 || ibexModule.stops != 1 || a.agents[1] != nil || a.agents[2] != nil {
		t.Fatal("disabled modules still running")
	}
}

const familyTestInput = "family_reload_test"

func setupFamilyInput(t *testing.T, mode inputs.FamilyMode) {
	t.Helper()
	inputs.InputCreators[familyTestInput] = func() inputs.Input { return &fragmentInput{} }
	inputs.FamilyCapabilities[familyTestInput] = inputs.FamilyCapability{Mode: mode, Missing: "dialer"}
	t.Cleanup(func() {
		delete(inputs.InputCreators, familyTestInput)
		delete(inputs.FamilyCapabilities, familyTestInput)
	})
}

func startAgent(t *testing.T, dir, filters string) *Agent {
	t.Helper()
	t.Setenv("HOSTIP", "127.0.0.1")
	t.Setenv("PREFER_IPV4_STACK", "")
	prev, host := config.Config.Load(), config.HostInfo
	t.Cleanup(func() { config.Config.Store(prev); config.HostInfo = host; config.ResetNetworkFamily() })
	if err := config.InitConfig(dir, 0, false, true, 0, filters); err != nil {
		t.Fatal(err)
	}
	a, err := NewAgent()
	if err != nil {
		t.Fatal(err)
	}
	a.Start()
	t.Cleanup(func() { a.Stop(); a.WaitStopped(time.Second) })
	return a
}

func writeFile(t *testing.T, name, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(name), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
}

// A global address family that a running plugin cannot apply in strict mode
// fails the whole reload; without strict mode the plugin keeps running.
func TestReloadFamilyRejectedByInput(t *testing.T) {
	setupFamilyInput(t, inputs.FamilyExternal)
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "config.toml"), "[global]\n")
	writeFile(t, filepath.Join(dir, "input."+familyTestInput, "a.toml"), "[[instances]]\n")
	a := startAgent(t, dir, familyTestInput)
	ma := a.agents[metricsModule].(*MetricsAgent)
	name := inputs.FormatInputName("local", familyTestInput)
	if r, _ := ma.InputReaders.GetInput(name); len(r) != 1 {
		t.Fatal("input not started")
	}
	before := config.Config.Load()
	writeFile(t, filepath.Join(dir, "config.toml"), "[global]\nip_family='ipv6'\n")
	err := a.Reload()
	if err == nil || !strings.Contains(err.Error(), name) {
		t.Fatalf("strict rejection accepted: %v", err)
	}
	if config.Config.Load() != before || config.MustModuleFamily(config.ModuleAgentWriter).Fixed() {
		t.Fatal("rejected family became active")
	}
	if r, _ := ma.InputReaders.GetInput(name); len(r) != 1 {
		t.Fatal("rejected reload stopped the input")
	}
	writeFile(t, filepath.Join(dir, "config.toml"), "[global]\nip_family='ipv6'\nip_family_strict=false\n")
	if err := a.Reload(); err != nil {
		t.Fatal(err)
	}
	if r, _ := ma.InputReaders.GetInput(name); len(r) != 1 || !config.MustModuleFamily(config.ModuleAgentWriter).Fixed() {
		t.Fatal("non-strict family not applied")
	}
}

type providerRemote struct {
	*httptest.Server
	requests atomic.Int32
	versions chan string
}

func newProviderRemote(t *testing.T) *providerRemote {
	r := &providerRemote{versions: make(chan string, 16)}
	r.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r.requests.Add(1)
		select {
		case r.versions <- req.URL.Query().Get("version"):
		default:
		}
		_, _ = io.WriteString(w, `{"version":"1","configs":{"input.mem":{"v1":{"format":"toml","config":"interval=60"}}}}`)
	}))
	t.Cleanup(r.Close)
	return r
}

func providerConfig(remote string, extra string) string {
	return fmt.Sprintf("[global]\nproviders=['http']\n%s\n[http_provider]\nremote_url=%q\nreload_interval=1\n", extra, remote)
}

// A new provider address is used from the next poll on, with the version
// already received, and the running inputs are kept.
func TestReloadHTTPProviderEndpoint(t *testing.T) {
	a1, b := newProviderRemote(t), newProviderRemote(t)
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "config.toml"), providerConfig(a1.URL, ""))
	a := startAgent(t, dir, "mem")
	ma := a.agents[metricsModule].(*MetricsAgent)
	readers, _ := ma.InputReaders.GetInput("http.mem")
	if readers["v1"] == nil {
		t.Fatal("http input not started")
	}
	writeFile(t, filepath.Join(dir, "config.toml"), providerConfig(b.URL, ""))
	if err := a.Reload(); err != nil {
		t.Fatal(err)
	}
	if b.requests.Load() != 0 || a.agents[metricsModule] != ma {
		t.Fatal("reload fetched immediately or rebuilt the metrics agent")
	}
	seenA := a1.requests.Load()
	select {
	case v := <-b.versions:
		if v != "1" {
			t.Fatalf("version %q, want the cached version", v)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("next poll did not use the new address")
	}
	if a1.requests.Load() != seenA {
		t.Fatal("old address still polled")
	}
	if after, _ := ma.InputReaders.GetInput("http.mem"); after["v1"] != readers["v1"] {
		t.Fatal("provider change restarted its inputs")
	}
}

// Changed plugin address-family settings restart the inputs of a remote
// provider from its cache, without requesting the remote.
func TestReloadFamilyRestartsProviderInputs(t *testing.T) {
	remote := newProviderRemote(t)
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "config.toml"), strings.Replace(providerConfig(remote.URL, ""), "reload_interval=1", "reload_interval=3600", 1))
	a := startAgent(t, dir, "mem")
	ma := a.agents[metricsModule].(*MetricsAgent)
	readers, _ := ma.InputReaders.GetInput("http.mem")
	requests := remote.requests.Load()
	writeFile(t, filepath.Join(dir, "config.toml"), strings.Replace(providerConfig(remote.URL, "ip_family='ipv4'"), "reload_interval=1", "reload_interval=3600", 1))
	if err := a.Reload(); err != nil {
		t.Fatal(err)
	}
	after, _ := ma.InputReaders.GetInput("http.mem")
	if after["v1"] == nil || after["v1"] == readers["v1"] {
		t.Fatal("http input not restarted under the new family")
	}
	if remote.requests.Load() != requests {
		t.Fatal("family change requested the remote")
	}
}
