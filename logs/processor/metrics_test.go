//go:build !no_logs

package processor

import (
	"regexp"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"flashcat.cloud/categraf/config"
	logsconfig "flashcat.cloud/categraf/config/logs"
	"flashcat.cloud/categraf/logs/message"
	"flashcat.cloud/categraf/logs/processor/pipeline"
)

func TestProcessorMetricsScope(t *testing.T) {
	setupLogHostname(t)
	chain, err := pipeline.Compile(pipeline.Spec{"processors": []any{pipeline.Spec{"type": "json"}}}, 0)
	if err != nil {
		t.Fatal(err)
	}
	p := New(nil, nil, nil, NewJSONEncoder(config.Logs{}), noopDiag{})
	rules := []*logsconfig.ProcessingRule{{Type: logsconfig.ExcludeAtMatch, Regex: regexp.MustCompile("^skip$")}}
	kept := events.WithLabelValues("kept")
	dropped := events.WithLabelValues("dropped")
	filtered := drops.WithLabelValues("filtered")
	for _, c := range []*pipeline.Pipeline{nil, chain} {
		src := logsconfig.NewLogSource("file", &logsconfig.LogsConfig{ProcessingRules: rules})
		src.Pipeline = c
		k, d, f := testutil.ToFloat64(kept), testutil.ToFloat64(dropped), testutil.ToFloat64(filtered)
		for _, line := range []string{"{}", "skip"} {
			m := message.NewMessageWithSource([]byte(line), "", src, 0)
			p.Process(m, nil)
			if m.Dropped != (line == "skip") || m.Dropped && m.Content != nil {
				t.Fatal("incorrect marker")
			}
		}
		want := 0.0
		if c != nil {
			want = 1
		}
		if testutil.ToFloat64(kept)-k != want || testutil.ToFloat64(dropped)-d != want || testutil.ToFloat64(filtered)-f != want {
			t.Fatalf("inconsistent counters for chain=%v", c != nil)
		}
	}
}

func TestSampleSourceIsolationAndMarkers(t *testing.T) {
	setupLogHostname(t)
	reg := logsconfig.NewPipelines(map[string]pipeline.Spec{"half": {"processors": []pipeline.Spec{{"type": "sample", "rate": 0.5}}}}, "http", false, 0)
	source := func(name string) *logsconfig.LogSource {
		s := logsconfig.NewLogSource(name, &logsconfig.LogsConfig{Type: "file", Path: name, Pipeline: "half"})
		var err error
		if s.Pipeline, err = reg.Bind(s.Config); err != nil {
			t.Fatal(err)
		}
		return s
	}
	a, b := source("a"), source("b")
	if a.Pipeline != b.Pipeline {
		t.Fatal("expected shared immutable pipeline")
	}
	p := New(nil, nil, nil, NewJSONEncoder(config.Logs{}), noopDiag{})
	sampled, dropped := drops.WithLabelValues("sampled"), events.WithLabelValues("dropped")
	before, db := testutil.ToFloat64(sampled), testutil.ToFloat64(dropped)
	for i, s := range []*logsconfig.LogSource{a, b, a, b, source("a")} {
		m := message.NewMessageWithSource([]byte("test"), "", s, 0)
		m.Origin.Offset = "123"
		m.Origin.Generation = 4
		outcome := p.Process(m, nil)
		if i == 2 || i == 3 {
			if m.Dropped || outcome != "kept" {
				t.Fatal(i, outcome)
			}
		} else if !m.Dropped || outcome != "sampled" || m.Content != nil || m.Origin.Offset != "123" || m.Origin.Generation != 4 {
			t.Fatal(i, outcome)
		}
	}
	if testutil.ToFloat64(sampled)-before != 3 || testutil.ToFloat64(dropped)-db != 3 {
		t.Fatal("missing sampled metrics")
	}
}
