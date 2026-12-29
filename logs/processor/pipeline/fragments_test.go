//go:build !no_logs

package pipeline

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func use(name string) Spec { return Spec{"type": "use", "fragment": name} }

func TestExpandFragments(t *testing.T) {
	fragments := map[string]Spec{
		"parse": {"sensitive": true, "processors": []Spec{{"type": "logfmt", "id": "parse"}, {"type": "mutate", "remove": []string{"token"}}}},
		"base":  {"processors": []Spec{use("parse"), {"type": "standard", "message": "msg"}}},
	}
	entry := Spec{"sensitive": true, "processors": []Spec{use("base"), use("base")}}
	p, err := CompileWithFragments(entry, fragments, 0)
	if err != nil {
		t.Fatal(err)
	}
	delete(fragments, "parse")
	var paths []string
	r := p.Run([]byte("msg=hello token=secret"), "", time.Time{}, func(i int, id, kind, result string, fields int) {
		paths = append(paths, p.StepPath(i))
	})
	if string(r.Body) != "hello" || len(r.Fields) != 0 || len(paths) != 6 || paths[0] == paths[3] || !strings.Contains(paths[0], "use(base)/step[0](id=)/use(parse)/step[0](id=parse)") {
		t.Fatal(r, paths)
	}
}

func TestFragmentPolicies(t *testing.T) {
	body := Spec{"type": "standard", "message": "msg"}
	cond := Spec{"field": "msg", "exists": true}
	for _, tc := range []struct {
		step      Spec
		sensitive bool
	}{
		{Spec{"type": "mutate", "when": cond, "remove": []string{"x"}}, true},
		{Spec{"type": "mutate", "when": cond, "mask": Spec{"x": "***"}}, true},
		{Spec{"type": "mutate", "copy": Spec{"x": "@raw"}}, true},
		{Spec{"type": "translate", "source": "@raw", "target": "k", "dictionary": Spec{"a": "b"}}, true},
		{Spec{"type": "sample", "mode": "hash", "rate": 1, "key_field": "@raw"}, true},
		{Spec{"type": "sample", "rate": 0.1, "when": Spec{"field": "@raw", "exists": true}}, true},
		{Spec{"type": "use", "fragment": "c", "when": cond}, false},
		{Spec{"type": "use", "fragment": "c", "on_error": "keep"}, false},
		{use("missing"), false},
	} {
		fragments := map[string]Spec{"a": {"processors": []Spec{use("b")}}, "b": {"processors": []Spec{tc.step}}, "c": {"processors": []Spec{body}}}
		_, err := CompileWithFragments(Spec{"sensitive": tc.sensitive, "processors": []Spec{use("a"), body}}, fragments, 0)
		if err == nil || !strings.Contains(err.Error(), "use(a)/step[0](id=)/use(b)") {
			t.Errorf("%v: %v", tc.step, err)
		}
	}
	fragments := map[string]Spec{"a": {"processors": []Spec{use("b")}}, "b": {"sensitive": true, "processors": []Spec{{"type": "json"}}}}
	for _, sensitive := range []bool{true, false} {
		// A plain entry cannot use b, a sensitive entry still needs a body.
		if _, err := CompileWithFragments(Spec{"sensitive": sensitive, "processors": []Spec{use("a")}}, fragments, 0); err == nil {
			t.Fatal("unsafe entry", sensitive)
		}
	}
	for _, key := range []string{"export", "keep_raw_content", "max_fields", "max_depth", "max_output_bytes", "dead_letter", "allowed_topics", "sensitive"} {
		fragments["b"] = Spec{"processors": []Spec{body}, key: 1}
		if _, err := CompileWithFragments(Spec{"processors": []Spec{use("a")}}, fragments, 0); err == nil {
			t.Fatal(key)
		}
	}
}

func TestFragmentExpansionLimits(t *testing.T) {
	fragments := map[string]Spec{"a": {"processors": []Spec{use("b")}}, "b": {"processors": []Spec{use("a")}}}
	compile := func(steps ...Spec) error {
		_, err := CompileWithFragments(Spec{"processors": steps}, fragments, 0)
		return err
	}
	if err := compile(use("a")); err == nil || !strings.Contains(err.Error(), "fragment.a -> fragment.b -> fragment.a") {
		t.Fatal(err)
	}
	step := Spec{"type": "logfmt"}
	for i := 1; i <= 9; i++ {
		name := fmt.Sprint(i)
		fragments[name] = Spec{"processors": []Spec{step}}
		step = use(name)
		if err := compile(step); (err != nil) != (i > 8) {
			t.Fatalf("depth %d: %v", i, err)
		}
	}
	steps := make([]Spec, 64)
	for i := range steps {
		steps[i] = use("1")
	}
	if err := compile(steps...); err != nil {
		t.Fatal(err)
	}
	if err := compile(append(steps, use("1"))...); err == nil {
		t.Fatal("accepted 65 steps")
	}
}
