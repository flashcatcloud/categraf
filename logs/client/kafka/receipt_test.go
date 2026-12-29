//go:build !no_logs

package kafka

import (
	"context"
	"errors"
	"testing"

	"github.com/IBM/sarama"
)

type fakeCallbacks struct {
	sarama.AsyncProducer
	in, ok chan *sarama.ProducerMessage
	fail   chan *sarama.ProducerError
}

func (f fakeCallbacks) Input() chan<- *sarama.ProducerMessage { return f.in }

func (f fakeCallbacks) Successes() <-chan *sarama.ProducerMessage { return f.ok }

func (f fakeCallbacks) Errors() <-chan *sarama.ProducerError { return f.fail }

func (f fakeCallbacks) AsyncClose() { close(f.ok); close(f.fail) }

func TestAsyncReceipts(t *testing.T) {
	f := fakeCallbacks{nil, make(chan *sarama.ProducerMessage, 2), make(chan *sarama.ProducerMessage), make(chan *sarama.ProducerError)}
	p := &AsyncProducerWrapper{f, make(chan struct{})}
	go p.consume()
	first := p.enqueue(context.Background(), 1, &sarama.ProducerMessage{})
	third := p.enqueue(context.Background(), 3, &sarama.ProducerMessage{})
	a, c := <-f.in, <-f.in
	if c.Metadata.(*receipt).sequence != 3 {
		t.Fatal("sequence")
	}
	f.ok <- c
	if <-third != nil || len(first) != 0 {
		t.Fatal("early callback")
	}
	f.fail <- &sarama.ProducerError{Msg: a, Err: errors.New("failed")}
	if <-first == nil {
		t.Fatal("missing failure")
	}
	p.Close()
}

func TestNoResponseRejected(t *testing.T) {
	cfg := sarama.NewConfig()
	cfg.Producer.RequiredAcks = sarama.NoResponse
	if _, err := New(AsyncProducer, nil, cfg); err == nil {
		t.Fatal("missing broker acknowledgements")
	}
}
