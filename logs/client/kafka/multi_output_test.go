//go:build !no_logs

package kafka

import (
	"testing"
	"testing/synctest"

	"github.com/IBM/sarama"

	"flashcat.cloud/categraf/logs/message"
	"flashcat.cloud/categraf/logs/sender"
)

func TestMultiOutputKafka(t *testing.T) {
	for _, code := range []sarama.KError{sarama.ErrNotEnoughReplicas, sarama.ErrTopicAuthorizationFailed} {
		t.Run(code.Error(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				main, bad, good := routedMessages(t)
				good.Origin.Offset, bad.Origin.Offset = "10", "20"
				archive := &Destination{
					topic: main.topic, destinationsContext: main.destinationsContext,
					contentEncoding: main.contentEncoding,
				}
				connect := func(d *Destination) fakeCallbacks {
					f := fakeCallbacks{nil, make(chan *sarama.ProducerMessage, 4), make(chan *sarama.ProducerMessage), make(chan *sarama.ProducerError)}
					p := &AsyncProducerWrapper{f, make(chan struct{})}
					d.client = p
					go p.consume()
					return f
				}
				a, b := connect(main), connect(archive)
				defer main.Close()
				defer archive.Close()
				strategy, err := sender.NewMultiOutputStrategy(2, 4096, []sender.AsyncOutput{main, archive}, func(m *message.Message) sender.OutputMask {
					if m.DLQ != nil {
						return 2
					}
					return 3
				}, main.destinationsContext.Context().Done())
				if err != nil {
					t.Fatal(err)
				}
				in, out := make(chan *message.Message, 2), make(chan *message.Message, 2)
				in <- good
				in <- bad
				close(in)
				done := make(chan struct{})
				go func() { strategy.Send(in, out, nil); close(done) }()
				defer strategy.BeginShutdown()
				first, copyRecord, dead := <-a.in, <-b.in, <-b.in
				assertRecord(t, first, "alerts")
				assertRecord(t, copyRecord, "alerts")
				assertRecord(t, dead, "dead")
				b.ok <- dead
				a.ok <- first
				b.fail <- &sarama.ProducerError{Msg: copyRecord, Err: code}
				synctest.Wait()
				if len(out) != 0 || len(a.in) != 0 {
					t.Fatal("committed partial delivery or replayed main")
				}
				if code == sarama.ErrNotEnoughReplicas {
					retry := <-b.in
					assertRecord(t, retry, "alerts")
					b.ok <- retry
					<-done
					if len(out) != 2 || <-out != good || <-out != bad {
						t.Fatal("wrong commit order")
					}
				} else {
					<-strategy.Failed()
					strategy.BeginShutdown()
					<-done
					if len(out) != 0 {
						t.Fatal("committed past rejected copy")
					}
				}
				if len(a.in)+len(b.in) != 0 {
					t.Fatal("unexpected extra delivery")
				}
			})
		})
	}
}
