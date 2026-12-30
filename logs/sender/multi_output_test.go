//go:build !no_logs

package sender

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"testing/synctest"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"flashcat.cloud/categraf/logs/client"
	"flashcat.cloud/categraf/logs/message"
)

type testOutput struct {
	submission
	retry func([]byte) error
}

func (o testOutput) IsAsync() bool                            { return o.submission != nil }
func (o testOutput) Submit(seq uint64, b []byte) <-chan error { return o.submission(seq, b) }
func (o testOutput) Send(b []byte) error                      { return o.retry(b) }

func TestMultiOutputConfig(t *testing.T) {
	abort := make(chan struct{})
	defer close(abort)
	selectOne := func(*message.Message) OutputMask { return 1 }
	valid := testOutput{submission: func(uint64, []byte) <-chan error { return nil }}
	for _, outputs := range [][]AsyncOutput{nil, {nil}, {testOutput{}}, {valid, valid, valid, valid, valid, valid, valid, valid, valid}} {
		if _, err := NewMultiOutputStrategy(1, 10, outputs, selectOne, abort); err == nil {
			t.Fatal("accepted invalid registry")
		}
	}
}

func TestMultiOutputOrder(t *testing.T) {
	initial, commits := testutil.ToFloat64(inFlight), testutil.ToFloat64(delivered)
	synctest.Test(t, func(t *testing.T) {
		abort := make(chan struct{})
		defer close(abort)
		a, b, c := make(chan error, 1), make(chan error, 1), make(chan error, 1)
		primary := testOutput{submission: func(seq uint64, data []byte) <-chan error {
			if seq != 1 || string(data) != "A" {
				t.Errorf("unexpected primary request %d", seq)
			}
			return a
		}}
		archive := testOutput{submission: func(seq uint64, data []byte) <-chan error {
			switch seq {
			case 1:
				return b
			case 4:
				return c
			default:
				t.Errorf("unexpected archive request %d", seq)
				return nil
			}
		}}
		outputs := []AsyncOutput{primary, archive}
		strategy, err := NewMultiOutputStrategy(4, 2, outputs, func(m *message.Message) OutputMask {
			if m.DLQ != nil {
				return 2
			}
			return 3
		}, abort)
		if err != nil {
			t.Fatal(err)
		}
		outputs[0] = nil // the registry must be a snapshot
		in, out := make(chan *message.Message, 5), make(chan *message.Message, 5)
		in <- event("A", "10")
		in <- event("", "20")
		in <- event("big", "30")
		dlq := event("D", "40")
		dlq.DLQ = &message.DeadLetter{Kind: "parse_error"}
		in <- dlq
		in <- event("", "50")
		close(in)
		go strategy.Send(in, out, nil)
		synctest.Wait()
		c <- nil
		a <- nil
		synctest.Wait()
		if testutil.ToFloat64(inFlight) != initial+4 || testutil.ToFloat64(delivered) != commits {
			t.Fatal("incorrect in-flight or committed metrics")
		}
		if len(out) != 0 || len(in) != 1 || len(c) != 1 || len(a) != 0 {
			t.Fatal("partial ACK advanced the window")
		}
		b <- nil
		synctest.Wait()
		if testutil.ToFloat64(inFlight) != initial || testutil.ToFloat64(delivered) != commits+2 {
			t.Fatal("markers or copies counted as logical commits")
		}
		for i, offset := range []string{"10", "20", "30", "40", "50"} {
			m := <-out
			if m.Origin.Offset != offset || m.Dropped != (i == 1 || i == 2 || i == 4) {
				t.Fatal("unexpected commit", m)
			}
		}
	})
}

func TestMultiOutputFlush(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		abort := make(chan struct{})
		defer close(abort)
		const size = 64
		var receipts [size]chan error
		output := testOutput{submission: func(seq uint64, data []byte) <-chan error {
			done := make(chan error, 1)
			receipts[seq-1] = done
			return done
		}}
		strategy, err := NewMultiOutputStrategy(3, 10, []AsyncOutput{output}, func(*message.Message) OutputMask { return 1 }, abort)
		if err != nil {
			t.Fatal(err)
		}
		in, out := make(chan *message.Message, size), make(chan *message.Message, size)
		for i := range size {
			in <- event("A", fmt.Sprint(i))
		}
		go strategy.Send(in, out, nil)
		defer close(in)
		flushed := make(chan struct{})
		go func() {
			strategy.Flush(context.Background())
			close(flushed)
		}()
		for i := range size {
			synctest.Wait()
			if len(out) != i || receipts[i] == nil || (i+3 < size && receipts[i+3] != nil) {
				t.Fatalf("window crossed slot %d", i)
			}
			select {
			case <-flushed:
				t.Fatal("premature flush")
			default:
			}
			receipts[i] <- nil
		}
		<-flushed
		for i := range size {
			if m := <-out; m.Origin.Offset != fmt.Sprint(i) {
				t.Fatalf("wrong offset at slot %d", i)
			}
		}
	})
}

func TestMultiOutputFailure(t *testing.T) {
	for _, mode := range []string{"empty", "unknown", "nil", "closed", "permanent", "canceled", "retry", "abort"} {
		t.Run(mode, func(t *testing.T) {
			initial, pauses, retries := testutil.ToFloat64(inFlight), testutil.ToFloat64(paused), testutil.ToFloat64(retried)
			synctest.Test(t, func(t *testing.T) {
				abort := make(chan struct{})
				defer func() {
					if mode != "abort" {
						close(abort)
					}
				}()
				receipt := make(chan error, 1)
				attempts := 0
				output := testOutput{
					submission: func(uint64, []byte) <-chan error {
						if mode == "empty" || mode == "unknown" {
							t.Error("submitted an invalid selection")
						}
						if mode == "nil" {
							return nil
						}
						return receipt
					},
					retry: func(data []byte) error {
						attempts++
						if attempts == 1 {
							return client.NewRetryableError(errors.New("busy"))
						}
						return errors.New("forbidden")
					},
				}
				strategy, err := NewMultiOutputStrategy(2, 1024, []AsyncOutput{output}, func(*message.Message) OutputMask {
					switch mode {
					case "empty":
						return 0
					case "unknown":
						return 3
					}
					return 1
				}, abort)
				if err != nil {
					t.Fatal(err)
				}
				in, out := make(chan *message.Message, 2), make(chan *message.Message, 2)
				in <- event("A", "10")
				in <- event("", "20")
				done := make(chan struct{})
				go func() { strategy.Send(in, out, nil); close(done) }()
				synctest.Wait()
				switch mode {
				case "closed":
					close(receipt)
				case "canceled":
					receipt <- context.Canceled
				case "permanent":
					receipt <- errors.New("forbidden")
				case "retry":
					receipt <- client.NewRetryableError(errors.New("busy"))
				case "abort":
					close(abort)
				}
				if mode != "abort" {
					<-strategy.Failed()
					strategy.Flush(context.Background())
					strategy.BeginShutdown()
				}
				close(in)
				<-done
				if mode == "abort" {
					receipt <- nil // late callback after forced shutdown
				}
				if mode != "abort" {
					pauses++
				}
				if testutil.ToFloat64(inFlight) != initial || testutil.ToFloat64(paused) != pauses || testutil.ToFloat64(retried) != retries+float64(attempts) {
					t.Fatal("incorrect shutdown, pause or retry metrics")
				}
				if len(out) != 0 || (mode == "retry" && attempts != 2) || (mode != "retry" && attempts != 0) {
					t.Fatal("unexpected commits or retries", len(out), attempts)
				}
			})
		})
	}
}

func TestMultiOutputWrappedCancelOnAbort(t *testing.T) {
	initial, pauses, retries := testutil.ToFloat64(inFlight), testutil.ToFloat64(paused), testutil.ToFloat64(retried)
	synctest.Test(t, func(t *testing.T) {
		abort := make(chan struct{})
		receipt := make(chan error, 1)
		output := testOutput{
			submission: func(uint64, []byte) <-chan error { return receipt },
			retry: func([]byte) error {
				close(abort)
				return fmt.Errorf("send aborted: %w", context.Canceled)
			},
		}
		strategy, err := NewMultiOutputStrategy(2, 1024, []AsyncOutput{output}, func(*message.Message) OutputMask { return 1 }, abort)
		if err != nil {
			t.Fatal(err)
		}
		in, out := make(chan *message.Message, 1), make(chan *message.Message, 1)
		in <- event("A", "10")
		done := make(chan struct{})
		go func() { strategy.Send(in, out, nil); close(done) }()
		synctest.Wait()
		receipt <- client.NewRetryableError(errors.New("busy"))
		close(in)
		<-done
		select {
		case <-strategy.Failed():
			t.Fatal("wrapped context.Canceled triggered permanent pause")
		default:
		}
		if testutil.ToFloat64(inFlight) != initial || testutil.ToFloat64(paused) != pauses || testutil.ToFloat64(retried) != retries+1 || len(out) != 0 {
			t.Fatalf("unexpected state: inflight=%v paused=%v retried=%v out=%d",
				testutil.ToFloat64(inFlight)-initial, testutil.ToFloat64(paused)-pauses, testutil.ToFloat64(retried)-retries, len(out))
		}
	})
}

func BenchmarkOrderedOutputs(b *testing.B) {
	for _, n := range []int{0, 1, 2, 8} {
		name := fmt.Sprintf("multi%d", n)
		if n == 0 {
			name = "single"
		}
		b.Run(name, func(b *testing.B) {
			abort := make(chan struct{})
			defer close(abort)
			submit := func(uint64, []byte) <-chan error {
				done := make(chan error, 1)
				done <- nil
				return done
			}
			s := NewAsyncStrategy(256, 4096, submit, abort)
			if n > 0 {
				outputs := make([]AsyncOutput, n)
				for i := range outputs {
					outputs[i] = testOutput{submission: submit}
				}
				var err error
				s, err = NewMultiOutputStrategy(256, 4096, outputs, func(*message.Message) OutputMask { return (1 << n) - 1 }, abort)
				if err != nil {
					b.Fatal(err)
				}
			}
			m := event("encoded", "1")
			in, out := make(chan *message.Message, 256), make(chan *message.Message, 256)
			go func() { s.Send(in, out, nil); close(out) }()
			b.ReportAllocs()
			for b.Loop() {
				in <- m
				<-out
			}
			close(in)
			for range out {
			}
		})
	}
}
