//go:build !no_logs && (linux || darwin)

package sender

import (
	"context"
	"errors"
	"io"
	"testing"
	"testing/synctest"
	"time"

	"flashcat.cloud/categraf/config"
	lc "flashcat.cloud/categraf/config/logs"
	"flashcat.cloud/categraf/logs/internal/spool"
	"flashcat.cloud/categraf/logs/message"
	"flashcat.cloud/categraf/logs/processor/pipeline"
	"flashcat.cloud/categraf/logs/spooling"
)

func handoffFixture(t testing.TB) (*spooling.Plan, func() *message.Message) {
	t.Helper()
	item := &lc.LogsConfig{Name: "app", Type: "file", Path: "x", Pipeline: "p", Topic: "events"}
	l := config.Logs{SendType: "kafka", SendTo: "a:9092", BatchConcurrence: 1, BatchMaxContentSize: 64, Items: []*lc.LogsConfig{item},
		Pipelines: map[string]pipeline.Spec{"p": {"processors": []pipeline.Spec{{"type": "json"}}, "allowed_topics": []string{"events"}, "delivery": map[string][]string{"events": {"main"}}}},
		Spool:     pipeline.Spec{"enable": true, "max_bytes": 4096, "batch_bytes": 256, "batch_records": 3, "linger_ms": 100, "sources": map[string]string{"app": "v1"}, "targets": map[string]string{"main": "cluster/domain"}}}
	p, err := spooling.Compile(l, l.CompilePipelines(false))
	if err != nil {
		t.Fatal(err)
	}
	source := lc.NewLogSource("app", item)
	return p, func() *message.Message { return message.NewMessageWithSource([]byte("x"), "", source, 0) }
}

func TestHandoffOrderedFlush(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		plan, row := handoffFixture(t)
		in, out := make(chan *message.Message, 11), make(chan *message.Message, 11)
		var sizes []int
		h := NewHandoff(plan, func(b spool.Batch) error { sizes = append(sizes, len(b.Records)); return nil }, nil, nil)
		done := make(chan error, 1)
		go func() { done <- h.Run(t.Context(), in, out) }()
		in <- row()
		time.Sleep(80 * time.Millisecond)
		in <- row()
		synctest.Wait()
		if len(out) > 0 {
			t.Fatal("early ACK")
		}
		time.Sleep(21 * time.Millisecond)
		synctest.Wait()
		if len(out) != 2 || sizes[0] != 2 {
			t.Fatal("sliding deadline")
		}
		for range 4 {
			in <- row()
		}
		h.Flush(t.Context())
		if len(out) != 6 || len(sizes) != 3 || sizes[1] != 3 || sizes[2] != 1 {
			t.Fatal("record limit or flush", sizes)
		}
		for range 3 {
			m := row()
			m.Content = make([]byte, 64)
			in <- m
		}
		marker := row()
		marker.Dropped = true
		in <- marker
		in <- row()
		close(in)
		if err := <-done; err != nil || len(out) != 11 {
			t.Fatal(err, len(out))
		}
		if len(sizes) != 6 || sizes[3] != 2 || sizes[4] != 1 || sizes[5] != 1 {
			t.Fatal("byte cap, marker or tail", sizes)
		}
	})
}

func TestHandoffFull(t *testing.T) {
	for _, result := range []error{nil, io.ErrShortWrite, context.Canceled} {
		synctest.Test(t, func(t *testing.T) {
			plan, row := handoffFixture(t)
			space, stop := make(chan struct{}, 1), make(chan struct{})
			in, out := make(chan *message.Message, 2), make(chan *message.Message, 2)
			in <- row()
			drop := row()
			drop.Dropped = true
			in <- drop
			close(in)
			calls := 0
			h := NewHandoff(plan, func(spool.Batch) error {
				calls++
				if calls == 1 {
					return spool.ErrFull
				}
				return result
			}, space, stop)
			done := make(chan error, 1)
			go func() { done <- h.Run(t.Context(), in, out) }()
			synctest.Wait()
			if calls != 1 || len(out) != 0 {
				t.Fatal("full queue spun or committed")
			}
			if result == context.Canceled {
				close(stop)
			} else {
				space <- struct{}{}
			}
			if err := <-done; !errors.Is(err, result) {
				t.Fatal(err)
			}
			if result == nil {
				if len(out) != 2 || (<-out).Dropped || <-out != drop {
					t.Fatal("commit order")
				}
			} else if len(out) != 0 {
				t.Fatal("acknowledged failed publication")
			}
		})
	}
}

func BenchmarkSpoolHandoff(b *testing.B) {
	p, row := handoffFixture(b)
	p.BatchRecords = 256
	p.BatchBytes = 1 << 20
	m := row()
	m.Content = make([]byte, 512)
	p.RecordBytes = 512
	in, out := make(chan *message.Message, 256), make(chan *message.Message, 256)
	h := NewHandoff(p, func(spool.Batch) error { return nil }, nil, nil)
	done := make(chan error, 1)
	go func() { done <- h.Run(b.Context(), in, out) }()
	b.ReportAllocs()
	b.SetBytes(256 * 512)
	for b.Loop() {
		for range 256 {
			in <- m
		}
		for range 256 {
			<-out
		}
	}
	close(in)
	if err := <-done; err != nil {
		b.Fatal(err)
	}
}
