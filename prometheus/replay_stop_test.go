//go:build !no_prometheus

package prometheus

import (
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	coreconfig "flashcat.cloud/categraf/config"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/prometheus/storage/remote"
	"github.com/prometheus/prometheus/tsdb/agent"
)

// Stopping an instance whose WAL replay cannot be interrupted returns after
// replayStopTimeout instead of stopTimeout, and keeps the WAL fenced off from
// new instances until the replay ends.
func TestStopDuringReplayIsBounded(t *testing.T) {
	dir := t.TempDir()
	scrape := filepath.Join(dir, "scrape.yaml")
	if err := os.WriteFile(scrape, []byte("global: {}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	prev := coreconfig.Config.Swap(&coreconfig.ConfigType{Prometheus: &coreconfig.Prometheus{
		Enable: true, LogLevel: "error", ScrapeConfigFile: scrape, WebAddress: freeAddr(t), StoragePath: filepath.Join(dir, "wal"),
	}})
	orig, origTimeout := openWAL, replayStopTimeout
	replayStopTimeout = 200 * time.Millisecond
	entered, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	openWAL = func(l *slog.Logger, reg prometheus.Registerer, rs *remote.Storage, path string, opts *agent.Options) (*agent.DB, error) {
		close(entered)
		<-release
		return orig(l, reg, rs, path, opts)
	}
	t.Cleanup(func() {
		unblock()
		if Stop() != nil {
			<-running.done
			_ = Stop()
		}
		openWAL, replayStopTimeout = orig, origTimeout
		coreconfig.Config.Store(prev)
	})
	if err := StartForReload(); err != nil {
		t.Fatal(err)
	}
	<-entered
	if !Replaying() || Exited() {
		t.Fatal("instance replaying its WAL not reported")
	}
	begin := time.Now()
	if err := Stop(); !errors.Is(err, errReplaying) || !errors.Is(err, errStopping) {
		t.Fatalf("stop during replay: %v", err)
	}
	if took := time.Since(begin); took > 5*time.Second {
		t.Fatalf("stop during replay took %v", took)
	}
	if Replaying() || !errors.Is(StartForReload(), errStopping) {
		t.Fatal("instance still holding the WAL was not fenced off")
	}
	unblock()
	select {
	case <-running.done:
	case <-time.After(10 * time.Second):
		t.Fatal("instance did not exit after the replay")
	}
	openWAL = orig
	if err := Start(); err != nil {
		t.Fatalf("restart after replay: %v", err)
	}
	if Replaying() {
		t.Fatal("ready instance reported as replaying")
	}
}
