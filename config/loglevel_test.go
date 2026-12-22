package config

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"flashcat.cloud/categraf/pkg/logx"
)

func TestLogLevel(t *testing.T) {
	for _, tc := range []struct {
		level string
		debug bool
		want  slog.Level
	}{
		{"", false, slog.LevelInfo},
		{"warn", false, slog.LevelWarn},
		{"ERROR", false, slog.LevelError},
		{"info", true, slog.LevelDebug},
		{"error", true, slog.LevelDebug},
	} {
		c := &ConfigType{DebugMode: tc.debug, Log: Log{Level: tc.level}}
		if got := c.LogLevel(); got != tc.want {
			t.Fatalf("level %q debug %v: got %v, want %v", tc.level, tc.debug, got, tc.want)
		}
	}
}

func TestInvalidLogLevelRejected(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte("[log]\nlevel = \"verbose\"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	// --debug does not hide an invalid value in the file.
	for _, debug := range []bool{false, true} {
		c, err := (options{dir: dir, debug: debug}).read()
		if err != nil {
			t.Fatal(err)
		}
		err = c.validate()
		if err == nil || !strings.Contains(err.Error(), "log.level") || !strings.Contains(err.Error(), "debug, info, warn, error") {
			t.Fatalf("debug %v: error %v", debug, err)
		}
	}
}

func TestReloadInvalidLogLevelKeepsLevel(t *testing.T) {
	write := setupReload(t, "[global]\ninterval=5\n[log]\nlevel = \"warn\"\n")
	write("[global]\ninterval=5\n[log]\nlevel = \"verbose\"\n")
	err := Reload("SIGHUP", func(*ConfigType, *ConfigType) (func() error, error) {
		t.Fatal("prepared an invalid log.level")
		return nil, nil
	})
	if err == nil || !strings.Contains(err.Error(), "log.level") {
		t.Fatalf("reload error %v", err)
	}
	if got := Config.Load().LogLevel(); got != slog.LevelWarn {
		t.Fatalf("level after failed reload %v, want warn", got)
	}
}

// At warn level a successful reload writes no audit line; the reload
// metrics still count it, and a failure is still written.
func TestReloadAuditAtWarnLevel(t *testing.T) {
	var buf bytes.Buffer
	prev := logx.GetLevel()
	logx.SetOutput(&buf)
	logx.SetLevel(slog.LevelWarn)
	t.Cleanup(func() { logx.SetOutput(os.Stderr); logx.SetLevel(prev) })

	write := setupReload(t, "[global]\ninterval=5\n[log]\nlevel = \"warn\"\n")
	write("[global]\ninterval=6\n[log]\nlevel = \"warn\"\n")
	if err := Reload("SIGHUP", func(*ConfigType, *ConfigType) (func() error, error) {
		return func() error { return nil }, nil
	}); err != nil {
		t.Fatal(err)
	}
	if s := ReloadMetrics(); s.Success != 1 || s.LastSuccess == 0 || strings.Contains(buf.String(), `msg="config reload"`) {
		t.Fatalf("success at warn level: metrics %+v, log %q", s, buf.String())
	}
	write("[global]\ninterval=-1\n")
	if err := Reload("SIGHUP", nil); err == nil || !strings.Contains(buf.String(), `level=ERROR msg="config reload" source=SIGHUP result=failure`) {
		t.Fatalf("failure not written at warn level: %v %q", err, buf.String())
	}
}
