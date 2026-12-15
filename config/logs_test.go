//go:build !no_logs

package config

import (
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"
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
		t.Fatalf("FileCloseTimeout() mutated Config.Logs.FileCloseTimeout to %d", Config.Load().Logs.FileCloseTimeout)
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
