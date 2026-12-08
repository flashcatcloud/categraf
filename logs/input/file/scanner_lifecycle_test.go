//go:build !no_logs

package file

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	logsconfig "flashcat.cloud/categraf/config/logs"
	"flashcat.cloud/categraf/logs/message"
)

func TestScannerRepeatedArchivingAndSamePathRecreation(t *testing.T) {
	dir := t.TempDir()
	pattern := filepath.Join(dir, "*.dat")
	sources := logsconfig.NewLogSources()
	src := logsconfig.NewLogSource("osw", &logsconfig.LogsConfig{
		Type:        logsconfig.FileType,
		Path:        pattern,
		TailingMode: "end",
	})
	outputChan := make(chan *message.Message) // permanently blocked
	scanner := NewScanner(sources, 10, 1000, 5, newTestPipelineProvider(outputChan), newTestRegistry(), 5*time.Millisecond, false, 20*time.Millisecond, 30*time.Millisecond)

	gaugeBefore := testutil.ToFloat64(scannerStoppingTailers)
	scanner.Start()
	defer scanner.Stop()

	sources.AddSource(src)

	for round := 0; round < 3; round++ {
		datPath := filepath.Join(dir, fmt.Sprintf("osw_%d.dat", round))
		writeTestFile(t, datPath, []byte(fmt.Sprintf("round-%d-line\n", round)))

		waitUntil(t, time.Second, fmt.Sprintf("active tailer for round %d", round), func() bool {
			inputs := src.GetInputs()
			return len(inputs) == 1 && inputs[0] == datPath
		})
		if err := os.Remove(datPath); err != nil {
			t.Fatalf("remove %s: %v", datPath, err)
		}
		// Inputs must be removed as well: the gauge is also at baseline before
		// the scanner notices the deletion and starts stopping the tailer.
		waitUntil(t, 2*time.Second, fmt.Sprintf("stopping gauge settles round %d", round), func() bool {
			return len(src.GetInputs()) == 0 && testutil.ToFloat64(scannerStoppingTailers) == gaugeBefore
		})
	}

	// Same path recreation while blocked: old completion event must not delete new active tailer.
	fixedPath := filepath.Join(dir, "same.dat")
	writeTestFile(t, fixedPath, []byte("first\n"))
	waitUntil(t, time.Second, "first same.dat tailed", func() bool {
		inputs := src.GetInputs()
		return len(inputs) == 1 && inputs[0] == fixedPath
	})
	if err := os.Remove(fixedPath); err != nil {
		t.Fatalf("remove same.dat: %v", err)
	}
	waitUntil(t, 2*time.Second, "old same.dat stopped", func() bool {
		return len(src.GetInputs()) == 0 && testutil.ToFloat64(scannerStoppingTailers) == gaugeBefore
	})

	writeTestFile(t, fixedPath, []byte("second\n"))
	waitUntil(t, time.Second, "new same.dat tailed", func() bool {
		inputs := src.GetInputs()
		return len(inputs) == 1 && inputs[0] == fixedPath
	})
}

func TestScannerSameKeyNonRotatedStoppingDefersNewTailerAndPreservesInput(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "recreate.log")
	writeTestFile(t, path, []byte("old-1\nold-2\n"))

	sources := logsconfig.NewLogSources()
	src := newTestFileSource(path)
	outputChan := make(chan *message.Message) // blocked
	scanner := NewScanner(sources, 10, 1000, 5, newTestPipelineProvider(outputChan), newTestRegistry(), 5*time.Millisecond, false, 100*time.Millisecond, 120*time.Millisecond)
	scanner.activeSources = []*logsconfig.LogSource{src}

	scanner.scan()
	oldTailer := scanner.tailers[path]
	if oldTailer == nil {
		t.Fatalf("expected active tailer for %s", path)
	}
	waitUntil(t, time.Second, "oldTailer reads file", func() bool {
		return oldTailer.GetReadOffset() > 0
	})

	// Delete file -> scan stops oldTailer and puts it in stoppingTailers.
	if err := os.Remove(path); err != nil {
		t.Fatalf("remove file: %v", err)
	}
	scanner.scan()
	if _, exists := scanner.tailers[path]; exists {
		t.Fatalf("expected oldTailer removed from active map")
	}
	if _, stopping := scanner.stoppingTailers[oldTailer]; !stopping {
		t.Fatalf("expected oldTailer tracked in stoppingTailers")
	}
	if len(src.GetInputs()) != 0 {
		t.Fatalf("expected RemoveInput called once on stop, got %v", src.GetInputs())
	}

	// Recreate file while oldTailer is still in non-rotated stopping state: both scan() and launchTailers() must defer.
	writeTestFile(t, path, []byte("new-1\n"))
	scanner.scan()
	if _, exists := scanner.tailers[path]; exists {
		t.Fatalf("scan() must defer creating new tailer while non-rotated tailer is stopping")
	}
	scanner.launchTailers(src)
	if _, exists := scanner.tailers[path]; exists {
		t.Fatalf("launchTailers() must defer creating new tailer while non-rotated tailer is stopping")
	}

	// Wait for oldTailer to finish and drain tailerDoneCh -> new tailer can now start cleanly.
	select {
	case doneTailer := <-scanner.tailerDoneCh:
		scanner.onTailerStopped(doneTailer)
	case <-time.After(time.Second):
		t.Fatalf("timed out waiting for oldTailer completion")
	}

	scanner.scan()
	newTailer := scanner.tailers[path]
	if newTailer == nil || newTailer == oldTailer {
		t.Fatalf("expected new tailer created after old tailer completed")
	}
	if len(src.GetInputs()) != 1 {
		t.Fatalf("expected new tailer input registered, got %v", src.GetInputs())
	}

	// Calling duplicate Stop / old completion event again must not remove new tailer's input.
	oldTailer.StartStop()
	scanner.onTailerStopped(oldTailer)
	if len(src.GetInputs()) != 1 {
		t.Fatalf("old tailer completion removed new tailer input: %v", src.GetInputs())
	}

	scanner.Stop()
}

func TestScannerDeferredLaunchPreservesMode(t *testing.T) {
	for _, tc := range []struct {
		name       string
		mode       string
		offset     string
		identifier string
		failRetry  bool
		want       string
	}{
		{name: "force end", mode: "forceEnd", offset: "11", want: "fresh"},
		{name: "force beginning", mode: "forceBeginning", offset: "11", want: "historical"},
		{name: "end mode change", mode: "end", offset: "11", want: "fresh"},
		{name: "beginning resumes offset", mode: "beginning", offset: "11", want: "second"},
		{name: "discovery overrides force end", mode: "forceEnd", identifier: "container", want: "historical"},
		{name: "failed retry preserves mode", mode: "forceEnd", failRetry: true, want: "fresh"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "deferred.log")
			writeTestFile(t, path, []byte("historical\nsecond\n"))
			reg := newTestRegistry()
			output := make(chan *message.Message, 10)
			provider := newTestPipelineProvider(make(chan *message.Message), output, output)
			scanner := NewScanner(logsconfig.NewLogSources(), 10, 1000, 5, provider, reg, time.Millisecond, false, time.Second, 100*time.Millisecond)
			defer scanner.Stop()

			old := newTestFileSource(path)
			old.Config.Identifier = tc.identifier
			scanner.addSource(old)
			key := NewFile(path, old, false).GetScanKey()
			oldTailer := scanner.tailers[key]
			if oldTailer == nil {
				t.Fatal("expected old tailer")
			}
			waitUntil(t, time.Second, "old file read", func() bool { return oldTailer.GetReadOffset() > 0 })
			scanner.removeSource(old)
			scanner.scan()

			reg.Set("file:"+path, tc.offset, "beginning")
			next := newTestFileSource(path)
			next.Config.TailingMode = tc.mode
			next.Config.Identifier = tc.identifier
			scanner.addSource(next)
			if scanner.tailers[key] != nil || scanner.deferredLaunches[key].source != next {
				t.Fatal("expected new source's initial launch to be deferred")
			}
			select {
			case tailer := <-scanner.tailerDoneCh:
				scanner.onTailerStopped(tailer)
			case <-time.After(time.Second):
				t.Fatal("old tailer did not stop")
			}

			if tc.failRetry {
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				if scanner.startNewOrRetryTailer(NewFile(path, next, false), logsconfig.Beginning) {
					t.Fatal("expected retry with a missing file to fail")
				}
				if scanner.deferredLaunches[key].source != next {
					t.Fatal("failed retry lost deferred launch")
				}
				writeTestFile(t, path, []byte("historical\nsecond\n"))
			}
			scanner.scan()
			if scanner.tailers[key] == nil {
				t.Fatal("expected deferred tailer to start")
			}
			if _, pending := scanner.deferredLaunches[key]; pending {
				t.Fatal("successful launch did not clear pending state")
			}
			f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
			if err != nil {
				t.Fatal(err)
			}
			_, err = f.WriteString("fresh\n")
			closeErr := f.Close()
			if err != nil || closeErr != nil {
				t.Fatalf("append: %v; close: %v", err, closeErr)
			}
			select {
			case msg := <-output:
				if string(msg.Content) != tc.want {
					t.Fatalf("want first message %q, got %q", tc.want, msg.Content)
				}
			case <-time.After(time.Second):
				t.Fatal("no output from deferred tailer")
			}
		})
	}
}

func TestScannerDeferredLaunchOwnershipAndCleanup(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ownership.log")
	writeTestFile(t, path, []byte("historical\n"))
	output := make(chan *message.Message, 10)
	scanner := NewScanner(logsconfig.NewLogSources(), 10, 1000, 5, newTestPipelineProvider(output), newTestRegistry(), time.Millisecond, false, time.Second, 100*time.Millisecond)
	defer scanner.Stop()
	old := newTestFileSource(path)
	next := newTestFileSource(path)
	scanner.activeSources = []*logsconfig.LogSource{old, next}
	scanner.deferredLaunches[path] = deferredLaunch{source: old, mode: logsconfig.ForceEnd}
	scanner.deferredLaunches["other"] = deferredLaunch{source: next, mode: logsconfig.ForceEnd}
	scanner.removeSource(old)
	if _, exists := scanner.deferredLaunches[path]; exists {
		t.Fatal("removed source retained a deferred launch")
	}
	if scanner.deferredLaunches["other"].source != next {
		t.Fatal("removing a source cleared another source's deferred launch")
	}

	// Even a stale entry must not change another source's requested mode.
	scanner.deferredLaunches[path] = deferredLaunch{source: old, mode: logsconfig.ForceEnd}
	if !scanner.startNewOrRetryTailer(NewFile(path, next, false), logsconfig.Beginning) {
		t.Fatal("replacement source did not start")
	}
	select {
	case msg := <-output:
		if string(msg.Content) != "historical" {
			t.Fatalf("unexpected first message: %q", msg.Content)
		}
	case <-time.After(time.Second):
		t.Fatal("replacement inherited stale forceEnd mode")
	}
	scanner.Stop()
	if len(scanner.deferredLaunches) != 0 {
		t.Fatal("scanner shutdown retained deferred launches")
	}
}

func TestScannerRotationNewTailerFailureRetriesFromBeginningAndCleansOnRemoveSource(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "rot.log")
	writeTestFile(t, path, []byte("2026-12-08T10:00:00Z line1\n"))

	reg := newTestRegistry()

	sources := logsconfig.NewLogSources()
	src := logsconfig.NewLogSource("rot-src", &logsconfig.LogsConfig{
		Type:                        logsconfig.FileType,
		Path:                        path,
		TailingMode:                 "beginning",
		AutoMultiLine:               true,
		AutoMultiLineSampleSize:     1,
		AutoMultiLineMatchThreshold: 0.4,
	})
	outputChan := make(chan *message.Message, 32)
	scanner := NewScanner(sources, 10, 1000, 5, newTestPipelineProvider(outputChan), reg, 5*time.Millisecond, false, 100*time.Millisecond, 100*time.Millisecond)
	scanner.activeSources = []*logsconfig.LogSource{src}

	scanner.scan()
	oldTailer := scanner.tailers[path]
	if oldTailer == nil {
		t.Fatalf("expected initial tailer")
	}
	waitUntil(t, time.Second, "auto multiline pattern detected", func() bool {
		return oldTailer.GetDetectedPattern() != nil
	})
	detected := oldTailer.GetDetectedPattern()
	reg.Set("file:"+path, "123", "beginning")

	// Simulate file missing when rotation attempts to open the new file.
	if err := os.Remove(path); err != nil {
		t.Fatalf("remove rotated target: %v", err)
	}
	succeeded, began := scanner.restartTailerAfterFileRotation(oldTailer, NewFile(path, src, false))
	if !began || succeeded {
		t.Fatalf("expected began=true, succeeded=false, got began=%v succeeded=%v", began, succeeded)
	}
	if _, inActive := scanner.tailers[path]; inActive {
		t.Fatalf("oldTailer must be removed from active map even if new tailer fails to start")
	}
	if _, inStopping := scanner.stoppingTailers[oldTailer]; !inStopping || !oldTailer.IsRotated() {
		t.Fatalf("oldTailer must stay in stoppingTailers with rotation mode preserved")
	}
	retry, ok := scanner.rotationRetries[path]
	if !ok || retry.source != src || retry.detectedPattern != detected {
		t.Fatalf("expected rotationRetry recorded for src with detected pattern, got %+v (ok=%v)", retry, ok)
	}

	// Verify next scan keeps oldTailer in rotation grace and retries new file from offset 0 ignoring registry offset 123.
	// Write two timestamped lines so MultiLineHandler flushes the first line immediately without waiting for AggregationTimeout.
	writeTestFile(t, path, []byte("2026-12-08T10:00:01Z fresh-after-rotate\n2026-12-08T10:00:02Z flush-line\n"))
	scanner.scan()
	retried := scanner.tailers[path]
	if retried == nil {
		t.Fatalf("expected retry tailer to start")
	}
	if retried.GetDetectedPattern() != detected {
		t.Fatalf("expected retried tailer to inherit detected pattern")
	}
	if _, stillPending := scanner.rotationRetries[path]; stillPending {
		t.Fatalf("expected rotationRetry cleared after success")
	}
	waitUntil(t, time.Second, "fresh rotated line read from offset 0", func() bool {
		for len(outputChan) > 0 {
			m := <-outputChan
			if string(m.Content) == "2026-12-08T10:00:01Z fresh-after-rotate" {
				return true
			}
		}
		return false
	})

	// Now test removeSource clearing retry and preventing a newly added source on the same path from inheriting it.
	if err := os.Remove(path); err != nil {
		t.Fatalf("remove path: %v", err)
	}
	succeeded2, began2 := scanner.restartTailerAfterFileRotation(retried, NewFile(path, src, false))
	if !began2 || succeeded2 {
		t.Fatalf("expected second rotation retry state")
	}
	scanner.removeSource(src)
	if _, stillPending := scanner.rotationRetries[path]; stillPending {
		t.Fatalf("removeSource must clear rotationRetries owned by removed source")
	}

	// Re-add a new source on the same path with registry offset 5: must honor registry offset, not StartFromBeginning.
	writeTestFile(t, path, []byte("skip5new-line\n"))
	reg.Set("file:"+path, "5", "beginning")
	newSrc := newTestFileSource(path)
	scanner.addSource(newSrc)
	newTailer := scanner.tailers[path]
	if newTailer == nil {
		t.Fatalf("expected newSrc tailer")
	}
	waitUntil(t, time.Second, "newSrc reads from offset 5", func() bool {
		for len(outputChan) > 0 {
			m := <-outputChan
			if string(m.Content) == "new-line" {
				return true
			}
		}
		return false
	})

	scanner.Stop()
}

func TestScannerReadExitingSkipsFalseDidRotate(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "race-rotate.log")
	writeTestFile(t, path, []byte("hello\n"))

	sources := logsconfig.NewLogSources()
	src := newTestFileSource(path)
	outputChan := make(chan *message.Message, 8)
	scanner := NewScanner(sources, 10, 1000, 5, newTestPipelineProvider(outputChan), newTestRegistry(), 5*time.Millisecond, false, 100*time.Millisecond, 50*time.Millisecond)
	scanner.activeSources = []*logsconfig.LogSource{src}

	scanner.scan()
	tailer := scanner.tailers[path]
	if tailer == nil {
		t.Fatalf("expected tailer")
	}

	// Force readExiting + closed FD while path still exists on disk: DidRotate would return true!
	tailer.mu.Lock()
	tailer.readExiting = true
	tailer.mu.Unlock()
	_ = tailer.osFile.Close()

	// Both scan() and direct restartTailerAfterFileRotation() must refuse rotation and move tailer to stopping.
	if succeeded, began := scanner.restartTailerAfterFileRotation(tailer, NewFile(path, src, false)); began || succeeded {
		t.Fatalf("expected TryBeginRotation to reject exiting tailer, got succeeded=%v began=%v", succeeded, began)
	}

	scanner.scan()
	if _, active := scanner.tailers[path]; active {
		t.Fatalf("expected exiting tailer removed from active map")
	}
	if _, stopping := scanner.stoppingTailers[tailer]; !stopping {
		t.Fatalf("expected exiting tailer tracked in stoppingTailers")
	}
	if tailer.IsRotated() {
		t.Fatalf("expected exiting tailer not marked rotated")
	}

	scanner.Stop()
}

func TestScannerLifecycleUnstartedDuplicateConcurrentAndBackoffStop(t *testing.T) {
	sources := logsconfig.NewLogSources()
	s1 := NewScanner(sources, 10, 1000, 5, newTestPipelineProvider(make(chan *message.Message)), newTestRegistry(), 5*time.Millisecond, false, 20*time.Millisecond, 30*time.Millisecond)
	// Unstarted Stop and duplicate Stop must be immediate and safe.
	s1.Stop()
	s1.Stop()
	s1.Start() // Start after Stop must be a no-op.

	// Concurrent Start/Stop stress.
	s2 := NewScanner(sources, 10, 1000, 5, newTestPipelineProvider(make(chan *message.Message)), newTestRegistry(), 5*time.Millisecond, false, 20*time.Millisecond, 30*time.Millisecond)
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			s2.Start()
		}()
		go func() {
			defer wg.Done()
			s2.Stop()
		}()
	}
	wg.Wait()

	// Panic into 5s SafeGoWithRestart backoff followed by Stop must return promptly via onDone and still clean up tailers.
	dir := t.TempDir()
	path := filepath.Join(dir, "backoff.log")
	writeTestFile(t, path, []byte("line\n"))

	panicked := make(chan struct{}, 1)
	prov := newTestPipelineProvider(make(chan *message.Message)) // blocked
	s3 := NewScanner(sources, 10, 1000, 5, prov, newTestRegistry(), 5*time.Millisecond, false, 20*time.Millisecond, 40*time.Millisecond)
	src := newTestFileSource(path)

	// Start a real active tailer before triggering panic in scan loop.
	s3.activeSources = []*logsconfig.LogSource{src}
	s3.scan()
	activeTailer := s3.tailers[path]
	if activeTailer == nil {
		t.Fatalf("expected active tailer")
	}

	// Inject a panic on the next NextPipelineChan call triggered when addedSources receives a source.
	prov.mu.Lock()
	prov.onNext = func() {
		select {
		case panicked <- struct{}{}:
		default:
		}
		panic("injected scanner panic")
	}
	prov.mu.Unlock()

	gaugeBefore := testutil.ToFloat64(scannerStoppingTailers)
	s3.Start()

	otherPath := filepath.Join(dir, "trigger-panic.log")
	writeTestFile(t, otherPath, []byte("boom\n"))
	sources.AddSource(newTestFileSource(otherPath))

	select {
	case <-panicked:
	case <-time.After(time.Second):
		t.Fatalf("timed out waiting for injected scanner panic")
	}
	// Allow SafeGoWithRestart to enter the 5s backoff select before stopping.
	time.Sleep(30 * time.Millisecond)

	startStop := time.Now()
	s3.Stop()
	if elapsed := time.Since(startStop); elapsed > 2*time.Second {
		t.Fatalf("Scanner.Stop() waited on 5s backoff (%v)", elapsed)
	}
	select {
	case <-activeTailer.Done():
	default:
		t.Fatalf("expected cleanup() to finish stopping activeTailer even after run panic backoff")
	}
	if got := testutil.ToFloat64(scannerStoppingTailers); got != gaugeBefore {
		t.Fatalf("expected stopping gauge restored to %v, got %v", gaugeBefore, got)
	}
}

func TestScannerMultiScannerGaugeRaceAccuracy(t *testing.T) {
	baseGauge := testutil.ToFloat64(scannerStoppingTailers)

	var wg sync.WaitGroup
	for idx := 0; idx < 3; idx++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			dir := t.TempDir()
			path := filepath.Join(dir, fmt.Sprintf("m-%d.log", id))
			writeTestFile(t, path, []byte("hello\n"))

			sources := logsconfig.NewLogSources()
			src := newTestFileSource(path)
			s := NewScanner(sources, 10, 1000, 5, newTestPipelineProvider(make(chan *message.Message)), newTestRegistry(), 5*time.Millisecond, false, 15*time.Millisecond, 30*time.Millisecond)
			s.Start()
			sources.AddSource(src)
			waitUntil(t, time.Second, "tailer started", func() bool {
				return len(src.GetInputs()) > 0
			})
			_ = os.Remove(path)
			time.Sleep(15 * time.Millisecond) // race completion event vs cleanup
			s.Stop()
		}(idx)
	}
	wg.Wait()

	if got := testutil.ToFloat64(scannerStoppingTailers); got != baseGauge {
		t.Fatalf("stopping gauge leaked across concurrent scanners: got %v, want %v", got, baseGauge)
	}
}

func TestDelayedOldPipelineMessageBoundary(t *testing.T) {
	// Documents and verifies the known cross-pipeline late-ack boundary described in the plan:
	// Waiting for old tailer Done() only guarantees the old tailer stops producing messages;
	// a message already sitting in an earlier pipeline channel can still arrive later and
	// overwrite the path-keyed registry offset.
	dir := t.TempDir()
	path := filepath.Join(dir, "boundary.log")
	writeTestFile(t, path, []byte("old-line\n"))

	pipe1 := make(chan *message.Message, 4)
	pipe2 := make(chan *message.Message, 4)
	src := newTestFileSource(path)

	t1 := NewTailerWithCloseTimeout(pipe1, NewFile(path, src, false), 5*time.Millisecond, NewDecoderFromSource(src), 40*time.Millisecond)
	if err := t1.Start(0, 0); err != nil {
		t.Fatalf("t1 Start failed: %v", err)
	}
	waitUntil(t, time.Second, "old message queued in pipe1", func() bool {
		return len(pipe1) == 1
	})
	t1.Stop()

	// Old tailer Done() is closed, now a new tailer starts on a different pipeline channel.
	writeTestFile(t, path, []byte("new\n"))
	t2 := NewTailerWithCloseTimeout(pipe2, NewFile(path, src, false), 5*time.Millisecond, NewDecoderFromSource(src), 40*time.Millisecond)
	if err := t2.Start(0, 0); err != nil {
		t.Fatalf("t2 Start failed: %v", err)
	}
	defer t2.Stop()

	newMsg := <-pipe2
	oldMsg := <-pipe1 // delayed delivery from pipe1 after t1.Done() and after newMsg

	reg := newTestRegistry()
	reg.Set(newMsg.Origin.Identifier, newMsg.Origin.Offset, "beginning")
	reg.Set(oldMsg.Origin.Identifier, oldMsg.Origin.Offset, "beginning")

	if got := reg.GetOffset("file:" + path); got != oldMsg.Origin.Offset {
		t.Fatalf("expected late pipe1 delivery (%s) to demonstrate path-key overwrite boundary, got %s", oldMsg.Origin.Offset, got)
	}
}

func TestScannerSamePathRenameAndTruncateRotation(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "app.log")
	rotatedPath := filepath.Join(dir, "app.log.1")
	writeTestFile(t, path, []byte("old-before-rename\n"))

	sources := logsconfig.NewLogSources()
	src := newTestFileSource(path)
	outputChan := make(chan *message.Message, 32)
	scanner := NewScanner(sources, 10, 1000, 5, newTestPipelineProvider(outputChan), newTestRegistry(), 5*time.Millisecond, false, 100*time.Millisecond, 80*time.Millisecond)
	scanner.activeSources = []*logsconfig.LogSource{src}

	scanner.scan()
	firstTailer := scanner.tailers[path]
	if firstTailer == nil {
		t.Fatalf("expected initial tailer")
	}
	select {
	case m := <-outputChan:
		if string(m.Content) != "old-before-rename" || m.Origin.Identifier == "" {
			t.Fatalf("unexpected initial message: content=%q id=%q", string(m.Content), m.Origin.Identifier)
		}
	case <-time.After(time.Second):
		t.Fatalf("timed out waiting for initial message")
	}

	// Rename-and-recreate rotation detected by real Scanner.scan() -> DidRotate.
	if err := os.Rename(path, rotatedPath); err != nil {
		t.Fatalf("rename file: %v", err)
	}
	writeTestFile(t, path, []byte("new-after-rename\n"))
	scanner.scan()

	secondTailer := scanner.tailers[path]
	if secondTailer == nil || secondTailer == firstTailer {
		t.Fatalf("expected new active tailer after rename rotation")
	}
	if _, stopping := scanner.stoppingTailers[firstTailer]; !stopping || !firstTailer.IsRotated() {
		t.Fatalf("expected firstTailer in stoppingTailers with rotation mode")
	}

	// Appending to renamed old file during grace period must still be read without path identifier.
	rf, err := os.OpenFile(rotatedPath, os.O_APPEND|os.O_WRONLY, 0644)
	if err != nil {
		t.Fatalf("open rotated file: %v", err)
	}
	if _, err := rf.WriteString("old-grace-tail\n"); err != nil {
		t.Fatalf("append rotated file: %v", err)
	}
	_ = rf.Close()

	var sawNewAfterRename, sawOldGraceTail bool
	waitUntil(t, time.Second, "new-after-rename and old-grace-tail messages", func() bool {
		for len(outputChan) > 0 {
			m := <-outputChan
			switch string(m.Content) {
			case "new-after-rename":
				if m.Origin.Identifier == "" {
					t.Errorf("new tailer message should track path identifier")
				}
				sawNewAfterRename = true
			case "old-grace-tail":
				if m.Origin.Identifier != "" || m.Origin.Offset != "0" {
					t.Errorf("rotated tailer message must not track path offset, got id=%q offset=%q", m.Origin.Identifier, m.Origin.Offset)
				}
				sawOldGraceTail = true
			}
		}
		return sawNewAfterRename && sawOldGraceTail
	})

	// Wait for firstTailer grace period to expire cleanly.
	select {
	case doneTailer := <-scanner.tailerDoneCh:
		scanner.onTailerStopped(doneTailer)
	case <-time.After(time.Second):
		t.Fatalf("timed out waiting for firstTailer completion")
	}

	// Truncate rotation detected by real Scanner.scan() -> DidRotate.
	waitUntil(t, time.Second, "secondTailer advances readOffset", func() bool {
		return secondTailer.GetReadOffset() >= int64(len("new-after-rename\n"))
	})
	if err := os.Truncate(path, 0); err != nil {
		t.Fatalf("truncate file: %v", err)
	}
	writeTestFile(t, path, []byte("after-trunc\n"))
	scanner.scan()

	thirdTailer := scanner.tailers[path]
	if thirdTailer == nil || thirdTailer == secondTailer {
		t.Fatalf("expected new active tailer after truncate rotation")
	}
	if _, stopping := scanner.stoppingTailers[secondTailer]; !stopping || !secondTailer.IsRotated() {
		t.Fatalf("expected secondTailer in stoppingTailers with rotation mode")
	}

	waitUntil(t, time.Second, "after-trunc read from beginning", func() bool {
		for len(outputChan) > 0 {
			m := <-outputChan
			if string(m.Content) == "after-trunc" {
				return true
			}
		}
		return false
	})

	scanner.Stop()
}
