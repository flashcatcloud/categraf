//go:build !no_logs

package pipeline

import (
	"fmt"
	"math"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestSampleVectors(t *testing.T) {
	p := compileSteps(t, Spec{"type": "logfmt"}, Spec{"type": "sample", "rate": 0.1, "mode": "hash", "key_field": "trace_id"})
	rng := rand.New(rand.NewPCG(1, 2))
	var kept [4]int
	for i := 1; i <= 10000; i++ {
		for j, id := range []string{fmt.Sprintf("%032x", i), fmt.Sprintf("%016x", i), fmt.Sprintf("req-%08d", i), fmt.Sprintf("%016x%016x", rng.Uint64(), rng.Uint64())} {
			r := parseLine(p, "trace_id="+id)
			switch r.Drop {
			case "sampled":
				if r.Error != "" || r.Body != nil || r.Fields != nil {
					t.Fatal(r)
				}
			case "":
				if r.Fields["trace_id"] != id {
					t.Fatal(r)
				}
				kept[j]++
			default:
				t.Fatal(r)
			}
		}
	}
	if kept != [4]int{1028, 1009, 1023, 976} {
		t.Fatal(kept)
	}
}

func TestHashSamplePolicies(t *testing.T) {
	step := Spec{"type": "sample", "mode": "hash", "rate": 0.5, "key_field": "id"}
	p := compileSteps(t, Spec{"type": "json"}, step)
	for _, v := range []string{`"中文"`, `true`, `""`, `1.0`, `"1"`, `18446744073709551615`} {
		if r := parseLine(p, `{"id":`+v+"}"); r.Drop != "sampled" {
			t.Fatalf("%s: %+v", v, r)
		}
	}
	for _, v := range []string{`42`, `"42"`, `4.2e1`, `-2.5`, `null`, `[]`} {
		if r := parseLine(p, `{"id":`+v+"}"); r.Drop != "" || r.Error != "" {
			t.Fatalf("%s: %+v", v, r)
		}
	}
	for policy, want := range map[string][3]string{
		"keep":             {"", "sampled", ""},
		"drop":             {"sampled", "sampled", "sampled"},
		"fallback_counter": {"sampled", "sampled", ""},
	} {
		step["on_missing_key"] = policy
		p = compileSteps(t, Spec{"type": "json"}, step)
		var state SampleState
		for i, line := range []string{"{}", `{"id":"1"}`, "{}"} {
			r := p.RunWithState([]byte(line), "", time.Time{}, nil, &state)
			if r.Drop != want[i] {
				t.Fatal(policy, i, r)
			}
		}
	}
	step["rate"] = 1.0
	step["on_missing_key"] = "drop"
	if r := parseLine(compileSteps(t, step), "line"); r.Drop != "" {
		t.Fatal(r)
	}
}

func TestCounterSampling(t *testing.T) {
	for _, rate := range []float64{0.1, 0.29, 0.5, 0.75, 1} {
		p := compileSteps(t, Spec{"type": "sample", "rate": rate, "when": Spec{"field": "@status", "eq": "info"}})
		var state SampleState
		kept := 0
		for range 100 {
			if r := p.RunWithState(nil, "error", time.Time{}, nil, &state); r.Drop != "" {
				t.Fatal("sampled error")
			}
			if r := p.RunWithState(nil, "info", time.Time{}, nil, &state); r.Drop == "" {
				kept++
			}
		}
		if kept != int(math.Round(100*rate)) {
			t.Errorf("rate %g kept %d", rate, kept)
		}
	}
	step := Spec{"type": "sample", "rate": 0.5}
	p := compileSteps(t, step, step)
	var state SampleState
	var kept atomic.Int64
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 1000 {
				if r := p.RunWithState(nil, "", time.Time{}, nil, &state); r.Drop == "" {
					kept.Add(1)
				}
			}
		})
	}
	wg.Wait()
	if kept.Load() != 2000 {
		t.Fatal(kept.Load())
	}
}

func TestSampleInvalid(t *testing.T) {
	for _, rate := range []any{nil, 0, -0.01, 1.1, math.NaN(), math.Inf(1), "0.5"} {
		if _, err := Compile(Spec{"processors": []Spec{{"type": "sample", "rate": rate}}}, 0); err == nil {
			t.Error(rate)
		}
	}
	for _, step := range []Spec{
		{"type": "sample"}, {"type": "sample", "rate": 1, "mode": "hash"},
		{"type": "sample", "rate": 1, "mode": "unknown"},
		{"type": "sample", "rate": 1, "key_field": "a"},
		{"type": "sample", "rate": 1, "on_missing_key": "keep"},
		{"type": "sample", "rate": 1, "mode": "hash", "key_field": "id", "on_missing_key": "oops"},
		{"type": "sample", "rate": 1, "on_error": "drop"},
	} {
		if _, err := Compile(Spec{"processors": []Spec{step}}, 0); err == nil {
			t.Error(step)
		}
	}
}
