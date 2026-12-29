//go:build !no_logs

package file

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	coreconfig "flashcat.cloud/categraf/config"
	logsconfig "flashcat.cloud/categraf/config/logs"
	"flashcat.cloud/categraf/logs/diagnostic"
	"flashcat.cloud/categraf/logs/message"
	"flashcat.cloud/categraf/logs/processor"
)

func TestTailerPassesRawLinesWhenLogFormatConfigured(t *testing.T) {
	// Structured parsing is applied in the processor (after redacting rules),
	// so the tailer must pass raw lines through unchanged.
	dir := t.TempDir()
	path := filepath.Join(dir, "spring.log")
	const logstashLine = `{"@timestamp":"2024-01-01T10:15:00.111037681+02:00","@version":"1","message":"failed","logger_name":"a.b.Json","thread_name":"worker-2","level":"ERROR","trace_id":"0123456789abcdef0123456789abcdef","stack_trace":"boom\n\tat a.b.Json","tenant_id":"t-1"}` + "\n"
	writeTestFile(t, path, []byte(logstashLine+"plain text\n"))

	src := logsconfig.NewLogSource("test-source", &logsconfig.LogsConfig{
		Type:        logsconfig.FileType,
		Path:        path,
		TailingMode: "beginning",
		Source:      "spring-boot",
		Service:     "test-svc",
		LogFormat:   logsconfig.LogFormatLogstash,
	})
	file := NewFile(path, src, false)
	outputChan := make(chan *message.Message, 16)
	tailer := NewTailerWithCloseTimeout(outputChan, file, 10*time.Millisecond, NewDecoderFromSource(src), 200*time.Millisecond)

	if err := tailer.Start(0, 0); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	defer tailer.Stop()

	var got []*message.Message
	waitUntil(t, time.Second, "2 messages drained", func() bool {
		for len(outputChan) > 0 {
			got = append(got, <-outputChan)
		}
		return len(got) == 2
	})

	if content, want := string(got[0].Content), logstashLine[:len(logstashLine)-1]; content != want {
		t.Fatalf("content = %q, want raw line %q", content, want)
	}
	if status, want := got[0].GetStatus(), message.StatusInfo; status != want {
		t.Fatalf("status = %q, want default %q", status, want)
	}
	if !got[0].Timestamp.IsZero() {
		t.Fatalf("timestamp = %v, want zero (parsed in processor)", got[0].Timestamp)
	}
	if len(got[0].ExtraFields) != 0 {
		t.Fatalf("unexpected extra fields: %v", got[0].ExtraFields)
	}

	if content, want := string(got[1].Content), "plain text"; content != want {
		t.Fatalf("fallback content = %q, want %q", content, want)
	}
}

func TestPodLogFormatChangeKeepsFilePosition(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "0.log")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	output := make(chan *message.Message, 8)
	// Replacing a source must also work when the only tailer slot is in use.
	scanner := NewScanner(logsconfig.NewLogSources(), 1, 1000, 5, newTestPipelineProvider(output),
		newTestRegistry(), 5*time.Millisecond, false, time.Second, 150*time.Millisecond)
	defer scanner.Stop()

	var previous *message.Message
	formats := []string{"", logsconfig.LogFormatLogstash, logsconfig.LogFormatSpringBoot, ""}
	for i, format := range formats {
		source := logsconfig.NewLogSource("ns/pod/app", &logsconfig.LogsConfig{
			Type: logsconfig.FileType, Path: filepath.Join(dir, "*.log"), Identifier: "container-id", LogFormat: format,
		})
		source.SetSourceType(logsconfig.KubernetesSourceType)
		source.SetcontainerdFlg("Y")
		if previous != nil {
			scanner.removeSource(previous.Origin.LogSource)
		}
		scanner.addSource(source)
		line := fmt.Sprintf("entry-%d", i)
		if _, err := fmt.Fprintf(f, "2026-01-01T00:00:02Z stdout F %s\n", line); err != nil {
			t.Fatal(err)
		}
		select {
		case msg := <-output:
			if string(msg.Content) != line || msg.Origin.LogSource != source {
				t.Fatalf("got %q with format %q, want %q with %q", msg.Content, msg.Origin.LogSource.Config.LogFormat, line, format)
			}
			if previous != nil {
				if got := previous.Origin.LogSource.Config.LogFormat; got != formats[i-1] {
					t.Fatalf("previous message format changed to %q", got)
				}
				if inputs := previous.Origin.LogSource.GetInputs(); len(inputs) != 0 {
					t.Fatalf("old source still tracking %v", inputs)
				}
			}
			if inputs := source.GetInputs(); len(inputs) != 1 || inputs[0] != path {
				t.Fatalf("current source tracks %v, want %s", inputs, path)
			}
			previous = msg
			scanner.scan()
		case <-time.After(2 * time.Second):
			t.Fatalf("missing %q with format %q", line, format)
		}
	}
}

// A pod metadata change that leaves log_format untouched (for example a new
// topic annotation or label) must still reach subsequent messages.
func TestPodSourceChangeWithoutFormatChange(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "0.log")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	output := make(chan *message.Message, 8)
	scanner := NewScanner(logsconfig.NewLogSources(), 1, 1000, 5, newTestPipelineProvider(output),
		newTestRegistry(), 5*time.Millisecond, false, time.Second, 150*time.Millisecond)
	defer scanner.Stop()

	var previous *message.Message
	topics := []string{"topic-a", "topic-b", "topic-c"}
	for i, topic := range topics {
		source := logsconfig.NewLogSource("ns/pod/app", &logsconfig.LogsConfig{
			Type: logsconfig.FileType, Path: filepath.Join(dir, "*.log"), Identifier: "container-id",
			LogFormat: logsconfig.LogFormatLogstash, Topic: topic, Tags: []string{"rev:" + topic},
		})
		source.SetSourceType(logsconfig.KubernetesSourceType)
		source.SetcontainerdFlg("Y")
		if previous != nil {
			scanner.removeSource(previous.Origin.LogSource)
			// Force the read loop to observe the gap before the replacement.
			tailer := scanner.tailers[NewFile(path, source, true).GetScanKey()]
			waitUntil(t, time.Second, "pod reader paused", func() bool {
				tailer.mu.Lock()
				defer tailer.mu.Unlock()
				return tailer.podChanged != nil
			})
		}
		scanner.addSource(source)
		line := fmt.Sprintf("entry-%d", i)
		if _, err := fmt.Fprintf(f, "2026-01-01T00:00:02Z stdout F %s\n", line); err != nil {
			t.Fatal(err)
		}
		select {
		case msg := <-output:
			if string(msg.Content) != line || msg.Origin.LogSource != source {
				t.Fatalf("got %q with topic %q, want %q with %q", msg.Content, msg.Origin.LogSource.Config.Topic, line, topic)
			}
			if !containsTag(msg.Origin.Tags(), "rev:"+topic) {
				t.Fatalf("tags %v do not include rev:%s", msg.Origin.Tags(), topic)
			}
			if previous != nil {
				if got := previous.Origin.LogSource.Config.Topic; got != topics[i-1] {
					t.Fatalf("previous message topic changed to %q", got)
				}
				if inputs := previous.Origin.LogSource.GetInputs(); len(inputs) != 0 {
					t.Fatalf("old source still tracking %v", inputs)
				}
			}
			if inputs := source.GetInputs(); len(inputs) != 1 || inputs[0] != path {
				t.Fatalf("current source tracks %v, want %s", inputs, path)
			}
			previous = msg
			scanner.scan()
		case <-time.After(2 * time.Second):
			t.Fatalf("missing %q with topic %q", line, topic)
		}
	}
}

func containsTag(tags []string, want string) bool {
	return slices.Contains(tags, want)
}

// When a pod annotation becomes invalid the launcher refuses the replacement
// source, so the container has no active source. Collection must pause instead
// of sending lines without the masking rules, and resume from the recorded
// offset once a valid source returns. Checks the final encoded message.
func TestPodSourcePausedWhileRefusedKeepsMasking(t *testing.T) {
	oldConfig, oldHost := coreconfig.Config.Load(), coreconfig.HostInfo
	t.Cleanup(func() {
		coreconfig.Config.Store(oldConfig)
		coreconfig.HostInfo = oldHost
	})
	coreconfig.Config.Store(&coreconfig.ConfigType{})
	coreconfig.HostInfo = &coreconfig.HostInfoCache{}
	coreconfig.HostInfo.SetHostname("test-agent")

	dir := t.TempDir()
	path := filepath.Join(dir, "0.log")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	writeLine := func(line string) {
		t.Helper()
		if _, err := fmt.Fprintf(f, "2026-01-01T00:00:02Z stdout F %s\n", line); err != nil {
			t.Fatal(err)
		}
	}

	tailed := make(chan *message.Message, 8)
	encoded := make(chan *message.Message, 8)
	proc := processor.New(tailed, encoded, nil, processor.NewJSONEncoder(coreconfig.Logs{}), &diagnostic.NoopMessageReceiver{})
	proc.Start()
	defer proc.Stop()

	reg := newTestRegistry()
	scanner := NewScanner(logsconfig.NewLogSources(), 1, 1000, 5, newTestPipelineProvider(tailed),
		reg, 5*time.Millisecond, false, time.Second, 150*time.Millisecond)
	defer scanner.Stop()

	newMaskedSource := func() *logsconfig.LogSource {
		cfg := &logsconfig.LogsConfig{
			Type: logsconfig.FileType, Path: filepath.Join(dir, "*.log"), Identifier: "container-id",
			ProcessingRules: []*logsconfig.ProcessingRule{{
				Type: logsconfig.MaskSequences, Name: "example", Pattern: "sample", ReplacePlaceholder: "REDACTED",
			}},
		}
		if err := cfg.Validate(); err != nil {
			t.Fatal(err)
		}
		source := logsconfig.NewLogSource("ns/pod/app", cfg)
		source.SetSourceType(logsconfig.KubernetesSourceType)
		source.SetcontainerdFlg("Y")
		return source
	}
	receive := func(want string, source *logsconfig.LogSource) {
		t.Helper()
		select {
		case msg := <-encoded:
			var record map[string]any
			if err := json.Unmarshal(msg.Content, &record); err != nil {
				t.Fatal(err)
			}
			if record["message"] != want || msg.Origin.LogSource != source {
				t.Fatalf("message = %v from %p, want %q from %p", record["message"], msg.Origin.LogSource, want, source)
			}
			reg.Commit(msg)
		case <-time.After(2 * time.Second):
			t.Fatalf("missing %q", want)
		}
	}

	initial := newMaskedSource()
	initial.Config.ProcessingRules = nil
	scanner.addSource(initial)
	writeLine("sample-0")
	receive("sample-0", initial)

	// The annotation turns invalid: the old source is removed and the launcher
	// adds nothing in its place.
	scanner.removeSource(initial)
	// A refused annotation must take effect before the next periodic scan.
	writeLine("sample-1")
	select {
	case msg := <-encoded:
		t.Fatalf("sent %q after removal, before scan", msg.Content)
	case <-time.After(100 * time.Millisecond):
	}
	scanner.scan()
	select {
	case tailer := <-scanner.tailerDoneCh:
		scanner.onTailerStopped(tailer)
	case <-time.After(2 * time.Second):
		t.Fatal("tailer kept running without an active source")
	}
	writeLine("sample-2")
	scanner.scan()
	select {
	case msg := <-encoded:
		t.Fatalf("sent %q while no valid source was active", msg.Content)
	case <-time.After(200 * time.Millisecond):
	}

	// The annotation is fixed: collection resumes after the last delivered line.
	fixed := newMaskedSource()
	scanner.addSource(fixed)
	receive("REDACTED-1", fixed)
	receive("REDACTED-2", fixed)
}

// While a pod source is paused (or removed) the file can be rotated. The
// registry keys offsets by path, so the next tailer must not resume the old
// file's offset in the replacement and skip lines written after the fix.
func TestPausedPodSourceResumesReplacedFileFromStart(t *testing.T) {
	for _, tc := range []struct {
		name string
		// writeBeforeResume writes the new lines before the source returns,
		// so the replacement already extends past the old offset.
		writeBeforeResume bool
	}{
		{name: "replacement empty at resume"},
		{name: "replacement past old offset at resume", writeBeforeResume: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "0.log")
			f, err := os.Create(path)
			if err != nil {
				t.Fatal(err)
			}
			writeLine := func(f *os.File, line string) {
				t.Helper()
				if _, err := fmt.Fprintf(f, "2026-01-01T00:00:02Z stdout F %s\n", line); err != nil {
					t.Fatal(err)
				}
			}

			output := make(chan *message.Message, 8)
			reg := newTestRegistry()
			scanner := NewScanner(logsconfig.NewLogSources(), 1, 1000, 5, newTestPipelineProvider(output),
				reg, 5*time.Millisecond, false, time.Second, 150*time.Millisecond)
			defer scanner.Stop()

			newSource := func() *logsconfig.LogSource {
				source := logsconfig.NewLogSource("ns/pod/app", &logsconfig.LogsConfig{
					Type: logsconfig.FileType, Path: filepath.Join(dir, "*.log"), Identifier: "container-id",
				})
				source.SetSourceType(logsconfig.KubernetesSourceType)
				source.SetcontainerdFlg("Y")
				return source
			}
			receive := func(want string) {
				t.Helper()
				select {
				case msg := <-output:
					if string(msg.Content) != want {
						t.Fatalf("got %q, want %q", msg.Content, want)
					}
					reg.Commit(msg)
				case <-time.After(2 * time.Second):
					t.Fatalf("missing %q", want)
				}
			}

			initial := newSource()
			scanner.addSource(initial)
			writeLine(f, "sample-0")
			receive("sample-0")

			scanner.removeSource(initial)
			scanner.scan()
			select {
			case tailer := <-scanner.tailerDoneCh:
				scanner.onTailerStopped(tailer)
			case <-time.After(2 * time.Second):
				t.Fatal("tailer did not stop")
			}

			// Rotate: keep the old file under another name, recreate the path.
			if err := f.Close(); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(path, path+".1"); err != nil {
				t.Fatal(err)
			}
			replacement, err := os.Create(path)
			if err != nil {
				t.Fatal(err)
			}
			defer replacement.Close()
			if tc.writeBeforeResume {
				writeLine(replacement, "sample-1")
				writeLine(replacement, "sample-2")
			}

			scanner.addSource(newSource())
			if !tc.writeBeforeResume {
				writeLine(replacement, "sample-1")
				writeLine(replacement, "sample-2")
			}
			scanner.scan()
			receive("sample-1")
			receive("sample-2")
		})
	}
}

// startTailerAt starts a tailer on path from offset as the scanner would after
// reading a registry entry with the given file identity, and returns the
// position it actually starts reading from.
func startTailerAt(t *testing.T, path string, recordedFileID string, offset int64, whence int) (*Tailer, chan *message.Message) {
	t.Helper()
	output := make(chan *message.Message, 8)
	source := newTestFileSource(path)
	tailer := NewTailerWithCloseTimeout(output, NewFile(path, source, false), 5*time.Millisecond, NewDecoderFromSource(source), 150*time.Millisecond)
	tailer.resumeFileID = recordedFileID
	if err := tailer.Start(offset, whence); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(tailer.Stop)
	return tailer, output
}

func TestTailerResumeOffset(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "app.log")
	other := filepath.Join(dir, "other.log")
	writeTestFile(t, path, []byte("0123456789"))
	writeTestFile(t, other, []byte("0123456789"))
	idOf := func(p string) string {
		t.Helper()
		f, err := openFile(p)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		return fileIDOf(f)
	}
	if idOf(path) == "" || idOf(path) == idOf(other) {
		t.Fatalf("file identities not usable: %q, %q", idOf(path), idOf(other))
	}

	for _, tc := range []struct {
		name     string
		recorded string
		offset   int64
		whence   int
		want     int64
	}{
		{name: "no recorded identity, offset within size", offset: 4, whence: io.SeekStart, want: 4},
		{name: "no recorded identity, offset past size", offset: 40, whence: io.SeekStart, want: 0},
		{name: "same file", recorded: idOf(path), offset: 4, whence: io.SeekStart, want: 4},
		{name: "replaced file longer than offset", recorded: idOf(other), offset: 4, whence: io.SeekStart, want: 0},
		{name: "seek from end is left alone", recorded: idOf(other), offset: 0, whence: io.SeekEnd, want: 10},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tailer, _ := startTailerAt(t, path, tc.recorded, tc.offset, tc.whence)
			// The reader may already have reached EOF when Start returns.
			// startOffset captures the actual seek before any reader runs.
			if got := tailer.startOffset; got != tc.want {
				t.Fatalf("read offset = %d, want %d", got, tc.want)
			}
		})
	}
}

// The identity must be checked on the handle the tailer reads, not on an
// earlier open of the path: a rotation after the registry was read but before
// the tailer opened the path would otherwise go unnoticed.
func TestTailerChecksIdentityOfOpenedFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "app.log")
	writeTestFile(t, path, []byte("old-0\n"))
	f, err := openFile(path)
	if err != nil {
		t.Fatal(err)
	}
	recorded := fileIDOf(f)
	f.Close()

	// The scanner has read (offset 6, identity of the old file); the file is
	// rotated before the tailer opens the path.
	if err := os.Rename(path, path+".1"); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, path, []byte("new-0\nnew-1\n"))

	_, output := startTailerAt(t, path, recorded, 6, io.SeekStart)
	select {
	case msg := <-output:
		if string(msg.Content) != "new-0" {
			t.Fatalf("first message %q, want new-0", msg.Content)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no message")
	}
}

// Offset, tailing mode and file identity must come from one registry entry:
// separate getters can see different commits and pair an offset with the
// identity of another file.
func TestStartNewTailerReadsOneRegistryEntry(t *testing.T) {
	path := filepath.Join(t.TempDir(), "app.log")
	writeTestFile(t, path, []byte("line-0\n"))
	reg := newTestRegistry()
	output := make(chan *message.Message, 8)
	scanner := NewScanner(logsconfig.NewLogSources(), 10, 1000, 5, newTestPipelineProvider(output),
		reg, 5*time.Millisecond, false, time.Second, 150*time.Millisecond)
	defer scanner.Stop()

	scanner.addSource(newTestFileSource(path))
	select {
	case <-output:
	case <-time.After(2 * time.Second):
		t.Fatal("no message")
	}
	if n := reg.SplitReads(); n != 0 {
		t.Fatalf("scanner made %d separate GetOffset/GetTailingMode reads", n)
	}
}

// The registry outlives the agent process. If the file is rotated while the
// agent is down and the replacement already extends past the recorded offset,
// the restarted agent must still read the replacement from its first line;
// an unrotated file must resume without duplicates.
func TestRestartResumesReplacedFileFromStart(t *testing.T) {
	for _, tc := range []struct {
		name    string
		rotate  bool
		want    []string
		appends []string
	}{
		{name: "rotated while down", rotate: true, appends: []string{"new-0", "new-1", "new-2"}, want: []string{"new-0", "new-1", "new-2"}},
		{name: "same file", appends: []string{"old-2"}, want: []string{"old-2"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "app.log")
			writeTestFile(t, path, []byte("old-0\nold-1\n"))
			reg := newTestRegistry()
			receive := func(output chan *message.Message, want string) {
				t.Helper()
				select {
				case msg := <-output:
					if string(msg.Content) != want {
						t.Fatalf("got %q, want %q", msg.Content, want)
					}
					reg.Commit(msg)
				case <-time.After(2 * time.Second):
					t.Fatalf("missing %q", want)
				}
			}

			// First run: read both lines, then stop as on agent shutdown.
			output := make(chan *message.Message, 8)
			first := NewScanner(logsconfig.NewLogSources(), 10, 1000, 5, newTestPipelineProvider(output),
				reg, 5*time.Millisecond, false, time.Second, 150*time.Millisecond)
			first.addSource(newTestFileSource(path))
			receive(output, "old-0")
			receive(output, "old-1")
			first.Stop()

			if tc.rotate {
				if err := os.Rename(path, path+".1"); err != nil {
					t.Fatal(err)
				}
				writeTestFile(t, path, nil)
			}
			f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
			if err != nil {
				t.Fatal(err)
			}
			for _, line := range tc.appends {
				if _, err := f.WriteString(line + "\n"); err != nil {
					t.Fatal(err)
				}
			}
			if err := f.Close(); err != nil {
				t.Fatal(err)
			}

			// Second run with the same registry.
			output = make(chan *message.Message, 8)
			second := NewScanner(logsconfig.NewLogSources(), 10, 1000, 5, newTestPipelineProvider(output),
				reg, 5*time.Millisecond, false, time.Second, 150*time.Millisecond)
			defer second.Stop()
			second.addSource(newTestFileSource(path))
			for _, want := range tc.want {
				receive(output, want)
			}
		})
	}
}
