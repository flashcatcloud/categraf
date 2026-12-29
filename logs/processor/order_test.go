//go:build !no_logs

package processor

import (
	"context"
	"strings"
	"testing"

	"flashcat.cloud/categraf/config"
	logsconfig "flashcat.cloud/categraf/config/logs"
	"flashcat.cloud/categraf/logs/message"
	"flashcat.cloud/categraf/logs/processor/pipeline"
)

type gateEncoder struct{ start, release chan struct{} }

func (g gateEncoder) Encode(_ *message.Message, b []byte) ([]byte, error) {
	if string(b) == "A" {
		close(g.start)
		<-g.release
	}
	return b, nil
}

func TestFlushOrdering(t *testing.T) {
	g := gateEncoder{make(chan struct{}), make(chan struct{})}
	in, out := make(chan *message.Message, 2), make(chan *message.Message, 2)
	p := New(in, out, nil, g, noopDiag{})
	source := logsconfig.NewLogSource("file", &logsconfig.LogsConfig{})
	p.Start()
	in <- message.NewMessageWithSource([]byte("A"), "", source, 0)
	<-g.start
	in <- message.NewMessageWithSource([]byte("B"), "", source, 0)
	flushed := make(chan struct{})
	go func() { p.Flush(context.Background()); close(flushed) }()
	close(g.release)
	<-flushed
	p.Stop()
	if string((<-out).Content) != "A" || string((<-out).Content) != "B" {
		t.Fatal("reordered")
	}
}

type captureDiag struct{ values []string }

func (d *captureDiag) HandleMessage(m message.Message, b []byte) {
	d.values = append(d.values, string(m.Content), string(b))
}

func TestSensitiveDiagnostic(t *testing.T) {
	setupLogHostname(t)
	d := &captureDiag{}
	p := New(nil, nil, nil, NewJSONEncoder(config.Logs{}), d)
	source := logsconfig.NewLogSource("file", &logsconfig.LogsConfig{})
	chain, err := pipeline.Compile(pipeline.Spec{"sensitive": true, "processors": []any{pipeline.Spec{"type": "json"}, pipeline.Spec{"type": "standard", "message": "msg"}}}, 0)
	if err != nil {
		t.Fatal(err)
	}
	source.Pipeline = chain
	for i, line := range []string{`{"msg":"safe","token":"secret"}`, `{"token":"secret"}`, `{"token":"secret"`} {
		m := message.NewMessageWithSource([]byte(line), "", source, 0)
		p.Process(m, nil)
		if strings.Contains(string(m.Content), "secret") || m.Dropped != (i != 0) || m.Dropped && m.Content != nil {
			t.Fatal(i)
		}
	}
	if strings.Join(d.values, ",") != "safe,safe" {
		t.Fatal("diagnostic leak")
	}
}
