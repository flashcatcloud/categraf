//go:build !no_logs

package logs

import (
	"testing"

	"flashcat.cloud/categraf/logs/processor/pipeline"
)

func TestProcessorFallback(t *testing.T) {
	defs := map[string]pipeline.Spec{
		"plain":  {"processors": []any{pipeline.Spec{"type": "json"}}},
		"secure": {"sensitive": true, "processors": []any{pipeline.Spec{"type": "json"}, pipeline.Spec{"type": "standard", "message": "msg"}}},
		"bad":    {"sensitive": true, "processors": []any{pipeline.Spec{"type": "regex", "pattern": "["}}},
	}
	r := NewPipelines(defs, "http", false, 0)
	snapshots := map[string]*LogSource{}
	for _, name := range []string{"plain", "secure"} {
		c := &LogsConfig{Type: "file", Path: "/var/./" + name, Pipeline: name}
		src := NewLogSource(name, c)
		var err error
		src.Pipeline, err = r.Bind(c)
		if err != nil {
			t.Fatal(err)
		}
		snapshots[c.StableID()] = src
	}
	for _, tc := range []struct {
		path, ref string
		reuse     bool
	}{{"secure", "bad", true}, {"plain", "bad", false}, {"plain", "unknown", false}, {"new", "bad", false}, {"secure", "unknown", false}} {
		c := &LogsConfig{Type: "file", Path: "/var/./" + tc.path, Pipeline: tc.ref}
		if _, err := r.Bind(c); err == nil {
			t.Fatal("invalid reference")
		}
		got := r.Fallback(c, snapshots[c.StableID()])
		if (got != nil) != tc.reuse || got != nil && !got.Pipeline.Sensitive {
			t.Fatal(tc)
		}
	}
	for _, transport := range []string{"http", "tcp"} {
		c := &LogsConfig{Type: "file", Path: "x", Pipeline: "plain"}
		if _, err := NewPipelines(defs, transport, transport == "http", 0).Bind(c); err == nil {
			t.Fatal(transport)
		}
	}
}
