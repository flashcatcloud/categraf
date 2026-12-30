//go:build !no_logs

package sender

import (
	"context"
	"errors"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"flashcat.cloud/categraf/logs/client"
	"flashcat.cloud/categraf/logs/internal/spool"
	"flashcat.cloud/categraf/logs/message"
	"flashcat.cloud/categraf/logs/spooling"
	"flashcat.cloud/categraf/logs/util"
	"flashcat.cloud/categraf/pkg/logx"
)

var (
	spoolEvents  = util.RegisterCollector(prometheus.DefaultRegisterer, prometheus.NewCounterVec(prometheus.CounterOpts{Name: "categraf_logs_spool_total", Help: "Durable batches, replay targets and queue failures."}, []string{"outcome"}))
	spoolWait    = util.RegisterCollector(prometheus.DefaultRegisterer, prometheus.NewCounter(prometheus.CounterOpts{Name: "categraf_logs_spool_blocked_seconds_total", Help: "Time spent waiting for spool capacity."}))
	spoolBytes   = util.RegisterCollector(prometheus.DefaultRegisterer, prometheus.NewGauge(prometheus.GaugeOpts{Name: "categraf_logs_spool_bytes", Help: "Committed batch bytes in the active queue."}))
	spoolBatches = util.RegisterCollector(prometheus.DefaultRegisterer, prometheus.NewGauge(prometheus.GaugeOpts{Name: "categraf_logs_spool_batches", Help: "Batches in the active queue."}))
	spoolAge     = util.RegisterCollector(prometheus.DefaultRegisterer, prometheus.NewGauge(prometheus.GaugeOpts{Name: "categraf_logs_spool_oldest_seconds", Help: "Age of the oldest batch in the active queue."}))
)

// ReplayTransport is owned exclusively by the single replay goroutine.
type ReplayTransport interface {
	Deliver(ctx context.Context, index int, topic string, records [][]byte) error
	Close()
}

type diskStrategy struct {
	*deliveryState
	*Handoff
	queue        *spool.Queue
	transport    ReplayTransport
	parent       context.Context
	replay       context.Context
	cancelReplay context.CancelFunc
	ready, freed chan struct{}
}

func signal(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// NewSpoolStrategy takes ownership of an already recovered, locked queue.
func NewSpoolStrategy(parent context.Context, plan *spooling.Plan, q *spool.Queue, transport ReplayTransport) Strategy {
	replay, cancel := context.WithCancel(parent)
	s := &diskStrategy{deliveryState: newDeliveryState(parent.Done()), queue: q, transport: transport, parent: parent, replay: replay, cancelReplay: cancel, ready: make(chan struct{}, 1), freed: make(chan struct{}, 1)}
	s.Handoff = NewHandoff(plan, func(b spool.Batch) error {
		if err := q.Append(b); err != nil {
			return err
		}
		spoolEvents.WithLabelValues("published").Inc()
		signal(s.ready)
		return nil
	}, s.freed, s.deliveryState.stopping)
	return s
}

// Stop old network activity immediately. Healthy in-memory tails may still
// be written until input close, but shutdown must not wait on a full disk.
func (s *diskStrategy) BeginShutdown() {
	s.cancelReplay()
	s.deliveryState.BeginShutdown()
}

func (s *diskStrategy) resolve(policy, target spool.ID) spool.Deliver {
	index, topic, ok := s.plan.Resolve(policy, target)
	if !ok {
		return nil
	}
	return func(ctx context.Context, records [][]byte) error {
		delay := 100 * time.Millisecond
		for {
			if err := ctx.Err(); err != nil {
				return err
			}
			err := s.transport.Deliver(ctx, index, topic, records)
			if !client.IsRetryable(err) {
				return err
			}
			spoolEvents.WithLabelValues("retry").Inc()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(delay):
			}
			delay = min(2*delay, 10*time.Second)
		}
	}
}

func (s *diskStrategy) replayLoop() error {
	for s.replay.Err() == nil {
		err := s.queue.ReplayOne(s.replay, s.resolve)
		switch {
		case err == nil:
			spoolEvents.WithLabelValues("replayed").Inc()
			signal(s.freed)
		case errors.Is(err, spool.ErrEmpty):
			select {
			case <-s.replay.Done():
				return nil
			case <-s.ready:
			}
		case s.replay.Err() != nil:
			return nil
		default:
			if errors.Is(err, context.Canceled) {
				return errMissingReceipt
			}
			return err
		}
	}
	return nil
}

func (s *diskStrategy) observe(ctx context.Context) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		n, size := s.queue.Usage()
		spoolBatches.Set(float64(n))
		spoolBytes.Set(float64(size))
		age := 0.0
		if oldest := s.queue.Oldest(); !oldest.IsZero() {
			age = max(0, time.Since(oldest).Seconds())
		}
		spoolAge.Set(age)
		select {
		case <-ctx.Done():
			spoolBytes.Set(0)
			spoolBatches.Set(0)
			spoolAge.Set(0)
			return
		case <-ticker.C:
		}
	}
}

func (s *diskStrategy) Send(in, out chan *message.Message, _ func([]byte) error) {
	writer, fail := context.WithCancelCause(s.parent)
	defer fail(nil)
	observe, stop := context.WithCancel(context.Background())
	observed := make(chan struct{})
	go func() { defer close(observed); s.observe(observe) }()
	replayed := make(chan struct{})
	go func() {
		defer close(replayed)
		if err := s.replayLoop(); err != nil {
			fail(err)
		}
	}()
	defer func() {
		s.cancelReplay()
		<-replayed
		s.transport.Close()
		stop()
		<-observed
		if err := s.queue.Close(); err != nil {
			logx.Error("failed to close log spool")
		}
	}()
	err := s.Run(writer, in, out)
	if err == nil {
		return
	}
	s.cancelReplay()
	if !errors.Is(err, context.Canceled) {
		outcome := "failed"
		if errors.Is(err, spool.ErrRevoked) {
			outcome = "revoked"
		}
		spoolEvents.WithLabelValues(outcome).Inc()
		s.pause(err)
	}
	// Unblock the processor on shutdown without committing the suffix.
	for range in {
	}
}
