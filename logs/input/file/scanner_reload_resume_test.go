//go:build !no_logs

package file

import (
	"fmt"
	"io"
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
			if reg.GetFileID(id) == "" {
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
				next.SetFileID(id, reg.GetFileID(id))
			}
			output = make(chan *message.Message, 32)
			second := NewScanner(logsconfig.NewLogSources(), 10, 1000, 5, newTestPipelineProvider(output),
				next, 5*time.Millisecond, false, time.Second, 150*time.Millisecond)
			defer second.Stop()
			second.Resume(first, map[string]auditor.RegistryEntry{id: {Offset: acked, TailingMode: tc.mode, FileID: next.GetFileID(id)}})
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

func TestReloadCheckResumeOffset(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "app.log")
	other := filepath.Join(dir, "other.log")
	writeTestFile(t, path, []byte("0123456789"))
	writeTestFile(t, other, []byte("0123456789"))
	if fileIDAt(path) == "" || fileIDAt(path) == fileIDAt(other) {
		t.Fatalf("file identities not usable: %q, %q", fileIDAt(path), fileIDAt(other))
	}
	for _, tc := range []struct {
		name     string
		recorded string
		offset   int64
		whence   int
		want     int64
	}{
		{name: "legacy entry, offset within size", offset: 4, whence: io.SeekStart, want: 4},
		{name: "legacy entry, offset past size", offset: 40, whence: io.SeekStart, want: 0},
		{name: "same file", recorded: fileIDAt(path), offset: 4, whence: io.SeekStart, want: 4},
		{name: "replaced file longer than offset", recorded: fileIDAt(other), offset: 4, whence: io.SeekStart, want: 0},
		{name: "seek from end is left alone", recorded: fileIDAt(other), offset: 0, whence: io.SeekEnd, want: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reg := newTestRegistry()
			reg.SetFileID("file:"+path, tc.recorded)
			s := &Scanner{registry: reg}
			if got := s.checkResumeOffset("file:"+path, path, tc.offset, tc.whence); got != tc.want {
				t.Fatalf("checkResumeOffset() = %d, want %d", got, tc.want)
			}
		})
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
