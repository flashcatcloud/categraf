//go:build !no_logs

package processor

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"flashcat.cloud/categraf/config"
	logsconfig "flashcat.cloud/categraf/config/logs"
	"flashcat.cloud/categraf/logs/message"
	"flashcat.cloud/categraf/logs/processor/pipeline"
	"flashcat.cloud/categraf/logs/sender"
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

func TestSampledOffsetWaitsForDelivery(t *testing.T) {
	setupLogHostname(t)
	chain, err := pipeline.Compile(pipeline.Spec{"processors": []pipeline.Spec{
		{"type": "logfmt"}, {"type": "sample", "mode": "hash", "key_field": "id", "rate": 0.5},
	}}, 0)
	if err != nil {
		t.Fatal(err)
	}
	src := logsconfig.NewLogSource("file", &logsconfig.LogsConfig{})
	src.Pipeline = chain
	p := New(nil, nil, nil, NewJSONEncoder(config.Logs{}), noopDiag{})
	for _, failure := range []error{nil, errors.New("delivery failed")} {
		in, out := make(chan *message.Message, 2), make(chan *message.Message, 2)
		for i, line := range []string{"id=42", "id=1"} {
			m := message.NewMessageWithSource([]byte(line), "", src, 0)
			m.Origin.Identifier = "file:sample"
			m.Origin.Offset = []string{"10", "20"}[i]
			if result := p.Process(m, nil); result != []string{"kept", "sampled"}[i] {
				t.Fatal(i, result)
			}
			in <- m
		}
		close(in)
		var sent []string
		sender.NewBatchStrategy(sender.ArraySerializer, time.Hour, 1, 1, 4096, "sample").Send(in, out, func(b []byte) error {
			sent = append(sent, string(b))
			return failure
		})
		if len(sent) != 1 || !strings.Contains(sent[0], "id=42") {
			t.Fatal(sent)
		}
		if failure != nil {
			if len(out) != 0 {
				t.Fatal("advanced past failed delivery")
			}
		} else if len(out) != 2 || (<-out).Origin.Offset != "10" || (<-out).Origin.Offset != "20" {
			t.Fatal("missing ordered offsets")
		}
	}
}
