//go:build !no_logs

package config

import (
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"

	logsconfig "flashcat.cloud/categraf/config/logs"
)

func TestLogsValidateAndFileCloseTimeout(t *testing.T) {
	original := Config.Load()
	t.Cleanup(func() { Config.Store(original) })

	Config.Store(nil)
	if got := FileCloseTimeout(); got != 60*time.Second {
		t.Fatalf("FileCloseTimeout() with nil Config = %v, want 60s", got)
	}

	cfg := &Logs{Enable: true, FileCloseTimeout: 0}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate() for 0 timeout failed: %v", err)
	}
	Config.Store(&ConfigType{Logs: *cfg})
	if got := FileCloseTimeout(); got != 60*time.Second {
		t.Fatalf("FileCloseTimeout() for 0 = %v, want 60s", got)
	}
	if Config.Load().Logs.FileCloseTimeout != 0 {
		t.Fatalf("FileCloseTimeout() mutated Config.Load().Logs.FileCloseTimeout to %d", Config.Load().Logs.FileCloseTimeout)
	}

	Config.Load().Logs.FileCloseTimeout = 15
	if err := Config.Load().Logs.Validate(); err != nil {
		t.Fatalf("Validate() for 15 failed: %v", err)
	}
	if got := FileCloseTimeout(); got != 15*time.Second {
		t.Fatalf("FileCloseTimeout() for 15 = %v, want 15s", got)
	}

	negEnabled := &Logs{Enable: true, FileCloseTimeout: -1}
	if err := negEnabled.Validate(); err == nil {
		t.Fatalf("Validate() expected error for negative file_close_timeout when enabled")
	}

	maxValidSeconds := int64(math.MaxInt64) / int64(time.Second)
	maxInt := int64(math.MaxInt)
	if maxValidSeconds < maxInt {
		overflow := int(maxValidSeconds + 1)
		overflowEnabled := &Logs{Enable: true, FileCloseTimeout: overflow}
		if err := overflowEnabled.Validate(); err == nil {
			t.Fatalf("Validate() expected error for overflowing file_close_timeout %d", overflow)
		}
	}

	negDisabled := &Logs{Enable: false, FileCloseTimeout: -5}
	if err := negDisabled.Validate(); err != nil {
		t.Fatalf("Validate() should skip semantic check when logs disabled, got: %v", err)
	}
}

func TestInitConfigLogsFileCloseTimeoutValidation(t *testing.T) {
	original := Config.Load()
	t.Cleanup(func() { Config.Store(original) })

	writeConfigs := func(t *testing.T, logsToml string) string {
		t.Helper()
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte("[global]\nhostname = \"test-host\"\n"), 0644); err != nil {
			t.Fatalf("write config.toml: %v", err)
		}
		if err := os.WriteFile(filepath.Join(dir, "logs.toml"), []byte(logsToml), 0644); err != nil {
			t.Fatalf("write logs.toml: %v", err)
		}
		return dir
	}

	badDir := writeConfigs(t, "[logs]\nenable = true\nfile_close_timeout = -10\n")
	if err := InitConfig(badDir, 0, false, false, 0, ""); err == nil {
		t.Fatalf("InitConfig() expected error for negative file_close_timeout when logs enabled")
	}

	disabledDir := writeConfigs(t, "[logs]\nenable = false\nfile_close_timeout = -10\n")
	if err := InitConfig(disabledDir, 0, false, false, 0, ""); err != nil {
		t.Fatalf("InitConfig() should allow invalid file_close_timeout when logs disabled, got: %v", err)
	}

	okDir := writeConfigs(t, "[logs]\nenable = true\nfile_close_timeout = 25\n")
	if err := InitConfig(okDir, 0, false, false, 0, ""); err != nil {
		t.Fatalf("InitConfig() unexpected error: %v", err)
	}
	if got := FileCloseTimeout(); got != 25*time.Second {
		t.Fatalf("FileCloseTimeout() = %v, want 25s", got)
	}
}

func TestInitConfigLogFormatMapping(t *testing.T) {
	original := Config.Load()
	t.Cleanup(func() { Config.Store(original) })

	writeConfigs := func(t *testing.T, logsToml string) string {
		t.Helper()
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte("[global]\nhostname = \"test-host\"\n"), 0644); err != nil {
			t.Fatalf("write config.toml: %v", err)
		}
		if err := os.WriteFile(filepath.Join(dir, "logs.toml"), []byte(logsToml), 0644); err != nil {
			t.Fatalf("write logs.toml: %v", err)
		}
		return dir
	}

	dir := writeConfigs(t, `[logs]
enable = true
tags = ["namespace:spring-boot", "profile:pre"]
[[logs.items]]
type = "file"
path = "/var/log/app/spring.log"
log_format = "spring-boot"
`)
	if err := InitConfig(dir, 0, false, false, 0, ""); err != nil {
		t.Fatalf("InitConfig() unexpected error: %v", err)
	}
	if len(Config.Load().Logs.Items) != 1 {
		t.Fatalf("items = %d, want 1", len(Config.Load().Logs.Items))
	}
	if got, want := Config.Load().Logs.Items[0].LogFormat, "spring-boot"; got != want {
		t.Fatalf("LogFormat = %q, want %q", got, want)
	}
	if got, want := Config.Load().Logs.Tags, []string{"namespace:spring-boot", "profile:pre"}; len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("logs.tags = %v, want %v", got, want)
	}

	invalidDir := writeConfigs(t, `[logs]
enable = true
[[logs.items]]
type = "file"
path = "/var/log/app/spring.log"
log_format = "json"
`)
	if err := InitConfig(invalidDir, 0, false, false, 0, ""); err != nil {
		t.Fatalf("InitConfig() should leave per-item validation to the logs agent: %v", err)
	}
	if err := Config.Load().Logs.Items[0].Validate(); err == nil {
		t.Fatal("item Validate() expected an error for an unsupported log_format")
	}
}

func TestNewLogSourceSetsGlobalTags(t *testing.T) {
	old := Config.Load()
	t.Cleanup(func() { Config.Store(old) })
	c := &ConfigType{}
	c.Logs.Tags = []string{"env:pre"}
	Config.Store(c)

	src := NewLogSourceWithGlobalTags("test", &logsconfig.LogsConfig{Type: logsconfig.FileType, Path: "/tmp/a.log"})
	tags := src.GlobalTags()
	if len(tags) != 1 || tags[0] != "env:pre" {
		t.Fatalf("GlobalTags() = %v, want [env:pre]", tags)
	}
}

func TestNewLogSourceNilConfig(t *testing.T) {
	old := Config.Load()
	t.Cleanup(func() { Config.Store(old) })
	Config.Store(nil)

	src := NewLogSourceWithGlobalTags("test", &logsconfig.LogsConfig{Type: logsconfig.FileType, Path: "/tmp/a.log"})
	if tags := src.GlobalTags(); len(tags) != 0 {
		t.Fatalf("GlobalTags() = %v, want empty", tags)
	}
}

func TestPodExpirationDuration(t *testing.T) {
	previous := Config.Load()
	t.Cleanup(func() { Config.Store(previous) })

	Config.Store(nil)
	if got := PodExpirationDuration(); got != 15*time.Minute {
		t.Errorf("PodExpirationDuration() with nil Config = %v, want 15m", got)
	}
	for seconds, want := range map[int]time.Duration{0: 15 * time.Minute, 60: time.Minute, -1: 0} {
		logs := Logs{Enable: true, KubeConfig: KubeConfig{PodExpirationDuration: seconds}}
		if err := logs.Validate(); err != nil {
			t.Errorf("Validate() for %d = %v", seconds, err)
		}
		Config.Store(&ConfigType{Logs: logs})
		if got := PodExpirationDuration(); got != want {
			t.Errorf("PodExpirationDuration() for %d = %v, want %v", seconds, got, want)
		}
	}
	if maxSeconds := int64(math.MaxInt64) / int64(time.Second); maxSeconds < int64(math.MaxInt) {
		overflow := Logs{Enable: true, KubeConfig: KubeConfig{PodExpirationDuration: int(maxSeconds + 1)}}
		if err := overflow.Validate(); err == nil {
			t.Error("Validate() accepted an overflowing duration")
		}
	}
}
