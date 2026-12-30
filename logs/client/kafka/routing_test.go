//go:build !no_logs

package kafka

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/IBM/sarama"

	"flashcat.cloud/categraf/config"
	logsconfig "flashcat.cloud/categraf/config/logs"
	"flashcat.cloud/categraf/logs/client"
	"flashcat.cloud/categraf/logs/message"
	"flashcat.cloud/categraf/logs/processor"
	"flashcat.cloud/categraf/logs/processor/pipeline"
	"flashcat.cloud/categraf/logs/sender"
)

type recordProducer struct {
	sarama.SyncProducer
	last *sarama.ProducerMessage
	err  error
}

func (p *recordProducer) SendMessage(m *sarama.ProducerMessage) (int32, int64, error) {
	p.last = m
	return 0, 0, p.err
}

type discardDiagnostic struct{}

func (discardDiagnostic) HandleMessage(message.Message, []byte) {}

func routedMessages(t *testing.T) (*Destination, *message.Message, *message.Message) {
	t.Helper()
	prev, host := config.Config.Load(), config.HostInfo
	t.Cleanup(func() { config.Config.Store(prev); config.HostInfo = host })
	cfg := &config.ConfigType{}
	cfg.Logs.SendType = "kafka"
	cfg.Logs.APIKey = "CREDENTIAL"
	config.Config.Store(cfg)
	config.HostInfo = &config.HostInfoCache{}
	config.HostInfo.SetHostname("agent")
	src := logsconfig.NewLogSource("app", &logsconfig.LogsConfig{Type: "file", Path: "app.log"})
	src.SetSourceType(logsconfig.FileType)
	var err error
	src.Pipeline, err = pipeline.Compile(pipeline.Spec{
		"allowed_topics": []string{"dead", "alerts"},
		"dead_letter":    pipeline.Spec{"enable": true, "topic": "dead"},
		"processors": []pipeline.Spec{
			{"type": "json", "on_error": "drop"},
			{"type": "route", "rules": []pipeline.Spec{{"when": pipeline.Spec{"field": "level", "eq": "error"}, "topic": "alerts"}}},
		},
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	proc := processor.New(nil, nil, nil, processor.NewJSONEncoder(cfg.Logs), discardDiagnostic{})
	process := func(s, offset string) *message.Message {
		m := message.NewMessageWithSource([]byte(s), "", src, 0)
		m.Origin.Offset = offset
		proc.Process(m, nil)
		return m
	}
	ctx := client.NewDestinationsContext()
	ctx.Start()
	t.Cleanup(ctx.Stop)
	d := &Destination{topic: "default", destinationsContext: ctx, contentEncoding: IdentityContentType}
	return d, process("SECRET", "10"), process(`{"level":"error"}`, "20")
}

func assertRecord(t *testing.T, m *sarama.ProducerMessage, topic string) {
	t.Helper()
	key, err := m.Key.Encode()
	if err != nil || string(key) != "agent/app.log" || m.Topic != topic {
		t.Fatal("wrong topic or key", m.Topic, err)
	}
	value, err := m.Value.Encode()
	var data map[string]any
	if err != nil || json.Unmarshal(value, &data) != nil || data["msg_key"] != string(key) || data["topic"] != topic || strings.Contains(string(value), "SECRET") || strings.Contains(string(value), "CREDENTIAL") {
		t.Fatal("invalid Kafka payload")
	}
	if topic == "dead" && (data["message"] != "" || data["dlq_error_kind"] != "parse_error") {
		t.Fatal(data)
	}
}

func TestSyncRoutingAndErrors(t *testing.T) {
	d, bad, good := routedMessages(t)
	rec := &recordProducer{}
	d.client = &SyncProducerWrapper{rec}
	for _, code := range []sarama.KError{sarama.ErrTopicAuthorizationFailed, sarama.ErrInvalidTopic, sarama.ErrMessageSizeTooLarge, sarama.ErrNotEnoughReplicas} {
		rec.err = fmt.Errorf("produce: %w", code)
		err := d.unconditionalSend(bad.Content)
		if err == nil || client.IsRetryable(err) != (code == sarama.ErrNotEnoughReplicas) {
			t.Fatal(err)
		}
		assertRecord(t, rec.last, "dead")
	}
	rec.err = nil
	if err := d.unconditionalSend(good.Content); err != nil {
		t.Fatal(err)
	}
	assertRecord(t, rec.last, "alerts")
}

func TestAsyncRoutingOrderedFailure(t *testing.T) {
	for _, code := range []sarama.KError{sarama.ErrTopicAuthorizationFailed, sarama.ErrInvalidTopic, sarama.ErrMessageSizeTooLarge, sarama.ErrNotEnoughReplicas, sarama.ErrNoError} {
		t.Run(fmt.Sprint(int(code)), func(t *testing.T) {
			d, bad, good := routedMessages(t)
			f := fakeCallbacks{nil, make(chan *sarama.ProducerMessage, 4), make(chan *sarama.ProducerMessage), make(chan *sarama.ProducerError)}
			producer := &AsyncProducerWrapper{f, make(chan struct{})}
			d.client = producer
			go producer.consume()
			defer producer.Close()
			strategy := sender.NewAsyncStrategy(2, 4096, d.Submit, d.destinationsContext.Context().Done())
			in, out := make(chan *message.Message, 2), make(chan *message.Message, 2)
			in <- bad
			in <- good
			close(in)
			done := make(chan struct{})
			go func() { defer close(done); strategy.Send(in, out, d.unconditionalSend) }()
			defer strategy.BeginShutdown()
			next := func() *sarama.ProducerMessage {
				t.Helper()
				select {
				case m := <-f.in:
					return m
				case <-time.After(3 * time.Second):
					t.Fatal("missing produce request")
					return nil
				}
			}
			first, second := next(), next()
			assertRecord(t, first, "dead")
			assertRecord(t, second, "alerts")
			f.ok <- second
			if len(out) != 0 {
				t.Fatal("normal record committed before dead letter")
			}
			if code == sarama.ErrNoError {
				f.ok <- first
			} else {
				f.fail <- &sarama.ProducerError{Msg: first, Err: code}
				if code == sarama.ErrNotEnoughReplicas {
					retry := next()
					assertRecord(t, retry, "dead")
					f.ok <- retry
				} else {
					select {
					case <-strategy.Failed():
					case <-f.in:
						t.Fatal("permanent failure retried")
					case <-time.After(3 * time.Second):
						t.Fatal("sender not paused")
					}
					strategy.BeginShutdown()
				}
			}
			select {
			case <-done:
			case <-time.After(3 * time.Second):
				t.Fatal("shutdown blocked")
			}
			if code == sarama.ErrNoError || code == sarama.ErrNotEnoughReplicas {
				if len(out) != 2 || (<-out).Origin.Offset != "10" || (<-out).Origin.Offset != "20" {
					t.Fatal("wrong commit order")
				}
			} else if len(out) != 0 {
				t.Fatal("committed after permanent rejection")
			}
		})
	}
}
