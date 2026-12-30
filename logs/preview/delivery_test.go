//go:build !no_logs

package preview

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDeliveryPreview(t *testing.T) {
	doc, err := os.ReadFile("../../docs/issue-1562-log-processors-p2-plan.md")
	if err != nil {
		t.Fatal(err)
	}
	_, example, ok := strings.Cut(string(doc), "```toml\n")
	if !ok {
		t.Fatal("no delivery example")
	}
	example, _, _ = strings.Cut(example, "```")
	example = strings.Replace(example, "[logs.outputs.archive]", "[logs.outputs.archive]\nsasl_enable=true\nsasl_user='test'\nsasl_password='SECRET'", 1)
	dir := t.TempDir()
	run := func(conf string, args ...string) (int, string, string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "logs.toml"), []byte(conf), 0600); err != nil {
			t.Fatal(err)
		}
		var out, diag bytes.Buffer
		sample := "{\"level\":\"info\",\"topic\":\"dead\"}\n{\"level\":\"error\"}\nSECRET\n"
		code := Run(append([]string{"test", "--configs", dir}, args...), strings.NewReader(sample), &out, &diag)
		for _, secret := range []string{"SECRET", "example.org", "sasl_password"} {
			if strings.Contains(out.String()+diag.String(), secret) {
				t.Fatal("preview leaked credentials or addresses")
			}
		}
		return code, out.String(), diag.String()
	}
	for _, args := range [][]string{{"--pipeline", "app"}, {"--item", "0"}} {
		code, plain, _ := run(example, args...)
		if code != 0 || strings.Count(plain, "\n") != 3 || strings.Contains(plain, "archive") || strings.Contains(plain, "quarantine") {
			t.Fatal("invalid preview payload")
		}
		code, _, diag := run(example, append(args, "--verbose")...)
		if code != 0 || !strings.Contains(diag, "line 1 outputs=[main]") || !strings.Contains(diag, "line 2 outputs=[main archive]") || !strings.Contains(diag, "line 3 outputs=[quarantine]") {
			t.Fatal("unexpected selections", diag)
		}
	}
	for _, edit := range [][2]string{
		{"batch_max_concurrence = 2", "batch_max_concurrence = 0"},
		{"batch_max_concurrence = 2", "batch_max_concurrence = 1\nbatch_max_content_size=67108865"},
		{`"kafka"`, `"http"`},
		{`topic = "app"`, `topic = "dead"`},
		{`topic = "alerts"`, `topic = "dead"`},
		{`pipeline = "app"`, "topic='dead'\npipeline='app'"},
		{`app = ["main"]`, ""},
		{`alerts = ["main", "archive"]`, ""},
		{`dead = ["quarantine"]`, `dead = ["quarantine","main"]`},
		{`["main", "archive"]`, `["archive","archive"]`},
		{`["main", "archive"]`, `[]`},
		{`["main", "archive"]`, `["unknown"]`},
		{`allowed_topics = ["alerts"]`, `allowed_topics = ["app"]`},
		{"archive.example.org:9092", "PRIMARY.EXAMPLE.ORG.:09092"},
		{"sasl_user", "sasl_usr"},
		{"[logs.outputs.archive]", "[logs.outputs.main]"},
		{"[logs.outputs.archive]", "[logs.outputs.BAD]"},
		{"[logs.pipelines.app.delivery]", "[logs.pipelines.app.delivry]"},
	} {
		bad := strings.Replace(example, edit[0], edit[1], 1)
		code, out, _ := run(bad, "--item", "0", "--verbose")
		if bad == example || code == 0 || out != "" {
			t.Errorf("accepted edit %q", edit)
		}
	}
}
