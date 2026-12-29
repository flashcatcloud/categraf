//go:build !no_logs

package pipeline

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func build(t testing.TB, s string) *Pipeline {
	t.Helper()
	var spec Spec
	if err := json.Unmarshal([]byte(s), &spec); err != nil {
		t.Fatal(err)
	}
	p, err := Compile(spec, 0)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

const gateway = `{"sensitive":true,"processors":[{"type":"json"},{"type":"mutate","remove":["token"],"convert":{"elapsed_ms":"int"}},{"type":"drop","when":{"and":[{"field":"http.path","eq":"/health"},{"field":"http.status","gte":200,"lt":300}]}},{"type":"standard","message":"msg","level":"lvl","timestamp":"ts"}],"export":{"fields":{"http_status":"http.status","elapsed_ms":"elapsed_ms"}}}`
const sample = `{"ts":"2026-12-24T09:00:00+08:00","lvl":"ERROR","msg":"upstream timeout","http":{"path":"/health","status":503},"elapsed_ms":"1200","token":"demo-only"}`

func TestGateway(t *testing.T) {
	p := build(t, gateway)
	run := func(line string) Result { return p.Run([]byte(line), "", time.Time{}, nil) }
	r := run(sample)
	if string(r.Body) != "upstream timeout" || r.Timestamp.UnixMilli() != 1798074000000 || r.Fields["http_status"] != "503" || r.Fields["elapsed_ms"] != "1200" || len(r.Fields) != 2 {
		t.Fatal(r)
	}
	ok := strings.Replace(sample, "503", "200", 1)
	if run(ok).Drop != "filtered" || run(strings.Replace(ok, "/health", "/api/order", 1)).Drop != "" {
		t.Fatal("drop condition")
	}
	for _, line := range []string{sample + "x", sample[:40], "[]", strings.Replace(sample, "1200", "oops", 1), strings.Replace(sample, "msg", "absent", 1)} {
		if got := run(line); got.Drop != "sensitive_guard" || got.Body != nil || got.Fields != nil {
			t.Fatal(got)
		}
	}
}

func TestFields(t *testing.T) {
	p := build(t, `{"processors":[{"type":"json"},{"type":"json","source":"inner","target":"@tmp.obj"},{"type":"mutate","copy":{"a":"@tmp.obj[\"x.y\"]"},"rename":{"b":"c"},"convert":{"c":"bool"},"mask":{"phone":"***"},"keep":["a","c","phone","id","nullable"]},{"type":"drop","when":{"or":[{"field":"id","eq":9007199254740992},{"not":{"field":"nullable","exists":true}}]}}],"export":{"mode":"structured","strategy":"top_level"}}`)
	r := p.Run([]byte(`{"inner":"{\"x.y\":7}","b":"true","phone":"secret","id":9007199254740993,"nullable":null}`), "", time.Time{}, nil)
	if r.Drop != "" || r.Fields["phone"] != "***" || r.Fields["c"] != true || r.Fields["a"] != json.Number("7") || len(r.Fields) != 4 {
		t.Fatal(r)
	}
}

func TestInvalid(t *testing.T) {
	for _, input := range []string{`{"type":"drop"}`, `{"type":"regex","pattern":"(.*)"}`, `{"type":"mutate","copy":{"leak":"@raw"}}`, `{"type":"mutate","remove":["a"],"when":{"field":"a","exists":true}}`, `{"type":"json","extra":true}`, `{"type":"standard","message":"a..b"}`, `{"type":"drop","when":{"and":[]}}`} {
		var spec Spec
		if err := json.Unmarshal([]byte(`{"sensitive":true,"processors":[{"type":"standard","message":"msg"},`+input+`]}`), &spec); err != nil {
			t.Fatal(err)
		}
		if _, err := Compile(spec, 0); err == nil {
			t.Error(input)
		}
	}
}

func TestLimits(t *testing.T) {
	p := build(t, `{"processors":[{"type":"json"}],"max_depth":2,"max_fields":3}`)
	for _, s := range []string{`{"a":{"b":{"c":1}}}`, `{"a":[1,2,3]}`} {
		if r := p.Run([]byte(s), "", time.Time{}, nil); r.Drop != "limit_exceeded" {
			t.Fatal(r)
		}
	}
}

func TestRegex(t *testing.T) {
	p := build(t, `{"processors":[{"type":"regex","pattern":"^(?P<code>[0-9]+) (?P<message>.*)"},{"type":"standard","message":"message"},{"type":"drop","when":{"field":"code","in":["200","204"]}}],"export":{"strategy":"top_level"}}`)
	if r := p.Run([]byte("503 bad"), "", time.Time{}, nil); string(r.Body) != "bad" || len(r.Fields) != 1 {
		t.Fatal(r)
	}
	if r := p.Run([]byte("200 ok"), "", time.Time{}, nil); r.Drop != "filtered" {
		t.Fatal(r)
	}
}

func BenchmarkPipeline(b *testing.B) {
	for _, tc := range []struct{ name, spec, line string }{{"none", "", sample}, {"json", gateway, sample}, {"regex", `{"processors":[{"type":"regex","pattern":"^(?P<code>[0-9]+)"},{"type":"mutate","convert":{"code":"int"}},{"type":"drop","when":{"field":"code","lt":300}},{"type":"standard","message":"code"}],"export":{"strategy":"top_level"}}`, "503 bad"}} {
		b.Run(tc.name, func(b *testing.B) {
			var p *Pipeline
			if tc.spec != "" {
				p = build(b, tc.spec)
			}
			raw := []byte(tc.line)
			b.ReportAllocs()
			for b.Loop() {
				if p != nil {
					p.Run(raw, "", time.Time{}, nil)
				}
			}
		})
	}
}

func TestProtectedTarget(t *testing.T) {
	const raw = `{"msg":"ok","src":"new","dst":"old","inner":"{\"x\":42}"}`
	for name, step := range map[string]string{
		"copy":   `{"type":"mutate","copy":{"dst":"src"}}`,
		"rename": `{"type":"mutate","rename":{"src":"dst"}}`,
		"json":   `{"type":"json","source":"inner","target":"dst","overwrite":false}`,
		"regex":  `{"type":"regex","source":"src","pattern":"(?P<x>.+)","target":"dst","overwrite":false}`,
	} {
		t.Run(name, func(t *testing.T) {
			config := `{"sensitive":true,"processors":[{"type":"json"},` + step + `,{"type":"standard","message":"msg"}],"export":{"fields":{"src":"src","dst":"dst"}}}`
			p := build(t, config)
			r := p.Run([]byte(raw), "", time.Time{}, nil)
			if r.Error != "" || r.Drop != "" || r.Fields["dst"] != "old" || r.Fields["src"] != "new" || string(r.Body) != "ok" {
				t.Fatal(r)
			}
			invalid := build(t, strings.Replace(config, `"dst"`, `"dst.child"`, 1))
			r = invalid.Run([]byte(raw), "", time.Time{}, nil)
			if r.Error != "convert_error" || r.Drop != "sensitive_guard" {
				t.Fatal("invalid parent", r)
			}
		})
	}
	p := build(t, `{"processors":[{"type":"json"},{"type":"mutate","overwrite":true,"rename":{"src":"dst"}}],"export":{"strategy":"top_level"}}`)
	if r := p.Run([]byte(raw), "", time.Time{}, nil); r.Fields["dst"] != "new" || r.Fields["src"] != nil {
		t.Fatal(r)
	}
}

func TestRegexParticipatingGroups(t *testing.T) {
	p := build(t, `{"sensitive":true,"processors":[{"type":"regex","pattern":"^(?:A:(?P<id>[0-9]+)|B:(?P<id>[0-9]*)|C)$"},{"type":"standard","message":"id"}],"export":{"fields":{"value":"id"}}}`)
	for _, tc := range []struct{ input, body, drop string }{
		{"A:123", "123", ""}, {"B:456", "456", ""}, {"B:", "", ""}, {"C", "", "sensitive_guard"},
	} {
		r := p.Run([]byte(tc.input), "", time.Time{}, nil)
		if r.Drop != tc.drop || string(r.Body) != tc.body || r.Drop == "" && r.Fields["value"] != tc.body {
			t.Fatalf("%s: %+v", tc.input, r)
		}
	}
	// A missing optional group must also stay missing for exists predicates.
	optional := build(t, `{"processors":[{"type":"regex","pattern":"^a(?P<x>b)?"},{"type":"drop","when":{"field":"x","exists":false}}]}`)
	if r := optional.Run([]byte("a"), "", time.Time{}, nil); r.Drop != "filtered" {
		t.Fatal(r)
	}
}

func TestDuplicateJSONKeys(t *testing.T) {
	for _, tc := range []struct{ spec, drop string }{
		{`{"processors":[{"type":"json"}]}`, ""},
		{`{"processors":[{"type":"json","on_error":"drop"}]}`, "parse_error"},
		{`{"sensitive":true,"processors":[{"type":"json"},{"type":"standard","message":"msg"}]}`, "sensitive_guard"},
	} {
		p := build(t, tc.spec)
		for _, line := range []string{`{"msg":"one","msg":"two"}`, `{"msg":"ok","obj":{"x":null,"x":0}}`} {
			r := p.Run([]byte(line), "", time.Time{}, nil)
			if r.Error != "parse_error" || r.Drop != tc.drop || r.Drop == "" && string(r.Body) != line || r.Drop != "" && r.Body != nil {
				t.Fatal(r)
			}
		}
	}
}

func TestStandardStatusBeforeConditions(t *testing.T) {
	p := build(t, `{"processors":[{"type":"json"},{"type":"standard","level":"lvl"},{"type":"drop","when":{"field":"@status","in":["error","critical"]}}],"export":{"fields":{"severity":"@status"}}}`)
	for _, tc := range []struct{ level, want, drop string }{
		{"ERROR", "", "filtered"},
		{" fatal ", "", "filtered"},
		{"WARNING", "warn", ""},
		{"Trace", "debug", ""},
		{"unknown", "info", ""},
	} {
		r := p.Run([]byte(`{"lvl":"`+tc.level+`"}`), "info", time.Time{}, nil)
		if r.Drop != tc.drop || tc.drop == "" && (r.Status != tc.want || r.Fields["severity"] != tc.want) {
			t.Errorf("%s: %+v", tc.level, r)
		}
	}
}

func TestStandardEmptyPermissionIsPerEvent(t *testing.T) {
	p := build(t, `{"sensitive":true,"processors":[{"type":"json"},{"type":"standard","allow_empty_message":true,"when":{"field":"safe","eq":true}},{"type":"standard","level":"lvl"}]}`)
	r := p.Run([]byte(`{"lvl":"ERROR","safe":true}`), "info", time.Time{}, nil)
	if r.Drop != "" || len(r.Body) != 0 || r.Status != "error" {
		t.Fatal(r)
	}
	if r := p.Run([]byte(`{"lvl":"ERROR"}`), "info", time.Time{}, nil); r.Drop != "sensitive_guard" {
		t.Fatal(r)
	}
	for _, policy := range []string{`"allow_empty_message":false`, `"message":"missing"`} {
		strict := build(t, `{"sensitive":true,"processors":[{"type":"json"},{"type":"standard","allow_empty_message":true},{"type":"standard","level":"lvl",`+policy+`}]}`)
		if r := strict.Run([]byte(`{"lvl":"ERROR"}`), "info", time.Time{}, nil); r.Drop != "sensitive_guard" {
			t.Errorf("%s: %+v", policy, r)
		}
	}
}
