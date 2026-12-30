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

func TestRevokedTopicsOnReload(t *testing.T) {
	for _, transport := range []string{"http", "kafka"} {
		t.Run(transport, func(t *testing.T) {
			def := pipeline.Spec{
				"sensitive": true, "allowed_topics": []string{"static", "routed", "dead", "unused"},
				"dead_letter": pipeline.Spec{"enable": true, "topic": "dead"},
				"processors":  []pipeline.Spec{{"type": "use", "fragment": "base"}, {"type": "route", "rules": []pipeline.Spec{{"when": pipeline.Spec{"field": "code", "eq": 500}, "topic": "routed"}}}, {"type": "standard", "message": "msg"}},
			}
			base := pipeline.Spec{"processors": []pipeline.Spec{{"type": "json"}}}
			registry := func() *Pipelines {
				return NewPipelinesWithFragments(map[string]pipeline.Spec{"secure": def}, map[string]pipeline.Spec{"base": base}, transport, false, 0)
			}
			cfg := &LogsConfig{Type: "file", Pipeline: "secure", Topic: "static", Path: "/log"}
			old := NewLogSource("app", cfg)
			var err error
			old.Pipeline, err = registry().Bind(cfg)
			if err != nil {
				t.Fatal(err)
			}
			next := *cfg
			next.Topic = "unlisted"
			if _, err := registry().Bind(&next); err == nil {
				t.Fatal("accepted unlisted static topic")
			}
			next.Topic = ""
			if _, err := registry().Bind(&next); err != nil {
				t.Fatal(err)
			}
			base["processors"] = []pipeline.Spec{{"type": "broken"}}
			for _, topics := range []any{[]string{"routed", "dead"}, []string{"static", "dead"}, []string{"static", "routed"}, []string{}, "bad", nil, []string{"static", "routed", "dead"}} {
				def["allowed_topics"] = topics
				bad := registry()
				if _, err := bad.Bind(&next); err == nil {
					t.Fatal("broken chain")
				}
				list, _ := topics.([]string)
				if (bad.Fallback(&next, old) != nil) != (len(list) == 3) {
					t.Fatalf("incorrect fallback for %v", topics)
				}
			}
			delete(def, "allowed_topics")
			if registry().Fallback(&next, old) != nil {
				t.Fatal("missing allowlist reactivated old entry")
			}
			// An in-flight source still owns its immutable, previously compiled policy.
			r := old.Pipeline.Run([]byte(`{"msg":"old","code":500}`), "", time.Time{}, nil)
			if r.TargetTopic() != "routed" || old.Pipeline.DeadLetterTopic("parse_error") != "dead" {
				t.Fatal(r)
			}
		})
	}
}

func TestInlineTopicPolicy(t *testing.T) {
	cfg := &LogsConfig{Type: FileType, Topic: "default", AllowedTopics: []string{"default", "dead"}, Processors: []pipeline.Spec{{"type": "json", "on_error": "drop"}}, DeadLetter: pipeline.Spec{"enable": true, "topic": "dead"}}
	for _, tc := range []struct {
		transport string
		proto, ok bool
	}{{"http", false, true}, {"kafka", false, true}, {"tcp", false, false}, {"http", true, false}} {
		reg := NewPipelines(nil, tc.transport, tc.proto, 0)
		p, err := reg.Bind(cfg)
		if (err == nil) != tc.ok || tc.ok && p.DeadLetterTopic("parse_error") != "dead" {
			t.Fatal(tc, err)
		}
	}
	cfg.Topic = "bad"
	if _, err := NewPipelines(nil, "http", false, 0).Bind(cfg); err == nil {
		t.Fatal("invalid static topic")
	}
}
