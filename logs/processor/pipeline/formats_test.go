//go:build !no_logs

package pipeline

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func compileSteps(t testing.TB, steps ...Spec) *Pipeline {
	t.Helper()
	p, err := Compile(Spec{"processors": steps, "export": Spec{"strategy": "top_level"}}, 0)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func parseLine(p *Pipeline, input string) Result {
	return p.Run([]byte(input), "info", time.Time{}, nil)
}

func TestDelimitedRecords(t *testing.T) {
	for _, tc := range []struct {
		name  string
		step  Spec
		input string
		want  map[string]any
	}{
		{"logfmt", Spec{"type": "logfmt"}, `flag  n=0042 empty= msg="a=b \"quoted\" \u4e2d\n" http.path=/api`, Spec{"flag": "", "n": "0042", "empty": "", "msg": "a=b \"quoted\" 中\n", "http.path": "/api"}},
		{"kv", Spec{"type": "kv", "quote": `"`}, "skip  a=1\tb=\"two words\" c=x=y d=", Spec{"a": "1", "b": "two words", "c": "x=y", "d": ""}},
		{"kv custom", Spec{"type": "kv", "field_split": "||", "value_split": "=>", "quote": "'", "trim_key": " ", "trim_value": " "}, `|| a => 'x||y\'z' |||| b => 2 ||`, Spec{"a": "x||y'z", "b": "2"}},
		{"csv", Spec{"type": "csv", "columns": []string{"a", "b", "c"}}, `"a,b","quote""d",`, Spec{"a": "a,b", "b": `quote"d`, "c": ""}},
		{"csv padding", Spec{"type": "csv", "columns": []string{"a", "b", "c"}, "separator": ";", "trim_space": true, "on_column_mismatch": "pad_empty"}, ` a ; "b;c"`, Spec{"a": "a", "b": "b;c", "c": ""}},
		{"csv truncate", Spec{"type": "csv", "columns": []string{"a", "b"}, "on_column_mismatch": "truncate"}, `0,01,2`, Spec{"a": "0", "b": "01"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := parseLine(compileSteps(t, tc.step), tc.input)
			if r.Drop != "" || r.Error != "" || r.Unmatched || !reflect.DeepEqual(r.Fields, map[string]any(tc.want)) {
				t.Fatalf("%+v", r)
			}
		})
	}
	long := strings.Repeat("x", 80<<10)
	r := parseLine(compileSteps(t, Spec{"type": "logfmt"}), "msg="+long+" n=1")
	if r.Fields["msg"] != long || r.Fields["n"] != "1" {
		t.Fatal("logfmt truncated a long record")
	}
}

func FuzzLogfmtQuotedValue(f *testing.F) {
	for _, value := range []string{"", "one two", "中文\n\t\x00", `\" key=other x="`, `\\`} {
		f.Add(value)
	}
	p := compileSteps(f, Spec{"type": "logfmt"})
	f.Fuzz(func(t *testing.T, value string) {
		if !utf8.ValidString(value) {
			t.Skip()
		}
		quoted, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		r := parseLine(p, "a="+string(quoted)+" b=end")
		if r.Error != "" || len(r.Fields) != 2 || r.Fields["a"] != value || r.Fields["b"] != "end" {
			t.Fatalf("failed to round-trip %q: %+v", value, r)
		}
	})
}

func TestMalformedRecordsAreAtomic(t *testing.T) {
	for _, tc := range []struct {
		step  Spec
		input string
	}{
		{Spec{"type": "logfmt"}, `msg=ok msg=second`},
		{Spec{"type": "logfmt"}, `msg=ok bad="\q"`},
		{Spec{"type": "logfmt"}, "msg=\"a\tb\""},
		{Spec{"type": "logfmt"}, "msg=\"a\tb\\\"c\""},
		{Spec{"type": "logfmt"}, "msg=\"a\x00b\""},
		{Spec{"type": "logfmt"}, `msg=ok bad="abc`},
		{Spec{"type": "logfmt"}, `msg=ok bad="ok"x`},
		{Spec{"type": "logfmt"}, `msg=ok =value`},
		{Spec{"type": "logfmt"}, `msg=ok bad=a=b`},
		{Spec{"type": "kv", "field_split": ",", "trim_key": " "}, `msg=ok, msg =again`},
		{Spec{"type": "kv", "quote": "'"}, `msg=ok x='open`},
		{Spec{"type": "csv", "columns": []string{"msg", "b"}}, `one`},
		{Spec{"type": "csv", "columns": []string{"msg"}}, `"one"oops`},
		{Spec{"type": "csv", "columns": []string{"msg"}}, "ok\nsecond"},
		{Spec{"type": "csv", "columns": []string{"msg"}}, "\"multi\nline\""},
		{Spec{"type": "csv", "columns": []string{"msg"}, "on_column_mismatch": "pad_empty"}, `a,b`},
		{Spec{"type": "csv", "columns": []string{"msg", "b"}, "on_column_mismatch": "truncate"}, `one`},
	} {
		t.Run(fmt.Sprint(tc.step["type"]), func(t *testing.T) {
			r := parseLine(compileSteps(t, tc.step), tc.input)
			if r.Error != "parse_error" || r.Drop != "" || len(r.Fields) > 0 || string(r.Body) != tc.input {
				t.Fatalf("keep: %+v", r)
			}
			tc.step["on_error"] = "drop"
			if r := parseLine(compileSteps(t, tc.step), tc.input); r.Drop != "parse_error" {
				t.Fatal(r)
			}
			tc.step["on_error"] = "keep"
			p, err := Compile(Spec{"sensitive": true, "processors": []Spec{tc.step, {"type": "standard", "message": "msg", "allow_empty_message": true}}}, 0)
			if err != nil {
				t.Fatal(err)
			}
			r = parseLine(p, tc.input)
			if r.Drop != "sensitive_guard" || r.Error != "parse_error" || r.Body != nil || r.Fields != nil {
				t.Fatal("sensitive parse failure did not fail closed")
			}
		})
	}
}

func TestDissect(t *testing.T) {
	p := build(t, `{"processors":[{"type":"dissect","pattern":"L %{ts} %{+ts} %{+ts/T} %{level->} %{} %{http.code} %{@tmp.body} END","target":"parsed"},{"type":"standard","message":"@tmp.body","level":"parsed.level"}],"export":{"fields":{"when":"parsed.ts","code":"parsed.http.code"}}}`)
	r := parseLine(p, "L Jan 01 12:34 ERROR    ignore 500 timeout END")
	if r.Error != "" || r.Status != "error" || r.Fields["when"] != "Jan 01T12:34" || r.Fields["code"] != "500" || string(r.Body) != "timeout" {
		t.Fatal(r)
	}
	p = compileSteps(t, Spec{"type": "dissect", "pattern": `%{["literal.key"]}:%{zero}:%{tail}`})
	r = parseLine(p, "value::end")
	if r.Fields["literal.key"] != "value" || r.Fields["zero"] != "" || r.Fields["tail"] != "end" {
		t.Fatal(r)
	}
	p = compileSteps(t, Spec{"type": "mutate", "set": Spec{"x": 1}}, Spec{"type": "dissect", "pattern": "%{first} %{x.child}"})
	r = parseLine(p, "one two")
	if r.Error != "convert_error" || r.Fields["first"] != nil {
		t.Fatal(r)
	}
}

func TestFormatUnmatched(t *testing.T) {
	for _, step := range []Spec{
		{"type": "grok", "pattern": `^%{INT:n}$`}, {"type": "kv"}, {"type": "dissect", "pattern": "%{a} %{b}!"}, {"type": "preset", "name": "nginx_error"},
	} {
		r := parseLine(compileSteps(t, step), "bad line")
		if !r.Unmatched || r.Error != "" || r.Drop != "" || len(r.Fields) != 0 {
			t.Fatal(r)
		}
		step["on_unmatched"] = "drop"
		if r := parseLine(compileSteps(t, step), "bad line"); r.Drop != "filtered" {
			t.Fatal(r)
		}
		step["source"] = "absent"
		if r := parseLine(compileSteps(t, step), ""); r.Drop != "filtered" {
			t.Fatal(r)
		}
	}
}

func TestPresets(t *testing.T) {
	for _, tc := range []struct {
		name, input string
		want        Spec
	}{
		{"nginx_combined", `127.0.0.1 - frank [24/Dec/2026:09:00:00 +0800] "GET /a HTTP/1.1" 503 42 "-" "example \"browser\""`, Spec{"client_ip": "127.0.0.1", "request": "GET /a HTTP/1.1", "bytes": "42", "user_agent": `example \"browser\"`, "http_status": "503"}},
		{"nginx_error", `2026/12/24 09:00:00 [error] 123#456: *7 upstream timeout`, Spec{"pid": "123", "tid": "456", "connection": "7", "msg": "upstream timeout", "level": "error"}},
		{"syslog_rfc3164", `<34>Oct  7 22:14:15 host sshd[123]: session opened`, Spec{"priority": "34", "hostname": "host", "app": "sshd", "pid": "123", "msg": "session opened"}},
		{"syslog_rfc3164", `Oct  7 22:14:15 host sshd[123]: session opened`, Spec{"priority": nil, "pid": "123", "msg": "session opened"}},
		{"syslog_rfc5424", `<165>1 2026-12-24T09:00:00Z host app 33 ID47 [a x="a\]b"][b y="123"] hello world`, Spec{"procid": "33", "msgid": "ID47", "structured_data": `[a x="a\]b"][b y="123"]`, "msg": "hello world"}},
		{"syslog_rfc5424", `<165>1 - - - - - -`, Spec{"structured_data": "-", "msg": nil}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := compileSteps(t, Spec{"type": "preset", "name": tc.name}, Spec{"type": "mutate", "rename": Spec{"status": "http_status"}})
			r := parseLine(p, tc.input)
			if r.Unmatched || r.Error != "" {
				t.Fatal(r)
			}
			for k, want := range tc.want {
				if r.Fields[k] != want {
					t.Errorf("%s: want %v, got %v", k, want, r.Fields)
				}
			}
			if r := parseLine(p, "invalid"); !r.Unmatched || len(r.Fields) != 0 {
				t.Fatal(r)
			}
		})
	}
}

func TestFormatCompileErrors(t *testing.T) {
	for _, step := range []Spec{
		{"type": "kv", "field_split": ""}, {"type": "kv", "value_split": ""}, {"type": "kv", "field_split": "=", "value_split": "=>"}, {"type": "kv", "quote": "ab"}, {"type": "kv", "quote": "'", "field_split": "'"},
		{"type": "csv"}, {"type": "csv", "columns": []string{}}, {"type": "csv", "columns": []string{"a", "a"}}, {"type": "csv", "columns": []string{" "}}, {"type": "csv", "columns": []string{"@raw"}},
		{"type": "csv", "columns": []string{"x"}, "on_column_mismatch": "ignore"},
		{"type": "csv", "columns": []string{"x"}, "separator": "\n"}, {"type": "csv", "columns": []string{"x"}, "separator": "::"}, {"type": "csv", "columns": []string{"x"}, "separator": "，"},
		{"type": "dissect", "pattern": "literal"}, {"type": "dissect", "pattern": "%{a}%{b}"}, {"type": "dissect", "pattern": "%{bad..path}"}, {"type": "dissect", "pattern": "%{unfinished"}, {"type": "dissect", "pattern": "%{a} %{a}"}, {"type": "dissect", "pattern": "%{a} %{a.b}"}, {"type": "dissect", "pattern": "%{a.b} %{a}"}, {"type": "dissect", "pattern": "%{@raw}"}, {"type": "dissect", "pattern": "%{@body}"}, {"type": "dissect", "pattern": "%{@topic}"}, {"type": "dissect", "pattern": "%{a} %{@tmp.x.b}", "target": "@tmp.x"},
		{"type": "logfmt", "target": "@raw"}, {"type": "kv", "target": "@topic"}, {"type": "preset", "name": "unknown"}, {"type": "preset", "name": "nginx_combined", "pattern": "bad"}, {"type": "kv", "on_unmatched": "skip"}, {"type": "logfmt", "trim_key": " "}, {"type": "grok"},
		{"type": "logfmt", "on_unmatched": "drop"}, {"type": "csv", "columns": []string{"msg"}, "on_unmatched": "drop"},
	} {
		step["id"] = "bad-step"
		if _, err := Compile(Spec{"processors": []Spec{step}}, 0); err == nil || !strings.Contains(err.Error(), "step[0](id=bad-step)") {
			t.Errorf("%v: %v", step, err)
		}
	}
}

func TestFormatPolicies(t *testing.T) {
	for _, tc := range []struct {
		step Spec
		line string
	}{
		{Spec{"type": "csv", "columns": []string{"a", "b"}}, "1,2"},
		{Spec{"type": "kv"}, "a=1 b=2"},
		{Spec{"type": "logfmt"}, "a=1 b=2"},
		{Spec{"type": "dissect", "pattern": "%{a} %{b}"}, "1 2"},
		{Spec{"type": "grok", "pattern": `^%{INT:a} %{INT:b}$`}, "1 2"},
		{Spec{"type": "preset", "name": "nginx_error"}, "2026/01/01 01:01:01 [warn] 1#2: test"},
	} {
		t.Run(tc.step["type"].(string), func(t *testing.T) {
			tc.step["target"] = "obj"
			tc.step["overwrite"] = false
			p := compileSteps(t, Spec{"type": "mutate", "set": Spec{"obj": "protected"}}, tc.step)
			if r := parseLine(p, tc.line); r.Error != "" || r.Fields["obj"] != "protected" {
				t.Fatal(r)
			}
			tc.step["target"] = "obj.child"
			p = compileSteps(t, Spec{"type": "mutate", "set": Spec{"obj": "protected"}}, tc.step)
			if r := parseLine(p, tc.line); r.Error != "convert_error" || r.Fields["obj"] != "protected" {
				t.Fatal(r)
			}
			tc.step["target"] = "@tmp.x"
			for _, limit := range []string{"max_fields", "max_depth"} {
				p, err := Compile(Spec{"sensitive": true, limit: 1, "processors": []Spec{tc.step, {"type": "standard", "allow_empty_message": true}}}, 0)
				if err != nil {
					t.Fatal(err)
				}
				if r := parseLine(p, tc.line); r.Drop != "sensitive_guard" || r.Error != "limit_exceeded" {
					t.Fatal(limit, r)
				}
			}
			tc.step["when"] = Spec{"field": "absent", "exists": true}
			if r := parseLine(compileSteps(t, tc.step), tc.line); !r.Unmatched || r.Error != "" {
				t.Fatal(r)
			}
		})
	}
}

func BenchmarkFormats(b *testing.B) {
	const access = `127.0.0.1 - - [24/Dec/2026:09:00:00 +0800] "GET /api HTTP/1.1" 503 12 123.5`
	for _, tc := range []struct {
		step            Spec
		line, key, want string
	}{
		{Spec{"type": "dissect", "pattern": `%{client_ip} - - [%{ts}] "%{method} %{path} %{proto}" %{status} %{bytes} %{elapsed_ms}`}, access, "path", "/api"},
		{Spec{"type": "regex", "pattern": `^(?P<client_ip>\S+) - - \[(?P<ts>[^\]]+)\] "(?P<method>\S+) (?P<path>\S+) (?P<proto>[^"]+)" (?P<status>\d+) (?P<bytes>\d+) (?P<elapsed_ms>[\d.]+)$`}, access, "path", "/api"},
		{Spec{"type": "grok", "pattern": `^%{IPV4:client_ip} - - \[%{HTTPDATE:ts}\] "%{WORD:method} %{URIPATH:path} %{DATA:proto}" %{INT:status} %{INT:bytes} %{NUMBER:elapsed_ms}$`}, access, "path", "/api"},
		{Spec{"type": "logfmt"}, `ts=123 level=INFO msg="hello world" service=web flag`, "msg", "hello world"},
		{Spec{"type": "kv", "quote": `"`}, `ts=123 level=INFO msg="hello world" service=web flag`, "msg", "hello world"},
		{Spec{"type": "csv", "columns": []string{"ts", "level", "msg", "service"}}, `123,INFO,"hello, world",web`, "msg", "hello, world"},
		{Spec{"type": "preset", "name": "syslog_rfc3164"}, `<34>Oct  7 22:14:15 host sshd[123]: session opened`, "msg", "session opened"},
	} {
		b.Run(tc.step["type"].(string), func(b *testing.B) {
			p := compileSteps(b, tc.step)
			raw := []byte(tc.line)
			if r := parseLine(p, tc.line); r.Fields[tc.key] != tc.want {
				b.Fatal(r)
			}
			b.ReportAllocs()
			b.SetBytes(int64(len(raw)))
			for b.Loop() {
				p.Run(raw, "info", time.Time{}, nil)
			}
		})
	}
}
