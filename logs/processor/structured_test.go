//go:build !no_logs

package processor

import (
	"strings"
	"testing"
	"time"

	"flashcat.cloud/categraf/config"
	logsconfig "flashcat.cloud/categraf/config/logs"
	"flashcat.cloud/categraf/logs/message"
)

func TestStructuredParsingAfterMasking(t *testing.T) {
	rules := []*logsconfig.ProcessingRule{
		{
			Name:               "mask-token",
			Type:               logsconfig.MaskSequences,
			Pattern:            `"token":"[^"]+"`,
			ReplacePlaceholder: `"token":"***"`,
		},
	}
	if err := logsconfig.CompileProcessingRules(rules); err != nil {
		t.Fatalf("compile rules: %v", err)
	}

	source := logsconfig.NewLogSource("test", &logsconfig.LogsConfig{LogFormat: logsconfig.LogFormatLogstash})
	raw := []byte(`{"@timestamp":"2024-01-01T10:15:00Z","@version":"1","message":"hello","logger_name":"a.b","thread_name":"main","level":"INFO","token":"secret"}`)
	msg := message.NewMessageWithSource(raw, message.StatusInfo, source, 0)
	p := &Processor{processingRules: rules}

	shouldProcess, redacted := p.applyRedactingRules(msg)
	if !shouldProcess {
		t.Fatal("message should be processed")
	}
	body := p.applyStructuredParsing(msg, redacted)

	if got, want := string(body), "hello"; got != want {
		t.Fatalf("body = %q, want %q", got, want)
	}
	if got, want := msg.ExtraFields["token"], "***"; got != want {
		t.Fatalf("token = %q, want masked %q", got, want)
	}
	if got, want := msg.ExtraFields["content"], string(redacted); got != want {
		t.Fatalf("content field = %q, want redacted line %q", got, want)
	}
	if got, want := msg.GetStatus(), message.StatusInfo; got != want {
		t.Fatalf("status = %q, want %q", got, want)
	}
	wantTime := time.Date(2024, 1, 1, 10, 15, 0, 0, time.UTC)
	if !msg.Timestamp.Equal(wantTime) {
		t.Fatalf("timestamp = %v, want %v", msg.Timestamp, wantTime)
	}
}

func TestExcludeAtMatchMatchesOriginalJSONLine(t *testing.T) {
	rules := []*logsconfig.ProcessingRule{
		{Name: "drop-debug", Type: logsconfig.ExcludeAtMatch, Pattern: `"level":"DEBUG"`},
	}
	if err := logsconfig.CompileProcessingRules(rules); err != nil {
		t.Fatalf("compile rules: %v", err)
	}

	source := logsconfig.NewLogSource("test", &logsconfig.LogsConfig{LogFormat: logsconfig.LogFormatLogstash})
	raw := []byte(`{"@timestamp":"2024-01-01T10:15:00Z","@version":"1","message":"hello","logger_name":"a.b","thread_name":"main","level":"DEBUG"}`)
	msg := message.NewMessageWithSource(raw, message.StatusInfo, source, 0)
	p := &Processor{processingRules: rules}

	shouldProcess, _ := p.applyRedactingRules(msg)
	if shouldProcess {
		t.Fatal("DEBUG line should be excluded by original JSON content")
	}
}

func TestIncludeAtMatchMatchesOriginalJSONLine(t *testing.T) {
	rules := []*logsconfig.ProcessingRule{
		{Name: "keep-error", Type: logsconfig.IncludeAtMatch, Pattern: `"level":"ERROR"`},
	}
	if err := logsconfig.CompileProcessingRules(rules); err != nil {
		t.Fatalf("compile rules: %v", err)
	}

	source := logsconfig.NewLogSource("test", &logsconfig.LogsConfig{LogFormat: logsconfig.LogFormatLogstash})
	raw := []byte(`{"@timestamp":"2024-01-01T10:15:00Z","@version":"1","message":"boom","logger_name":"a.b","thread_name":"main","level":"ERROR"}`)
	msg := message.NewMessageWithSource(raw, message.StatusInfo, source, 0)
	p := &Processor{processingRules: rules}

	shouldProcess, redacted := p.applyRedactingRules(msg)
	if !shouldProcess {
		t.Fatal("ERROR line should be included by original JSON content")
	}
	body := p.applyStructuredParsing(msg, redacted)
	if string(body) != "boom" {
		t.Fatalf("body = %q, want boom", string(body))
	}
	if msg.GetStatus() != message.StatusError {
		t.Fatalf("status = %q, want %q", msg.GetStatus(), message.StatusError)
	}
}

func TestStructuredParsingKeepRawContentFalse(t *testing.T) {
	keep := false
	source := logsconfig.NewLogSource("test", &logsconfig.LogsConfig{
		LogFormat:      logsconfig.LogFormatLogstash,
		KeepRawContent: &keep,
	})
	raw := []byte(`{"@timestamp":"2024-01-01T10:15:00Z","@version":"1","message":"hello","logger_name":"a.b","thread_name":"main","level":"INFO","tenant_id":"t-1"}`)
	msg := message.NewMessageWithSource(raw, message.StatusInfo, source, 0)
	p := &Processor{}

	body := p.applyStructuredParsing(msg, raw)
	if string(body) != "hello" {
		t.Fatalf("body = %q, want hello", string(body))
	}
	if _, exists := msg.ExtraFields["content"]; exists {
		t.Fatal("content field should be omitted when keep_raw_content is false")
	}
	if got := msg.ExtraFields["tenant_id"]; got != "t-1" {
		t.Fatalf("tenant_id = %q, want t-1", got)
	}
}

func TestStructuredParsingMDCAllowDeny(t *testing.T) {
	source := logsconfig.NewLogSource("test", &logsconfig.LogsConfig{
		LogFormat:    logsconfig.LogFormatLogstash,
		MDCAllowKeys: []string{"tenant_id"},
		MDCDenyKeys:  []string{"secret"},
	})
	raw := []byte(`{"@timestamp":"2024-01-01T10:15:00Z","@version":"1","message":"hello","logger_name":"a.b","thread_name":"main","level":"INFO","tenant_id":"t-1","secret":"x","other":"y"}`)
	msg := message.NewMessageWithSource(raw, message.StatusInfo, source, 0)
	p := &Processor{}

	p.applyStructuredParsing(msg, raw)
	if got := msg.ExtraFields["tenant_id"]; got != "t-1" {
		t.Fatalf("tenant_id = %q, want t-1", got)
	}
	if _, exists := msg.ExtraFields["secret"]; exists {
		t.Fatal("secret should be denied")
	}
	if _, exists := msg.ExtraFields["other"]; exists {
		t.Fatal("other should be filtered by allowlist")
	}
	// standard fields remain
	if got := msg.ExtraFields["logger"]; got != "a.b" {
		t.Fatalf("logger = %q, want a.b", got)
	}
}

func TestApplyStructuredParsingBranches(t *testing.T) {
	p := &Processor{}

	// no origin
	msg := &message.Message{Content: []byte("hello")}
	if got := string(p.applyStructuredParsing(msg, []byte("hello"))); got != "hello" {
		t.Fatalf("got %q", got)
	}

	// no log_format
	source := logsconfig.NewLogSource("test", &logsconfig.LogsConfig{})
	msg2 := message.NewMessageWithSource([]byte("hello"), message.StatusInfo, source, 0)
	if got := string(p.applyStructuredParsing(msg2, []byte("hello"))); got != "hello" {
		t.Fatalf("got %q", got)
	}

	// parse returns nil
	source2 := logsconfig.NewLogSource("test", &logsconfig.LogsConfig{LogFormat: logsconfig.LogFormatLogstash})
	msg3 := message.NewMessageWithSource([]byte("plain"), message.StatusInfo, source2, 0)
	if got := string(p.applyStructuredParsing(msg3, []byte("plain"))); got != "plain" {
		t.Fatalf("got %q", got)
	}
	if len(msg3.ExtraFields) != 0 {
		t.Fatalf("unexpected fields: %v", msg3.ExtraFields)
	}
}

func TestFilterMDCFields(t *testing.T) {
	fields := map[string]string{"level": "INFO", "logger": "a.b", "tenant": "t1", "secret": "x", "other": "y"}
	out := filterMDCFields(fields, []string{"tenant", " "}, []string{"secret", ""})
	if out["level"] != "INFO" || out["logger"] != "a.b" {
		t.Fatalf("standard fields lost: %v", out)
	}
	if out["tenant"] != "t1" {
		t.Fatalf("tenant missing: %v", out)
	}
	if _, ok := out["secret"]; ok {
		t.Fatalf("secret should be denied: %v", out)
	}
	if _, ok := out["other"]; ok {
		t.Fatalf("other should be filtered: %v", out)
	}
}

func TestFilterMDCFieldsDenyOnly(t *testing.T) {
	fields := map[string]string{"level": "INFO", "tenant": "t1", "secret": "x"}
	out := filterMDCFields(fields, nil, []string{"secret"})
	if out["tenant"] != "t1" {
		t.Fatalf("tenant missing: %v", out)
	}
	if _, ok := out["secret"]; ok {
		t.Fatalf("secret should be denied: %v", out)
	}
	if out["level"] != "INFO" {
		t.Fatalf("level missing: %v", out)
	}
}

type noopDiag struct{}

func (noopDiag) HandleMessage(message.Message, []byte) {}

func TestProcessMessageAppliesStructuredParsing(t *testing.T) {
	oldConfig, oldHost := config.Config, config.HostInfo
	t.Cleanup(func() { config.Config, config.HostInfo = oldConfig, oldHost })
	config.Config = &config.ConfigType{}
	config.HostInfo = &config.HostInfoCache{}
	config.HostInfo.SetHostname("test-agent")

	source := logsconfig.NewLogSource("test", &logsconfig.LogsConfig{Path: "app.log", Source: "spring-boot", Service: "demo", LogFormat: logsconfig.LogFormatLogstash})
	raw := []byte(`{"@timestamp":"2024-01-01T10:15:00Z","@version":"1","message":"hello","logger_name":"a.b","thread_name":"main","level":"INFO","tenant_id":"t-1"}`)
	msg := message.NewMessageWithSource(raw, message.StatusInfo, source, 0)

	out := make(chan *message.Message, 1)
	p := &Processor{
		outputChan:                out,
		encoder:                   JSONEncoder,
		diagnosticMessageReceiver: noopDiag{},
	}
	p.processMessage(msg)

	got := <-out
	if got.GetStatus() != message.StatusInfo {
		t.Fatalf("status = %q", got.GetStatus())
	}
	// encoded content should contain parsed message and tenant_id
	if !strings.Contains(string(got.Content), `"message":"hello"`) {
		t.Fatalf("encoded content missing message: %s", string(got.Content))
	}
	if !strings.Contains(string(got.Content), `"tenant_id":"t-1"`) {
		t.Fatalf("encoded content missing tenant_id: %s", string(got.Content))
	}
}
