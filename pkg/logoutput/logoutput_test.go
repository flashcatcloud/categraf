package logoutput

import (
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"flashcat.cloud/categraf/config"
)

func reset(t *testing.T) {
	t.Helper()
	out := log.Writer()
	t.Cleanup(func() {
		state.Lock()
		if state.closer != nil {
			_ = state.closer.Close()
		}
		state.initialized, state.active, state.closer, state.fallback = false, config.Log{}, nil, ""
		state.Unlock()
		log.SetOutput(out)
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
	log.Println("before")
	commit, err := Prepare(config.Log{FileName: f2, MaxSize: 2, MaxBackups: 3})
	if err != nil {
		t.Fatal(err)
	}
	commit()
	log.Println("after")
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
	if _, err := Prepare(config.Log{FileName: filepath.Join(blocker, "x.log")}); err == nil {
		t.Fatal("accepted a log file under a regular file")
	}
	log.Println("still here")
	if s := read(t, f1); !strings.Contains(s, "still here") {
		t.Fatalf("log output moved: %q", s)
	}
}

func TestPrepareBeforeInitAndUnchanged(t *testing.T) {
	reset(t)
	commit, err := Prepare(config.Log{FileName: filepath.Join(t.TempDir(), "x.log")})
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
	commit, err = Prepare(config.Log{FileName: "stdout"})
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
