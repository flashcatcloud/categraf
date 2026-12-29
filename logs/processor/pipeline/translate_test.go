//go:build !no_logs

package pipeline

import (
	"strconv"
	"testing"
	"time"
)

func TestTranslate(t *testing.T) {
	for _, tc := range []struct {
		line    string
		options Spec
		want    any
		err     string
	}{
		{`{"k":42}`, nil, "number", ""},
		{`{"k":true}`, nil, "bool", ""},
		{`{"k":"get"}`, nil, "get", ""},
		{`{"k":"GET"}`, Spec{"overwrite": false}, "GET", ""},
		{`{"k":"get"}`, Spec{"fallback": ""}, "", ""},
		{`{}`, Spec{"fallback": "unused"}, nil, ""},
		{`{}`, Spec{"ignore_missing": false}, nil, "convert_error"},
		{`{"k":[]}`, nil, nil, "convert_error"},
		{`{"k":"GET","a":0}`, Spec{"target": "a.x"}, "GET", "convert_error"},
	} {
		step := Spec{"type": "translate", "source": "k", "dictionary": Spec{"GET": "read", "true": "bool", "42": "number"}}
		for k, v := range tc.options {
			step[k] = v
		}
		r := parseLine(compileSteps(t, Spec{"type": "json"}, step), tc.line)
		if r.Fields["k"] != tc.want || r.Error != tc.err || r.Drop != "" {
			t.Fatal(tc, r)
		}
	}
	p := compileSteps(t, Spec{"type": "logfmt"}, Spec{"type": "translate", "source": "k", "target": "@tmp.x", "dictionary": Spec{"GET": "read"}}, Spec{"type": "standard", "message": "@tmp.x"})
	if r := parseLine(p, "k=GET"); string(r.Body) != "read" || r.Fields["k"] != "GET" {
		t.Fatal(r)
	}
}

func TestTranslateLimits(t *testing.T) {
	for _, step := range []Spec{
		{"type": "translate", "source": "k"},
		{"type": "translate", "dictionary": Spec{"x": "y"}},
		{"type": "translate", "source": "k", "dictionary": Spec{"a": nil}},
		{"type": "translate", "source": "k", "dictionary": Spec{"a": 1}},
		{"type": "translate", "source": "@raw", "dictionary": Spec{"a": "b"}},
		{"type": "translate", "source": "k", "target": "@raw", "dictionary": Spec{"a": "b"}},
	} {
		if _, err := Compile(Spec{"processors": []Spec{step}}, 0); err == nil {
			t.Fatal(step)
		}
	}
	dict := map[string]string{}
	for i := range 1024 {
		dict[strconv.Itoa(i)] = "mapped"
	}
	step := Spec{"type": "translate", "source": "@raw", "target": "k", "dictionary": dict}
	p := compileSteps(t, step)
	dict["0"] = "changed"
	dict["extra"] = "extra"
	if r := parseLine(p, "0"); r.Fields["k"] != "mapped" {
		t.Fatal(r)
	}
	if _, err := Compile(Spec{"processors": []Spec{step}}, 0); err == nil {
		t.Fatal("accepted 1025 entries")
	}
}

func BenchmarkComposition(b *testing.B) {
	parse := Spec{"type": "logfmt"}
	translate := Spec{"type": "translate", "source": "method", "dictionary": Spec{"GET": "read", "POST": "write"}}
	steps := []Spec{parse, translate}
	fragments := map[string]Spec{"base": {"processors": steps}}
	for _, tc := range []struct {
		name string
		list []Spec
	}{
		{"inline", steps}, {"fragment", []Spec{use("base")}},
		{"counter", []Spec{parse, translate, {"type": "sample", "rate": 0.1}}},
		{"hash", []Spec{parse, translate, {"type": "sample", "rate": 0.1, "mode": "hash", "key_field": "id"}}},
	} {
		b.Run(tc.name, func(b *testing.B) {
			p, err := CompileWithFragments(Spec{"processors": tc.list}, fragments, 0)
			if err != nil {
				b.Fatal(err)
			}
			var state SampleState
			var records [1024][]byte
			for i := range records {
				records[i] = []byte("method=GET id=req-" + strconv.Itoa(1000+i) + " msg=hello")
			}
			i := 0
			b.ReportAllocs()
			b.SetBytes(int64(len(records[0])))
			for b.Loop() {
				p.RunWithState(records[i%len(records)], "", time.Time{}, nil, &state)
				i++
			}
		})
	}
}

func BenchmarkTranslateLookup(b *testing.B) {
	p := compileSteps(b, Spec{"type": "translate", "source": "k", "target": "dst", "dictionary": Spec{"GET": "read"}})
	e := &event{fields: map[string]any{"k": "GET", "dst": ""}}
	b.ReportAllocs()
	for b.Loop() {
		p.steps[0].apply(e)
	}
	if e.fields["dst"] != "read" {
		b.Fatal(e.fields)
	}
}
