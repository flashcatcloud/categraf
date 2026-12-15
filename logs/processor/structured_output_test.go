//go:build !no_logs

package processor

import (
	"encoding/json"
	"testing"

	"flashcat.cloud/categraf/config"
	logsconfig "flashcat.cloud/categraf/config/logs"
	"flashcat.cloud/categraf/logs/message"
)

func setupLogHostname(t *testing.T) {
	t.Helper()
	oldConfig, oldHost := config.Config, config.HostInfo
	t.Cleanup(func() { config.Config, config.HostInfo = oldConfig, oldHost })
	config.Config = &config.ConfigType{}
	config.HostInfo = &config.HostInfoCache{}
	config.HostInfo.SetHostname("test-agent")
}

func flushJSON(t *testing.T, msg *message.Message) map[string]any {
	t.Helper()
	in, out := make(chan *message.Message, 1), make(chan *message.Message, 1)
	in <- msg
	New(in, out, nil, JSONEncoder, noopDiag{}).Flush(t.Context())
	if len(out) != 1 {
		t.Fatal("expected one encoded message")
	}
	var payload map[string]any
	if err := json.Unmarshal((<-out).Content, &payload); err != nil {
		t.Fatal(err)
	}
	return payload
}

func TestReplaceKeyFieldCollisions(t *testing.T) {
	setupLogHostname(t)
	cfg := &logsconfig.LogsConfig{
		Type: logsconfig.FileType, Path: "app.log", LogFormat: logsconfig.LogFormatLogstash,
		ProcessingRules: []*logsconfig.ProcessingRule{{
			Name: "strip-prefix", Type: logsconfig.ReplaceKey, Pattern: "^(mdc|app)_(.+)$", ReplacePlaceholder: "$2",
		}},
	}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	source := logsconfig.NewLogSource("app", cfg)
	line := []byte(`{"@timestamp":"2026-01-01T00:00:00Z","message":"ok","tenant":"original","mdc_tenant":"other","mdc_id":"second","app_id":"first"}`)
	// Iterate because Go map traversal order varies between messages.
	for range 64 {
		got := flushJSON(t, message.NewMessageWithSource(line, "", source, 0))
		if got["tenant"] != "original" || got["id"] != "first" {
			t.Fatalf("want original tenant and lexically first renamed id, got %v", got)
		}
	}
}

func TestReplaceKeyAllTagSources(t *testing.T) {
	setupLogHostname(t)
	cfg := &logsconfig.LogsConfig{
		Type: logsconfig.FileType, Path: "app.log", Tags: []string{"mdc_env :item", "mdc_service=orders"},
		ProcessingRules: []*logsconfig.ProcessingRule{{
			Name: "strip-prefix", Type: logsconfig.ReplaceKey, Pattern: "^mdc_(.+)$", ReplacePlaceholder: "$1",
		}},
	}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	source := logsconfig.NewLogSource("app", cfg)
	source.SetGlobalTags([]string{"mdc_source:boot", "env:global"})
	msg := message.NewMessageWithSource([]byte("plain"), "", source, 0)
	msg.Origin.SetTags([]string{"mdc_filename:app.log", "env:runtime"})
	got := flushJSON(t, msg)
	if got["fctags"] != `{"env":"item","filename":"app.log","service":"orders","source":"boot"}` ||
		got["fcsource"] != "boot" || got["fcservice"] != "orders" {
		t.Fatalf("unexpected tags or fallback values: %v", got)
	}
	if tags := message.NewOrigin(source).TagsToJsonString(); tags != `{"env":"global","mdc_env":"item","mdc_service":"orders","mdc_source":"boot"}` {
		t.Fatalf("renaming changed the shared source: %s", tags)
	}
}

func TestEmptyMessageRespectsMDCFilter(t *testing.T) {
	setupLogHostname(t)
	keep := false
	source := logsconfig.NewLogSource("app", &logsconfig.LogsConfig{
		LogFormat: logsconfig.LogFormatLogstash, KeepRawContent: &keep,
		MDCAllowKeys: []string{" tenant ", "secret", "logger", " "},
		MDCDenyKeys:  []string{" secret ", "logger", ""},
	})
	line := []byte(`{"@timestamp":"2026-01-01T00:00:00Z","message":"","level":"ERROR","tenant":"demo","secret":"private","logger":"private","extra":"no"}`)
	got := flushJSON(t, message.NewMessageWithSource(line, "", source, 0))
	if got["message"] != "" || got["tenant"] != "demo" || got["level"] != "ERROR" {
		t.Fatalf("unexpected empty-message payload: %v", got)
	}
	for _, key := range []string{"content", "secret", "logger", "extra"} {
		if _, ok := got[key]; ok {
			t.Errorf("unexpected field %s in %v", key, got)
		}
	}
}

func TestSparseLogstashMessageDoesNotExposeRawContent(t *testing.T) {
	setupLogHostname(t)
	keep := false
	source := logsconfig.NewLogSource("app", &logsconfig.LogsConfig{
		LogFormat: logsconfig.LogFormatSpringBoot, KeepRawContent: &keep, MDCDenyKeys: []string{"secret"},
	})
	for _, tc := range []struct{ line, want string }{
		{`{"@timestamp":"2026-01-01T00:00:00Z","message":"","secret":"private"}`, ""},
		{`{"@timestamp":"2026-01-01T00:00:00Z","message":"","stack_trace":"boom","secret":"private"}`, "boom"},
		{`{"@timestamp":"2026-01-01T00:00:00Z","stack_trace":"boom","secret":"private"}`, "boom"},
	} {
		got := flushJSON(t, message.NewMessageWithSource([]byte(tc.line), "", source, 0))
		if got["message"] != tc.want || got["secret"] != nil || got["content"] != nil {
			t.Errorf("want only parsed body %q, got %v", tc.want, got)
		}
	}
}

func TestStructuredOutputDenyOnly(t *testing.T) {
	setupLogHostname(t)
	source := logsconfig.NewLogSource("app", &logsconfig.LogsConfig{
		LogFormat: logsconfig.LogFormatLogstash, MDCDenyKeys: []string{"secret", "logger"},
	})
	line := []byte(`{"@timestamp":"2026-01-01T00:00:00Z","message":"ok","logger_name":"a.b","level":"INFO","tenant":"t1","secret":"x"}`)
	got := flushJSON(t, message.NewMessageWithSource(line, "", source, 0))
	if got["tenant"] != "t1" || got["logger"] != "a.b" || got["level"] != "INFO" || got["content"] != string(line) {
		t.Fatalf("unexpected payload: %v", got)
	}
	if _, exists := got["secret"]; exists {
		t.Fatal("secret should be denied")
	}
}
