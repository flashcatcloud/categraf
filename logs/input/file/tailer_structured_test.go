//go:build !no_logs

package file

import (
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
