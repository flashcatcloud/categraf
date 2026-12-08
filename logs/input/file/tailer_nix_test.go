//go:build !no_logs && !windows

package file

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"flashcat.cloud/categraf/logs/decoder"
	"flashcat.cloud/categraf/logs/message"
)

func TestUnixSingleChunkCancelReturnsZeroAndDoesNotAdvanceReadOffset(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "single-chunk.log")
	payload := []byte(strings.Repeat("a", 128) + "\n")
	writeTestFile(t, path, payload)

	src := newTestFileSource(path)
	file := NewFile(path, src, false)
	outputChan := make(chan *message.Message)
	dec := decoder.New(make(chan *decoder.Input), make(chan *decoder.Message), decoder.NewSingleLineParser(nil, nil), 1024, &decoder.NewLineMatcher{}, &decoder.DetectedPattern{})
	tailer := NewTailerWithCloseTimeout(outputChan, file, 10*time.Millisecond, dec, 40*time.Millisecond)

	if err := tailer.setup(0, 0); err != nil {
		t.Fatalf("setup failed: %v", err)
	}
	defer func() {
		_ = tailer.osFile.Close()
	}()

	type readResult struct {
		n   int
		err error
	}
	resCh := make(chan readResult, 1)
	go func() {
		n, err := tailer.read()
		resCh <- readResult{n: n, err: err}
	}()

	// Give read() a moment to read the chunk and block on unbuffered decoder.InputChan.
	time.Sleep(20 * time.Millisecond)
	tailer.forceStopCancel()

	var res readResult
	select {
	case res = <-resCh:
	case <-time.After(time.Second):
		t.Fatalf("timed out waiting for cancelled read()")
	}
	if !errors.Is(res.err, errTailerStopped) {
		t.Fatalf("read() err = %v, want errTailerStopped", res.err)
	}
	if res.n != 0 {
		t.Fatalf("read() handed bytes = %d, want 0", res.n)
	}
	if tailer.GetReadOffset() != 0 {
		t.Fatalf("readOffset = %d, want 0", tailer.GetReadOffset())
	}
	tailer.mu.Lock()
	unhanded := tailer.unhandedBytes
	tailer.mu.Unlock()
	if unhanded != int64(len(payload)) {
		t.Fatalf("unhandedBytes = %d, want %d", unhanded, len(payload))
	}
}

func TestUnixReadForeverIOErrorWhileForwardBlocked(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "ioerr.log")
	writeTestFile(t, path, []byte("line-1\nline-2\n"))

	src := newTestFileSource(path)
	file := NewFile(path, src, false)
	outputChan := make(chan *message.Message) // unbuffered, blocked
	tailer := NewTailerWithCloseTimeout(outputChan, file, 10*time.Millisecond, NewDecoderFromSource(src), 60*time.Millisecond)

	readExited := make(chan *Tailer, 1)
	tailer.setOnReadExit(func(tl *Tailer) {
		readExited <- tl
	})

	if err := tailer.Start(0, 0); err != nil {
		t.Fatalf("Start failed: %v", err)
	}

	// Wait until forwardMessages is blocked on outputChan and close osFile to induce a read error.
	waitUntil(t, time.Second, "readOffset > 0", func() bool {
		return tailer.GetReadOffset() > 0
	})
	_ = tailer.osFile.Close()

	select {
	case <-tailer.readDone:
	case <-time.After(time.Second):
		t.Fatalf("expected readDone to close after I/O error")
	}

	select {
	case <-readExited:
	case <-time.After(time.Second):
		t.Fatalf("expected onReadExit callback on unexpected read error")
	}

	// forwardMessages is still blocked, so Done() must remain open even though readDone closed.
	select {
	case <-tailer.Done():
		t.Fatalf("Done() closed prematurely before forwardMessages finished")
	case <-time.After(30 * time.Millisecond):
	}

	forceBefore := testutil.ToFloat64(tailerForceStopTotal.WithLabelValues("stop"))
	tailer.Stop()

	if _, err := tailer.osFile.Stat(); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("expected osFile closed, got stat err = %v", err)
	}
	if forceAfter := testutil.ToFloat64(tailerForceStopTotal.WithLabelValues("stop")); forceAfter != forceBefore+1 {
		t.Fatalf("expected force_stop_total{stop} increment by 1, got %v -> %v", forceBefore, forceAfter)
	}
}
