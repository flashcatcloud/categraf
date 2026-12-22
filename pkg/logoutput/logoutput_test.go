package logoutput

import (
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"flashcat.cloud/categraf/config"
	"flashcat.cloud/categraf/pkg/logx"
)

func reset(t *testing.T) {
	t.Helper()
	level := logx.GetLevel()
	t.Cleanup(func() {
		state.Lock()
		if state.closer != nil {
			_ = state.closer.Close()
		}
		state.initialized, state.active, state.closer, state.fallback = false, config.Log{}, nil, ""
		state.Unlock()
		logx.SetOutput(os.Stderr)
		logx.SetLevel(level)
	})
}

func read(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestReloadMovesLogFile(t *testing.T) {
	reset(t)
	dir := t.TempDir()
	f1, f2 := filepath.Join(dir, "a.log"), filepath.Join(dir, "sub", "b.log")
	Init(config.Log{FileName: f1, MaxSize: 1})
	logx.Info("before")
	commit, err := Prepare(config.Log{FileName: f2, MaxSize: 2, MaxBackups: 3}, slog.LevelInfo)
	if err != nil {
		t.Fatal(err)
	}
	commit()
	logx.Info("after")
	if s := read(t, f1); !strings.Contains(s, "before") || strings.Contains(s, "after") || !strings.Contains(s, "continues in "+f2) {
		t.Fatalf("old file: %q", s)
	}
	if s := read(t, f2); !strings.Contains(s, "after") {
		t.Fatalf("new file: %q", s)
	}
	state.Lock()
	active := state.active
	state.Unlock()
	if active.MaxSize != 2 || active.MaxBackups != 3 {
		t.Fatalf("rotation settings not applied: %+v", active)
	}
}

func TestReloadRejectsUnwritableFile(t *testing.T) {
	reset(t)
	dir := t.TempDir()
	f1 := filepath.Join(dir, "a.log")
	blocker := filepath.Join(dir, "file")
	if err := os.WriteFile(blocker, nil, 0600); err != nil {
		t.Fatal(err)
	}
	Init(config.Log{FileName: f1})
	if _, err := Prepare(config.Log{FileName: filepath.Join(blocker, "x.log")}, slog.LevelInfo); err == nil {
		t.Fatal("accepted a log file under a regular file")
	}
	logx.Info("still here")
	if s := read(t, f1); !strings.Contains(s, "still here") {
		t.Fatalf("log output moved: %q", s)
	}
}

func TestPrepareBeforeInitAndUnchanged(t *testing.T) {
	reset(t)
	commit, err := Prepare(config.Log{FileName: filepath.Join(t.TempDir(), "x.log")}, slog.LevelInfo)
	if err != nil {
		t.Fatal(err)
	}
	commit()
	state.Lock()
	initialized := state.initialized
	state.Unlock()
	if initialized {
		t.Fatal("prepare before Init took over the process log")
	}
	SetFileFallback(filepath.Join(t.TempDir(), "svc.log"))
	Init(config.Log{FileName: "stdout"})
	state.Lock()
	closer := state.closer
	state.Unlock()
	if closer == nil {
		t.Fatal("service fallback not applied")
	}
	commit, err = Prepare(config.Log{FileName: "stdout"}, slog.LevelInfo)
	if err != nil {
		t.Fatal(err)
	}
	commit()
	state.Lock()
	same := state.closer == closer
	state.Unlock()
	if !same {
		t.Fatal("unchanged section reopened the log file")
	}
}

func TestReloadSwitchesLevel(t *testing.T) {
	reset(t)
	f := filepath.Join(t.TempDir(), "a.log")
	Init(config.Log{FileName: f})
	logx.SetLevel(slog.LevelInfo)
	state.Lock()
	closer := state.closer
	state.Unlock()
	switchTo := func(level string) {
		t.Helper()
		c := config.Log{FileName: f, Level: level}
		l, err := logx.ParseLevel(level)
		if err != nil {
			t.Fatal(err)
		}
		commit, err := Prepare(c, l)
		if err != nil {
			t.Fatal(err)
		}
		commit()
	}
	logx.Debug("hidden before")
	switchTo("debug")
	logx.Debug("shown in debug")
	switchTo("info")
	logx.Debug("hidden after")
	logx.Info("info after")
	s := read(t, f)
	if strings.Contains(s, "hidden") || !strings.Contains(s, "shown in debug") || !strings.Contains(s, "info after") {
		t.Fatalf("level not switched by reload: %q", s)
	}
	state.Lock()
	same := state.closer == closer
	state.Unlock()
	if !same {
		t.Fatal("a level change reopened the log file")
	}
}

func TestPrepareBeforeInitSetsLevel(t *testing.T) {
	reset(t)
	logx.SetLevel(slog.LevelInfo)
	commit, err := Prepare(config.Log{Level: "warn"}, slog.LevelWarn)
	if err != nil {
		t.Fatal(err)
	}
	commit()
	if logx.GetLevel() != slog.LevelWarn {
		t.Fatalf("level %v, want warn", logx.GetLevel())
	}
}
