//go:build !no_logs

package sender

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"flashcat.cloud/categraf/logs/client"
	"flashcat.cloud/categraf/logs/message"
	"flashcat.cloud/categraf/logs/util"
	"flashcat.cloud/categraf/pkg/logx"
)

var (
	oversized  = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "categraf_logs_sender_dropped_total", Help: "Local drops before delivery."}, []string{"reason"})
	sendErrors = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "categraf_logs_sender_errors_total", Help: "Delivery failures that stop offset commits."}, []string{"kind"})
)

func init() {
	oversized = util.RegisterCollector(prometheus.DefaultRegisterer, oversized)
	sendErrors = util.RegisterCollector(prometheus.DefaultRegisterer, sendErrors)
}

type submission func(uint64, []byte) <-chan error

type batchStrategy struct {
	serializer         Serializer
	wait               time.Duration
	limit, size, bytes int
	submit             submission
	multi              *multiOutput
	*deliveryState
	flush   chan chan struct{}
	stopped chan struct{}
}

func NewBatchStrategy(serializer Serializer, wait time.Duration, concurrent, size, bytes int, _ string, abort ...<-chan struct{}) Strategy {
	var cancel <-chan struct{}
	if len(abort) > 0 {
		cancel = abort[0]
	}
	return &batchStrategy{
		deliveryState: newDeliveryState(cancel),
		serializer:    serializer, wait: wait, limit: max(1, concurrent),
		size: max(1, size), bytes: bytes,
		flush: make(chan chan struct{}), stopped: make(chan struct{}),
	}
}

// NewAsyncStrategy assigns an ordered slot before waiting for a broker receipt.
func NewAsyncStrategy(limit, maxBytes int, submit submission, abort <-chan struct{}) Strategy {
	return &batchStrategy{limit: max(1, limit), bytes: maxBytes, submit: submit, deliveryState: newDeliveryState(abort), flush: make(chan chan struct{}), stopped: make(chan struct{})}
}

func (s *batchStrategy) Flush(ctx context.Context) {
	done := make(chan struct{})
	select {
	case s.flush <- done:
	case <-ctx.Done():
		return
	case <-s.failed:
		return
	case <-s.stopped:
		return
	}
	select {
	case <-done:
	case <-ctx.Done():
	case <-s.failed:
		return
	case <-s.stopped:
	}
}

type pendingBatch struct {
	entries []*message.Message
	receipt <-chan error
	copies  []outputReceipt
}

// One owner handles input, timers, flushes and commits. A completed batch still
// occupies its slot until all preceding batches have been acknowledged.
func (s *batchStrategy) Send(in, out chan *message.Message, send func([]byte) error) {
	defer close(s.stopped)
	var sends sync.WaitGroup
	defer sends.Wait()
	var tick <-chan time.Time
	var buffer *MessageBuffer
	async := s.submit != nil || s.multi != nil
	if !async {
		timer := time.NewTicker(s.wait)
		defer timer.Stop()
		tick = timer.C
		buffer = NewMessageBuffer(s.size, s.bytes)
	}
	var window deliveryWindow
	if s.multi != nil {
		defer window.close()
	}
	var pending []pendingBatch
	var first int
	queued := func() int { return len(pending) - first }
	var entries []*message.Message
	var sequence uint64
	var failed bool
	commit := func(err error, ok bool) {
		select {
		case <-s.abort:
			failed = true
			return
		default:
		}
		head := &pending[first]
		if len(head.copies) > 0 {
			if !ok {
				err = errMissingReceipt
			}
			err = head.copies[0].retry(err, head.entries[0].Content, s.abort)
			if err == nil && len(head.copies) > 1 {
				// Keep this slot at the head while accepting further input
				// up to the window limit.
				head.copies = head.copies[1:]
				head.receipt = head.copies[0].done
				return
			}
		} else if s.submit != nil && err != nil && client.IsRetryable(err) {
			// Retry via the main destination's normal backoff path, waiting for
			// the real success callback before releasing this slot.
			err = send(head.entries[0].Content)
		}
		if err != nil {
			if s.multi != nil && !errors.Is(err, context.Canceled) {
				paused.Inc()
			}
			s.pause(err)
			failed = true
			return
		}
		for _, m := range coalesce(head.entries) {
			select {
			case <-s.abort:
				failed = true
				return
			case out <- m:
			}
		}
		if s.multi != nil {
			if len(head.copies) > 0 {
				delivered.Inc()
			}
			window.pop()
		}
		pending[first] = pendingBatch{}
		first++
		// Reuse the queue storage. Move at most one live slot per freed
		// slot on average, even if the window never drains completely.
		if first >= queued() {
			n := copy(pending, pending[first:])
			clear(pending[n:])
			pending, first = pending[:n], 0
		}
	}
	waitHead := func() {
		select {
		case <-s.abort:
			failed = true
		case err, ok := <-pending[first].receipt:
			commit(err, ok)
		}
	}
	// A closed receipt represents a local completion, never an empty request.
	local := make(chan error)
	close(local)
	dispatch := func() {
		if len(entries) == 0 || failed {
			return
		}
		for queued() >= s.limit {
			waitHead()
			if failed {
				return
			}
		}
		if s.multi != nil {
			window.push()
		}
		b := pendingBatch{entries: entries, receipt: local}
		entries = nil
		if async {
			sequence++
			if m := b.entries[0]; !m.Dropped {
				if s.multi != nil {
					b.copies = s.multi.submit(sequence, m)
					b.receipt = firstReceipt(b.copies)
				} else {
					b.receipt = s.submit(sequence, m.Content)
				}
			}
		} else if !buffer.IsEmpty() {
			payload := s.serializer.Serialize(buffer.GetMessages())
			buffer.Clear()
			done := make(chan error, 1)
			b.receipt = done
			sends.Add(1)
			go func() { defer sends.Done(); done <- send(payload) }()
		}
		pending = append(pending, b)
		if b.receipt == local && queued() == 1 {
			commit(nil, true)
		}
	}
	add := func(m *message.Message) {
		if m.Origin != nil && m.Origin.LogSource != nil {
			m.Origin.LogSource.LatencyStats.Add(m.GetLatency())
		}
		checkSize(m, s.bytes)
		if async {
			entries = []*message.Message{m}
			dispatch()
			return
		}
		if !m.Dropped && !buffer.AddMessage(m) {
			dispatch()
			buffer.AddMessage(m)
		}
		entries = append(entries, m)
		if buffer.IsEmpty() || buffer.IsFull() || len(entries) >= s.size {
			dispatch()
		}
	}
	drain := func() {
		dispatch()
		for queued() > 0 && !failed {
			waitHead()
		}
	}
	for !failed {
		if queued() >= s.limit {
			waitHead()
			continue
		}
		var head <-chan error
		if queued() > 0 {
			head = pending[first].receipt
		}
		select {
		case <-s.abort:
			failed = true
		case err, ok := <-head:
			commit(err, ok)
		case m, ok := <-in:
			if !ok {
				drain()
				return
			}
			add(m)
		case <-tick:
			dispatch()
		case done := <-s.flush:
			for range len(in) {
				if failed {
					break
				}
				add(<-in)
			}
			drain()
			close(done)
		}
	}
	// Forced shutdown must unblock a processor stuck on its output channel.
	for range in {
	}
}

// Check the final encoded record before either a Kafka submit or HTTP
// batching. Keep the origin in the queue as an ordered local completion.
func checkSize(m *message.Message, limit int) {
	if limit > 0 && len(m.Content) > limit {
		oversized.WithLabelValues("too_large").Inc()
		logx.Errorf("log exceeds batch limit (%d > %d), dropping", len(m.Content), limit)
		m.Content, m.ExtraFields, m.Exported, m.Dropped = nil, nil, nil, true
		m.TargetTopic, m.DLQ = "", nil
	}
}

func coalesce(entries []*message.Message) []*message.Message {
	if len(entries) < 2 {
		return entries
	}
	type key struct {
		id, file string
		gen      uint64
	}
	last := make(map[key]int)
	for i, m := range entries {
		if o := m.Origin; o != nil && o.Identifier != "" {
			last[key{o.Identifier, o.FileID, o.Generation}] = i
		}
	}
	result := entries[:0]
	for i, m := range entries {
		if o := m.Origin; o == nil || o.Identifier == "" || last[key{o.Identifier, o.FileID, o.Generation}] == i {
			result = append(result, m)
		}
	}
	return result
}
