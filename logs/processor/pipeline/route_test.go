//go:build !no_logs

package pipeline

import (
	"strings"
	"testing"
)

func TestRouteOrderAndDefault(t *testing.T) {
	p := build(t, `{"allowed_topics":["error","all","all"],"processors":[
		{"type":"json"},
		{"type":"route","when":{"field":"enabled","eq":true},"rules":[
		  {"when":{"field":"code","gte":500},"topic":"error"},
		  {"when":{"field":"code","gte":100},"topic":"all"}]},
		{"type":"mutate","set":{"topic":"forged","msg_key":"forged"}}],
		"export":{"strategy":"top_level"}}`)
	for line, want := range map[string]string{
		`{"enabled":true,"code":500,"topic":"bad","@topic":"bad"}`: "error",
		`{"enabled":true,"code":200}`:                              "all",
		`{"enabled":true,"code":0}`:                                "",
		`{"enabled":false,"code":500}`:                             "",
	} {
		r := parseLine(p, line)
		if r.Drop != "" || r.TargetTopic() != want || r.Fields["topic"] != nil || r.Fields["msg_key"] != nil {
			t.Fatal(line, r)
		}
	}
}

func TestRoutingValidation(t *testing.T) {
	rule := Spec{"when": Spec{"field": "code", "eq": 500}, "topic": "error"}
	route := Spec{"type": "route", "rules": []Spec{rule}}
	fragments := map[string]Spec{"r": {"processors": []Spec{route}}}
	for _, step := range []Spec{
		{"type": "route", "rules": []Spec{}},
		{"type": "route", "rules": []Spec{{"topic": "error"}}},
		{"type": "route", "rules": []Spec{{"when": rule["when"], "topic": "bad"}}},
		{"type": "route", "rules": []Spec{{"when": rule["when"], "topic": "error", "extra": 1}}},
		{"type": "route", "rules": []Spec{rule}, "on_error": "keep"},
		{"type": "translate", "source": "k", "target": "@topic", "dictionary": Spec{"x": "y"}},
		{"type": "dissect", "pattern": "%{@topic}"},
		{"type": "mutate", "set": Spec{"@topic": "error"}},
	} {
		if _, err := Compile(Spec{"processors": []Spec{step}, "allowed_topics": []string{"error"}}, 0); err == nil {
			t.Error(step)
		}
	}
	for _, spec := range []Spec{
		{"processors": []Spec{route}},
		{"processors": []Spec{use("r"), route}, "allowed_topics": []string{"error"}},
		{"sensitive": true, "processors": []Spec{{"type": "route", "rules": []Spec{{"when": Spec{"field": "@raw", "exists": true}, "topic": "error"}}}, {"type": "standard", "message": "msg"}}, "allowed_topics": []string{"error"}},
		{"processors": []Spec{{"type": "json"}}, "export": Spec{"fields": Spec{"topic": "a"}}},
		{"processors": []Spec{{"type": "json"}}, "export": Spec{"fields": Spec{"msg_key": "a"}}},
	} {
		if _, err := CompileWithFragments(spec, fragments, 0); err == nil {
			t.Error(spec)
		}
	}
	for _, topics := range []any{nil, []string{}, []string{""}, []string{" "}, []string{"error", ""}, "error", []int{1}} {
		if _, err := Compile(Spec{"processors": []Spec{{"type": "json"}}, "allowed_topics": topics}, 0); err == nil {
			t.Error(topics)
		}
	}
	for _, dlq := range []any{
		nil, Spec{}, Spec{"enable": true}, Spec{"enable": true, "topic": "bad"},
		Spec{"enable": true, "topic": "error", "mode": "raw"}, Spec{"enable": true, "topic": "error", "extra": true},
		Spec{"enable": true, "topic": "error", "include_errors": []string{"filtered"}},
		Spec{"enable": true, "topic": "error", "include_errors": []string{}},
	} {
		if _, err := Compile(Spec{"processors": []Spec{{"type": "json"}}, "allowed_topics": []string{"error"}, "dead_letter": dlq}, 0); err == nil {
			t.Error(dlq)
		}
	}
}

func TestDeadLetterRootCause(t *testing.T) {
	p, err := CompileWithFragments(Spec{"allowed_topics": []string{"dlq"}, "sensitive": true, "dead_letter": Spec{"enable": true, "topic": "dlq"}, "processors": []Spec{use("parse"), {"type": "standard", "message": "msg"}}}, map[string]Spec{"parse": {"processors": []Spec{{"type": "json", "id": "read"}}}}, 0)
	if err != nil {
		t.Fatal(err)
	}
	r := parseLine(p, "invalid")
	if r.Drop != "sensitive_guard" || r.Error != "parse_error" || !strings.HasSuffix(r.ErrorPath, "use(parse)/step[0](id=read)") || p.DeadLetterTopic(r.Error) != "dlq" {
		t.Fatal(r)
	}
	r = parseLine(p, "{}")
	if r.Error != "missing_safe_body" || r.Drop != "sensitive_guard" || !strings.Contains(r.ErrorPath, "step[1]") || p.DeadLetterTopic(r.Error) != "" {
		t.Fatal(r)
	}
}

func BenchmarkTopicRouting(b *testing.B) {
	for name, rules := range map[string]string{
		"baseline": "",
		"route":    `,{"type":"route","rules":[{"when":{"field":"lvl","eq":"ERROR"},"topic":"alerts"}]}`,
	} {
		b.Run(name, func(b *testing.B) {
			p := build(b, `{"allowed_topics":["alerts"],"processors":[{"type":"logfmt"}`+rules+`]}`)
			const raw = "lvl=ERROR msg=failed"
			b.SetBytes(int64(len(raw)))
			b.ReportAllocs()
			for b.Loop() {
				parseLine(p, raw)
			}
		})
	}
}
