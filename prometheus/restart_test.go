//go:build !no_prometheus

package prometheus

import (
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	coreconfig "flashcat.cloud/categraf/config"
	"flashcat.cloud/categraf/pkg/logx"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/prometheus/storage/remote"
	"github.com/prometheus/prometheus/tsdb/agent"
)

func TestInterruptedWALOpen(t *testing.T) {
	for _, mode := range []string{"stop", "readiness", "reload"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			scrape := filepath.Join(dir, "scrape.yaml")
			if err := os.WriteFile(scrape, []byte("global: {}\n"), 0600); err != nil {
				t.Fatal(err)
			}
			prev := coreconfig.Config.Swap(&coreconfig.ConfigType{Prometheus: &coreconfig.Prometheus{
				Enable: true, LogLevel: "error", ScrapeConfigFile: scrape, WebAddress: freeAddr(t), StoragePath: filepath.Join(dir, "wal"),
			}})
			// Hold the real WAL lock before readyStorage has received the DB.
			orig := openWAL
			opened, release := make(chan struct{}), make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			openWAL = func(l *slog.Logger, reg prometheus.Registerer, rs *remote.Storage, path string, opts *agent.Options) (*agent.DB, error) {
				db, err := orig(l, reg, rs, path, opts)
				if err != nil {
					t.Errorf("opening WAL: %v", err)
				}
				close(opened)
				<-release
				return db, err
			}
			t.Cleanup(func() {
				unblock()
				if err := Stop(); err != nil {
					<-running.done
					_ = Stop()
				}
				openWAL = orig
				coreconfig.Config.Store(prev)
			})
			if mode == "reload" {
				result := make(chan error, 1)
				go func() { result <- StartForReload() }()
				select {
				case err := <-result:
					if err != nil {
						t.Fatal(err)
					}
				case <-time.After(5 * time.Second):
					unblock()
					<-result
					t.Fatal("reload blocked on WAL replay")
				}
			} else if mode == "stop" {
				if err := StartAsync(); err != nil {
					t.Fatal(err)
				}
			} else if err := start(100 * time.Millisecond); err == nil {
				t.Fatal("start unexpectedly ready")
			}
			select {
			case <-opened:
			case <-time.After(10 * time.Second):
				t.Fatal("WAL did not open")
			}
			if mode == "reload" {
				if Exited() {
					t.Fatal("replaying WAL reported as exited")
				}
				unblock()
				if err := waitReady(coreconfig.Config.Load().Prometheus.WebAddress); err != nil {
					t.Fatal(err)
				}
				return
			}
			if mode == "stop" && !errors.Is(stopWithin(50*time.Millisecond), errStopping) {
				t.Fatal("stop timeout was not reported")
			}
			if !errors.Is(Stop(), errStopping) || !errors.Is(Start(), errStopping) || !errors.Is(StartAsync(), errStopping) {
				t.Fatal("instance still holding the WAL was not fenced off")
			}
			unblock()
			select {
			case <-running.done:
			case <-time.After(10 * time.Second):
				t.Fatal("interrupted instance did not exit")
			}
			openWAL = orig
			if err := Start(); err != nil {
				t.Fatalf("could not reuse the same WAL and listener: %v", err)
			}
		})
	}
}

func freeAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().String()
}

func waitReady(addr string) error {
	deadline := time.Now().Add(10 * time.Second)
	for {
		resp, err := http.Get("http://" + addr + "/-/ready")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
			err = fmt.Errorf("status %d", resp.StatusCode)
		}
		if time.Now().After(deadline) {
			return err
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// The embedded agent stops, restarts with new settings and reports a set-up
// failure instead of exiting the process.
func TestRestartWithNewSettings(t *testing.T) {
	dir := t.TempDir()
	scrape := filepath.Join(dir, "scrape.yaml")
	if err := os.WriteFile(scrape, []byte("global:\n  scrape_interval: 15s\n"), 0600); err != nil {
		t.Fatal(err)
	}
	prev := coreconfig.Config.Load()
	t.Cleanup(func() { Stop(); coreconfig.Config.Store(prev) })
	use := func(addr string) {
		coreconfig.Config.Store(&coreconfig.ConfigType{Prometheus: &coreconfig.Prometheus{
			Enable: true, LogLevel: "error", ScrapeConfigFile: scrape, WebAddress: addr, StoragePath: filepath.Join(dir, "wal"),
		}})
	}

	first := freeAddr(t)
	use(first)
	if err := Start(); err != nil {
		t.Fatal(err)
	}
	if slog.Default() != logx.Logger() {
		t.Fatal("embedded prometheus took over the process log")
	}
	// Start returns once ready, so no polling is needed.
	resp, err := http.Get("http://" + first + "/-/ready")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("start returned before ready: status %d", resp.StatusCode)
	}
	Stop()
	if _, err := http.Get("http://" + first + "/-/ready"); err == nil {
		t.Fatal("stopped agent still serving")
	}

	second := freeAddr(t)
	use(second)
	if err := Start(); err != nil {
		t.Fatalf("restart failed: %v", err)
	}
	if err := waitReady(second); err != nil {
		t.Fatalf("restart not ready: %v", err)
	}
	Stop()

	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	use(busy.Addr().String())
	if Start() == nil {
		t.Fatal("started on an address in use")
	}
	missing := freeAddr(t)
	coreconfig.Config.Store(&coreconfig.ConfigType{Prometheus: &coreconfig.Prometheus{
		Enable: true, LogLevel: "error", ScrapeConfigFile: filepath.Join(dir, "missing.yaml"), WebAddress: missing, StoragePath: filepath.Join(dir, "wal"),
	}})
	// A missing scrape file fails after WAL replay. Process startup must
	// return before that result, while reload must observe the failure.
	if err := StartAsync(); err != nil {
		t.Fatalf("startup waited for the initial scrape configuration: %v", err)
	}
	select {
	case <-running.done:
	case <-time.After(10 * time.Second):
		t.Fatal("failed asynchronous start did not exit")
	}
	if !Exited() || StartForReload() == nil {
		t.Fatal("did not detect failed startup or missing scrape config")
	}
	Stop()
	if Start() == nil {
		t.Fatal("started without a scrape configuration")
	}
	if _, err := http.Get("http://" + missing + "/-/ready"); err == nil {
		t.Fatal("failed start left the agent serving")
	}
	use(second)
	if err := Start(); err != nil {
		t.Fatalf("start after a failed start: %v", err)
	}
	if err := waitReady(second); err != nil {
		t.Fatal(err)
	}
}
