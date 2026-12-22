package config

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"flashcat.cloud/categraf/pkg/logx"
)

func setupReload(t *testing.T, initial string) func(string) {
	t.Helper()
	prev, opts, metrics := Config.Load(), startup, stats.Load()
	t.Cleanup(func() { Config.Store(prev); startup = opts; stats.Store(metrics) })
	startup = options{dir: t.TempDir()}
	stats.Store(nil)
	write := func(body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(startup.dir, "config.toml"), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(initial)
	c, err := startup.read()
	if err != nil {
		t.Fatal(err)
	}
	if err = c.validate(); err != nil {
		t.Fatal(err)
	}
	Config.Store(c)
	return write
}

func TestReloadInvalid(t *testing.T) {
	write := setupReload(t, "[global]\ninterval=5")
	old := Config.Load()
	defer logx.SetOutput(os.Stderr)
	var buf bytes.Buffer
	logx.SetOutput(&buf)
	reject := func() {
		before := ReloadMetrics()
		err := Reload("SIGHUP", func(*ConfigType, *ConfigType) (func() error, error) {
			t.Fatal("invalid configuration reached prepare")
			return nil, nil
		})
		if err == nil || Config.Load() != old || ReloadMetrics().Failure != before.Failure+1 {
			t.Fatalf("should reject reload: %v", err)
		}
	}
	for _, s := range []string{
		"[global\ninterval=1",
		"[global]\ninterval='hidden-value'",
		"[global]\nproviders=['unknown']",
		"[global]\nproviders=[]\n[ibex]\nenable=false",
		"[global]\nip_family='invalid'",
		"[global]\ninterval=-2",
		"[heartbeat]\nenable=true\nurl='http://localhost'\nheaders=['hidden-value']",
		"[[writers]]\nurl='hidden-value'",
		"[[writers]]\nurl=''",
		"[writer_opt.persist]\nenable=true\n[[writers]]\nurl='http://localhost'\npersist_max_disk_usage='hidden-value'",
		"[writer_opt.persist]\nenable=true\nmax_disk_usage_per_writer='hidden-value'",
		"[writer_opt.persist]\nenable=true\nmax_inmemory_blocks=-1",
	} {
		write(s)
		reject()
	}
	write("[global]\ninterval=6")
	if err := os.WriteFile(filepath.Join(startup.dir, "duplicate.toml"), []byte("[global]\ninterval=3"), 0600); err != nil {
		t.Fatal(err)
	}
	reject()
	if err := os.Remove(filepath.Join(startup.dir, "config.toml")); err != nil {
		t.Fatal(err)
	}
	reject()
	if strings.Contains(buf.String(), "hidden-value") {
		t.Fatal("configuration value in audit log")
	}
	if !strings.Contains(buf.String(), `level=ERROR msg="config reload" source=SIGHUP result=failure`) {
		t.Fatalf("failure audit line not at error level: %s", buf.String())
	}
}

func TestReloadDefaultsAndAudit(t *testing.T) {
	const base = `[ibex]
enable=true
[heartbeat]
enable=true
url="https://localhost"
[[writers]]
url="http://old"
`
	write := setupReload(t, base)
	old := Config.Load()
	write(strings.Replace(base, "http://old", "http://changed", 1) + `
basic_auth_pass="hidden-value"
headers=["Authorization","hidden-value"]
[writer_opt.persist]
enable=true
data_dir="hidden-value"
[global]
print_configs=true
interval=2
hostname="new"
precision="s"
omit_hostname=true
concurrency=3
[global.labels]
Region="West"
appName="App"
`)
	var buf bytes.Buffer
	defer logx.SetOutput(os.Stderr)
	logx.SetOutput(&buf)
	if err := Reload("SIGHUP", func(prev, next *ConfigType) (func() error, error) {
		if prev != old || Config.Load() != old {
			t.Fatal("published configuration before preparation")
		}
		return func() error {
			if next != Config.Load() {
				t.Fatal("incorrect switch")
			}
			return nil
		}, nil
	}); err != nil {
		t.Fatal(err)
	}
	c := Config.Load()
	if old.Global.Hostname != "" || c.Global.Hostname != "new" || !c.Global.OmitHostname || c.Interval() != 2*time.Second || c.Concurrency() != 3 || c.Global.Precision != "s" || c.Global.Labels["Region"] != "West" || c.Global.Labels["appName"] != "App" {
		t.Fatal("incorrect global snapshot")
	}
	if c.WriterOpt.Persist.Enable || c.WriterOpt.Persist.DataDir != "" || c.Writers[0].Url != "http://changed" {
		t.Fatal("writer reload or pinned storage settings incorrect")
	}
	if c.Ibex.MetaDir != "tasks.d" || time.Duration(c.Ibex.DrainGrace) != 5*time.Second || !c.Heartbeat.UseTLS {
		t.Fatal("missing defaults")
	}
	for _, key := range []string{"需重启生效", `level=INFO msg="config reload" source=SIGHUP result=success`, "global.labels", "writers.url", "writers.headers", "high impact", `deferred="[writer_opt.persist.enable writer_opt.persist.data_dir]"`} {
		if !strings.Contains(buf.String(), key) {
			t.Errorf("missing %s", key)
		}
	}
	if strings.Contains(buf.String(), "hidden-value") {
		t.Fatal("credential leaked")
	}
	if s := ReloadMetrics(); s.Success != 1 || s.Failure != 0 || s.LastSuccess == 0 {
		t.Fatalf("wrong metrics: %+v", s)
	}
}

func prepareNoop(*ConfigType, *ConfigType) (func() error, error) {
	return func() error { return nil }, nil
}

func TestReloadRecovery(t *testing.T) {
	write := setupReload(t, "[global]\ninterval=2")
	old := Config.Load()
	write("[global]\ninterval=3")
	for _, failRestore := range []bool{false, true} {
		calls := 0
		err := Reload("SIGHUP", func(_, target *ConfigType) (func() error, error) {
			return func() error {
				calls++
				if target != Config.Load() {
					t.Fatal("wrong active configuration")
				}
				if target != old || failRestore {
					return errors.New("sensitive module error")
				}
				return nil
			}, nil
		})
		if err == nil || strings.Contains(err.Error(), "sensitive") || calls != 2 || Config.Load() != old || (ReloadMetrics().Degraded == 1) != failRestore {
			t.Fatalf("incorrect rollback: %v", err)
		}
	}
	write("[bad")
	if Reload("SIGHUP", nil) == nil || ReloadMetrics().Degraded != 1 {
		t.Fatal("failed validation cleared degraded state")
	}
	write("[global]\ninterval=4")
	if err := Reload("SIGHUP", prepareNoop); err != nil || ReloadMetrics().Degraded != 0 || GetInterval() != 4*time.Second {
		t.Fatal("did not recover")
	}
}

func TestReloadSerializesReadAndApply(t *testing.T) {
	write := setupReload(t, "[global]\ninterval=1")
	write("[global]\ninterval=2")
	entered, release := make(chan struct{}), make(chan struct{})
	done := make(chan error, 2)
	go func() {
		done <- Reload("SIGHUP", func(prev, next *ConfigType) (func() error, error) {
			close(entered)
			<-release
			return prepareNoop(prev, next)
		})
	}()
	<-entered
	go func() { done <- Reload("SIGHUP", prepareNoop) }()
	write("[global]\ninterval=3")
	close(release)
	for range 2 {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	if GetInterval() != 3*time.Second || ReloadMetrics().Success != 2 {
		t.Fatal("did not apply latest file")
	}
}

func TestReloadActivePersistenceStaysPinned(t *testing.T) {
	write := setupReload(t, `[writer_opt.persist]
enable=true
data_dir="original"
`)
	write(`[writer_opt]
batch=17
chan_size=321
[writer_opt.persist]
enable=false
data_dir="other"
max_disk_usage_per_writer="2MiB"
max_inmemory_blocks=0
flush_interval="2s"
`)
	if err := Reload("SIGHUP", prepareNoop); err != nil {
		t.Fatal(err)
	}
	o := Config.Load().WriterOpt
	p := o.Persist
	if !p.Enable || p.DataDir != "original" || o.Batch != 17 || o.ChanSize != 321 ||
		p.MaxDiskUsageBytes != 2<<20 || p.MaxInmemoryBlocks == nil || *p.MaxInmemoryBlocks != 0 ||
		p.FlushInterval != Duration(2*time.Second) {
		t.Fatal("unexpected writer_opt after reload")
	}
}

// A configuration accepted at startup must never make a later reload fail:
// the fallbacks applied at startup are applied on reload too, and the fields
// the user did not touch are not reported as changed.
func TestReloadAcceptsStartupFallbacks(t *testing.T) {
	const base = `[global]
precision="us"
[writer_opt.persist]
max_disk_usage_per_writer="hidden-value"
[[writers]]
url="http://localhost"
persist_max_disk_usage="hidden-value"
`
	write := setupReload(t, "[global]\ninterval=5")
	host := HostInfo
	t.Cleanup(func() { HostInfo = host; ResetNetworkFamily() })
	t.Setenv("HOSTIP", "127.0.0.1")
	var buf bytes.Buffer
	defer logx.SetOutput(os.Stderr)
	logx.SetOutput(&buf)
	write(base)
	if err := InitConfig(startup.dir, 0, false, false, 0, ""); err != nil {
		t.Fatal(err)
	}
	if Config.Load().Global.Precision != "ms" {
		t.Fatal("expected ms fallback")
	}
	for _, key := range []string{"unrecognized global.precision", "ignoring invalid writer_opt.persist.max_disk_usage_per_writer, writers.persist_max_disk_usage"} {
		if !strings.Contains(buf.String(), key) {
			t.Fatalf("startup did not warn %q: %s", key, buf.String())
		}
	}
	if err := Reload("SIGHUP", prepareNoop); err != nil {
		t.Fatalf("reload of the unchanged startup configuration failed: %v", err)
	}
	buf.Reset()
	write(base + "[global.labels]\nregion=\"west\"\n")
	if err := Reload("SIGHUP", prepareNoop); err != nil {
		t.Fatalf("unrelated change rejected: %v", err)
	}
	c := Config.Load()
	if c.Global.Labels["region"] != "west" || c.Global.Precision != "ms" {
		t.Fatal("change not applied")
	}
	if !strings.Contains(buf.String(), `level=INFO msg="config reload" source=SIGHUP result=success reason=- changed=[global.labels] deferred=[]`) {
		t.Fatalf("unexpected audit line: %s", buf.String())
	}
	if !strings.Contains(buf.String(), "unrecognized global.precision") {
		t.Fatal("reload did not warn about the precision fallback")
	}
	if strings.Contains(buf.String(), "hidden-value") {
		t.Fatal("configuration value in log")
	}
	// Enabling persistence makes the limits matter at the next restart.
	write(strings.Replace(base, "[writer_opt.persist]\n", "[writer_opt.persist]\nenable=true\n", 1))
	if err := Reload("SIGHUP", prepareNoop); err == nil || !strings.Contains(err.Error(), "writer_opt.persist") {
		t.Fatalf("invalid limits accepted with persistence enabled in the file: %v", err)
	}
}

func TestReloadDeferredPinnedPersist(t *testing.T) {
	write := setupReload(t, "[global]\ninterval=5")
	var buf bytes.Buffer
	defer logx.SetOutput(os.Stderr)
	logx.SetOutput(&buf)
	write("[global]\ninterval=6\n[writer_opt.persist]\nenable=true\n")
	if err := Reload("SIGHUP", prepareNoop); err != nil {
		t.Fatal(err)
	}
	if GetInterval() != 6*time.Second || Config.Load().WriterOpt.Persist.Enable {
		t.Fatal("expected interval applied and persistence pinned off")
	}
	if !strings.Contains(buf.String(), `changed="[writer_opt.persist.enable global.interval]" deferred=[writer_opt.persist.enable]`) {
		t.Fatalf("deferred does not list the pinned field: %s", buf.String())
	}
}

func TestStartupPrecisionFallback(t *testing.T) {
	write := setupReload(t, "[global]\ninterval=5")
	host := HostInfo
	t.Cleanup(func() { HostInfo = host; ResetNetworkFamily() })
	t.Setenv("HOSTIP", "127.0.0.1")
	write("[global]\nprecision='legacy'\n[http]\nenable=true\naddress='127.0.0.1:9100'\ncert_file='unused.crt'")
	if err := InitConfig(startup.dir, 0, false, true, 0, ""); err != nil {
		t.Fatal(err)
	}
	if Config.Load().Global.Precision != "ms" {
		t.Fatal("expected ms fallback")
	}
	if err := Reload("SIGHUP", prepareNoop); err != nil || Config.Load().Global.Precision != "ms" {
		t.Fatalf("reload must apply the same fallback as startup: %v", err)
	}
}
