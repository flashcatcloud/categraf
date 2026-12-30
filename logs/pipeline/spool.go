//go:build !no_logs

package pipeline

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"time"

	"github.com/IBM/sarama"

	"flashcat.cloud/categraf/config"
	lc "flashcat.cloud/categraf/config/logs"
	"flashcat.cloud/categraf/logs/client"
	"flashcat.cloud/categraf/logs/client/kafka"
	"flashcat.cloud/categraf/logs/diagnostic"
	"flashcat.cloud/categraf/logs/internal/spool"
	"flashcat.cloud/categraf/logs/message"
	"flashcat.cloud/categraf/logs/processor"
	"flashcat.cloud/categraf/logs/sender"
	"flashcat.cloud/categraf/logs/spooling"
)

// The file registry and its durable queue must move together. Check even
// after removal of every delivery rule, before permitting a direct sender.
func CheckSpoolDisabled(runPath string) error {
	dir := filepath.Join(runPath, "log-spool")
	info, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil || !info.IsDir() {
		return errors.New("cannot verify disabled log spool directory")
	}
	q, err := spool.OpenAuthorized(dir, 1<<62, func(spool.ID, []spool.ID) bool { return false })
	if err != nil {
		return errors.New("cannot disable log spool with pending or inaccessible data")
	}
	return q.Close()
}

// Clients are created on the first pending batch for each target. An
// unavailable archive at startup must not prevent local publication.
type spoolTransport struct {
	logs      config.Logs
	registry  *lc.OutputRegistry
	main      lc.Endpoint
	ctx       *client.DestinationsContext
	producers []*kafka.Destination
}

func (s *spoolTransport) Deliver(ctx context.Context, i int, topic string, records [][]byte) error {
	if i < 0 || i >= len(s.producers) {
		return spool.ErrRevoked
	}
	if s.producers[i] == nil {
		l, ep := s.logs, s.main
		if i != 0 {
			o := s.registry.Additional[i-1]
			l, ep = outputConfig(s.logs, o), outputEndpoint(s.main, o)
		}
		d, err := kafka.NewDestinationFromConfig(l, ep, kafka.JSONContentType, s.ctx, time.Duration(s.logs.ProducerTimeout)*time.Second, 0)
		if err != nil {
			if errors.Is(err, sarama.ErrOutOfBrokers) || errors.Is(err, sarama.ErrBrokerNotAvailable) {
				return client.NewRetryableError(errors.New("kafka replay broker unavailable"))
			}
			var network net.Error
			if errors.As(err, &network) {
				return client.NewRetryableError(errors.New("kafka replay connection failed"))
			}
			return errors.New("cannot open Kafka replay producer")
		}
		s.producers[i] = d
	}
	return s.producers[i].Replay(ctx, topic, records)
}

func (s *spoolTransport) Close() {
	for _, d := range s.producers {
		if d != nil {
			d.Close()
		}
	}
}

func NewSpoolPipeline(out chan *message.Message, rules []*lc.ProcessingRule, ep *lc.Endpoints, ctx *client.DestinationsContext, diag diagnostic.MessageReceiver, l config.Logs, chains *lc.Pipelines) (*Pipeline, error) {
	plan, err := spooling.Compile(l, chains)
	if err != nil {
		return nil, err
	}
	if plan == nil || ep.Type != "kafka" || ep.UseProto || len(ep.Additionals) != 0 || ep.BatchMaxContentSize != plan.RecordBytes {
		return nil, errors.New("invalid Kafka spool endpoints")
	}
	dir := filepath.Join(l.RunPath, "log-spool")
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() {
		return nil, errors.New("log spool requires a dedicated private directory under run_path")
	}
	q, err := spool.OpenAuthorized(dir, plan.Limit, plan.Allows)
	if errors.Is(err, spool.ErrRevoked) {
		return nil, err
	}
	if err != nil {
		return nil, errors.New("cannot open log spool: check directory, lock, quota and batch integrity")
	}
	transport := &spoolTransport{logs: l, registry: chains.Outputs, main: ep.Main, ctx: ctx, producers: make([]*kafka.Destination, 1+len(chains.Outputs.Additional))}
	strategy := sender.NewSpoolStrategy(ctx.Context(), plan, q, transport)
	in, encoded := make(chan *message.Message, l.ChanSize), make(chan *message.Message, l.ChanSize)
	return &Pipeline{InputChan: in, processor: processor.New(in, encoded, rules, processor.NewJSONEncoder(l), diag), sender: sender.NewSender(encoded, out, nil, strategy)}, nil
}
