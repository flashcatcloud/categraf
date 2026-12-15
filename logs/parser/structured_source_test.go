//go:build !no_logs

package parser

import (
	"strings"
	"testing"
	"time"

	logsconfig "flashcat.cloud/categraf/config/logs"
	"flashcat.cloud/categraf/logs/message"
)

func TestSpringBootEmptyCorrelationID(t *testing.T) {
	for _, app := range []string{"[demo] ", ""} {
		line := "2026-01-01T00:00:00.000Z ERROR 123 --- " + app + "[main] [" + strings.Repeat(" ", 49) + "] a.b.Test : boom"
		got := ParseStructured(logsconfig.LogFormatSpringBoot, []byte(line))
		if got == nil || got.Status != message.StatusError || got.Fields["thread"] != "main" ||
			got.Fields["logger"] != "a.b.Test" || got.Fields["trace_id"] != "" || got.Fields["span_id"] != "" {
			t.Errorf("unexpected event for empty correlation ID with app %q: %+v", app, got)
		}
	}
}

func TestParseStructuredSpringBootWithOptionalJSONFieldsExcluded(t *testing.T) {
	line := []byte(`{"@timestamp":"2026-12-12T10:00:00Z","message":"failed","level":"ERROR","tenant":"demo"}`)
	parsed := ParseStructuredForSource(logsconfig.NewLogSource("app", &logsconfig.LogsConfig{LogFormat: logsconfig.LogFormatSpringBoot}), line)
	if parsed == nil || string(parsed.Content) != "failed" || parsed.Status != message.StatusError ||
		parsed.Fields["tenant"] != "demo" || !parsed.Timestamp.Equal(time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)) {
		t.Fatalf("expected a Logstash event without @version or logger_name, got %+v", parsed)
	}
}

func TestParseStructuredLogstashEmptyMessageKeepsRawContentSeparate(t *testing.T) {
	line := []byte(`{"@timestamp":"2026-12-12T10:00:00.001Z","@version":"1","message":"","logger_name":"a.b","thread_name":"main","level":"ERROR"}`)
	parsed := ParseStructuredForSource(logsconfig.NewLogSource("app", &logsconfig.LogsConfig{LogFormat: logsconfig.LogFormatLogstash}), line)
	if parsed == nil {
		t.Fatal("expected parsed")
	}
	if len(parsed.Content) != 0 || parsed.Fields["content"] != string(line) {
		t.Fatalf("want empty message and original content, got %+v", parsed)
	}
}

func TestSpringBootMicrometerCorrelationID(t *testing.T) {
	for _, app := range []string{"[demo] ", ""} {
		line := "2026-01-01T00:00:00.000Z ERROR 123 --- " + app + "[           main] [803B448A0489F84084905D3093480352-3425F23BB2432450] a.b.Test : boom"
		got := ParseStructured(logsconfig.LogFormatSpringBoot, []byte(line))
		if got == nil || got.Status != message.StatusError || got.Fields["thread"] != "main" ||
			got.Fields["logger"] != "a.b.Test" || got.Fields["trace_id"] != "803B448A0489F84084905D3093480352" ||
			got.Fields["span_id"] != "3425F23BB2432450" {
			t.Errorf("unexpected event with app %q: %+v", app, got)
		}
	}
}
