//go:build !no_logs

package kafka

import (
	"context"
	"fmt"

	"github.com/IBM/sarama"
)

const (
	AsyncProducer = "async"
	SyncProducer  = "sync"
)

type (
	Producer interface {
		Send(*sarama.ProducerMessage) error
		Close() error
	}

	AsyncProducerWrapper struct {
		asyncProducer sarama.AsyncProducer
		done          chan struct{}
	}

	SyncProducerWrapper struct {
		syncProducer sarama.SyncProducer
	}
)

func New(typ string, brokers []string, config *sarama.Config) (Producer, error) {
	if config == nil {
		config = sarama.NewConfig()
	}
	cfg := *config
	config = &cfg
	if config.Producer.RequiredAcks == sarama.NoResponse {
		return nil, fmt.Errorf("logs require Kafka acknowledgements")
	}
	config.Producer.Return.Successes = true
	config.Producer.Return.Errors = true
	switch typ {
	case AsyncProducer:
		p, err := sarama.NewAsyncProducer(brokers, config)
		if err != nil {
			return nil, err
		}
		apw := &AsyncProducerWrapper{
			asyncProducer: p,
			done:          make(chan struct{}),
		}
		go apw.consume()
		return apw, nil
	case SyncProducer:
		p, err := sarama.NewSyncProducer(brokers, config)
		return &SyncProducerWrapper{syncProducer: p}, err
	default:
		return nil, fmt.Errorf("unknown producer type: %s", typ)
	}
}

type receipt struct {
	sequence uint64
	done     chan error
}

func (p *AsyncProducerWrapper) enqueue(ctx context.Context, seq uint64, msg *sarama.ProducerMessage) <-chan error {
	r := &receipt{seq, make(chan error, 1)}
	msg.Metadata = r
	select {
	case p.asyncProducer.Input() <- msg:
	case <-ctx.Done():
		r.done <- ctx.Err()
	}
	return r.done
}

func (p *AsyncProducerWrapper) Send(msg *sarama.ProducerMessage) error {
	return <-p.enqueue(context.Background(), 0, msg)
}

func (p *AsyncProducerWrapper) Close() error {
	p.asyncProducer.AsyncClose()
	<-p.done
	return nil
}

// Always drain both channels through AsyncClose. One buffered receipt per
// request keeps out-of-order broker callbacks independent of commit order.
func (p *AsyncProducerWrapper) consume() {
	defer close(p.done)
	successes, failures := p.asyncProducer.Successes(), p.asyncProducer.Errors()
	for successes != nil || failures != nil {
		select {
		case m, ok := <-successes:
			if !ok {
				successes = nil
				continue
			}
			m.Metadata.(*receipt).done <- nil
		case e, ok := <-failures:
			if !ok {
				failures = nil
				continue
			}
			e.Msg.Metadata.(*receipt).done <- deliveryError(e.Err)
		}
	}
}

func (p *SyncProducerWrapper) Send(msg *sarama.ProducerMessage) error {
	_, _, err := p.syncProducer.SendMessage(msg)
	return err
}

func (p *SyncProducerWrapper) Close() error {

	return p.syncProducer.Close()
}
