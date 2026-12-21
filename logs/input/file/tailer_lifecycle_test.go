//go:build !no_logs

package file

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	logsconfig "flashcat.cloud/categraf/config/logs"
	"flashcat.cloud/categraf/logs/message"
)

func TestTailerNormalStopDrainsCleanly(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "normal.log")
	writeTestFile(t, path, []byte("line-1\nline-2\n"))

	src := newTestFileSource(path)
	file := NewFile(path, src, false)
	outputChan := make(chan *message.Message, 16)
	tailer := NewTailerWithCloseTimeout(outputChan, file, 10*time.Millisecond, NewDecoderFromSource(src), 200*time.Millisecond)

	forceBefore := testutil.ToFloat64(tailerForceStopTotal.WithLabelValues("stop"))
	droppedBefore := testutil.ToFloat64(tailerDroppedMessagesTotal)

	if err := tailer.Start(0, 0); err != nil {
		t.Fatalf("Start failed: %v", err)
	}

	var got []string
	waitUntil(t, time.Second, "2 messages drained", func() bool {
		for len(outputChan) > 0 {
			m := <-outputChan
			got = append(got, string(m.Content))
		}
		return len(got) == 2
	})

	tailer.Stop()

	if _, err := tailer.osFile.Stat(); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("expected FD closed, got stat err: %v", err)
	}
	if len(src.GetInputs()) != 0 {
		t.Fatalf("expected source inputs empty, got %v", src.GetInputs())
	}
	if testutil.ToFloat64(tailerForceStopTotal.WithLabelValues("stop")) != forceBefore {
		t.Fatalf("unexpected force_stop_total increment on normal stop")
	}
	if testutil.ToFloat64(tailerDroppedMessagesTotal) != droppedBefore {
		t.Fatalf("unexpected dropped_messages_total increment on normal stop")
	}
}

func TestTailerBlockedDownstreamDeletedFileRecoversBeforeTimeout(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "recover.log")
	writeTestFile(t, path, []byte("line-1\nline-2\nline-3\n"))

	src := newTestFileSource(path)
	file := NewFile(path, src, false)
	outputChan := make(chan *message.Message) // unbuffered
	tailer := NewTailerWithCloseTimeout(outputChan, file, 10*time.Millisecond, NewDecoderFromSource(src), 500*time.Millisecond)

	if err := tailer.Start(0, 0); err != nil {
		t.Fatalf("Start failed: %v", err)
	}

	waitUntil(t, time.Second, "tailer reads initial lines", func() bool {
		return tailer.GetReadOffset() > 0
	})

	if err := os.Remove(path); err != nil {
		t.Fatalf("remove file: %v", err)
	}

	forceBefore := testutil.ToFloat64(tailerForceStopTotal.WithLabelValues("stop"))
	droppedBefore := testutil.ToFloat64(tailerDroppedMessagesTotal)

	stopReturned := make(chan struct{})
	go func() {
		tailer.Stop()
		close(stopReturned)
	}()

	// Recover consumer before 500ms timeout expires.
	var received []string
	deadline := time.After(time.Second)
drainLoop:
	for {
		select {
		case msg := <-outputChan:
			received = append(received, string(msg.Content))
		case <-stopReturned:
			for len(outputChan) > 0 {
				msg := <-outputChan
				received = append(received, string(msg.Content))
			}
			break drainLoop
		case <-deadline:
			t.Fatalf("timed out waiting for recovery stop")
		}
	}

	if len(received) != 3 {
		t.Fatalf("expected 3 drained messages, got %d (%v)", len(received), received)
	}
	if _, err := tailer.osFile.Stat(); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("expected FD closed, got stat err: %v", err)
	}
	if testutil.ToFloat64(tailerForceStopTotal.WithLabelValues("stop")) != forceBefore {
		t.Fatalf("unexpected force_stop_total increment after recovery before timeout")
	}
	if testutil.ToFloat64(tailerDroppedMessagesTotal) != droppedBefore {
		t.Fatalf("unexpected dropped_messages_total increment after recovery before timeout")
	}
}

func TestTailerBlockedDownstreamDeletedFileForceStopsOnTimeout(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "stuck.log")
	// Write enough data across multiple 4KB chunks so read() blocks on decoder.InputChan as well.
	var sb strings.Builder
	for i := 0; i < 600; i++ {
		sb.WriteString(fmt.Sprintf("2026-12-08T10:00:00Z line-%04d %s\n", i, strings.Repeat("x", 64)))
	}
	writeTestFile(t, path, []byte(sb.String()))

	src := newTestFileSource(path)
	file := NewFile(path, src, false)
	outputChan := make(chan *message.Message) // permanently blocked
	tailer := NewTailerWithCloseTimeout(outputChan, file, 10*time.Millisecond, NewDecoderFromSource(src), 50*time.Millisecond)

	forceBefore := testutil.ToFloat64(tailerForceStopTotal.WithLabelValues("stop"))
	droppedMsgBefore := testutil.ToFloat64(tailerDroppedMessagesTotal)
	droppedBytesBefore := testutil.ToFloat64(tailerDroppedBytesTotal)
	unhandedBefore := testutil.ToFloat64(tailerUnhandedBytesTotal)

	if err := tailer.Start(0, 0); err != nil {
		t.Fatalf("Start failed: %v", err)
	}

	waitUntil(t, time.Second, "tailer reads initial chunk", func() bool {
		return tailer.GetReadOffset() > 0
	})

	if err := os.Remove(path); err != nil {
		t.Fatalf("remove file: %v", err)
	}

	logs := captureLogs(t, func() {
		tailer.Stop()
	})

	if _, err := tailer.osFile.Stat(); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("expected FD closed, got stat err: %v", err)
	}
	select {
	case <-tailer.readDone:
	default:
		t.Fatalf("expected readDone closed")
	}
	select {
	case <-tailer.forwardDone:
	default:
		t.Fatalf("expected forwardDone closed")
	}

	if got := testutil.ToFloat64(tailerForceStopTotal.WithLabelValues("stop")); got != forceBefore+1 {
		t.Fatalf("force_stop_total{stop} = %v, want %v", got, forceBefore+1)
	}
	if testutil.ToFloat64(tailerDroppedMessagesTotal) <= droppedMsgBefore {
		t.Fatalf("expected dropped_messages_total to increase")
	}
	if testutil.ToFloat64(tailerDroppedBytesTotal) <= droppedBytesBefore {
		t.Fatalf("expected dropped_bytes_total to increase")
	}
	if testutil.ToFloat64(tailerUnhandedBytesTotal) < unhandedBefore {
		t.Fatalf("unexpected decrease in unhanded_bytes_total")
	}
	if !strings.Contains(logs, `level=WARN msg="Tailer force-stopped after close timeout:`) || !strings.Contains(logs, "reason=stop") {
		t.Fatalf("expected force-stop warning log with path and reason, got:\n%s", logs)
	}
}

func TestTailerIrreversibleDiscardWhenDownstreamRecoversAtTimeout(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "discard-race.log")
	var sb strings.Builder
	for i := 0; i < 100; i++ {
		sb.WriteString(fmt.Sprintf("msg-%03d\n", i))
	}
	writeTestFile(t, path, []byte(sb.String()))

	src := newTestFileSource(path)
	file := NewFile(path, src, false)
	outputChan := make(chan *message.Message)
	tailer := NewTailerWithCloseTimeout(outputChan, file, 10*time.Millisecond, NewDecoderFromSource(src), 40*time.Millisecond)

	if err := tailer.Start(0, 0); err != nil {
		t.Fatalf("Start failed: %v", err)
	}

	// Receive only the first message so forwardMessages blocks on msg-001.
	first := <-outputChan
	if string(first.Content) != "msg-000" {
		t.Fatalf("first message = %q, want msg-000", string(first.Content))
	}

	tailer.StartStop()
	// Wait until force-stop context is cancelled, then start draining outputChan aggressively.
	select {
	case <-tailer.forceStopCtx.Done():
	case <-time.After(time.Second):
		t.Fatalf("timed out waiting for forceStopCtx cancellation")
	}

	var late []string
	var wg sync.WaitGroup
	stopReader := make(chan struct{})
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case m := <-outputChan:
				late = append(late, string(m.Content))
			case <-stopReader:
				return
			}
		}
	}()

	<-tailer.Done()
	close(stopReader)
	wg.Wait()

	if len(late) > 1 {
		t.Fatalf("expected at most 1 in-flight message at forceStopCtx cancel, got %d (%v)", len(late), late)
	}
	if len(late) == 1 && late[0] != "msg-001" {
		t.Fatalf("only msg-001 may win simultaneous select at cancel time, got %v", late)
	}
	tailer.mu.Lock()
	dropped := tailer.droppedMessages
	tailer.mu.Unlock()
	if dropped < 98 {
		t.Fatalf("expected >= 98 dropped messages after irreversible discard, got %d", dropped)
	}
}

func TestTailerMultilineAndUnterminatedFlushUnderBlockedOutput(t *testing.T) {
	cases := []struct {
		name             string
		cfg              func(path string) *logsconfig.LogsConfig
		body             string
		wantDropMsgs     float64
		wantDropBytes    float64
		wantResidualByte int64
	}{
		{
			name: "single-line-unterminated",
			cfg: func(path string) *logsconfig.LogsConfig {
				return &logsconfig.LogsConfig{Type: logsconfig.FileType, Path: path, TailingMode: "beginning"}
			},
			body:             "line-1\nline-without-newline",
			wantDropMsgs:     1,
			wantDropBytes:    7,
			wantResidualByte: 20,
		},
		{
			name: "multiline-rule",
			cfg: func(path string) *logsconfig.LogsConfig {
				return &logsconfig.LogsConfig{
					Type:        logsconfig.FileType,
					Path:        path,
					TailingMode: "beginning",
					ProcessingRules: []*logsconfig.ProcessingRule{
						{
							Type:    logsconfig.MultiLine,
							Name:    "ts",
							Pattern: `^\d{4}-\d{2}-\d{2}`,
							Regex:   regexp.MustCompile(`^\d{4}-\d{2}-\d{2}`),
						},
					},
				}
			},
			body:             "2026-12-08 first\n  cont-1\n2026-12-08 second\n  cont-2",
			wantDropMsgs:     2,
			wantDropBytes:    44,
			wantResidualByte: 8,
		},
		{
			name: "auto-multiline",
			cfg: func(path string) *logsconfig.LogsConfig {
				return &logsconfig.LogsConfig{
					Type:                        logsconfig.FileType,
					Path:                        path,
					TailingMode:                 "beginning",
					AutoMultiLine:               true,
					AutoMultiLineSampleSize:     2,
					AutoMultiLineMatchThreshold: 0.4,
				}
			},
			body:             "2026-12-08T10:00:00Z first\n  detail\n2026-12-08T10:00:01Z second\n  detail2",
			wantDropMsgs:     3,
			wantDropBytes:    64,
			wantResidualByte: 9,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, tc.name+".log")
			writeTestFile(t, path, []byte(tc.body))

			src := logsconfig.NewLogSource(tc.name, tc.cfg(path))
			file := NewFile(path, src, false)
			outputChan := make(chan *message.Message) // blocked
			tailer := NewTailerWithCloseTimeout(outputChan, file, 10*time.Millisecond, NewDecoderFromSource(src), 40*time.Millisecond)

			dropMsgBefore := testutil.ToFloat64(tailerDroppedMessagesTotal)
			dropBytesBefore := testutil.ToFloat64(tailerDroppedBytesTotal)

			if err := tailer.Start(0, 0); err != nil {
				t.Fatalf("Start failed: %v", err)
			}

			waitUntil(t, time.Second, "read full file", func() bool {
				return tailer.GetReadOffset() == int64(len(tc.body))
			})

			logs := captureLogs(t, func() {
				tailer.Stop()
			})

			select {
			case <-tailer.Done():
			default:
				t.Fatalf("expected tailer Done closed")
			}

			if got := testutil.ToFloat64(tailerDroppedMessagesTotal) - dropMsgBefore; got != tc.wantDropMsgs {
				t.Fatalf("dropped_messages delta = %v, want %v", got, tc.wantDropMsgs)
			}
			if got := testutil.ToFloat64(tailerDroppedBytesTotal) - dropBytesBefore; got != tc.wantDropBytes {
				t.Fatalf("dropped_bytes delta = %v, want %v", got, tc.wantDropBytes)
			}
			wantResidualToken := fmt.Sprintf("decoder_residual_bytes=%d", tc.wantResidualByte)
			if !strings.Contains(logs, `level=WARN msg="Tailer force-stopped after close timeout:`) || !strings.Contains(logs, wantResidualToken) {
				t.Fatalf("expected warning containing %q, got:\n%s", wantResidualToken, logs)
			}
		})
	}
}

func TestTailerHealthyRotationNaturalExpiryDoesNotReportForceStop(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "rotate-healthy.log")
	writeTestFile(t, path, []byte("rot-line-1\nrot-line-2\n"))

	src := newTestFileSource(path)
	file := NewFile(path, src, false)
	outputChan := make(chan *message.Message, 16)
	tailer := NewTailerWithCloseTimeout(outputChan, file, 10*time.Millisecond, NewDecoderFromSource(src), 40*time.Millisecond)

	rotBefore := testutil.ToFloat64(tailerForceStopTotal.WithLabelValues("rotation"))
	stopBefore := testutil.ToFloat64(tailerForceStopTotal.WithLabelValues("stop"))

	if err := tailer.Start(0, 0); err != nil {
		t.Fatalf("Start failed: %v", err)
	}

	var drained []*message.Message
	waitUntil(t, time.Second, "2 messages drained", func() bool {
		for len(outputChan) > 0 {
			drained = append(drained, <-outputChan)
		}
		return len(drained) == 2
	})

	if !tailer.TryBeginRotation() {
		t.Fatalf("TryBeginRotation failed")
	}

	// Appending while in rotation grace window should still be read and must not carry path identifier.
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0644)
	if err != nil {
		t.Fatalf("open append: %v", err)
	}
	if _, err := f.WriteString("rot-line-3\n"); err != nil {
		t.Fatalf("append: %v", err)
	}
	_ = f.Close()

	var rotMsg *message.Message
	select {
	case rotMsg = <-outputChan:
	case <-time.After(time.Second):
		t.Fatalf("expected rotated message to be read during grace period")
	}
	if rotMsg.Origin.Identifier != "" || rotMsg.Origin.Offset != "0" {
		t.Fatalf("expected rotated message not to track path offset, got id=%q offset=%q", rotMsg.Origin.Identifier, rotMsg.Origin.Offset)
	}

	logs := captureLogs(t, func() {
		select {
		case <-tailer.Done():
		case <-time.After(time.Second):
			t.Fatalf("expected rotated tailer to finish at grace deadline")
		}
	})

	if got := testutil.ToFloat64(tailerForceStopTotal.WithLabelValues("rotation")); got != rotBefore {
		t.Fatalf("healthy rotation natural expiry should not increment force_stop_total{rotation}, got %v -> %v", rotBefore, got)
	}
	if got := testutil.ToFloat64(tailerForceStopTotal.WithLabelValues("stop")); got != stopBefore {
		t.Fatalf("healthy rotation should not increment force_stop_total{stop}")
	}
	if strings.Contains(logs, "level=WARN") {
		t.Fatalf("expected no warning log on clean healthy rotation expiry, got:\n%s", logs)
	}
}

func TestTailerRotationWithUnterminatedTrailingLineReportsResidualWarning(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "rotate-unterminated.log")
	body := "complete\npending-without-newline"
	writeTestFile(t, path, []byte(body))

	src := newTestFileSource(path)
	file := NewFile(path, src, false)
	outputChan := make(chan *message.Message, 8)
	tailer := NewTailerWithCloseTimeout(outputChan, file, 10*time.Millisecond, NewDecoderFromSource(src), 40*time.Millisecond)

	rotBefore := testutil.ToFloat64(tailerForceStopTotal.WithLabelValues("rotation"))
	dropMsgBefore := testutil.ToFloat64(tailerDroppedMessagesTotal)
	dropBytesBefore := testutil.ToFloat64(tailerDroppedBytesTotal)

	if err := tailer.Start(0, 0); err != nil {
		t.Fatalf("Start failed: %v", err)
	}

	waitUntil(t, time.Second, "read full file and emit complete line", func() bool {
		return tailer.GetReadOffset() == int64(len(body)) && len(outputChan) == 1
	})

	msg := <-outputChan
	if string(msg.Content) != "complete" {
		t.Fatalf("expected \"complete\", got %q", string(msg.Content))
	}

	logs := captureLogs(t, func() {
		if !tailer.TryBeginRotation() {
			t.Fatalf("TryBeginRotation failed")
		}
		select {
		case <-tailer.Done():
		case <-time.After(time.Second):
			t.Fatalf("expected rotated tailer Done")
		}
	})

	select {
	case extra := <-outputChan:
		t.Fatalf("expected unterminated trailing line not to be emitted, got %q", string(extra.Content))
	default:
	}

	if got := testutil.ToFloat64(tailerDroppedMessagesTotal) - dropMsgBefore; got != 0 {
		t.Fatalf("expected dropped_messages_total delta = 0, got %v", got)
	}
	if got := testutil.ToFloat64(tailerDroppedBytesTotal) - dropBytesBefore; got != 0 {
		t.Fatalf("expected dropped_bytes_total delta = 0, got %v", got)
	}
	if got := testutil.ToFloat64(tailerForceStopTotal.WithLabelValues("rotation")) - rotBefore; got != 0 {
		t.Fatalf("expected force_stop_total{rotation} delta = 0, got %v", got)
	}
	if !strings.Contains(logs, `level=WARN msg="Tailer rotation grace expired without clean EOF evidence:`) || !strings.Contains(logs, "decoder_residual_bytes=23") {
		t.Fatalf("expected warning with decoder_residual_bytes=23, got:\n%s", logs)
	}
}

func TestTailerPostDeadlineUpgradePreservesCleanRotationClassification(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "upgrade-after-deadline.log")
	writeTestFile(t, path, []byte("clean-line\n"))

	src := newTestFileSource(path)
	file := NewFile(path, src, false)
	outputChan := make(chan *message.Message, 4)
	tailer := NewTailerWithCloseTimeout(outputChan, file, 5*time.Millisecond, NewDecoderFromSource(src), 30*time.Millisecond)

	rotBefore := testutil.ToFloat64(tailerForceStopTotal.WithLabelValues("rotation"))
	stopBefore := testutil.ToFloat64(tailerForceStopTotal.WithLabelValues("stop"))

	if err := tailer.Start(0, 0); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	select {
	case <-outputChan:
	case <-time.After(time.Second):
		t.Fatalf("timed out waiting for clean-line")
	}

	if !tailer.TryBeginRotation() {
		t.Fatalf("TryBeginRotation failed")
	}

	// Wait until rotation timer fires (deadlineReached=true, timeoutMode=stopModeRotation),
	// then call normal Stop() while completion may still be running or finishing.
	select {
	case <-tailer.forceStopCtx.Done():
	case <-time.After(time.Second):
		t.Fatalf("timed out waiting for rotation deadline")
	}
	logs := captureLogs(t, func() {
		tailer.Stop()
	})

	if testutil.ToFloat64(tailerForceStopTotal.WithLabelValues("rotation")) != rotBefore {
		t.Fatalf("clean rotation must not increment force_stop_total{rotation}")
	}
	if testutil.ToFloat64(tailerForceStopTotal.WithLabelValues("stop")) != stopBefore {
		t.Fatalf("post-deadline upgrade of clean rotation must not misclassify as stop force-stop")
	}
	if strings.Contains(logs, "level=WARN") {
		t.Fatalf("expected no force-stop warning for clean rotation upgraded post-deadline, got:\n%s", logs)
	}
}

func TestTailerRotationStopUpgradePreservesDidFileRotateAndDeadline(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "upgrade.log")
	writeTestFile(t, path, []byte("u1\nu2\n"))

	src := newTestFileSource(path)
	file := NewFile(path, src, false)
	outputChan := make(chan *message.Message) // blocked
	tailer := NewTailerWithCloseTimeout(outputChan, file, 10*time.Millisecond, NewDecoderFromSource(src), 60*time.Millisecond)

	if err := tailer.Start(0, 0); err != nil {
		t.Fatalf("Start failed: %v", err)
	}

	waitUntil(t, time.Second, "read offset > 0", func() bool {
		return tailer.GetReadOffset() > 0
	})

	tailer.StopAfterFileRotation()
	if !tailer.IsRotated() {
		t.Fatalf("expected IsRotated() true")
	}
	// Duplicate StopAfterFileRotation and upgrade to normal Stop must preserve didFileRotate=true and not extend deadline.
	tailer.StopAfterFileRotation()
	start := time.Now()
	tailer.Stop()
	tailer.Stop() // duplicate Stop must return immediately
	elapsed := time.Since(start)
	if elapsed > 500*time.Millisecond {
		t.Fatalf("Stop took too long (%v), deadline may have been extended", elapsed)
	}
	if !tailer.IsRotated() {
		t.Fatalf("didFileRotate was cleared after normal Stop() upgrade")
	}
}

func TestTailerUnstartedAndOpenFailureStopDoNotHang(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "does-not-exist.log")
	src := newTestFileSource(missing)
	file := NewFile(missing, src, false)
	outputChan := make(chan *message.Message, 4)

	unstarted := NewTailerWithCloseTimeout(outputChan, file, 10*time.Millisecond, NewDecoderFromSource(src), 50*time.Millisecond)
	doneCh := make(chan struct{})
	go func() {
		unstarted.Stop()
		close(doneCh)
	}()
	select {
	case <-doneCh:
	case <-time.After(time.Second):
		t.Fatalf("Stop() on unstarted tailer hung")
	}

	failedStart := NewTailerWithCloseTimeout(outputChan, file, 10*time.Millisecond, NewDecoderFromSource(src), 50*time.Millisecond)
	if err := failedStart.Start(0, 0); err == nil {
		t.Fatalf("expected Start on missing file to fail")
	}
	doneCh2 := make(chan struct{})
	go func() {
		failedStart.Stop()
		close(doneCh2)
	}()
	select {
	case <-doneCh2:
	case <-time.After(time.Second):
		t.Fatalf("Stop() after failed Start() hung")
	}
}

func TestTailerFailedStartIsTerminal(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing.log")
	src := newTestFileSource(path)
	output := make(chan *message.Message, 4)
	failed := NewTailerWithCloseTimeout(output, NewFile(path, src, false), time.Millisecond, NewDecoderFromSource(src), 50*time.Millisecond)
	defer failed.Stop()
	if err := failed.Start(0, 0); err == nil {
		t.Fatal("expected missing file to fail setup")
	}
	select {
	case <-failed.Done():
	default:
		t.Fatal("failed setup did not finish cleanup")
	}

	writeTestFile(t, path, []byte("fresh\n"))
	if err := failed.Start(0, 0); !errors.Is(err, errTailerStopped) {
		t.Fatalf("Start after failed setup: got %v, want errTailerStopped", err)
	}
	if err := failed.StartFromBeginning(); !errors.Is(err, errTailerStopped) {
		t.Fatalf("StartFromBeginning after failed setup: got %v, want errTailerStopped", err)
	}
	if len(src.GetInputs()) != 0 {
		t.Fatal("rejected start registered a source input")
	}

	// Scanner retries use a fresh instance, which must still read normally.
	fresh := NewTailerWithCloseTimeout(output, NewFile(path, src, false), time.Millisecond, NewDecoderFromSource(src), 50*time.Millisecond)
	defer fresh.Stop()
	if err := fresh.StartFromBeginning(); err != nil {
		t.Fatalf("start fresh tailer: %v", err)
	}
	select {
	case msg := <-output:
		if string(msg.Content) != "fresh" {
			t.Fatalf("unexpected message: %q", msg.Content)
		}
	case <-time.After(time.Second):
		t.Fatal("fresh tailer did not read the file")
	}
}

func TestTailerSharedPipelineChannelNotClosedWhenOneTailerStops(t *testing.T) {
	dir := t.TempDir()
	path1 := filepath.Join(dir, "f1.log")
	path2 := filepath.Join(dir, "f2.log")
	writeTestFile(t, path1, []byte("from-1\n"))
	writeTestFile(t, path2, []byte("from-2\n"))

	sharedChan := make(chan *message.Message, 8)
	src1 := newTestFileSource(path1)
	src2 := newTestFileSource(path2)
	t1 := NewTailerWithCloseTimeout(sharedChan, NewFile(path1, src1, false), 10*time.Millisecond, NewDecoderFromSource(src1), 50*time.Millisecond)
	t2 := NewTailerWithCloseTimeout(sharedChan, NewFile(path2, src2, false), 10*time.Millisecond, NewDecoderFromSource(src2), 50*time.Millisecond)

	if err := t1.Start(0, 0); err != nil {
		t.Fatalf("t1 Start failed: %v", err)
	}
	if err := t2.Start(0, 0); err != nil {
		t.Fatalf("t2 Start failed: %v", err)
	}

	t1.Stop()

	// Append a new line to file 2 after file 1 stopped; sharedChan must still accept messages from t2.
	f, err := os.OpenFile(path2, os.O_APPEND|os.O_WRONLY, 0644)
	if err != nil {
		t.Fatalf("open f2: %v", err)
	}
	if _, err := f.WriteString("from-2-after\n"); err != nil {
		t.Fatalf("write f2: %v", err)
	}
	_ = f.Close()

	var seenAfter bool
	deadline := time.After(time.Second)
	for !seenAfter {
		select {
		case msg, ok := <-sharedChan:
			if !ok {
				t.Fatalf("shared outputChan was closed when t1 stopped")
			}
			if string(msg.Content) == "from-2-after" {
				seenAfter = true
			}
		case <-deadline:
			t.Fatalf("timed out waiting for t2 message after t1 stopped")
		}
	}

	t2.Stop()
}

func TestTailerDropCountsIgnoreEmptyLinesAndAvoidDoubleCountWithSnapshot(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "empty-and-nonempty.log")
	// Empty line ("\n", 1 byte) + non-empty line ("abc\n", 4 bytes) + non-empty ("xyz\n", 4 bytes)
	writeTestFile(t, path, []byte("\nabc\nxyz\n"))

	src := newTestFileSource(path)
	file := NewFile(path, src, false)
	outputChan := make(chan *message.Message) // unbuffered, blocked
	tailer := NewTailerWithCloseTimeout(outputChan, file, 10*time.Millisecond, NewDecoderFromSource(src), 40*time.Millisecond)

	msgBefore := testutil.ToFloat64(tailerDroppedMessagesTotal)
	bytesBefore := testutil.ToFloat64(tailerDroppedBytesTotal)

	if err := tailer.Start(0, 0); err != nil {
		t.Fatalf("Start failed: %v", err)
	}

	waitUntil(t, time.Second, "read entire file", func() bool {
		return tailer.GetReadOffset() == 9
	})

	tailer.Stop()

	if got := testutil.ToFloat64(tailerDroppedMessagesTotal) - msgBefore; got != 2 {
		t.Fatalf("dropped messages = %v, want 2 (empty line must not count)", got)
	}
	if got := testutil.ToFloat64(tailerDroppedBytesTotal) - bytesBefore; got != 8 {
		t.Fatalf("dropped bytes = %v, want 8 (abc\\n + xyz\\n)", got)
	}

	// Verify reportStopOutcome snapshot logic for unhanded + unread delta (not summed) and uncertain cases.
	t.Run("snapshot-classification", func(t *testing.T) {
		rotBefore := testutil.ToFloat64(tailerForceStopTotal.WithLabelValues("rotation"))
		unhandedBefore := testutil.ToFloat64(tailerUnhandedBytesTotal)

		t1 := NewTailerWithCloseTimeout(outputChan, file, 10*time.Millisecond, NewDecoderFromSource(src), 40*time.Millisecond)
		t1.mu.Lock()
		t1.deadlineReached = true
		t1.mode = stopModeRotation
		t1.abortedSend = true
		t1.unhandedBytes = 100
		t1.closeStatChecked = true
		t1.closeFileSize = 150
		t1.closeReadOffset = 50
		t1.mu.Unlock()

		logs := captureLogs(t, func() {
			t1.reportStopOutcome()
		})
		if got := testutil.ToFloat64(tailerForceStopTotal.WithLabelValues("rotation")) - rotBefore; got != 1 {
			t.Fatalf("expected rotation force_stop_total += 1, got %v", got)
		}
		if got := testutil.ToFloat64(tailerUnhandedBytesTotal) - unhandedBefore; got != 100 {
			t.Fatalf("expected unhanded_bytes += 100, got %v", got)
		}
		if !strings.Contains(logs, "unhanded_bytes=100 snapshot_unread_bytes=100") {
			t.Fatalf("expected separate unhanded_bytes and snapshot_unread_bytes in log, got:\n%s", logs)
		}

		// Stat failure / truncation without dropped or aborted bytes should report insufficient EOF evidence, not force_stop.
		rotBefore2 := testutil.ToFloat64(tailerForceStopTotal.WithLabelValues("rotation"))
		t2 := NewTailerWithCloseTimeout(outputChan, file, 10*time.Millisecond, NewDecoderFromSource(src), 40*time.Millisecond)
		t2.mu.Lock()
		t2.deadlineReached = true
		t2.mode = stopModeRotation
		t2.closeStatChecked = true
		t2.closeFileSize = 20
		t2.closeReadOffset = 50 // truncated
		t2.mu.Unlock()
		logs2 := captureLogs(t, func() {
			t2.reportStopOutcome()
		})
		if got := testutil.ToFloat64(tailerForceStopTotal.WithLabelValues("rotation")) - rotBefore2; got != 0 {
			t.Fatalf("expected uncertain stat truncation not to increment force_stop_total, got %v", got)
		}
		if !strings.Contains(logs2, "without clean EOF evidence") {
			t.Fatalf("expected insufficient EOF evidence log, got:\n%s", logs2)
		}

		rotBefore3 := testutil.ToFloat64(tailerForceStopTotal.WithLabelValues("rotation"))
		t3 := NewTailerWithCloseTimeout(outputChan, file, 10*time.Millisecond, NewDecoderFromSource(src), 40*time.Millisecond)
		t3.mu.Lock()
		t3.deadlineReached = true
		t3.mode = stopModeRotation
		t3.closeStatChecked = true
		t3.closeStatErr = errors.New("stat boom")
		t3.mu.Unlock()
		logs3 := captureLogs(t, func() {
			t3.reportStopOutcome()
		})
		if got := testutil.ToFloat64(tailerForceStopTotal.WithLabelValues("rotation")) - rotBefore3; got != 0 {
			t.Fatalf("expected stat error without drops not to increment force_stop_total, got %v", got)
		}
		if !strings.Contains(logs3, "without clean EOF evidence") {
			t.Fatalf("expected insufficient EOF evidence log on stat error, got:\n%s", logs3)
		}
	})
}

func TestTailerConcurrentSetDecodedOffsetAndForwardRace(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "decoded-race.log")
	var sb strings.Builder
	for i := 0; i < 200; i++ {
		sb.WriteString("payload-line\n")
	}
	writeTestFile(t, path, []byte(sb.String()))

	src := newTestFileSource(path)
	file := NewFile(path, src, false)
	outputChan := make(chan *message.Message, 256)
	tailer := NewTailerWithCloseTimeout(outputChan, file, 5*time.Millisecond, NewDecoderFromSource(src), 100*time.Millisecond)

	if err := tailer.Start(0, 0); err != nil {
		t.Fatalf("Start failed: %v", err)
	}

	stopReset := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stopReset:
				return
			default:
				tailer.SetDecodedOffset(0)
			}
		}
	}()

	var count int
	waitUntil(t, 2*time.Second, "receive 200 messages", func() bool {
		for len(outputChan) > 0 {
			msg := <-outputChan
			if _, err := strconv.ParseInt(msg.Origin.Offset, 10, 64); err != nil {
				t.Errorf("invalid offset: %v", err)
			}
			count++
		}
		return count == 200
	})

	close(stopReset)
	wg.Wait()
	tailer.Stop()
}
