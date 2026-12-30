//go:build !no_logs

package processor

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"flashcat.cloud/categraf/config"
	logsconfig "flashcat.cloud/categraf/config/logs"
	"flashcat.cloud/categraf/logs/message"
	"flashcat.cloud/categraf/logs/processor/pipeline"
)

func processingSource(t *testing.T, spec pipeline.Spec) *logsconfig.LogSource {
	t.Helper()
	s := logsconfig.NewLogSource("app", &logsconfig.LogsConfig{Type: "file", Path: "app.log", Topic: "static"})
	s.SetSourceType(logsconfig.FileType)
	var err error
	s.Pipeline, err = pipeline.Compile(spec, 0)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestProcessorRoutePriority(t *testing.T) {
	setupLogHostname(t)
	for _, transport := range []string{"http", "kafka"} {
		logs := config.Logs{SendType: transport}
		logs.Topic = "cluster"
		p := New(nil, nil, nil, NewJSONEncoder(logs), noopDiag{})
		src := processingSource(t, pipeline.Spec{
			"allowed_topics": []string{"alerts", "static"},
			"processors":     []pipeline.Spec{{"type": "logfmt"}, {"type": "route", "rules": []pipeline.Spec{{"when": pipeline.Spec{"field": "lvl", "eq": "ERROR"}, "topic": "alerts"}}}},
			"export":         pipeline.Spec{"strategy": "top_level"},
		})
		matched, def := routed.WithLabelValues("matched"), routed.WithLabelValues("default")
		a, b := testutil.ToFloat64(matched), testutil.ToFloat64(def)
		for _, tc := range []struct{ lvl, static, want string }{{"ERROR", "static", "alerts"}, {"INFO", "static", "static"}, {"INFO", "", "cluster"}} {
			src.Config.Topic = tc.static
			m := message.NewMessageWithSource([]byte("lvl="+tc.lvl+" topic=forged msg_key=forged"), "", src, 0)
			p.Process(m, nil)
			var got map[string]any
			if err := json.Unmarshal(m.Content, &got); err != nil || got["topic"] != tc.want || got["msg_key"] == "forged" {
				t.Fatal(err, got)
			}
		}
		if testutil.ToFloat64(matched)-a != 1 || testutil.ToFloat64(def)-b != 2 {
			t.Fatal("incorrect route metrics")
		}
	}
}

type rejectBusiness struct{ Encoder }

func (r rejectBusiness) Encode(m *message.Message, b []byte) ([]byte, error) {
	if m.DLQ == nil {
		return nil, errors.New("encode failure")
	}
	return r.Encoder.Encode(m, b)
}

func TestDeadLetterMetadataOnly(t *testing.T) {
	setupLogHostname(t)
	for _, transport := range []string{"http", "kafka"} {
		for _, kind := range []string{"limit_exceeded", "convert_error", "parse_error", "missing_safe_body"} {
			t.Run(transport+"/"+kind, func(t *testing.T) {
				spec := pipeline.Spec{
					"sensitive": true, "allowed_topics": []string{"static", "dead", "normal"},
					"dead_letter": pipeline.Spec{"enable": true, "topic": "dead", "include_errors": []string{kind}},
					"processors": []pipeline.Spec{
						{"type": "json", "id": "parse"},
						{"type": "route", "rules": []pipeline.Spec{{"when": pipeline.Spec{"field": "token", "exists": true}, "topic": "normal"}}},
						{"type": "standard", "message": "msg", "trace_id": "trace", "span_id": "span", "level": "level"},
					},
					"export": pipeline.Spec{"fields": pipeline.Spec{"business": "token"}},
				}
				var enc Encoder = NewJSONEncoder(config.Logs{SendType: transport, APIKey: "SECRET"})
				line := `{"msg":"SECRET","level":"info","trace":"trace_SECRET","span":"span_SECRET","token":"SECRET"}`
				path := "encode"
				switch kind {
				case "limit_exceeded":
					spec["max_output_bytes"] = 10
				case "convert_error":
					enc = rejectBusiness{enc}
				case "parse_error":
					line = "SECRET"
					path = "step[0](id=parse)"
				case "missing_safe_body":
					line = `{"token":"SECRET"}`
					path = "step[2](id=)"
				}
				source := processingSource(t, spec)
				diag := &captureDiag{}
				p := New(nil, nil, nil, enc, diag)
				m := message.NewMessageWithSource([]byte(line), "SECRET", source, 123)
				m.ExtraFields = map[string]string{"private": "SECRET"}
				m.Exported = map[string]any{"span_id": "SECRET"}
				m.Origin.Offset = "72"
				counter := deadLetters.WithLabelValues(kind)
				start := testutil.ToFloat64(counter)
				if p.Process(m, nil) != "dlq" || m.DLQ == nil || m.Dropped || m.TargetTopic != "dead" || m.Origin.Offset != "72" || m.Exported != nil || m.ExtraFields != nil || len(diag.values) != 0 {
					t.Fatal("invalid dead letter")
				}
				if p.Process(m, nil) != "dlq" || testutil.ToFloat64(counter)-start != 1 {
					t.Fatal("recursive DLQ")
				}
				var data map[string]any
				if err := json.Unmarshal(m.Content, &data); err != nil || strings.Contains(string(m.Content), "SECRET") {
					t.Fatal("invalid or unsafe payload")
				}
				if data["topic"] != "dead" || data["message"] != "" || data["status"] != "error" || data["dlq_error_kind"] != kind || data["dlq_step_path"] != path {
					t.Fatal(data)
				}
				if transport == "kafka" {
					if data["msg_key"] != "test-agent/app.log" {
						t.Fatal(data)
					}
					delete(data, "msg_key")
				}
				for _, k := range []string{"message", "topic", "status", "timestamp", "agent_hostname", "fcservice", "fcsource", "fctags", "dlq_error_kind", "dlq_step_path"} {
					if _, ok := data[k]; !ok {
						t.Fatal(k)
					}
					delete(data, k)
				}
				if len(data) != 0 {
					t.Fatal("unexpected metadata", data)
				}
			})
		}
	}
}

func TestSingleDisposition(t *testing.T) {
	setupLogHostname(t)
	p := New(nil, nil, nil, NewJSONEncoder(config.Logs{SendType: "http"}), noopDiag{})
	for _, tc := range []struct {
		step pipeline.Spec
		want string
	}{
		{pipeline.Spec{"type": "json"}, "kept"},
		{pipeline.Spec{"type": "json", "on_error": "drop"}, "dlq"},
		{pipeline.Spec{"type": "drop", "when": pipeline.Spec{"field": "@raw", "exists": true}}, "filtered"},
		{pipeline.Spec{"type": "kv", "on_unmatched": "drop"}, "filtered"},
		{pipeline.Spec{"type": "sample", "rate": 0.5}, "sampled"},
		{pipeline.Spec{"type": "translate", "source": "missing", "ignore_missing": false, "dictionary": pipeline.Spec{"a": "b"}, "on_error": "drop"}, "convert_error"},
	} {
		src := processingSource(t, pipeline.Spec{"allowed_topics": []string{"static", "dead"}, "dead_letter": pipeline.Spec{"enable": true, "topic": "dead", "include_errors": []string{"parse_error"}}, "processors": []pipeline.Spec{tc.step}})
		m := message.NewMessageWithSource([]byte("bad"), "", src, 0)
		wantDrop := tc.want != "kept" && tc.want != "dlq"
		if got := p.Process(m, nil); got != tc.want || (m.DLQ != nil) != (tc.want == "dlq") || m.Dropped != wantDrop || (m.Content == nil) != wantDrop {
			t.Fatal(tc, got)
		}
	}
}
