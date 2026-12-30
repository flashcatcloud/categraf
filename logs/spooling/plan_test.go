//go:build !no_logs && (linux || darwin)

package spooling

import (
	"errors"
	"os"
	"testing"

	"flashcat.cloud/categraf/config"
	lc "flashcat.cloud/categraf/config/logs"
	"flashcat.cloud/categraf/logs/internal/spool"
	"flashcat.cloud/categraf/logs/message"
	"flashcat.cloud/categraf/logs/processor/pipeline"
)

func settingsFixture() config.Logs {
	return config.Logs{
		SendType: "kafka", SendTo: "a:9092", BatchConcurrence: 1,
		Items: []*lc.LogsConfig{{Type: "file", Name: "app", Path: "app.log", Topic: "events", Pipeline: "p"}},
		Pipelines: map[string]pipeline.Spec{"p": {
			"processors":     []pipeline.Spec{{"type": "json"}},
			"allowed_topics": []string{"events", "dead", "unused"},
			"dead_letter":    pipeline.Spec{"enable": true, "topic": "dead"},
			"delivery":       map[string][]string{"events": {"archive", "main"}, "dead": {"archive"}, "unused": {"main"}},
		}},
		Outputs: map[string]pipeline.Spec{"archive": {"send_to": "b:9092", "allowed_topics": []string{"events", "dead"}}},
		Spool:   pipeline.Spec{"enable": true, "max_bytes": 8 << 20, "sources": map[string]string{"app": "v1"}, "targets": map[string]string{"main": "primary/service", "archive": "backup/service"}},
	}
}

func TestSpoolSettings(t *testing.T) {
	l := settingsFixture()
	l.Spool = nil
	if p, err := Compile(l, nil); err != nil || p != nil {
		t.Fatal("not opt-in")
	}
	for k, v := range map[string]any{"enable": false, "batch_bytes": 1000100, "batch_records": 1025, "max_bytes": 100, "linger_ms": 0, "Enable": true, "targets": map[string]string{"main": "primary"}, "sources": map[string]string{"other": "v1"}} {
		l := settingsFixture()
		l.Spool[k] = v
		if _, err := Compile(l, l.CompilePipelines(false)); err == nil {
			t.Errorf("accepted %s", k)
		}
	}
	for _, mutate := range []func(*config.Logs){
		func(l *config.Logs) { l.Items = append(l.Items, l.Items[0]) },
		func(l *config.Logs) { l.Items[0].Name = "" },
		func(l *config.Logs) { l.BatchConcurrence = 0 },
		func(l *config.Logs) { delete(l.Pipelines["p"], "delivery") },
	} {
		l := settingsFixture()
		mutate(&l)
		if _, err := Compile(l, l.CompilePipelines(false)); err == nil {
			t.Error("accepted invalid binding")
		}
	}
}

func TestSpoolReauthorizeWholeBacklog(t *testing.T) {
	l := settingsFixture()
	compile := func() *Plan {
		p, err := Compile(l, l.CompilePipelines(false))
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	p := compile()
	m := message.NewMessageWithSource(nil, "", lc.NewLogSource("app", l.Items[0]), 0)
	policy, targets := p.Select(m)
	if len(targets) != 2 {
		t.Fatal("missing copies")
	}
	m.TargetTopic = "unused"
	if _, bad := p.Select(m); bad != nil {
		t.Fatal("unreachable route authorized")
	}
	m.TargetTopic = "dead"
	if _, bad := p.Select(m); bad != nil {
		t.Fatal("DLQ accepted business record")
	}
	m.DLQ = &message.DeadLetter{}
	dead, single := p.Select(m)
	if len(single) != 1 || single[0] != targets[1] || dead == policy {
		t.Fatal("lost DLQ isolation")
	}
	l.SaslPassword = "rotated"
	if !compile().Allows(policy, targets) {
		t.Fatal("credential affected policy")
	}
	l.Items[0].Path = "another.log"
	if compile().Allows(policy, targets) {
		t.Fatal("path took over backlog")
	}
	l.Items[0].Path = "app.log"
	l.Spool["sources"] = map[string]string{"app": "v2"}
	if compile().Allows(policy, targets) {
		t.Fatal("version ignored")
	}
	l.Spool["sources"] = map[string]string{"app": "v1"}
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	q, err := spool.Open(dir, p.Limit)
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range []spool.Batch{{Policy: dead, Targets: single}, {Policy: policy, Targets: targets}} {
		b.Records = [][]byte{[]byte("encoded")}
		if err := q.Append(b); err != nil {
			t.Fatal(err)
		}
	}
	if err := q.Close(); err != nil {
		t.Fatal(err)
	}
	l.SendTo = "other:9092"
	if _, err := spool.OpenAuthorized(dir, p.Limit, compile().Allows); !errors.Is(err, spool.ErrRevoked) {
		t.Fatalf("authorized revoked second batch: %v", err)
	}
	q, err = spool.OpenAuthorized(dir, p.Limit, p.Allows)
	if err != nil {
		t.Fatal(err)
	}
	if n, _ := q.Usage(); n != 2 {
		t.Fatal("lost backlog")
	}
	if err := q.Close(); err != nil {
		t.Fatal(err)
	}
}
