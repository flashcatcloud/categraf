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
	oldConfig, oldHost := config.Config.Load(), config.HostInfo
	t.Cleanup(func() {
		config.Config.Store(oldConfig)
		config.HostInfo = oldHost
	})
	config.Config.Store(&config.ConfigType{})
	config.HostInfo = &config.HostInfoCache{}
	config.HostInfo.SetHostname("test-agent")
}

func flushJSON(t *testing.T, msg *message.Message) map[string]any {
	t.Helper()
	in, out := make(chan *message.Message, 1), make(chan *message.Message, 1)
	in <- msg
	New(in, out, nil, NewJSONEncoder(config.Logs{}), noopDiag{}).Flush(t.Context())
	if len(out) != 1 {
		t.Fatal("expected one encoded message")
	}
	var payload map[string]any
	if err := json.Unmarshal((<-out).Content, &payload); err != nil {
		t.Fatal(err)
	}
	return payload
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

func TestNonLogstashJSONPassesThrough(t *testing.T) {
	setupLogHostname(t)
	keep := false
	for _, format := range []string{logsconfig.LogFormatLogstash, logsconfig.LogFormatSpringBoot} {
		t.Run(format, func(t *testing.T) {
			src := logsconfig.NewLogSource("app", &logsconfig.LogsConfig{LogFormat: format, KeepRawContent: &keep})
			for _, line := range []string{
				`{"@timestamp":"2026-01-01T00:00:00Z","level":"ERROR","message":{"text":"failed"}}`,
				`{"@timestamp":"2026-01-01T00:00:00Z","level":"ERROR","message":123,"stack_trace":"boom"}`,
				`{"@timestamp":"2026-01-01T00:00:00Z","level":"ERROR","message":null}`,
				`{"@timestamp":"2026-01-01T00:00:00Z","level":"ERROR","text":"failed"}`,
				`{"@timestamp":"2026-01-01T00:00:00Z","message":"failed","stack_trace":["boom"]}`,
				`{"@timestamp":"2026-01-01T00:00:00Z","log.level":"ERROR","message":"failed","ecs.version":"8.11"}`,
				`{"@timestamp":"2026-01-01T00:00:00Z","log":{"level":"ERROR"},"message":"failed","ecs":{"version":"8.11"}}`,
			} {
				got := flushJSON(t, message.NewMessageWithSource([]byte(line), message.StatusInfo, src, 0))
				if got["message"] != line || got["status"] != message.StatusInfo || got["level"] != nil {
					t.Errorf("unexpected rewrite of %s: %v", line, got)
				}
			}
		})
	}
}

func TestStructuredOutputPreservesMDCStrings(t *testing.T) {
	setupLogHostname(t)
	keep := false
	src := logsconfig.NewLogSource("app", &logsconfig.LogsConfig{
		LogFormat: logsconfig.LogFormatLogstash, KeepRawContent: &keep, MDCDenyKeys: []string{"hidden"},
	})
	line := []byte(`{"@timestamp":"2026-01-01T00:00:00Z","message":"ok","padded":" x ","empty":"","blank":"  ","hidden":"","absent":null,"msg_key":"ignored"}`)
	got := flushJSON(t, message.NewMessageWithSource(line, "", src, 0))
	for key, want := range map[string]string{"padded": " x ", "empty": "", "blank": "  "} {
		if got[key] != want {
			t.Errorf("%s = %#v, want %q", key, got[key], want)
		}
	}
	for _, key := range []string{"hidden", "absent", "msg_key"} {
		if _, found := got[key]; found {
			t.Errorf("unexpected %q in %v", key, got)
		}
	}
}
