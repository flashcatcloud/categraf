package agent

import (
	"bytes"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"flashcat.cloud/categraf/config"
	"flashcat.cloud/categraf/inputs"
	"flashcat.cloud/categraf/pkg/logx"
	"flashcat.cloud/categraf/types"
)

// slowInput blocks in Gather until release is closed.
type slowInput struct {
	started   chan struct{}
	release   chan struct{}
	processed atomic.Bool
	once      sync.Once
}

func (s *slowInput) Clone() inputs.Input          { return s }
func (s *slowInput) Name() string                 { return "slow" }
func (s *slowInput) GetLabels() map[string]string { return nil }
func (s *slowInput) GetInterval() config.Duration { return config.Duration(time.Hour) }
func (s *slowInput) InitInternalConfig() error    { return nil }
func (s *slowInput) Process(l *types.SampleList) *types.SampleList {
	s.processed.Store(true)
	return l
}
func (s *slowInput) Gather(l *types.SampleList) {
	s.once.Do(func() { close(s.started) })
	<-s.release
	l.PushSample("", "slow_metric", 1)
}

func startSlowReader(t *testing.T) (*MetricsAgent, *slowInput, *InputReader) {
	t.Helper()
	prev := config.Config.Load()
	t.Cleanup(func() { config.Config.Store(prev) })
	// Test mode prints samples instead of writing them.
	config.Config.Store(&config.ConfigType{TestMode: true})
	in := &slowInput{started: make(chan struct{}), release: make(chan struct{})}
	ma := &MetricsAgent{InputReaders: NewReaders()}
	r := newInputReader("slow", in)
	go r.startInput()
	ma.InputReaders.Add("slow", "sum", r)
	<-in.started
	return ma, in, r
}

func TestWaitStoppedWaitsForGatherInProgress(t *testing.T) {
	ma, in, _ := startSlowReader(t)
	if err := ma.Stop(); err != nil {
		t.Fatal(err)
	}
	go func() {
		time.Sleep(100 * time.Millisecond)
		close(in.release)
	}()
	start := time.Now()
	ma.WaitStopped(5 * time.Second)
	if !in.processed.Load() {
		t.Fatal("WaitStopped returned before the gather in progress was forwarded")
	}
	if d := time.Since(start); d < 50*time.Millisecond {
		t.Fatalf("WaitStopped did not wait: %s", d)
	}
}

func TestWaitStoppedTimesOut(t *testing.T) {
	var buf bytes.Buffer
	logx.SetOutput(&buf)
	defer logx.SetOutput(os.Stderr)

	ma, in, r := startSlowReader(t)
	defer func() {
		// let the reader finish before the config is restored
		close(in.release)
		<-r.done
	}()
	_ = ma.Stop()
	start := time.Now()
	ma.WaitStopped(50 * time.Millisecond)
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("WaitStopped ignored the timeout: %s", d)
	}
	if !strings.Contains(buf.String(), "still gathering") || !strings.Contains(buf.String(), "slow/sum") {
		t.Fatalf("expected a warning naming the input, got %q", buf.String())
	}
}

func TestWaitStoppedNilAgent(t *testing.T) {
	var ma *MetricsAgent
	ma.WaitStopped(time.Millisecond)
	(&Agent{agents: []AgentModule{nil}}).WaitStopped(time.Millisecond)
}

// Reload stops the readers once; the shutdown Stop that follows must not make
// WaitStopped forget the old readers that are still gathering.
func TestWaitStoppedAfterReload(t *testing.T) {
	ma, in, _ := startSlowReader(t)
	_ = ma.Stop() // from Reload
	// Reload starts a fresh reader, which the shutdown Stop stops again.
	fresh := &slowInput{started: make(chan struct{}), release: make(chan struct{})}
	r2 := newInputReader("slow", fresh)
	go r2.startInput()
	ma.InputReaders.Add("slow", "sum2", r2)
	<-fresh.started
	close(fresh.release)
	_ = ma.Stop() // shutdown

	go func() {
		time.Sleep(100 * time.Millisecond)
		close(in.release)
	}()
	ma.WaitStopped(5 * time.Second)
	if !in.processed.Load() {
		t.Fatal("WaitStopped returned before the reader stopped by Reload forwarded its gather")
	}
	if !fresh.processed.Load() {
		t.Fatal("WaitStopped returned before the fresh reader finished")
	}
}

func TestWaitStoppedAfterDeregister(t *testing.T) {
	ma, in, _ := startSlowReader(t)
	ma.DeregisterInput("slow", "sum")
	go func() {
		time.Sleep(100 * time.Millisecond)
		close(in.release)
	}()
	ma.WaitStopped(5 * time.Second)
	if !in.processed.Load() {
		t.Fatal("WaitStopped ignored a reader stopped by DeregisterInput")
	}
}

// Readers that have exited are not kept forever.
func TestStoppedReadersArePruned(t *testing.T) {
	ma, in, r := startSlowReader(t)
	_ = ma.Stop()
	close(in.release)
	<-r.done
	r2 := newInputReader("other", in)
	close(r2.done)
	ma.trackStopped(r2, "other", "other/x")
	ma.stoppedMu.Lock()
	n := len(ma.stopped)
	ma.stoppedMu.Unlock()
	if n != 1 {
		t.Fatalf("%d readers tracked, want only the latest", n)
	}
}
