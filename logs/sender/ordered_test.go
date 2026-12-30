//go:build !no_logs

package sender

import (
	"context"
	"errors"
	"testing"
	"time"

	"flashcat.cloud/categraf/logs/client"
	"flashcat.cloud/categraf/logs/message"
)

func event(data, offset string) *message.Message {
	return &message.Message{Content: []byte(data), Dropped: data == "", Origin: &message.Origin{Identifier: "file:test", FileID: "dev:1", Generation: 1, Offset: offset}}
}

func TestBatchMarkers(t *testing.T) {
	in, out := make(chan *message.Message, 5), make(chan *message.Message, 5)
	in <- event("A", "10")
	in <- event("", "20")
	in <- event("C", "30")
	in <- event("big", "40")
	in <- event("", "50")
	close(in)
	var payloads []string
	NewBatchStrategy(ArraySerializer, time.Hour, 1, 3, 2, "test").Send(in, out, func(b []byte) error { payloads = append(payloads, string(b)); return nil })
	if len(payloads) != 1 || payloads[0] != "[A,C]" || len(out) != 3 || (<-out).Origin.Offset != "30" || !(<-out).Dropped || (<-out).Origin.Offset != "50" {
		t.Fatal(payloads, len(out))
	}
}

func TestBlockedBatch(t *testing.T) {
	for _, err := range []error{nil, errors.New("403"), context.Canceled} {
		in, out := make(chan *message.Message, 5), make(chan *message.Message, 5)
		for _, s := range []string{"A", "C", "", "D"} {
			in <- event(s, s)
		}
		close(in)
		release, second, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
		go func() {
			defer close(done)
			NewBatchStrategy(ArraySerializer, time.Hour, 3, 1, 10, "test").Send(in, out, func(b []byte) error {
				switch string(b) {
				case "[A]":
					<-release
					return err
				case "[C]":
					close(second)
				}
				return nil
			})
		}()
		<-second
		if len(out) != 0 || len(in) < 1 {
			t.Fatal("passed pending head")
		}
		close(release)
		<-done
		if err != nil {
			if len(out) != 0 {
				t.Fatal("committed after failure")
			}
			continue
		}
		for _, s := range []string{"A", "C", "", "D"} {
			if len(out) == 0 || (<-out).Origin.Offset != s {
				t.Fatal(s)
			}
		}
	}
}

func TestAsyncReceipts(t *testing.T) {
	in, out := make(chan *message.Message, 4), make(chan *message.Message, 4)
	for _, s := range []string{"A", "", "C"} {
		in <- event(s, s)
	}
	close(in)
	first, third := make(chan error, 1), make(chan error, 1)
	submitted, retry, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	strategy := NewAsyncStrategy(3, 10, func(seq uint64, b []byte) <-chan error {
		switch seq {
		case 1:
			return first
		case 3:
			close(submitted)
			return third
		}
		panic("marker submitted")
	}, nil)
	go func() {
		defer close(done)
		strategy.Send(in, out, func(b []byte) error {
			if string(b) != "A" {
				panic("wrong retry")
			}
			<-retry
			return nil
		})
	}()
	<-submitted
	third <- nil
	first <- client.NewRetryableError(errors.New("broker"))
	if len(out) > 0 {
		t.Fatal("premature ACK")
	}
	close(retry)
	<-done
	for _, s := range []string{"A", "", "C"} {
		if len(out) == 0 || (<-out).Origin.Offset != s {
			t.Fatal(s)
		}
	}
}

func TestPermanentFailureShutdown(t *testing.T) {
	for _, mode := range []string{"batch", "stream"} {
		t.Run(mode, func(t *testing.T) {
			abort := make(chan struct{})
			defer close(abort)
			strategy := NewStreamStrategy(abort, 10)
			if mode == "batch" {
				strategy = NewBatchStrategy(ArraySerializer, time.Hour, 1, 1, 10, "test", abort)
			}
			in, out := make(chan *message.Message, 1), make(chan *message.Message, 4)
			done := make(chan struct{})
			calls := 0
			go func() {
				defer close(done)
				strategy.Send(in, out, func([]byte) error { calls++; return errors.New("403") })
			}()
			in <- event("A", "10")
			select {
			case <-strategy.Failed():
			case <-time.After(time.Second):
				t.Fatal("not paused")
			}
			in <- event("", "20")
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			strategy.Flush(ctx)
			if ctx.Err() != nil || len(in) != 1 {
				t.Fatal("Flush blocked or lost backpressure")
			}
			strategy.BeginShutdown()
			strategy.BeginShutdown()
			select {
			case in <- event("C", "30"):
			case <-time.After(time.Second):
				t.Fatal("input still blocked")
			}
			close(in)
			select {
			case <-done:
			case <-time.After(time.Second):
				t.Fatal("shutdown blocked")
			}
			if calls != 1 || len(out) != 0 {
				t.Fatal("sent or committed after failure", calls, len(out))
			}
		})
	}
}

func TestShutdownStillCommitsHealthyBatches(t *testing.T) {
	abort := make(chan struct{})
	defer close(abort)
	strategy := NewBatchStrategy(ArraySerializer, time.Hour, 2, 3, 10, "test", abort)
	in, out := make(chan *message.Message, 2), make(chan *message.Message, 2)
	in <- event("A", "10")
	in <- event("", "20")
	close(in)
	strategy.BeginShutdown()
	var payload string
	strategy.Send(in, out, func(b []byte) error { payload = string(b); return nil })
	if payload != "[A]" || len(out) != 1 || (<-out).Origin.Offset != "20" {
		t.Fatal("lost healthy batch", payload)
	}
}

func TestFailureDuringFlush(t *testing.T) {
	abort := make(chan struct{})
	defer close(abort)
	strategy := NewBatchStrategy(ArraySerializer, time.Hour, 1, 10, 100, "test", abort)
	in, out := make(chan *message.Message, 1), make(chan *message.Message, 1)
	in <- event("A", "10")
	done := make(chan struct{})
	go func() {
		defer close(done)
		strategy.Send(in, out, func([]byte) error { return errors.New("400") })
	}()
	// Only Flush can dispatch the partial batch. Its caller must be woken
	// even when the sender is waiting inside the flush handler itself.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	strategy.Flush(ctx)
	if ctx.Err() != nil {
		t.Fatal("flush waited for forced cancellation")
	}
	strategy.BeginShutdown()
	close(in)
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("shutdown stalled")
	}
	if len(out) != 0 {
		t.Fatal("committed a failed batch")
	}
}

func TestKafkaFinalSize(t *testing.T) {
	for _, async := range []bool{false, true} {
		in, out := make(chan *message.Message, 3), make(chan *message.Message, 3)
		in <- event("aa", "10")
		dlq := event("oversized", "20")
		dlq.DLQ = &message.DeadLetter{Kind: "parse_error"}
		in <- dlq
		in <- event("cc", "30")
		close(in)
		var payloads []string
		send := func(b []byte) error { payloads = append(payloads, string(b)); return nil }
		s := NewStreamStrategy(nil, 2)
		if async {
			s = NewAsyncStrategy(3, 2, func(seq uint64, b []byte) <-chan error {
				done := make(chan error, 1)
				done <- send(b)
				return done
			}, nil)
		}
		s.Send(in, out, send)
		if len(payloads) != 2 || payloads[0] != "aa" || payloads[1] != "cc" || len(out) != 3 {
			t.Fatal(payloads)
		}
		for i, off := range []string{"10", "20", "30"} {
			m := <-out
			if m.Origin.Offset != off || m.Dropped != (i == 1) || m.Dropped && m.Content != nil {
				t.Fatal(m)
			}
		}
	}
}
