//go:build !no_logs

package logs

import (
	"testing"
	"time"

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

func TestFragmentBindingAndReload(t *testing.T) {
	yes := true
	defs := map[string]pipeline.Spec{
		"entry":       {"sensitive": true, "processors": []pipeline.Spec{{"type": "use", "fragment": "outer"}}},
		"independent": {"processors": []pipeline.Spec{{"type": "logfmt"}}},
	}
	fragments := map[string]pipeline.Spec{
		"base":   {"sensitive": true, "processors": []pipeline.Spec{{"type": "logfmt"}}},
		"finish": {"processors": []pipeline.Spec{{"type": "standard", "message": "msg"}}},
		"outer":  {"processors": []pipeline.Spec{{"type": "use", "fragment": "base"}, {"type": "use", "fragment": "finish"}}},
	}
	registry := func() *Pipelines { return NewPipelinesWithFragments(defs, fragments, "http", false, 0) }
	r := registry()
	for _, c := range []LogsConfig{
		{Pipeline: "base"},
		{Pipelines: []string{}},
		{Pipelines: []string{"entry"}},
		{Pipelines: []string{"outer"}},
		{Pipelines: []string{"base", "finish"}, Sensitive: &yes, KeepRawContent: &yes},
		{Pipelines: []string{"finish"}, Pipeline: "independent"},
		{Pipelines: []string{"finish"}, Processors: []pipeline.Spec{{"type": "json"}}},
		{Pipelines: []string{"finish"}, LogFormat: "logstash"},
	} {
		c.Type = FileType
		if _, err := r.Bind(&c); err == nil {
			t.Fatalf("accepted %+v", c)
		}
	}
	bind := func(c *LogsConfig) *LogSource {
		c.Type = FileType
		c.Path = "/test"
		src := NewLogSource("file", c)
		var err error
		if src.Pipeline, err = r.Bind(c); err != nil {
			t.Fatal(err)
		}
		return src
	}
	plain := bind(&LogsConfig{Pipeline: "independent"})
	named := bind(&LogsConfig{Pipeline: "entry"})
	composed := bind(&LogsConfig{Pipelines: []string{"base", "finish"}, Sensitive: &yes})
	fragments["base"]["processors"] = []pipeline.Spec{{"type": "regex", "pattern": "["}}
	bad := registry()
	if _, err := bad.Bind(plain.Config); err != nil {
		t.Fatal(err)
	}
	for _, old := range []*LogSource{named, composed} {
		if _, err := bad.Bind(old.Config); err == nil {
			t.Fatal("broken dependency ignored")
		}
		if bad.Fallback(old.Config, nil) != nil || bad.Fallback(old.Config, plain) != nil {
			t.Fatal("revived plaintext")
		}
		snapshot := bad.Fallback(old.Config, old)
		if snapshot == nil || snapshot == old || snapshot.Pipeline != old.Pipeline {
			t.Fatal("lost valid snapshot")
		}
		if result := snapshot.Pipeline.Run([]byte("msg=ok token=secret"), "", time.Time{}, nil); string(result.Body) != "ok" || len(result.Fields) != 0 {
			t.Fatal(result)
		}
	}
	for _, c := range []*LogsConfig{
		{Type: FileType, Path: "/test", Pipelines: []string{"outer"}},
		{Type: FileType, Path: "/test", Processors: []pipeline.Spec{{"type": "use", "fragment": "outer"}}},
	} {
		if _, err := bad.Bind(c); err == nil || bad.Fallback(c, plain) != nil {
			t.Fatal("unsafe downgrade")
		}
	}
}
