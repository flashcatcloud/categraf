//go:build !no_logs

package preview

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
)

func TestDocumentedExamples(t *testing.T) {
	data, err := os.ReadFile("../../docs/issue-1562-log-processors-plan.md")
	if err != nil {
		t.Fatal(err)
	}
	blocks := regexp.MustCompile("(?s)```toml\\s+(\\[logs\\.pipelines\\..*?)```").FindAllSubmatch(data, -1)
	if len(blocks) < 3 {
		t.Fatal("missing examples")
	}
	dir := t.TempDir()
	var config strings.Builder
	fmt.Fprintf(&config, "[logs]\nsend_type=\"http\"\nrun_path=%q\n", dir)
	for _, b := range blocks {
		config.Write(b[1])
		config.WriteString("\n")
	}
	if err := os.WriteFile(filepath.Join(dir, "logs.toml"), []byte(config.String()), 0600); err != nil {
		t.Fatal(err)
	}
	const gateway = `{"ts":"2026-12-24T09:00:00+08:00","lvl":"ERROR","msg":"upstream timeout","http":{"path":"/health","status":503},"elapsed_ms":"1200","token":"SECRET"}`
	for _, tc := range []struct{ selector, line, key, want string }{
		{"--item 0", gateway, "message", "upstream timeout"},
		{"--pipeline gateway_json", gateway, "http_status", "503"},
		{"--pipeline gateway_json", strings.Replace(gateway, "503", "200", 1), "", ""},
		{"--pipeline gateway_json", `{"token":"SECRET"`, "", ""},
		{"--pipeline nested_json", `{"payload":"{\"service.name\":\"svc\",\"msg\":\"hello\"}","phone":"SECRET"}`, "phone", "***"},
		{"--pipeline nested_json", `{"payload":"{}","phone":"SECRET"}`, "", ""},
		{"--pipeline nginx_access", `127.0.0.1 - - [24/Dec/2026:09:00:00 +0800] "GET /api HTTP/1.1" 503 12 123.5`, "elapsed_ms", "123.5"},
	} {
		var out, diag bytes.Buffer
		args := append([]string{"test", "--configs", dir, "--verbose", "--sample", "-"}, strings.Fields(tc.selector)...)
		code := Run(args, strings.NewReader(tc.line), &out, &diag)
		if code != 0 || !strings.Contains(diag.String(), "step[0]") || strings.Contains(out.String()+diag.String(), "SECRET") {
			t.Fatalf("%s: code %d, trace %q", tc.selector, code, diag.String())
		}
		if tc.key == "" {
			if out.Len() != 0 {
				t.Fatal("drop emitted payload")
			}
			continue
		}
		var got map[string]any
		if err := json.Unmarshal(out.Bytes(), &got); err != nil || got[tc.key] != tc.want {
			t.Fatal(err, got)
		}
		if tc.line == gateway && (got["timestamp"] != float64(1798074000000) || got["status"] != "error" || got["elapsed_ms"] != "1200") {
			t.Fatal(got)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "registry.json")); !os.IsNotExist(err) {
		t.Fatal("registry touched")
	}
}

func TestPreviewRulesAndValidation(t *testing.T) {
	dir := t.TempDir()
	const conf = `[logs]
send_type="http"
[[logs.items]]
type="file"
path="a"
[[logs.items.log_processing_rules]]
type="mask_sequences"
name="mask"
pattern="SECRET"
replace_placeholder="safe"
[[logs.items.processors]]
type="json"
[[logs.items.processors]]
type="standard"
message="msg"`
	for _, bad := range []bool{false, true} {
		s := conf
		if bad {
			s += "\nunknown=true"
		}
		if err := os.WriteFile(filepath.Join(dir, "logs.toml"), []byte(s), 0600); err != nil {
			t.Fatal(err)
		}
		var out, diag bytes.Buffer
		code := Run([]string{"test", "--configs", dir, "--item", "0"}, strings.NewReader(`{"msg":"SECRET"}`), &out, &diag)
		if bad {
			if code == 0 || out.Len() > 0 || !strings.Contains(diag.String(), "step[1]") {
				t.Fatal(code, diag.String())
			}
		} else if code != 0 || !strings.Contains(out.String(), `"message":"safe"`) {
			t.Fatal(code, diag.String())
		}
	}
}

type brokenWriter struct{}

func (brokenWriter) Write([]byte) (int, error) { return 0, os.ErrClosed }

func TestVerboseOutputFailure(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "logs.toml"), []byte(`[logs]
send_type="http"
[[logs.pipelines.test.processors]]
type="json"`), 0600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	code := Run([]string{"test", "--configs", dir, "--pipeline", "test", "--verbose"}, strings.NewReader("{}"), &out, brokenWriter{})
	if code == 0 || out.Len() != 0 {
		t.Fatal("expected a preview error when trace cannot be written")
	}
}

func TestFormatExamples(t *testing.T) {
	data, err := os.ReadFile("../README.md")
	if err != nil {
		t.Fatal(err)
	}
	block := regexp.MustCompile("(?s)```toml\\s+(\\[logs\\.pipelines\\.app_logfmt\\].*?)```").FindSubmatch(data)
	if block == nil {
		t.Fatal("missing format examples")
	}
	dir := t.TempDir()
	config := append([]byte("[logs]\nsend_type='http'\n"), block[1]...)
	if err := os.WriteFile(filepath.Join(dir, "logs.toml"), config, 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, input, want string }{
		{"app_logfmt", `lvl=ERROR msg="order failed" token=SECRET`, "order failed"},
		{"app_logfmt", `msg="first" token=SECRET msg=second`, ""},
		{"audit_csv", `2026-12-24T09:00:00Z,web,"action=""open file"" token=SECRET"`, "open file"},
		{"audit_csv", `2026-12-24T09:00:00Z,web,action=ok action=SECRET`, ""},
		{"access_dissect", `127.0.0.1 - - [24/Dec/2026:09:00:00 +0800] "GET /api HTTP/1.1" 503 12`, "/api"},
		{"access_dissect", "SECRET", ""},
		{"web_error", "2026/12/24 09:00:00 [error] 123#456: *7 upstream timeout", "upstream timeout"},
		{"web_error", "SECRET", ""},
		{"app_grok", "ERROR api request failed token=SECRET", "request failed"},
		{"app_grok", "ERROR other request failed token=SECRET", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out, diag bytes.Buffer
			code := Run([]string{"test", "--configs", dir, "--pipeline", tc.name, "--verbose"}, strings.NewReader(tc.input), &out, &diag)
			if code != 0 || !strings.Contains(diag.String(), "step[0]") || strings.Contains(out.String()+diag.String(), "SECRET") {
				t.Fatalf("code=%d trace=%s", code, diag.String())
			}
			if tc.want == "" {
				if out.Len() > 0 {
					t.Fatal("invalid input emitted data")
				}
				return
			}
			var got map[string]any
			if err := json.Unmarshal(out.Bytes(), &got); err != nil || got["message"] != tc.want {
				t.Fatal(got, err)
			}
			if tc.name == "app_grok" && (got["service"] != "api" || got["status"] != "error") {
				t.Fatal(got)
			}
			if tc.name == "access_dissect" && (got["http_status"] != "503" || got["method"] != "GET" || got["timestamp"] != float64(1798074000000)) {
				t.Fatal(got)
			}
		})
	}
}

func TestFragmentExamples(t *testing.T) {
	data, err := os.ReadFile("../README.md")
	if err != nil {
		t.Fatal(err)
	}
	block := regexp.MustCompile("(?s)```toml\\s+(\\[logs\\.fragments\\.app_fields\\].*?)```").FindSubmatch(data)
	if block == nil {
		t.Fatal("missing fragment examples")
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "logs.toml"), append([]byte("[logs]\nsend_type='http'\n"), block[1]...), 0600); err != nil {
		t.Fatal(err)
	}
	input := "lvl=INFO request=42 method=GET msg=ok token=SECRET\nlvl=INFO request=1 method=GET msg=discard token=SECRET\nlvl=ERROR request=1 method=POST msg=fail token=SECRET\n"
	for _, selector := range [][]string{{"--pipeline", "app_requests"}, {"--item", "0"}, {"--pipeline", "app_fields"}} {
		var out, diag bytes.Buffer
		code := Run(append([]string{"test", "--configs", dir, "--verbose"}, selector...), strings.NewReader(input), &out, &diag)
		if strings.Contains(out.String()+diag.String(), "SECRET") {
			t.Fatal("leaked sensitive data")
		}
		if selector[1] == "app_fields" {
			if code == 0 || out.Len() != 0 || !strings.Contains(diag.String(), "fragment.app_fields") {
				t.Fatal(code, diag.String())
			}
			continue
		}
		if code != 0 || !strings.Contains(diag.String(), "use(app_fields)/step[0](id=parse)") || !strings.Contains(diag.String(), "result=sampled dropped=true") || strings.Count(out.String(), "\n") != 2 {
			t.Fatal(code, out.String(), diag.String())
		}
		d := json.NewDecoder(&out)
		for _, want := range [][2]string{{"ok", "read"}, {"fail", "write"}} {
			var event map[string]any
			if err := d.Decode(&event); err != nil || event["message"] != want[0] || event["action"] != want[1] {
				t.Fatal(event, err)
			}
		}
	}
}

func TestRouteAndDeadLetterPreview(t *testing.T) {
	var configText strings.Builder
	for _, doc := range []struct{ file, entry string }{
		{"../README.md", "logs.pipelines.app_routing"},
		{"../../docs/issue-1562-log-processors-p1-plan.md", "logs.pipelines.nginx_dissect"},
		{"../../docs/issue-1562-log-processors-p1-plan.md", "logs.fragments.base_logfmt"},
	} {
		data, err := os.ReadFile(doc.file)
		if err != nil {
			t.Fatal(err)
		}
		block := regexp.MustCompile("(?s)```toml\\s+(\\[" + regexp.QuoteMeta(doc.entry) + "\\].*?)```").FindSubmatch(data)
		if block == nil {
			t.Fatal(doc.entry)
		}
		configText.Write(block[1])
		configText.WriteByte('\n')
	}
	for _, mode := range []string{"http", "kafka"} {
		dir := t.TempDir()
		conf := "[logs]\nsend_type='" + mode + "'\ntopic='cluster'\napi_key='SECRET'\n" + configText.String()
		if err := os.WriteFile(filepath.Join(dir, "logs.toml"), []byte(conf), 0600); err != nil {
			t.Fatal(err)
		}
		for _, tc := range []struct{ selector, line, topic, kind string }{
			{"--item 0", `{"msg":"ok","token":"SECRET"}`, "app", ""},
			{"--pipeline app_routing", `{"msg":"ok","token":"SECRET"}`, "cluster", ""},
			{"--pipeline app_routing", `{"msg":"failed","lvl":"ERROR","token":"SECRET"}`, "app-alerts", ""},
			{"--pipeline app_routing", "SECRET", "app-dlq", "parse_error"},
			{"--pipeline payment_logfmt", "msg=one msg=two token=SECRET", "payment-dlq", "parse_error"},
			{"--pipeline nginx_dissect", `127.0.0.1 - - [24/Dec/2026:09:00:00 +0800] "GET /api HTTP/1.1" 503 12 123.5`, "nginx-error", ""},
		} {
			var out, diag bytes.Buffer
			args := append([]string{"test", "--configs", dir, "--verbose"}, strings.Fields(tc.selector)...)
			code := Run(args, strings.NewReader(tc.line), &out, &diag)
			if code != 0 || strings.Contains(out.String()+diag.String(), "SECRET") {
				t.Fatalf("%s %s code=%d trace=%q", mode, tc.selector, code, diag.String())
			}
			var record map[string]any
			if err := json.Unmarshal(out.Bytes(), &record); err != nil || record["topic"] != tc.topic || (record["msg_key"] != nil) != (mode == "kafka") {
				t.Fatal(err, record)
			}
			if tc.kind != "" && (record["dlq_error_kind"] != tc.kind || record["message"] != "" || !strings.Contains(diag.String(), "dlq=true")) {
				t.Fatal(record, diag.String())
			}
			if tc.topic == "payment-dlq" && !strings.Contains(fmt.Sprint(record["dlq_step_path"]), "use(base_logfmt)/step[0](id=parse)") {
				t.Fatal(record)
			}
		}
	}
}

func TestSpoolPreviewNoIO(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("spool platform")
	}
	dir := t.TempDir()
	run := filepath.Join(dir, "absent")
	conf := fmt.Sprintf(`[logs]
enable=true
run_path=%q
send_type="kafka"
send_to="invalid.example:9092"
batch_max_concurrence=1
topic="events"
[logs.pipelines.app]
allowed_topics=["events"]
processors=[{type="json"}]
delivery={events=["main"]}
[[logs.items]]
type="file"
path="/absent.log"
pipeline="app"
name="app"
[logs.spool]
enable=true
max_bytes=8388608
sources={app="v1"}
targets={main="primary/service"}
`, run)
	for _, bad := range []bool{false, true} {
		if bad {
			conf += "batch_record=12\n"
		}
		if err := os.WriteFile(filepath.Join(dir, "logs.toml"), []byte(conf), 0600); err != nil {
			t.Fatal(err)
		}
		var out, diag bytes.Buffer
		code := Run([]string{"test", "--configs", dir, "--item", "0", "--verbose"}, strings.NewReader("{}\n"), &out, &diag)
		if (code != 0) != bad || strings.Contains(diag.String(), "primary/service") {
			t.Fatal(code, diag.String())
		}
		if _, err := os.Stat(run); !os.IsNotExist(err) {
			t.Fatal("touched spool path")
		}
	}
}
