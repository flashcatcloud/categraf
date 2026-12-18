package agent

import (
	"errors"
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
	"flashcat.cloud/categraf/inputs/snmp"
	"flashcat.cloud/categraf/pkg/netx"
	"flashcat.cloud/categraf/types"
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
			rebuild: modules[prometheusModule].rebuild,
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

type reloadCandidate struct {
	fragmentInput
	Fail    bool `toml:"fail"`
	dropped *int
}

func (in *reloadCandidate) Init() error {
	if in.Fail {
		return errors.New("temporary init failure")
	}
	if len(in.Instances) == 0 {
		return types.ErrInstancesEmpty
	}
	return nil
}

func (in *reloadCandidate) Drop() { (*in.dropped)++ }

func TestLocalInputReplacement(t *testing.T) {
	setupFamilyInput(t, inputs.FamilySupported)
	drops := 0
	inputs.InputCreators[familyTestInput] = func() inputs.Input { return &reloadCandidate{dropped: &drops} }
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "config.toml"), "[global]\n")
	path := filepath.Join(dir, "input."+familyTestInput, "a.toml")
	writeFile(t, path, "[[instances]]\n")
	a := startAgent(t, dir, familyTestInput)
	ma := a.agents[metricsModule].(*MetricsAgent)
	reader := func() *InputReader {
		r, _ := ma.InputReaders.GetInput("local." + familyTestInput)
		return r["default"]
	}
	old := reader()
	if err := a.Reload(); err != nil || old == nil || reader() != old || drops != 0 {
		t.Fatalf("unchanged input restarted: %v", err)
	}
	writeFile(t, path, "fail=true\n[[instances]]\n")
	writeFile(t, filepath.Join(dir, "config.toml"), "[global]\nhostname='updated'")
	if err := a.Reload(); err != nil || config.Config.Load().GetHostname() != "updated" || reader() != old || drops != 1 || config.ReloadMetrics().Degraded != 0 {
		t.Fatalf("failed replacement: err=%v drops=%d", err, drops)
	}
	writeFile(t, path, "# [[instances]]\n")
	if err := ma.reloadLocalInputs([]string{familyTestInput}); err != nil || reader() != nil || drops != 3 {
		t.Fatalf("empty input: err=%v drops=%d", err, drops)
	}
}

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

func TestReloadFamilyRejectsSNMPTarget(t *testing.T) {
	dir := t.TempDir()
	main := filepath.Join(dir, "config.toml")
	path := filepath.Join(dir, "input.snmp", "snmp.toml")
	const target = "[[instances]]\ninterval_times=100\nagents=['udp://192.0.2.1:161']\n"
	writeFile(t, main, "[global]\nip_family='ipv4'")
	writeFile(t, path, target)
	a := startAgent(t, dir, "snmp")
	old := localReader(a, "snmp")
	if old == nil {
		t.Fatal("SNMP did not start")
	}
	before, stats := config.Config.Load(), config.ReloadMetrics()
	writeFile(t, main, "[global]\nip_family='ipv6'")
	for i := range 2 {
		err := a.Reload()
		if err == nil || !strings.Contains(err.Error(), "local.snmp") || strings.Contains(err.Error(), "192.0.2.1") {
			t.Errorf("attempt %d: expected a rejection naming only the input, got %v", i+1, err)
		}
		if config.Config.Load() != before || a.applied[metricsModule] != before || localReader(a, "snmp") != old ||
			config.MustModuleFamily(config.ModuleAgentWriter).Family() != netx.FamilyIPv4 {
			t.Errorf("attempt %d: changed snapshot, applied policy or reader", i+1)
		}
	}
	if now := config.ReloadMetrics(); now.Failure != stats.Failure+2 || now.Success != stats.Success || now.Degraded != stats.Degraded {
		t.Errorf("reload counters: before=%+v after=%+v", stats, now)
	}

	// An explicit instance policy takes precedence over the new global family.
	writeFile(t, path, target+"ip_family='ipv4'\n")
	if err := a.Reload(); err != nil {
		t.Fatal(err)
	}
	active := localReader(a, "snmp")
	if active == nil || config.MustModuleFamily(config.ModuleAgentWriter).Family() != netx.FamilyIPv6 ||
		active.input.(*snmp.Snmp).Instances[0].FamilyPolicy().Family() != netx.FamilyIPv4 {
		t.Fatal("lost the global family or SNMP instance override")
	}
}

func TestReloadFamilyWithBrokenPluginEdit(t *testing.T) {
	dir := t.TempDir()
	main := filepath.Join(dir, "config.toml")
	path := filepath.Join(dir, "input.snmp", "snmp.toml")
	const target = "[[instances]]\ninterval_times=100\nagents=['udp://192.0.2.1:161']\n"
	writeFile(t, main, "[global]\nip_family='ipv4'")
	writeFile(t, path, target)
	a := startAgent(t, dir, "snmp")
	old, before := localReader(a, "snmp"), config.Config.Load()
	if old == nil {
		t.Fatal("SNMP did not start")
	}
	// A broken file must not let the still-active IPv4 target bypass preflight.
	writeFile(t, main, "[global]\nip_family='ipv6'")
	writeFile(t, path, "interval=")
	if err := a.Reload(); err == nil || !strings.Contains(err.Error(), "local.snmp") || config.Config.Load() != before {
		t.Fatalf("skipped last good target: %v", err)
	}
	// The edited target passes static checks, but its translator fails Init.
	// The last good target cannot be restarted under IPv6 either.
	writeFile(t, path, strings.Replace(target, "192.0.2.1", "[2001:db8::1]", 1)+"translator='invalid'\n")
	if err := a.Reload(); err == nil || config.Config.Load() != before || localReader(a, "snmp") != old || config.ReloadMetrics().Degraded != 0 {
		t.Fatalf("failed replacement left stale policy: %v", err)
	}
	// A compatible global change can proceed with the last good files.
	writeFile(t, main, "[global]\nip_family='auto'\nhostname='updated'")
	if err := a.Reload(); err != nil || config.Config.Load().GetHostname() != "updated" {
		t.Fatalf("broken plugin blocked compatible change: %v", err)
	}
	now := localReader(a, "snmp")
	if now == nil || now == old || now.checksum != old.checksum || now.input.(*snmp.Snmp).Instances[0].FamilyPolicy().Fixed() {
		t.Fatal("last good configuration did not adopt the new policy")
	}
	writeFile(t, path, "[[instances]]\nagents=[]")
	writeFile(t, main, "[global]\nip_family='ipv6'")
	if err := a.Reload(); err != nil || localReader(a, "snmp") != nil {
		t.Fatalf("empty target list should stop SNMP: %v", err)
	}
}

func TestReloadFamilyWithUnreadableLocalInput(t *testing.T) {
	for _, mode := range []inputs.FamilyMode{inputs.FamilyExternal, inputs.FamilySupported} {
		t.Run(mode.String(), func(t *testing.T) {
			setupFamilyInput(t, mode)
			dir := t.TempDir()
			main := filepath.Join(dir, "config.toml")
			inputDir := filepath.Join(dir, "input."+familyTestInput)
			writeFile(t, main, "[global]\n")
			body := "[[instances]]\n"
			if mode == inputs.FamilySupported {
				body += "[[instances]]\nip_family='ipv4'\n"
			}
			writeFile(t, filepath.Join(inputDir, "a.toml"), body)
			a := startAgent(t, dir, familyTestInput)
			ma := a.agents[metricsModule].(*MetricsAgent)
			name := "local." + familyTestInput
			old, _ := ma.InputReaders.GetInput(name)
			if old["default"] == nil {
				t.Fatal("input not started")
			}
			if err := os.Symlink("missing", filepath.Join(inputDir, "missing.toml")); err != nil {
				t.Skip(err)
			}
			before := config.Config.Load()
			writeFile(t, main, "[global]\nip_family='ipv6'\n")
			err := a.Reload()
			now, _ := ma.InputReaders.GetInput(name)
			if mode == inputs.FamilyExternal {
				if err == nil || !strings.Contains(err.Error(), name) || config.Config.Load() != before || now["default"] != old["default"] {
					t.Fatalf("strict change bypassed unreadable input: %v", err)
				}
				return
			}
			if err != nil || now["default"] == nil || now["default"] == old["default"] {
				t.Fatalf("input was not rebuilt under the new family: %v", err)
			}
			instances := now["default"].input.(*fragmentInput).Instances
			if len(instances) != 2 || instances[0].FamilyPolicy().Family() != netx.FamilyIPv6 || instances[1].FamilyPolicy().Family() != netx.FamilyIPv4 {
				t.Fatal("lost inherited family or per-instance override")
			}
		})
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

func TestReloadProviderAfterFailedRecovery(t *testing.T) {
	var offline atomic.Bool
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if offline.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = io.WriteString(w, `{"version":"1","configs":{"input.mem":{"v1":{"format":"toml","config":"interval=60"}}}}`)
	}))
	t.Cleanup(remote.Close)
	// Fail after metrics has switched to local. Restoring HTTP also fails
	// until the remote is back, so the snapshot and running agent diverge.
	original := modules
	t.Cleanup(func() { modules = original })
	modules = append(modules[:len(modules):len(modules)], moduleSpec{
		enabled: func(c *config.ConfigType) bool { return c.Global.Hostname == "broken" },
		create:  func() AgentModule { return nil },
	})
	dir := t.TempDir()
	main := filepath.Join(dir, "config.toml")
	base := providerConfig(remote.URL, "")
	writeFile(t, main, base)
	writeFile(t, filepath.Join(dir, "input.mem", "mem.toml"), "interval=60")
	a := startAgent(t, dir, "mem")
	has := func(name string) bool {
		readers, _ := a.agents[metricsModule].(*MetricsAgent).InputReaders.GetInput(name)
		return len(readers) > 0
	}
	offline.Store(true)
	writeFile(t, main, "[global]\nproviders=['local']\nhostname='broken'")
	if err := a.Reload(); err == nil || config.ReloadMetrics().Degraded != 1 || !has("local.mem") {
		t.Fatalf("expected partial application: %v", err)
	}
	writeFile(t, main, base)
	if err := a.Reload(); err == nil || config.ReloadMetrics().Degraded != 1 || !has("local.mem") {
		t.Fatalf("unavailable HTTP provider reported recovered: %v", err)
	}
	offline.Store(false)
	if err := a.Reload(); err != nil || config.ReloadMetrics().Degraded != 0 || !has("http.mem") || has("local.mem") {
		t.Fatalf("failed to restore the HTTP provider: %v", err)
	}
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
	if a.agents[metricsModule] != ma {
		t.Fatal("reload rebuilt the metrics agent")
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
	if err := a.ReloadFrom("paramchange"); err != nil {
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

func TestSIGHUPRefreshesExistingProvider(t *testing.T) {
	remote := newProviderRemote(t)
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "config.toml"), strings.Replace(providerConfig(remote.URL, ""), "reload_interval=1", "reload_interval=3600", 1))
	a := startAgent(t, dir, "mem")
	<-remote.versions
	if err := a.Reload(); err != nil {
		t.Fatal(err)
	}
	select {
	case v := <-remote.versions:
		if v != "1" {
			t.Fatalf("lost cached version: %q", v)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("SIGHUP did not refresh the remote provider")
	}
}

func TestWatchInputFamilyAndFilter(t *testing.T) {
	setupFamilyInput(t, inputs.FamilyExternal)
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "config.toml"), "[global]\n")
	path := filepath.Join(dir, "input."+familyTestInput, "a.toml")
	writeFile(t, path, "[[instances]]\n")
	a := startAgent(t, dir, familyTestInput)
	ma := a.agents[metricsModule].(*MetricsAgent)
	name := "local." + familyTestInput
	before, _ := ma.InputReaders.GetInput(name)
	writeFile(t, path, "[[instances]]\nip_family='ipv4'\n")
	writeFile(t, filepath.Join(dir, "input.cpu", "cpu.toml"), "")
	if err := ma.reloadLocalInputs([]string{familyTestInput, "cpu"}); err == nil {
		t.Fatal("unsupported family accepted")
	}
	after, _ := ma.InputReaders.GetInput(name)
	if before["default"] == nil || after["default"] != before["default"] {
		t.Fatal("old reader lost")
	}
	if _, ok := ma.InputReaders.GetInput("local.cpu"); ok {
		t.Fatal("ignored --inputs filter")
	}
}

func TestParamChangeRefreshesHTTPProvider(t *testing.T) {
	remote := newProviderRemote(t)
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "config.toml"), strings.Replace(providerConfig(remote.URL, ""), "reload_interval=1", "reload_interval=600", 1))
	a := startAgent(t, dir, "mem")
	<-remote.versions
	if err := a.ReloadFrom("paramchange"); err != nil {
		t.Fatal(err)
	}
	select {
	case v := <-remote.versions:
		if v != "1" {
			t.Fatalf("version=%q", v)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("paramchange did not refresh http provider")
	}
}
