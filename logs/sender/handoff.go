//go:build !no_logs

package sender

import (
	"context"
	"errors"
	"time"

	"flashcat.cloud/categraf/logs/internal/spool"
	"flashcat.cloud/categraf/logs/message"
	"flashcat.cloud/categraf/logs/spooling"
)

// Handoff has one owner for input, publication and ordered file commits.
// The replay worker signals space only after durable reclamation.
type Handoff struct {
	plan        *spooling.Plan
	appendBatch func(spool.Batch) error
	space       <-chan struct{}
	stopping    <-chan struct{}
	flush       chan chan struct{}
	done        chan struct{}
}

func NewHandoff(plan *spooling.Plan, publish func(spool.Batch) error, space, stopping <-chan struct{}) *Handoff {
	return &Handoff{plan: plan, appendBatch: publish, space: space, stopping: stopping, flush: make(chan chan struct{}), done: make(chan struct{})}
}

// Flush is a local durability barrier. It does not wait on a remote broker.
func (h *Handoff) Flush(ctx context.Context) {
	done := make(chan struct{})
	select {
	case <-h.done:
		return
	case <-ctx.Done():
		return
	case h.flush <- done:
	}
	select {
	case <-h.done:
	case <-ctx.Done():
	case <-done:
	}
}

func (h *Handoff) publish(ctx context.Context, b spool.Batch) error {
	var start time.Time
	defer func() {
		if !start.IsZero() {
			spoolWait.Add(time.Since(start).Seconds())
		}
	}()
	for {
		if ctx.Err() != nil {
			return context.Cause(ctx)
		}
		err := h.appendBatch(b)
		if !errors.Is(err, spool.ErrFull) {
			return err
		}
		if start.IsZero() {
			start = time.Now()
			spoolEvents.WithLabelValues("full").Inc()
		}
		select {
		case <-ctx.Done():
			return context.Cause(ctx)
		case <-h.stopping:
			return context.Canceled
		case <-h.space:
		}
	}
}

func (h *Handoff) Run(ctx context.Context, in <-chan *message.Message, out chan<- *message.Message) error {
	defer close(h.done)
	var batch spool.Batch
	var pending []*message.Message
	var used int
	var deadline time.Time
	var tick <-chan time.Time
	timer := time.NewTimer(time.Hour)
	defer timer.Stop()
	seal := func() error {
		if len(pending) == 0 {
			return nil
		}
		timer.Stop()
		tick = nil
		if err := h.publish(ctx, batch); err != nil {
			return err
		}
		for _, m := range coalesce(pending) {
			select {
			case <-ctx.Done():
				return context.Cause(ctx)
			case out <- m:
			}
		}
		clear(pending)
		pending = pending[:0]
		batch = spool.Batch{}
		return nil
	}
	add := func(m *message.Message) error {
		checkSize(m, h.plan.RecordBytes)
		if m.Dropped {
			// A local marker cannot overtake an unpublished prefix.
			if err := seal(); err != nil {
				return err
			}
			select {
			case <-ctx.Done():
				return context.Cause(ctx)
			case out <- m:
				return nil
			}
		}
		policy, targets := h.plan.Select(m)
		if len(targets) == 0 {
			return spool.ErrRevoked
		}
		n := 4 + len(m.Content)
		if len(pending) > 0 && (policy != batch.Policy || used+n > h.plan.BatchBytes || !time.Now().Before(deadline)) {
			if err := seal(); err != nil {
				return err
			}
		}
		if len(pending) == 0 {
			batch.Policy, batch.Targets = policy, targets
			used = spool.HeaderSize(len(targets))
			deadline = time.Now().Add(h.plan.Linger)
			timer.Reset(h.plan.Linger)
			tick = timer.C
		}
		if n+used > h.plan.BatchBytes {
			return spool.ErrTooLarge
		}
		batch.Records = append(batch.Records, m.Content)
		pending = append(pending, m)
		used += n
		if used == h.plan.BatchBytes || len(pending) == h.plan.BatchRecords {
			return seal()
		}
		return nil
	}
	for {
		select {
		case <-ctx.Done():
			return context.Cause(ctx)
		case m, ok := <-in:
			if !ok {
				return seal()
			}
			if err := add(m); err != nil {
				return err
			}
		case <-tick:
			if err := seal(); err != nil {
				return err
			}
		case done := <-h.flush:
			// Bound a flush to the snapshot, even under continuous input.
			for range len(in) {
				if err := add(<-in); err != nil {
					return err
				}
			}
			if err := seal(); err != nil {
				return err
			}
			close(done)
		}
	}
}
