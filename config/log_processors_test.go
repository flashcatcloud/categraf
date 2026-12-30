//go:build !no_logs

package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	logsconfig "flashcat.cloud/categraf/config/logs"
	"flashcat.cloud/categraf/pkg/cfg"
)

func TestProcessorConfigs(t *testing.T) {
	for ext, data := range map[string]string{
		"toml": `[logs]
send_type="http"
[[logs.items]]
type="file"
path="a"
[[logs.items.processors]]
type="json"
[[logs.items.processors]]
type="drop"
when={field="code",eq=200}
[[logs.items]]
type="file"
path="b"
sensitve=true`,
		"json": `{"logs":{"send_type":"http","items":[{"type":"file","path":"a","processors":[{"type":"json"},{"type":"drop","when":{"field":"code","eq":200}}]},{"type":"file","path":"b","sensitve":true}]}}`,
		"yaml": `logs:
  send_type: http
  items:
    - type: file
      path: a
      processors:
        - type: json
        - type: drop
          when: {field: code, eq: 200}
    - type: file
      path: b
      sensitve: true`,
	} {
		t.Run(ext, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "config."+ext), []byte(data), 0600); err != nil {
				t.Fatal(err)
			}
			var c ConfigType
			if err := cfg.LoadMain(dir, &c, false); err != nil {
				t.Fatal(err)
			}
			r := logsconfig.NewPipelines(nil, c.Logs.SendType, false, 0)
			p, err := r.Bind(c.Logs.Items[0])
			if err != nil {
				t.Fatal(err)
			}
			if p == nil || p.Run([]byte(`{"code":200}`), "", time.Time{}, nil).Drop != "filtered" {
				t.Fatal("numeric condition")
			}
			if _, err = r.Bind(c.Logs.Items[1]); err == nil {
				t.Fatal("typo ignored")
			}
		})
	}
}

func TestNamedSensitiveType(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte(`[logs.pipelines.secure]
sensitive="bad"`), 0600); err != nil {
		t.Fatal(err)
	}
	if cfg.LoadMain(dir, &ConfigType{}, false) == nil {
		t.Fatal("sensitive type ignored")
	}
}

func TestCompositionConfig(t *testing.T) {
	for ext, data := range map[string]string{
		"toml": `[logs]
send_type="http"
[logs.fragments.base]
processors=[{type="logfmt"}]
[[logs.items]]
type="file"
path="one"
pipelines=["base"]
[[logs.items]]
type="file"
path="two"
pipelines=[]
[[logs.items]]
type="file"
path="three"
pipelins=["base"]`,
		"yaml": `logs:
  send_type: http
  fragments:
    base:
      processors:
        - type: logfmt
  items:
    - {type: file, path: one, pipelines: [base]}
    - {type: file, path: two, pipelines: []}
    - {type: file, path: three, pipelins: [base]}`,
		"json": `{"logs":{"send_type":"http","fragments":{"base":{"processors":[{"type":"logfmt"}]}},"items":[{"type":"file","path":"one","pipelines":["base"]},{"type":"file","path":"two","pipelines":[]},{"type":"file","path":"three","pipelins":["base"]}]}}`,
	} {
		t.Run(ext, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "config."+ext), []byte(data), 0600); err != nil {
				t.Fatal(err)
			}
			var c ConfigType
			if err := cfg.LoadMain(dir, &c, false); err != nil {
				t.Fatal(err)
			}
			l := c.Logs
			r := logsconfig.NewPipelinesWithFragments(l.Pipelines, l.Fragments, l.SendType, false, 0)
			if len(l.Items) != 3 {
				t.Fatal(len(l.Items))
			}
			for i, item := range l.Items {
				p, err := r.Bind(item)
				if !item.HasProcessors() || (i == 0 && (err != nil || p == nil)) || i != 0 && err == nil {
					t.Fatal(i, err)
				}
			}
		})
	}
}

func TestInlineRoutingPolicyIsolation(t *testing.T) {
	for ext, text := range map[string]string{
		"toml": `[logs]
send_type="kafka"
[[logs.items]]
type="file"
path="a"
allowed_topics=["dead"]
processors=[{type="json",on_error="drop"}]
[logs.items.dead_letter]
enable=true
topic="dead"
[[logs.items]]
type="file"
path="b"
allowed_topics="bad"
processors=[{type="json"}]`,
		"json": `{"logs":{"send_type":"kafka","items":[{"type":"file","path":"a","allowed_topics":["dead"],"processors":[{"type":"json","on_error":"drop"}],"dead_letter":{"enable":true,"topic":"dead"}},{"type":"file","path":"b","allowed_topics":"bad","processors":[{"type":"json"}]}]}}`,
		"yaml": `logs:
  send_type: kafka
  items:
    - type: file
      path: a
      allowed_topics: [dead]
      processors: [{type: json, on_error: drop}]
      dead_letter: {enable: true, topic: dead}
    - type: file
      path: b
      allowed_topics: bad
      processors: [{type: json}]`,
	} {
		t.Run(ext, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "config."+ext), []byte(text), 0600); err != nil {
				t.Fatal(err)
			}
			var c ConfigType
			if err := cfg.LoadMain(dir, &c, false); err != nil {
				t.Fatal(err)
			}
			reg := logsconfig.NewPipelines(nil, c.Logs.SendType, false, 0)
			p, err := reg.Bind(c.Logs.Items[0])
			if err != nil || p == nil || p.DeadLetterTopic("parse_error") != "dead" {
				t.Fatal(err)
			}
			if _, err := reg.Bind(c.Logs.Items[1]); err == nil {
				t.Fatal("malformed whitelist bound")
			}
		})
	}
}
