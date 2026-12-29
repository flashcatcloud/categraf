//go:build !no_logs

package pipeline

import (
	"fmt"
	"net/netip"
	"strings"
	"testing"
)

func TestGrokBuiltins(t *testing.T) {
	for name, input := range map[string]string{
		"IP": "2001:db8::1", "IPV4": "127.0.0.1", "IPV6": "::ffff:192.0.2.1",
		"PORT": "65535", "WORD": "get_id", "DATA": "abc def", "GREEDYDATA": "hello world",
		"URI": "https://example.org/path?q=test", "URIPATH": "/api/v1/users",
		"HTTPDATE": "24/Dec/2026:09:00:00 +0800", "TIMESTAMP_ISO8601": "2026-12-24T09:00:00.123+08:00",
		"NUMBER": "-1.50", "INT": "+001", "LOGLEVEL": "Warning",
	} {
		t.Run(name, func(t *testing.T) {
			p := compileSteps(t, Spec{"type": "grok", "pattern": "^%{" + name + ":value}$"})
			if r := parseLine(p, input); r.Fields["value"] != input {
				t.Fatal(r)
			}
		})
	}
	p := compileSteps(t, Spec{"type": "grok", "pattern": `^%{IP:addr}:%{PORT:port}$`})
	for _, addr := range []string{
		"::", "::1", "fe80::", "2001:db8::1", "1:2:3:4:5:6:7:8", "1:2:3:4:5:6:7::",
		"::ffff:192.0.2.128", "2001:db8::192.0.2.1", "1:2:3:4:5:6:192.0.2.1", "192.0.2.1",
		"256.1.2.3", "1:::2", "1:2:3:4:5:6:7:8:9", "1::2::3", "abcd", "1:2:3:4:5:6::192.0.2.1",
	} {
		_, err := netip.ParseAddr(addr)
		if r := parseLine(p, addr+":443"); r.Unmatched != (err != nil) || err == nil && r.Fields["addr"] != addr {
			t.Errorf("%s: %+v", addr, r)
		}
	}
	if r := parseLine(p, "127.0.0.1:65536"); !r.Unmatched {
		t.Fatal(r)
	}
}

func TestGrokCustomPatterns(t *testing.T) {
	step := Spec{
		"type": "grok", "source": "line", "target": "@tmp.result",
		"patterns":     map[string]string{"HEADER": `%{LOGLEVEL:lvl} %{SERVICE}`, "SERVICE": `api|web`},
		"pattern":      `^%{HEADER} (?:(?:id=%{INT:id}) )?%{DATA:msg} token=%{GREEDYDATA}$`,
		"on_unmatched": "drop",
	}
	p, err := Compile(Spec{"sensitive": true, "processors": []Spec{
		{"type": "json"}, step, {"type": "standard", "level": "@tmp.result.lvl", "message": "@tmp.result.msg"},
	}}, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{`{"line":"ERROR web id=1 request failed token=secret"}`, `{"line":"ERROR api request failed token=secret"}`} {
		if r := parseLine(p, line); r.Status != "error" || string(r.Body) != "request failed" || len(r.Fields) != 0 {
			t.Fatal(r)
		}
	}
	if r := parseLine(p, `{"line":"ERROR other token=secret"}`); r.Drop != "filtered" || r.Body != nil || r.Fields != nil {
		t.Fatal(r)
	}
	// A definition on one processor is not available on another.
	if _, err := Compile(Spec{"processors": []Spec{step, {"type": "grok", "pattern": "%{SERVICE:s}"}}}, 0); err == nil {
		t.Fatal("custom pattern leaked across steps")
	}
}

func TestGrokCompileErrors(t *testing.T) {
	for _, pattern := range []string{
		`%{WORD}`, `%{UNKNOWN:msg}`, `%{WORD:msg`, `%{WORD:}`, `%{:msg}`,
		`%{WORD:@raw}`, `%{WORD:@topic}`, `%{INT:count:int}`, `%{WORD:a.b}`,
		`%{INT:id} %{WORD:id}`, `(?P<name>.*)%{WORD:id}`, `\Q%{WORD:id}\E`,
		`(?<=abc)%{INT:n}`, `%{INT:n}\1`, `%{INT:n}(`,
	} {
		if _, err := grokDecoder(pattern, nil); err == nil {
			t.Errorf("accepted %q", pattern)
		}
	}
	for _, custom := range []map[string]string{
		{"WORD": "x"}, {"bad-key": "x"}, {"A": ""}, {"A": "%{MISSING}"}, {"A": "%{A}"},
		{"A": "%{B}", "B": "%{A}"}, {"A": `x)|(?:y`}, {"A": `(?=x)`}, {"A": "%{WORD:id} %{INT:id}"},
	} {
		if _, err := grokDecoder("%{INT:n}", custom); err == nil {
			t.Errorf("accepted %v", custom)
		}
	}
}

func TestGrokLimits(t *testing.T) {
	custom := make(map[string]string)
	for i := 0; i < 64; i++ {
		custom[fmt.Sprintf("M%d", i)] = "x"
	}
	if _, err := grokDecoder("%{M63:x}", custom); err != nil {
		t.Fatal(err)
	}
	custom["extra"] = "x"
	if _, err := grokDecoder("%{M63:x}", custom); err == nil {
		t.Fatal("accepted 65 definitions")
	}
	custom = map[string]string{"A": "%{B}", "B": "%{C}", "C": "%{INT}"}
	if _, err := grokDecoder("%{A:n}", custom); err != nil {
		t.Fatal(err)
	}
	custom["D"] = "%{A}"
	if _, err := grokDecoder("%{D:n}", custom); err == nil {
		t.Fatal("accepted depth 5")
	}
	custom = map[string]string{"BIG": strings.Repeat("a", 8192-len("(?P<x>)"))}
	if _, err := grokDecoder("%{BIG:x}", custom); err != nil {
		t.Fatal(err)
	}
	for _, pattern := range []string{"%{BIG:x}$", "%{BIG:x}%{BIG}"} {
		if _, err := grokDecoder(pattern, custom); err == nil || !strings.Contains(err.Error(), "8192") {
			t.Fatalf("expected expanded byte limit, got %v", err)
		}
	}
}
