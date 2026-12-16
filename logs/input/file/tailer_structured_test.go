//go:build !no_logs

package file

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	logsconfig "flashcat.cloud/categraf/config/logs"
	"flashcat.cloud/categraf/logs/message"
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
	for _, tag := range tags {
		if tag == want {
			return true
		}
	}
	return false
}
