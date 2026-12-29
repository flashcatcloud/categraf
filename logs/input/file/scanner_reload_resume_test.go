//go:build !no_logs

package file

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	logsconfig "flashcat.cloud/categraf/config/logs"
	"flashcat.cloud/categraf/logs/auditor"
	"flashcat.cloud/categraf/logs/message"
)

// A reload rebuilds the logs pipeline: the old scanner stops and a new one
// resumes from the offsets the old auditor acknowledged. If the file was
// rotated (renamed and recreated) just before the rebuild, before the old
// tailer noticed, the acknowledged offset belongs to the old file. The new
// file may already be longer than that offset, so only the recorded file
// identity can tell; the new scanner must read it from its first line.
func TestReloadResumeAfterRotation(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mode   string
		rotate bool
		legacy bool // registry entry without file identity (older versions)
		write  []string
		want   []string
	}{
		{name: "rotated, beginning", mode: "beginning", rotate: true,
			write: numberedLines("new", 10), want: numberedLines("new", 10)},
		{name: "rotated, end", mode: "end", rotate: true,
			write: numberedLines("new", 10), want: numberedLines("new", 10)},
		{name: "same file resumes exactly", mode: "beginning",
			write: []string{"old-2", "old-3"}, want: []string{"old-2", "old-3"}},
		{name: "same file resumes exactly, end", mode: "end",
			write: []string{"old-2", "old-3"}, want: []string{"old-2", "old-3"}},
		{name: "legacy entry resumes at offset", mode: "beginning", legacy: true,
			write: []string{"old-2", "old-3"}, want: []string{"old-2", "old-3"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "app.log")
			writeTestFile(t, path, []byte("old-pre\n"))
			id := "file:" + path
			source := func() *logsconfig.LogSource {
				src := newTestFileSource(path)
				src.Config.TailingMode = tc.mode
				return src
			}

			// Old pipeline: deliver and acknowledge old-0 and old-1.
			reg := newTestRegistry()
			output := make(chan *message.Message, 32)
			first := NewScanner(logsconfig.NewLogSources(), 10, 1000, 5, newTestPipelineProvider(output),
				reg, 5*time.Millisecond, false, time.Second, 150*time.Millisecond)
			first.addSource(source())
			if tc.mode == "end" {
				waitUntil(t, time.Second, "tailer at end", func() bool {
					tailer := first.tailers[NewFile(path, nil, false).GetScanKey()]
					return tailer != nil && tailer.GetReadOffset() == int64(len("old-pre\n"))
				})
			} else {
				expectLines(t, output, nil, "old-pre")
			}
			appendLines(t, path, "old-0", "old-1")
			expectLines(t, output, func(msg *message.Message) {
				reg.Set(msg.Origin.Identifier, msg.Origin.Offset, tc.mode)
				reg.SetFileID(msg.Origin.Identifier, msg.Origin.FileID)
			}, "old-0", "old-1")
			if entry, _ := reg.GetEntry(id); entry.FileID == "" {
				t.Fatal("acknowledged offset has no file identity")
			}
			acked := reg.GetOffset(id)
			ackedOffset, err := strconv.ParseInt(acked, 10, 64)
			if err != nil || ackedOffset <= 0 {
				t.Fatalf("acknowledged offset %q", acked)
			}

			// The app rotates and keeps writing before the old tailer looks
			// at the path again; then the reload stops the old pipeline.
			if tc.rotate {
				if err := os.Rename(path, path+".1"); err != nil {
					t.Fatal(err)
				}
				writeTestFile(t, path, nil)
			}
			appendLines(t, path, tc.write...)
			if info, err := os.Stat(path); err != nil || tc.rotate && info.Size() <= ackedOffset {
				t.Fatalf("new file must be longer than the acknowledged offset %s: %v, %v", acked, info, err)
			}
			first.Stop()

			// New pipeline, resumed from the old auditor's entries.
			next := newTestRegistry()
			next.Set(id, acked, tc.mode)
			if !tc.legacy {
				entry, _ := reg.GetEntry(id)
				next.SetFileID(id, entry.FileID)
			}
			output = make(chan *message.Message, 32)
			second := NewScanner(logsconfig.NewLogSources(), 10, 1000, 5, newTestPipelineProvider(output),
				next, 5*time.Millisecond, false, time.Second, 150*time.Millisecond)
			defer second.Stop()
			second.Resume(first, map[string]auditor.RegistryEntry{id: {Offset: acked, TailingMode: tc.mode, FileID: func() string { e, _ := next.GetEntry(id); return e.FileID }()}})
			second.addSource(source())
			expectLines(t, output, nil, tc.want...)
			select {
			case msg := <-output:
				t.Fatalf("unexpected extra message %q", msg.Content)
			case <-time.After(100 * time.Millisecond):
			}
		})
	}
}

// A start the old pipeline never acknowledged is carried over by Resume. It
// belongs to the file the old tailer had open, so an identity the registry
// recorded for an earlier file at the same path must not reset it to 0.
func TestReloadResumeUnacknowledgedStart(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "app.log")
	writeTestFile(t, path, []byte("pre-0\npre-1\n"))
	other := filepath.Join(dir, "other.log")
	writeTestFile(t, other, []byte("x\n"))
	f, err := openFile(other)
	if err != nil {
		t.Fatal(err)
	}
	otherID := fileIDOf(f)
	_ = f.Close()
	id := "file:" + path
	source := func() *logsconfig.LogSource {
		return logsconfig.NewLogSource("app", &logsconfig.LogsConfig{Type: logsconfig.FileType, Path: path, TailingMode: "end"})
	}

	output := make(chan *message.Message, 32)
	first := NewScanner(logsconfig.NewLogSources(), 10, 1000, 5, newTestPipelineProvider(output),
		newTestRegistry(), 5*time.Millisecond, false, time.Second, 150*time.Millisecond)
	first.addSource(source())
	waitUntil(t, time.Second, "tailer at end", func() bool {
		tailer := first.tailers[NewFile(path, nil, false).GetScanKey()]
		return tailer != nil && tailer.GetReadOffset() == int64(len("pre-0\npre-1\n"))
	})
	appendLines(t, path, "new-0")
	first.Stop()

	// The registry still holds an identity from an earlier file at path,
	// without an offset for the running file.
	next := newTestRegistry()
	next.SetFileID(id, otherID)
	output = make(chan *message.Message, 32)
	second := NewScanner(logsconfig.NewLogSources(), 10, 1000, 5, newTestPipelineProvider(output),
		next, 5*time.Millisecond, false, time.Second, 150*time.Millisecond)
	defer second.Stop()
	second.Resume(first, nil)
	second.addSource(source())
	expectLines(t, output, nil, "new-0")
	select {
	case msg := <-output:
		t.Fatalf("unexpected extra message %q", msg.Content)
	case <-time.After(100 * time.Millisecond):
	}
}

func numberedLines(prefix string, n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("%s-%02d", prefix, i)
	}
	return out
}

func appendLines(t *testing.T, path string, lines ...string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.WriteString(strings.Join(lines, "\n") + "\n")
	closeErr := f.Close()
	if err != nil || closeErr != nil {
		t.Fatalf("append: %v; close: %v", err, closeErr)
	}
}

func expectLines(t *testing.T, output chan *message.Message, ack func(*message.Message), want ...string) {
	t.Helper()
	for _, line := range want {
		select {
		case msg := <-output:
			if string(msg.Content) != line {
				t.Fatalf("got %q, want %q", msg.Content, line)
			}
			if ack != nil {
				ack(msg)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("missing %q", line)
		}
	}
}

// A paused item may span multiple reloads. Only the same configured source
// without an acknowledged offset should retain its original start.
func TestPausedStartOwnership(t *testing.T) {
	path := filepath.Join(t.TempDir(), "app.log")
	cfg := logsconfig.LogsConfig{Type: logsconfig.FileType, Name: "app", Path: path}
	id := "file:" + path
	first := &Scanner{starts: map[string]fileStart{path: {id: id, source: sourceIdentity(&cfg), offset: 42}}}
	for _, tc := range []struct {
		name string
		edit func(*logsconfig.LogsConfig)
		ack  string
		keep bool
	}{
		{"same", func(c *logsconfig.LogsConfig) { c.TailingMode = "end" }, "", true},
		{"renamed", func(c *logsconfig.LogsConfig) { c.Name = "other" }, "", false},
		{"repointed", func(c *logsconfig.LogsConfig) { c.Path += ".new" }, "", false},
		{"mode changed", func(c *logsconfig.LogsConfig) { c.TailingMode = "beginning" }, "", false},
		{"deleted", nil, "", false},
		{"confirmed", func(c *logsconfig.LogsConfig) {}, "64", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			previous := first
			for range 2 {
				paused := NewScanner(logsconfig.NewLogSources(), 1, 1000, 5, newTestPipelineProvider(), newTestRegistry(), time.Millisecond, false, time.Second, time.Second)
				paused.Resume(previous, nil)
				if tc.edit != nil {
					item := cfg
					tc.edit(&item)
					paused.PauseSource(&item)
				}
				paused.Stop()
				previous = paused
			}
			next := &Scanner{}
			next.Resume(previous, map[string]auditor.RegistryEntry{id: {Offset: tc.ack}})
			if start, ok := next.resume[path]; ok != tc.keep || ok && start.offset != 42 {
				t.Fatalf("unexpected resume: %+v", next.resume)
			}
		})
	}
}
