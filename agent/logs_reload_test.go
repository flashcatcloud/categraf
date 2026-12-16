//go:build !no_logs

package agent

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"flashcat.cloud/categraf/config"
	"flashcat.cloud/categraf/logs/auditor"
)

func TestLogsReloadResumesFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "input.log")
	if err := os.WriteFile(path, []byte("before-reload\n"), 0600); err != nil {
		t.Fatal(err)
	}
	got := make(chan string, 10)
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got <- r.Header.Get("CATEGRAF-API-KEY") + ":" + string(b)
	}))
	defer sink.Close()
	write := func(key, addr string) {
		body := fmt.Sprintf(`[logs]
enable=true
send_type="http"
send_to=%q
api_key=%q
batch_wait=1
pipeline=1
run_path=%q
scan_period=1
[[logs.items]]
type="file"
path=%q
start_position="forceBeginning"
`, addr, key, filepath.Join(dir, key), path)
		if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	wait := func(prefix, line string) {
		t.Helper()
		select {
		case body := <-got:
			if !strings.HasPrefix(body, prefix+":") || !strings.Contains(body, line) || (prefix == "next" && strings.Contains(body, "before-reload")) {
				t.Fatalf("unexpected log batch %s", body)
			}
		case <-time.After(8 * time.Second):
			t.Fatal("no log batch")
		}
	}
	addr := strings.TrimPrefix(sink.URL, "http://")
	write("first", addr)
	prev, host := config.Config.Load(), config.HostInfo
	t.Cleanup(func() { config.Config.Store(prev); config.HostInfo = host })
	t.Setenv("HOSTIP", "127.0.0.1")
	if err := config.InitConfig(dir, 0, false, true, 0, "mem"); err != nil {
		t.Fatal(err)
	}
	a, err := NewAgent()
	if err != nil {
		t.Fatal(err)
	}
	a.Start()
	defer a.Stop()
	wait("first", "before-reload")
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		tick := time.NewTicker(time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-stop:
				return
			case <-tick.C:
				_ = auditor.GetCollectorStatus()
			}
		}
	}()
	defer func() { close(stop); <-done }()
	old := a.agents[logsModule]
	if err := a.Reload(); err != nil || old != a.agents[logsModule] {
		t.Fatal("unchanged pipeline restarted")
	}
	write("next", "invalid")
	if a.Reload() == nil || old != a.agents[logsModule] {
		t.Fatal("invalid endpoint replaced pipeline")
	}
	write("next", addr)
	if err := a.Reload(); err != nil {
		t.Fatal(err)
	}
	if old == a.agents[logsModule] {
		t.Fatal("changed pipeline still active")
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.WriteString("after-reload\n")
	f.Close()
	if err != nil {
		t.Fatal(err)
	}
	wait("next", "after-reload")
}
