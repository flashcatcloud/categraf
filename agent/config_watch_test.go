package agent

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fsnotify/fsnotify"

	"flashcat.cloud/categraf/config"
	"flashcat.cloud/categraf/pkg/logx"
)

func TestWatchRelevant(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "conf")
	cw := &configWatcher{dir: dir}
	for name, want := range map[string]bool{
		"config.toml":              true,
		"logs.toml":                true,
		"extra.yaml":               true,
		"extra.yml":                true,
		"extra.json":               true,
		"..data":                   true,
		"config.toml~":             false,
		".config.toml.swp":         false,
		".#config.toml":            false,
		"4913":                     false,
		"categraf.log":             false,
		"input.mem/mem.toml":       true,
		"input.mem/..data":         true,
		"input.mem/.mem.toml.swp":  false,
		"input.mem/sub/mem.toml":   false,
		"zbx_templates/a.toml":     false,
		"zbx_templates/input.toml": false,
	} {
		ev := fsnotify.Event{Name: filepath.Join(dir, name), Op: fsnotify.Write}
		if got := cw.relevant(ev); got != want {
			t.Errorf("%s: relevant=%t, want %t", name, got, want)
		}
	}
	if cw.relevant(fsnotify.Event{Name: filepath.Join(dir, "config.toml"), Op: fsnotify.Chmod}) {
		t.Error("a permission change is not a configuration change")
	}
}

type logCapture struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *logCapture) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *logCapture) count(s string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Count(l.buf.String(), s)
}

type watchEnv struct {
	t    *testing.T
	dir  string
	a    *Agent
	logs *logCapture
}

func newWatchEnv(t *testing.T, main string) *watchEnv {
	quiet, maxDelay := watchQuiet, watchMaxDelay
	watchQuiet, watchMaxDelay = 200*time.Millisecond, 2*time.Second
	t.Cleanup(func() { watchQuiet, watchMaxDelay = quiet, maxDelay })
	logs := new(logCapture)
	logx.SetOutput(logs)
	t.Cleanup(func() { logx.SetOutput(os.Stderr) })

	e := &watchEnv{t: t, dir: t.TempDir(), logs: logs}
	e.write("config.toml", main)
	t.Setenv("HOSTIP", "127.0.0.1")
	prev, host := config.Config.Load(), config.HostInfo
	t.Cleanup(func() { config.Config.Store(prev); config.HostInfo = host })
	if err := config.InitConfig(e.dir, 0, false, true, 0, ""); err != nil {
		t.Fatal(err)
	}
	a, err := NewAgent()
	if err != nil {
		t.Fatal(err)
	}
	a.Start()
	t.Cleanup(func() { a.Stop(); a.WaitStopped(time.Second) })
	e.a = a
	return e
}

func (e *watchEnv) write(name, body string) {
	e.t.Helper()
	path := filepath.Join(e.dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		e.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		e.t.Fatal(err)
	}
}

// replace saves name the way editors and distribution tools do: write a
// temporary file, then rename it over the original.
func (e *watchEnv) replace(name, body string) {
	e.t.Helper()
	tmp := filepath.Join(e.dir, "."+name+".tmp")
	if err := os.WriteFile(tmp, []byte(body), 0600); err != nil {
		e.t.Fatal(err)
	}
	if err := os.Rename(tmp, filepath.Join(e.dir, name)); err != nil {
		e.t.Fatal(err)
	}
}

func (e *watchEnv) reloads() int { return e.logs.count(`msg="config reload" source=` + watchSource) }

// settle waits for exactly want file-triggered reloads and then makes sure no
// further reload follows.
func (e *watchEnv) settle(want int) {
	e.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for e.reloads() < want && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	time.Sleep(3 * watchQuiet)
	if got := e.reloads(); got != want {
		e.t.Fatalf("file-triggered reloads=%d, want %d\n%s", got, want, e.logs.buf.String())
	}
}

func (e *watchEnv) input(name string) bool {
	ma, _ := e.a.agents[metricsModule].(*MetricsAgent)
	_, ok := ma.InputReaders.GetInput("local." + name)
	return ok
}

func TestWatchDisabledByDefault(t *testing.T) {
	e := newWatchEnv(t, "[global]\nhostname='a'")
	e.write("config.toml", "[global]\nhostname='b'")
	e.write("input.mem/mem.toml", "")
	e.settle(0)
	if config.Config.Load().GetHostname() != "a" || e.input("mem") || e.a.watch != nil {
		t.Fatal("changes applied without a trigger")
	}
}

func TestWatchMainConfig(t *testing.T) {
	e := newWatchEnv(t, "[global]\nwatch_configs=true\nhostname='a'")
	if e.logs.count("config file watch enabled") != 1 {
		t.Fatal("missing enable log")
	}
	e.write("config.toml", "[global]\nwatch_configs=true\nhostname='b'")
	e.settle(1)
	if config.Config.Load().GetHostname() != "b" {
		t.Fatal("saved change not applied")
	}

	e.replace("config.toml", "[global]\nwatch_configs=true\nhostname='c'")
	e.settle(2)
	if config.Config.Load().GetHostname() != "c" {
		t.Fatal("renamed file not applied")
	}

	// A file read half-written fails to decode and keeps the last good config;
	// finishing the write reloads again.
	failures := config.ReloadMetrics().Failure
	e.write("config.toml", "[global]\nwatch_configs=true\nhostname='d")
	e.settle(3)
	if config.ReloadMetrics().Failure != failures+1 || config.Config.Load().GetHostname() != "c" {
		t.Fatal("partial file was not rejected")
	}
	e.write("config.toml", "[global]\nwatch_configs=true\nhostname='d'")
	e.settle(4)
	if config.Config.Load().GetHostname() != "d" {
		t.Fatal("completed file not applied")
	}
}

func TestWatchInputs(t *testing.T) {
	e := newWatchEnv(t, "[global]\nwatch_configs=true")
	e.write("input.mem/mem.toml", "")
	e.settle(1)
	if !e.input("mem") {
		t.Fatal("new input directory not loaded")
	}
	e.write("input.mem/mem.toml", "interval = 30")
	e.settle(2)
	ma := e.a.agents[metricsModule].(*MetricsAgent)
	readers, _ := ma.InputReaders.GetInput("local.mem")
	if r := readers["default"]; r == nil || time.Duration(r.input.GetInterval()) != 30*time.Second {
		t.Fatal("modified input not applied")
	}
	if err := os.Remove(filepath.Join(e.dir, "input.mem", "mem.toml")); err != nil {
		t.Fatal(err)
	}
	e.settle(3)
	if err := os.Remove(filepath.Join(e.dir, "input.mem")); err != nil {
		t.Fatal(err)
	}
	e.settle(4)
	if e.input("mem") {
		t.Fatal("removed input still running")
	}
}

func TestWatchTurnedOff(t *testing.T) {
	e := newWatchEnv(t, "[global]\nwatch_configs=true\nhostname='a'")
	e.write("config.toml", "[global]\nhostname='b'")
	if err := e.a.Reload(); err != nil {
		t.Fatal(err)
	}
	if e.logs.count("config file watch disabled") != 1 || e.a.watch != nil {
		t.Fatal("explicit reload did not turn watching off")
	}
	e.write("config.toml", "[global]\nhostname='c'")
	e.settle(0)
	if config.Config.Load().GetHostname() != "b" {
		t.Fatal("change applied after watching was turned off")
	}
	// Turning it back on needs another explicit trigger.
	e.write("config.toml", "[global]\nwatch_configs=true\nhostname='c'")
	e.settle(0)
	if err := e.a.Reload(); err != nil || e.a.watch == nil {
		t.Fatal("explicit reload did not turn watching on")
	}
}

func TestReloadAfterStopIgnored(t *testing.T) {
	e := newWatchEnv(t, "[global]\nwatch_configs=true")
	e.a.Stop()
	if e.a.watch != nil {
		t.Fatal("watch kept running after stop")
	}
	if err := e.a.ReloadFrom("paramchange"); err != errNotRunning {
		t.Fatalf("reload after stop: %v", err)
	}
}

func (e *watchEnv) reader(name string) *InputReader {
	ma, _ := e.a.agents[metricsModule].(*MetricsAgent)
	readers, _ := ma.InputReaders.GetInput("local." + name)
	return readers["default"]
}

func TestWatchPartialInputKeepsRunning(t *testing.T) {
	e := newWatchEnv(t, "[global]\nwatch_configs=true")
	e.write("input.mem/mem.toml", "interval = 30")
	e.settle(1)
	before := e.reader("mem")
	if before == nil {
		t.Fatal("input not loaded")
	}
	failures := config.ReloadMetrics().Failure
	e.write("input.mem/mem.toml", "interval =")
	e.settle(2)
	if config.ReloadMetrics().Failure != failures+1 || e.reader("mem") != before ||
		e.logs.count(`level=ERROR msg="input local.mem: new configuration not applied (cannot decode configuration), previous configuration keeps running`) != 1 ||
		e.logs.count(`result=failure reason="input local.mem: cannot decode configuration"`) != 1 {
		t.Fatal("half-written input stopped the running input")
	}
	// An explicit reload succeeds without the input, and names it the same way.
	if err := e.a.Reload(); err != nil || e.reader("mem") != before ||
		e.logs.count(`level=ERROR msg="input local.mem: new configuration not applied (cannot decode configuration)`) != 2 {
		t.Fatalf("explicit reload hid the failed input: %v", err)
	}
	e.write("input.mem/mem.toml", "interval = 40")
	e.settle(3)
	if r := e.reader("mem"); r == nil || time.Duration(r.input.GetInterval()) != 40*time.Second {
		t.Fatal("completed input not applied")
	}
}

func TestWatchEmptyMainConfigRejected(t *testing.T) {
	e := newWatchEnv(t, "[global]\nwatch_configs=true\nhostname='a'")
	cw := e.a.watch
	failures := config.ReloadMetrics().Failure
	e.write("config.toml", "")
	e.settle(1)
	if config.ReloadMetrics().Failure != failures+1 || config.Config.Load().GetHostname() != "a" || e.a.watch != cw || e.logs.count("config.toml is empty") != 1 {
		t.Fatal("empty main configuration applied")
	}
	e.write("config.toml", "[global]\nwatch_configs=true\nhostname='b'")
	e.settle(2)
	if config.Config.Load().GetHostname() != "b" {
		t.Fatal("completed main configuration not applied")
	}
}

// A file that loses the switch while it is being written must not stop the
// watcher, or the rest of the write would never be applied.
func TestWatchSwitchFollowsExplicitTriggers(t *testing.T) {
	e := newWatchEnv(t, "[global]\nwatch_configs=true\nhostname='a'")
	cw := e.a.watch
	e.write("config.toml", "[global]\nhostname='b'")
	e.settle(1)
	if config.Config.Load().GetHostname() != "b" || e.a.watch != cw || e.logs.count("config file watch disabled") != 0 {
		t.Fatal("file-triggered reload changed the watcher")
	}
	e.write("config.toml", "[global]\nwatch_configs=true\nhostname='c'")
	e.settle(2)
	if config.Config.Load().GetHostname() != "c" {
		t.Fatal("watcher stopped applying changes")
	}
}

// An explicit reload that turns watching off wins over a file-triggered
// reload of the old watcher that was already waiting for the lock.
func TestWatchStaleCallbackIgnored(t *testing.T) {
	e := newWatchEnv(t, "[global]\nwatch_configs=true\nhostname='a'")
	stale := e.a.watch
	e.write("config.toml", "[global]\nhostname='b'")
	if err := e.a.Reload(); err != nil || e.a.watch != nil {
		t.Fatal("explicit reload did not turn watching off")
	}
	e.write("config.toml", "[global]\nhostname='c'")
	before := config.ReloadMetrics()
	e.a.reloadFromWatch(stale, nil)
	if config.ReloadMetrics() != before || config.Config.Load().GetHostname() != "b" {
		t.Fatal("stopped watcher reloaded")
	}
	e.settle(0)
}

func TestWatchManyInputDirs(t *testing.T) {
	e := newWatchEnv(t, "[global]\nwatch_configs=true")
	const n = 200
	for i := 0; i < n; i++ {
		if err := os.Mkdir(filepath.Join(e.dir, fmt.Sprintf("input.x%03d", i)), 0700); err != nil {
			t.Fatal(err)
		}
	}
	e.settle(1)
	if got := len(e.a.watch.w.WatchList()); got != n+1 {
		t.Fatalf("watched directories=%d, want %d", got, n+1)
	}
	e.write(fmt.Sprintf("input.x%03d/x.toml", n-1), "")
	e.settle(2)
}

func TestWatchOnlyChangedInputs(t *testing.T) {
	e := newWatchEnv(t, "[global]\nwatch_configs=true")
	e.write("input.mem/mem.toml", "interval=10")
	e.write("input.cpu/cpu.toml", "interval=12")
	e.settle(1)
	mem, cpu := e.reader("mem"), e.reader("cpu")
	if mem == nil || cpu == nil {
		t.Fatal("inputs not started")
	}
	base := config.Config.Load()
	e.write("input.mem/mem.toml", "interval=20")
	e.settle(2)
	if e.reader("mem") == mem || e.reader("cpu") != cpu || config.Config.Load() != base {
		t.Fatal("input-only reload touched another reader or the main snapshot")
	}
	mem = e.reader("mem")
	e.write("input.mem/mem.toml", "interval=20")
	e.settle(3)
	if e.reader("mem") != mem {
		t.Fatal("identical contents restarted reader")
	}

	// A failed main change must not block later plugin-only edits.
	e.write("config.toml", "[invalid")
	e.settle(4)
	e.write("input.mem/mem.toml", "interval=40")
	e.settle(5)
	if r := e.reader("mem"); r == nil || time.Duration(r.input.GetInterval()) != 40*time.Second || e.reader("cpu") != cpu {
		t.Fatal("plugin-only edit depended on invalid main configuration")
	}
	e.write("input.mem/mem.toml", "interval=50")
	e.write("config.toml", "[global]\nwatch_configs=true\nhostname='mixed'")
	e.settle(6)
	if config.Config.Load().GetHostname() != "mixed" || e.reader("cpu") == cpu || time.Duration(e.reader("mem").input.GetInterval()) != 50*time.Second {
		t.Fatal("mixed batch did not perform one full reload")
	}
}

func TestWatchRetryReadWithoutAnotherEvent(t *testing.T) {
	e := newWatchEnv(t, "[global]\nwatch_configs=true")
	path := filepath.Join(e.dir, "config.toml")
	e.write("config.toml", "[global]\nwatch_configs=true\nhostname='retry'")
	if err := os.Chmod(path, 0); err != nil {
		t.Skip(err)
	}
	if _, err := os.ReadFile(path); err == nil {
		_ = os.Chmod(path, 0600)
		t.Skip("current user can read mode 000")
	}
	failures := config.ReloadMetrics().Failure
	time.Sleep(watchQuiet + 150*time.Millisecond)
	if err := os.Chmod(path, 0600); err != nil {
		t.Fatal(err)
	}
	e.settle(1)
	if config.Config.Load().GetHostname() != "retry" || config.ReloadMetrics().Failure != failures {
		t.Fatal("failed to retry locked configuration")
	}
}

func TestReloadUnreadableInput(t *testing.T) {
	e := newWatchEnv(t, "[global]\nhostname='before'")
	e.write("input.mem/mem.toml", "interval=10")
	if err := e.a.Reload(); err != nil {
		t.Fatal(err)
	}
	mem := e.reader("mem")
	if err := os.Symlink("missing", filepath.Join(e.dir, "input.mem", "missing.toml")); err != nil {
		t.Skip(err)
	}
	e.write("input.cpu/cpu.toml", "interval=20")
	e.write("config.toml", "[global]\nhostname='after'")
	if err := e.a.Reload(); err != nil {
		t.Fatal(err)
	}
	if mem == nil || e.reader("mem") != mem || e.reader("cpu") == nil || config.Config.Load().GetHostname() != "after" || e.logs.count("failed to read local.mem") != 1 {
		t.Fatal("unreadable file interrupted reload or silently retired its reader")
	}
}

func TestWatchRetriesOnlyUnreadableFiles(t *testing.T) {
	old := watchRetryDelays
	watchRetryDelays = []time.Duration{80 * time.Millisecond, 400 * time.Millisecond}
	t.Cleanup(func() { watchRetryDelays = old })
	e := newWatchEnv(t, "[global]\nwatch_configs=true")
	failures := config.ReloadMetrics().Failure
	// Create the target outside the watched directory, so it will not
	// generate a second event when the file becomes readable.
	target := filepath.Join(t.TempDir(), "mem.toml")
	dir := filepath.Join(e.dir, "input.mem")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(dir, "mem.toml")); err != nil {
		t.Skip(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for e.logs.count("retrying read of") < 2 {
		if time.Now().After(deadline) {
			t.Fatal("missing delayed read retries")
		}
		time.Sleep(10 * time.Millisecond)
	}
	writeFile(t, target, "interval=5")
	e.settle(1)
	if e.reader("mem") == nil || config.ReloadMetrics().Failure != failures {
		t.Fatal("delayed read did not recover")
	}
	e.write("input.mem.bak/mem.toml", "interval=")
	e.settle(2)
	if config.ReloadMetrics().Failure != failures {
		t.Fatal("backup directory counted as failure")
	}
	e.write("config.toml", "[global")
	e.settle(3)
	if e.logs.count("retrying read of") != 2 || config.ReloadMetrics().Failure != failures+1 {
		t.Fatal("invalid main retried")
	}
	e.write("input.mem/broken.toml", "interval=")
	e.settle(4)
	if e.logs.count("retrying read of") != 2 || config.ReloadMetrics().Failure != failures+2 {
		t.Fatal("invalid plugin retried")
	}
}

func TestWatchReadRetryExhausted(t *testing.T) {
	old := watchRetryDelays
	watchRetryDelays = []time.Duration{30 * time.Millisecond, 60 * time.Millisecond}
	t.Cleanup(func() { watchRetryDelays = old })
	e := newWatchEnv(t, "[global]\nwatch_configs=true")
	failures := config.ReloadMetrics().Failure
	if err := os.Remove(filepath.Join(e.dir, "config.toml")); err != nil {
		t.Fatal(err)
	}
	e.settle(1)
	if e.logs.count("retrying read of") != 2 || config.ReloadMetrics().Failure != failures+1 {
		t.Fatal("missing main should count once after retries")
	}
}
