//go:build !no_logs

package processor

import (
	"testing"

	logsconfig "flashcat.cloud/categraf/config/logs"
	"flashcat.cloud/categraf/logs/message"
)

func TestApplyKeyReplaceRules(t *testing.T) {
	rules := []*logsconfig.ProcessingRule{
		{Name: "rename-trace", Type: logsconfig.ReplaceKey, Pattern: "^traceId$", ReplacePlaceholder: "trace_id"},
		{Name: "strip-prefix", Type: logsconfig.ReplaceKey, Pattern: "^mdc_(.+)$", ReplacePlaceholder: "$1"},
	}
	if err := logsconfig.CompileProcessingRules(rules); err != nil {
		t.Fatalf("compile rules: %v", err)
	}

	source := logsconfig.NewLogSource("test", &logsconfig.LogsConfig{})
	msg := message.NewMessageWithSource([]byte("hello"), message.StatusInfo, source, 0)
	msg.ExtraFields = map[string]string{
		"traceId":     "abc",
		"mdc_user_id": "u1",
		"keep":        "yes",
	}
	msg.Origin.SetTags([]string{"mdc_env:prod", "keep:yes"})

	p := &Processor{processingRules: rules}
	p.applyKeyReplaceRules(msg)

	for key, want := range map[string]string{
		"trace_id": "abc",
		"user_id":  "u1",
		"keep":     "yes",
	} {
		if got := msg.ExtraFields[key]; got != want {
			t.Fatalf("extra field %s = %q, want %q", key, got, want)
		}
	}
	if _, exists := msg.ExtraFields["traceId"]; exists {
		t.Fatal("traceId should be renamed")
	}
	if _, exists := msg.ExtraFields["mdc_user_id"]; exists {
		t.Fatal("mdc_user_id should be renamed")
	}

	tags := msg.Origin.RuntimeTags()
	if len(tags) != 2 || tags[0] != "env:prod" || tags[1] != "keep:yes" {
		t.Fatalf("runtime tags = %v, want [env:prod keep:yes]", tags)
	}
}
