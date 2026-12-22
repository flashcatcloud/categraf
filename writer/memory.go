package writer

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/api"
	"github.com/prometheus/prometheus/prompb"

	"flashcat.cloud/categraf/config"
	"flashcat.cloud/categraf/pkg/logx"
	"flashcat.cloud/categraf/types"
)

const removalTimeout = 5 * time.Second

// Samples are shared read-only, but each destination owns its FIFO. A slow
// retired writer must not hold the routing lock or stall the other senders.
type memorySender struct {
	queue   *types.SafeList[*prompb.TimeSeries]
	client  atomic.Pointer[Writer]
	batch   atomic.Int64
	ctx     context.Context
	cancel  context.CancelFunc
	drain   chan struct{}
	active  sync.WaitGroup // queue reader and synchronous writes
	dropped atomic.Uint64
}

func newMemorySender(w Writer, batch int) *memorySender {
	ctx, cancel := context.WithCancel(context.Background())
	s := &memorySender{
		queue: types.NewSafeList[*prompb.TimeSeries](),
		ctx:   ctx, cancel: cancel, drain: make(chan struct{}),
	}
	s.client.Store(&w)
	s.batch.Store(int64(batch))
	s.active.Go(s.run)
	return s
}

func (s *memorySender) run() {
	for s.ctx.Err() == nil {
		items := s.queue.PopBackN(int(s.batch.Load()))
		if len(items) > 0 {
			s.send(toSeries(items))
			continue
		}
		select {
		case <-s.drain:
			// The last enqueue may have raced with the empty pop above.
			if s.queue.Len() == 0 {
				return
			}
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func (s *memorySender) send(items []prompb.TimeSeries) {
	w := s.client.Load()
	err := w.write(s.ctx, items)
	// The client can retire between Load and the request obtaining a
	// connection. Close any connections returned after the swap as well.
	if w != s.client.Load() {
		w.closeIdle()
	}
	if err != nil {
		select {
		case <-s.drain:
			s.dropped.Add(uint64(len(items)))
		default:
		}
	}
}

func (w Writer) closeIdle() {
	if c, ok := w.Client.(api.CloseIdler); ok {
		c.CloseIdleConnections()
	}
}

// Keep the historical last-writer-per-URL behavior in memory mode. A changed
// tenant is a removal and an addition, never reroute its backlog.
func (ws *Writers) replaceMemory(list []Writer, opts config.WriterOpt, timeout time.Duration) {
	targets := make(map[string]Writer, len(list))
	for _, w := range list {
		targets[w.Opts.Url] = w
	}
	ws.Lock()
	next := make(map[string]*memorySender, len(targets))
	for url, w := range targets {
		s := ws.memory[url]
		if s != nil {
			old := s.client.Load()
			if queueDirName(url, old.Opts, old.tlsIdentity) == queueDirName(url, w.Opts, w.tlsIdentity) {
				delete(ws.memory, url)
				s.batch.Store(int64(opts.Batch))
				if w.Client != old.Client {
					s.client.Store(&w)
					old.closeIdle()
				}
				next[url] = s
				continue
			}
		}
		next[url] = newMemorySender(w, opts.Batch)
	}
	removed := ws.memory
	ws.memory, ws.capacity = next, opts.ChanSize
	for _, s := range removed {
		close(s.drain)
	}
	ws.Unlock()

	if len(removed) == 0 {
		return
	}
	timer := time.AfterFunc(timeout, func() {
		for _, s := range removed {
			s.cancel()
		}
	})
	defer timer.Stop()
	for _, s := range removed {
		s.active.Wait()
		s.cancel()
		w := s.client.Load()
		w.closeIdle()
		n := s.dropped.Load() + uint64(s.queue.Len())
		ws.Lock()
		ws.RemovedDropped += n
		ws.Unlock()
		logx.Infof("writer removed destination=%s dropped_series=%d", writerLabel(w.Opts.Url), n)
	}
}
