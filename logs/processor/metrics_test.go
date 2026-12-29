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
