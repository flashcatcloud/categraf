//go:build !no_logs

package parser

import (
	"testing"
	"time"

	logsconfig "flashcat.cloud/categraf/config/logs"
	"flashcat.cloud/categraf/logs/message"
)

func TestParseStructuredLogstash(t *testing.T) {
	line := []byte(`{"@timestamp":"2024-01-01T10:15:00.111037681+02:00","@version":"1","message":"No active profile set","logger_name":"org.example.Application","thread_name":"main","level":"INFO","level_value":20000,"tenant_id":"t-1","retry":3,"sampled":true,"nested":{"a":1},"list":[1,2]}`)

	parsed := ParseStructured(logsconfig.LogFormatLogstash, line)
	if parsed == nil {
		t.Fatal("expected a parsed event")
	}
	if got, want := string(parsed.Content), "No active profile set"; got != want {
		t.Fatalf("content = %q, want %q", got, want)
	}
	if got, want := parsed.Fields["content"], string(line); got != want {
		t.Fatalf("content field = %q, want raw line %q", got, want)
	}
	if got, want := parsed.Status, message.StatusInfo; got != want {
		t.Fatalf("status = %q, want %q", got, want)
	}
	wantTime := time.Date(2024, 1, 1, 8, 15, 0, 111037681, time.UTC)
	if !parsed.Timestamp.Equal(wantTime) {
		t.Fatalf("timestamp = %v, want %v", parsed.Timestamp, wantTime)
	}
	for key, want := range map[string]string{
		"level":     "INFO",
		"logger":    "org.example.Application",
		"thread":    "main",
		"tenant_id": "t-1",
		"retry":     "3",
		"sampled":   "true",
	} {
		if got := parsed.Fields[key]; got != want {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}
	if _, exists := parsed.Fields["log_message"]; exists {
		t.Error("unexpected log_message")
	}
	if _, exists := parsed.Fields["trace_id"]; exists {
		t.Error("unexpected trace_id")
	}
	if _, exists := parsed.Fields["nested"]; exists {
		t.Error("nested object was extracted as an MDC field")
	}
	if _, exists := parsed.Fields["list"]; exists {
		t.Error("array was extracted as an MDC field")
	}
}

func TestParseStructuredLogstashStackTraceAndAliases(t *testing.T) {
	line := []byte(`{"@timestamp":"2026-12-12T10:00:00.001Z","@version":"1","message":"failed","logger_name":"a.b.Json","thread_name":"worker-2","level":"ERROR","traceId":"0123456789abcdef0123456789abcdef","spanId":"0123456789abcdef","stack_trace":"boom\n\tat a.b.Json","logger":"mdc-logger"}`)

	parsed := ParseStructured(logsconfig.LogFormatLogstash, line)
	if parsed == nil {
		t.Fatal("expected a parsed event")
	}
	if got, want := string(parsed.Content), "failed\nboom\n\tat a.b.Json"; got != want {
		t.Fatalf("content = %q, want %q", got, want)
	}
	if got, want := parsed.Fields["content"], string(line); got != want {
		t.Fatalf("content field = %q, want raw line %q", got, want)
	}
	if got, want := parsed.Status, message.StatusError; got != want {
		t.Fatalf("status = %q, want %q", got, want)
	}
	for key, want := range map[string]string{
		"level":    "ERROR",
		"logger":   "a.b.Json",
		"thread":   "worker-2",
		"trace_id": "0123456789abcdef0123456789abcdef",
		"span_id":  "0123456789abcdef",
	} {
		if got := parsed.Fields[key]; got != want {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}
	if _, exists := parsed.Fields["log_message"]; exists {
		t.Error("unexpected log_message")
	}
}

func TestParseStructuredSpringBootJSON(t *testing.T) {
	line := []byte(`{"@timestamp":"2026-12-12T10:00:00.001Z","@version":"1","message":"hello","logger_name":"a.b.Json","thread_name":"main","level":"WARN"}`)

	parsed := ParseStructured(logsconfig.LogFormatSpringBoot, line)
	if parsed == nil {
		t.Fatal("expected a parsed event")
	}
	if got, want := string(parsed.Content), "hello"; got != want {
		t.Fatalf("content = %q, want %q", got, want)
	}
	if got, want := parsed.Fields["content"], string(line); got != want {
		t.Fatalf("content field = %q, want raw line %q", got, want)
	}
	if got, want := parsed.Status, message.StatusWarning; got != want {
		t.Fatalf("status = %q, want %q", got, want)
	}
	if got, want := parsed.Fields["logger"], "a.b.Json"; got != want {
		t.Fatalf("logger = %q, want %q", got, want)
	}
}

func TestParseStructuredSpringBootText(t *testing.T) {
	tests := []struct {
		name   string
		line   string
		fields map[string]string
		status string
	}{
		{
			name: "default pattern",
			line: "2026-12-12T10:00:00.001+08:00  INFO 123 --- [demo] [pool-1] trace_id=0123456789abcdef0123456789abcdef span_id=0123456789abcdef a.b.Test    : hello",
			fields: map[string]string{
				"level":    "INFO",
				"thread":   "pool-1",
				"logger":   "a.b.Test",
				"trace_id": "0123456789abcdef0123456789abcdef",
				"span_id":  "0123456789abcdef",
			},
			status: message.StatusInfo,
		},
		{
			name: "Micrometer with application name",
			line: "2026-01-01T00:00:00.000Z ERROR 123 --- [demo] [           main] [803B448A0489F84084905D3093480352-3425F23BB2432450] a.b.Test : boom",
			fields: map[string]string{
				"thread": "main", "logger": "a.b.Test",
				"trace_id": "803B448A0489F84084905D3093480352", "span_id": "3425F23BB2432450",
			},
			status: message.StatusError,
		},
		{
			name: "Micrometer without application name",
			line: "2026-01-01T00:00:00.000Z ERROR 123 --- [main] [803B448A0489F84084905D3093480352-3425F23BB2432450] a.b.Test : boom",
			fields: map[string]string{
				"thread": "main", "logger": "a.b.Test",
				"trace_id": "803B448A0489F84084905D3093480352", "span_id": "3425F23BB2432450",
			},
			status: message.StatusError,
		},
		{
			name: "client pattern",
			line: "2026-12-12 10:00:00.001 WARN  [123] [worker] [a.b.Client#?:?] - retry",
			fields: map[string]string{
				"level":  "WARN",
				"thread": "worker",
				"logger": "a.b.Client",
			},
			status: message.StatusWarning,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			parsed := ParseStructured(logsconfig.LogFormatSpringBoot, []byte(tc.line))
			if parsed == nil {
				t.Fatal("expected a parsed line")
			}
			if got := string(parsed.Content); got != tc.line {
				t.Fatalf("content changed to %q", got)
			}
			if got := parsed.Status; got != tc.status {
				t.Fatalf("status = %q, want %q", got, tc.status)
			}
			if _, exists := parsed.Fields["content"]; exists {
				t.Error("unexpected content field on a plain-text line")
			}
			for key, want := range tc.fields {
				if got := parsed.Fields[key]; got != want {
					t.Errorf("%s = %q, want %q", key, got, want)
				}
			}
		})
	}
}

func TestParseStructuredKeepsUnmatchedLines(t *testing.T) {
	tests := []struct {
		name   string
		format string
		line   string
	}{
		{"plain text with logstash format", logsconfig.LogFormatLogstash, "2026-12-12 10:00:00.001 WARN  [123] [worker] [a.b.Client#?:?] - retry"},
		{"invalid json", logsconfig.LogFormatLogstash, "{not json"},
		{"json without timestamp", logsconfig.LogFormatLogstash, `{"message":"hello","level":"INFO"}`},
		{"json array", logsconfig.LogFormatLogstash, `[{"@timestamp":"2026-12-12T10:00:00Z","message":"hello"}]`},
		{"spring boot plain unmatched", logsconfig.LogFormatSpringBoot, "hello"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if parsed := ParseStructured(tc.format, []byte(tc.line)); parsed != nil {
				t.Fatalf("expected no parsed event, got %+v", parsed)
			}
		})
	}
}

func TestStatusFromLevel(t *testing.T) {
	tests := map[string]string{
		"TRACE":    message.StatusDebug,
		"debug":    message.StatusDebug,
		"INFO":     message.StatusInfo,
		"WARN":     message.StatusWarning,
		"warning":  message.StatusWarning,
		"ERROR":    message.StatusError,
		"FATAL":    message.StatusCritical,
		"CRITICAL": message.StatusCritical,
		"":         "",
		"NOTICE":   "",
	}
	for level, want := range tests {
		if got := statusFromLevel(level); got != want {
			t.Errorf("statusFromLevel(%q) = %q, want %q", level, got, want)
		}
	}
}

func TestParseStructuredUnknownFormat(t *testing.T) {
	if got := ParseStructured("json", []byte(`{"@timestamp":"2024-01-01T10:15:00Z","message":"x"}`)); got != nil {
		t.Fatalf("expected nil, got %+v", got)
	}
}

func TestParseStructuredLogstashStackTraceOnly(t *testing.T) {
	line := []byte(`{"@timestamp":"2026-12-12T10:00:00.001Z","@version":"1","message":"","logger_name":"a.b","thread_name":"main","level":"ERROR","stack_trace":"boom"}`)
	parsed := ParseStructured(logsconfig.LogFormatLogstash, line)
	if parsed == nil {
		t.Fatal("expected parsed")
	}
	if got := string(parsed.Content); got != "boom" {
		t.Fatalf("content = %q, want boom", got)
	}
}

func TestParseStructuredInvalidTimestampKeepsZero(t *testing.T) {
	line := []byte(`{"@timestamp":"not-a-time","@version":"1","message":"hello","logger_name":"a.b","thread_name":"main","level":"INFO"}`)
	parsed := ParseStructured(logsconfig.LogFormatLogstash, line)
	if parsed == nil {
		t.Fatal("expected parsed")
	}
	if !parsed.Timestamp.IsZero() {
		t.Fatalf("timestamp = %v, want zero", parsed.Timestamp)
	}
	if got := string(parsed.Content); got != "hello" {
		t.Fatalf("content = %q, want hello", got)
	}
}

func TestParseStructuredNonStringTimestamp(t *testing.T) {
	line := []byte(`{"@timestamp":123,"@version":"1","message":"hello","logger_name":"a.b","thread_name":"main","level":"INFO"}`)
	if got := ParseStructured(logsconfig.LogFormatLogstash, line); got != nil {
		t.Fatalf("expected nil for non-string timestamp, got %+v", got)
	}
}

func TestParseStructuredSpringBootWithOptionalJSONFieldsExcluded(t *testing.T) {
	line := []byte(`{"@timestamp":"2026-12-12T10:00:00Z","message":"failed","level":"ERROR","tenant":"demo"}`)
	parsed := ParseStructured(logsconfig.LogFormatSpringBoot, line)
	if parsed == nil || string(parsed.Content) != "failed" || parsed.Status != message.StatusError ||
		parsed.Fields["tenant"] != "demo" || !parsed.Timestamp.Equal(time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)) {
		t.Fatalf("expected a Logstash event without @version or logger_name, got %+v", parsed)
	}
}

func TestParseStructuredLogstashEmptyMessageKeepsRawContentSeparate(t *testing.T) {
	line := []byte(`{"@timestamp":"2026-12-12T10:00:00.001Z","@version":"1","message":"","logger_name":"a.b","thread_name":"main","level":"ERROR"}`)
	parsed := ParseStructured(logsconfig.LogFormatLogstash, line)
	if parsed == nil {
		t.Fatal("expected parsed")
	}
	if len(parsed.Content) != 0 || parsed.Fields["content"] != string(line) {
		t.Fatalf("want empty message and original content, got %+v", parsed)
	}
}

func TestParseStructuredLogstashMissingCoreFields(t *testing.T) {
	line := []byte(`{"@timestamp":"2026-12-12T10:00:00Z","@version":"1","foo":"bar"}`)
	if got := ParseStructured(logsconfig.LogFormatLogstash, line); got != nil {
		t.Fatalf("expected nil, got %+v", got)
	}
}

func TestRawScalarStringInvalid(t *testing.T) {
	if _, ok := rawScalarString(nil); ok {
		t.Fatal("expected false for nil")
	}
	if _, ok := rawScalarString([]byte{}); ok {
		t.Fatal("expected false for empty")
	}
	if _, ok := rawScalarString([]byte("not-json")); ok {
		t.Fatal("expected false for invalid token")
	}
}
