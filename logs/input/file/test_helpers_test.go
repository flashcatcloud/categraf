//go:build !no_logs

package file

import (
	"bytes"
	"context"
	"os"
	"sync"
	"testing"
	"time"

	coreconfig "flashcat.cloud/categraf/config"
	logsconfig "flashcat.cloud/categraf/config/logs"
	"flashcat.cloud/categraf/logs/auditor"
	"flashcat.cloud/categraf/logs/message"
	"flashcat.cloud/categraf/pkg/logx"
)

func TestMain(m *testing.M) {
	if coreconfig.Config.Load() == nil {
		coreconfig.Config.Store(&coreconfig.ConfigType{})
	}
	os.Exit(m.Run())
}

type testPipelineProvider struct {
	mu       sync.Mutex
	chans    []chan *message.Message
	idx      int
	onNext   func()
	fallback chan *message.Message
}

func newTestPipelineProvider(chans ...chan *message.Message) *testPipelineProvider {
	return &testPipelineProvider{chans: chans}
}

func (p *testPipelineProvider) Ready() bool    { return true }
func (p *testPipelineProvider) BeginShutdown() {}
func (p *testPipelineProvider) Start()         {}
func (p *testPipelineProvider) Stop()          {}
func (p *testPipelineProvider) Flush(ctx context.Context) {
}

func (p *testPipelineProvider) NextPipelineChan() chan *message.Message {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.onNext != nil {
		p.onNext()
	}
	if len(p.chans) == 0 {
		return p.fallback
	}
	ch := p.chans[p.idx%len(p.chans)]
	p.idx++
	return ch
}

type testRegistry struct {
	mu      sync.Mutex
	offsets map[string]string
	modes   map[string]string
	fileIDs map[string]string
	// splitReads counts GetOffset/GetTailingMode calls, which the scanner
	// must not use when starting a tailer (see GetEntry).
	splitReads int
}

func newTestRegistry() *testRegistry {
	return &testRegistry{
		offsets: make(map[string]string),
		modes:   make(map[string]string),
		fileIDs: make(map[string]string),
	}
}

// Commit stands in for the auditor: it records a delivered message's offset
// together with the identity of the file it was read from.
func (r *testRegistry) Commit(msg *message.Message) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.offsets[msg.Origin.Identifier] = msg.Origin.Offset
	r.modes[msg.Origin.Identifier] = "beginning"
	r.fileIDs[msg.Origin.Identifier] = msg.Origin.FileID
}

func (r *testRegistry) SetFileID(identifier, fileID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.fileIDs[identifier] = fileID
}

func (r *testRegistry) GetEntry(identifier string) (auditor.RegistryEntry, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	offset, ok := r.offsets[identifier]
	return auditor.RegistryEntry{Offset: offset, TailingMode: r.modes[identifier], FileID: r.fileIDs[identifier]}, ok
}

func (r *testRegistry) SplitReads() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.splitReads
}

func (r *testRegistry) Set(identifier, offset, mode string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.offsets[identifier] = offset
	r.modes[identifier] = mode
}

func (r *testRegistry) GetOffset(identifier string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.splitReads++
	return r.offsets[identifier]
}

func (r *testRegistry) GetTailingMode(identifier string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.splitReads++
	return r.modes[identifier]
}

func newTestFileSource(path string) *logsconfig.LogSource {
	return logsconfig.NewLogSource("test-source", &logsconfig.LogsConfig{
		Type:        logsconfig.FileType,
		Path:        path,
		TailingMode: "beginning",
		Source:      "test",
		Service:     "test-svc",
	})
}

func writeTestFile(t *testing.T, path string, content []byte) {
	t.Helper()
	if err := os.WriteFile(path, content, 0644); err != nil {
		t.Fatalf("write file %s: %v", path, err)
	}
}

func captureLogs(t *testing.T, fn func()) string {
	t.Helper()
	var buf bytes.Buffer
	logx.SetOutput(&buf)
	t.Cleanup(func() { logx.SetOutput(os.Stderr) })
	fn()
	return buf.String()
}

func waitUntil(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}
