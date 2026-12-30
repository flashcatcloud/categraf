//go:build !no_logs && (linux || darwin)

package sender

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"flashcat.cloud/categraf/logs/client"
	"flashcat.cloud/categraf/logs/internal/spool"
	"flashcat.cloud/categraf/logs/message"
)

type diskTransport struct {
	deliver func(context.Context, int, string, [][]byte) error
	close   func()
}

func (d diskTransport) Deliver(ctx context.Context, i int, topic string, b [][]byte) error {
	return d.deliver(ctx, i, topic, b)
}
func (d diskTransport) Close() { d.close() }

func TestSpoolFullRestart(t *testing.T) {
	p, row := handoffFixture(t)
	p.BatchRecords = 1
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	open := func() *spool.Queue {
		q, err := spool.OpenAuthorized(dir, 70, p.Allows)
		if err != nil {
			t.Fatal(err)
		}
		return q
	}
	q := open()
	attempts := make(chan string, 4)
	released := make(chan error, 1)
	tpt := diskTransport{
		deliver: func(ctx context.Context, i int, topic string, b [][]byte) error {
			if i != 0 || topic != "events" || len(b) != 1 {
				return errors.New("wrong binding")
			}
			attempts <- string(b[0])
			<-ctx.Done()
			return ctx.Err()
		},
		close: func() { _, err := spool.Open(dir, 70); released <- err },
	}
	in, out := make(chan *message.Message, 2), make(chan *message.Message, 2)
	done := make(chan struct{}, 1)
	start := func(q *spool.Queue, tpt diskTransport) Strategy {
		s := NewSpoolStrategy(t.Context(), p, q, tpt)
		go func() { s.Send(in, out, nil); done <- struct{}{} }()
		return s
	}
	s := start(q, tpt)
	m := row()
	in <- m
	in <- row()
	select {
	case <-attempts:
	case <-time.After(3 * time.Second):
		t.Fatal("missing replay")
	}
	if <-out != m {
		t.Fatal("lost head")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	s.Flush(ctx)
	if ctx.Err() == nil || len(out) > 0 {
		t.Fatal("advanced past full queue")
	}
	s.BeginShutdown()
	close(in)
	if !errors.Is(<-released, spool.ErrBusy) {
		t.Fatal("premature lock release")
	}
	<-done
	q = open()
	if n, _ := q.Usage(); n != 1 || len(out) != 0 {
		t.Fatal("lost backlog or committed blocked suffix")
	}
	calls := 0
	tpt.deliver = func(ctx context.Context, i int, topic string, b [][]byte) error {
		calls++
		if calls == 1 {
			return client.NewRetryableError(errors.New("offline"))
		}
		return nil
	}
	in = make(chan *message.Message, 1)
	in <- row()
	s = start(q, tpt)
	select {
	case <-out:
	case <-time.After(3 * time.Second):
		t.Fatal("capacity never released")
	}
	s.BeginShutdown()
	close(in)
	<-done
	if !errors.Is(<-released, spool.ErrBusy) || calls < 2 {
		t.Fatal("missing retry or lock")
	}
}
