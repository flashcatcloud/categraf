//go:build !no_logs && !windows

package file

import (
	"path/filepath"
	"testing"
	"time"

	logsconfig "flashcat.cloud/categraf/config/logs"
	"flashcat.cloud/categraf/logs/message"
)

func TestUnixScannerTruncateRotation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "truncate.log")
	before := "long-line-before-truncation\n"
	writeTestFile(t, path, []byte(before))
	src := newTestFileSource(path)
	output := make(chan *message.Message, 8)
	scanner := NewScanner(logsconfig.NewLogSources(), 10, 1000, 5, newTestPipelineProvider(output), newTestRegistry(), time.Millisecond, false, time.Second, 80*time.Millisecond)
	defer scanner.Stop()
	scanner.activeSources = []*logsconfig.LogSource{src}
	scanner.scan()
	old := scanner.tailers[path]
	if old == nil {
		t.Fatal("expected initial tailer")
	}
	waitUntil(t, time.Second, "old file read", func() bool { return old.GetReadOffset() == int64(len(before)) })

	// Unix reads do not rewind on truncation, so only the scanner handles it.
	// Windows polling can rewind first and is tested separately.
	writeTestFile(t, path, []byte("after-trunc\n"))
	scanner.scan()
	if next := scanner.tailers[path]; next == nil || next == old {
		t.Fatal("expected a new tailer after truncation")
	}
	if _, stopping := scanner.stoppingTailers[old]; !stopping || !old.IsRotated() {
		t.Fatal("expected old tailer in rotation grace")
	}
	waitUntil(t, time.Second, "truncated file read from beginning", func() bool {
		for len(output) > 0 {
			if msg := <-output; string(msg.Content) == "after-trunc" {
				return true
			}
		}
		return false
	})
}
