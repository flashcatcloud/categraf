package writer

import (
	"context"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"flashcat.cloud/categraf/config"
	"flashcat.cloud/categraf/types"
	"github.com/prometheus/client_golang/api"
	"github.com/prometheus/prometheus/prompb"
)

type retiringClient struct {
	api.Client
	swap func()
	idle bool
}

func (c *retiringClient) Do(context.Context, *http.Request) (*http.Response, []byte, error) {
	c.swap()
	c.idle = true
	return &http.Response{StatusCode: http.StatusOK}, nil, nil
}

func (c *retiringClient) CloseIdleConnections() { c.idle = false }

func TestMemoryCloseIdleAfterClientSwap(t *testing.T) {
	s := &memorySender{ctx: t.Context()}
	old := &retiringClient{}
	opt := config.WriterOption{Url: "http://example.invalid/write"}
	s.client.Store(&Writer{Opts: opt, Client: old})
	ws := &Writers{memory: map[string]*memorySender{opt.Url: s}}
	old.swap = func() {
		opt.Timeout = 1000
		ws.replaceMemory([]Writer{{Opts: opt, Client: &retiringClient{}}}, config.WriterOpt{}, time.Second)
	}
	s.send([]prompb.TimeSeries{{}})
	if old.idle || s.client.Load().Client == old {
		t.Fatal("request returned an idle connection to the retired client")
	}
}

func reloadWriters(t *testing.T, c *config.ConfigType) {
	t.Helper()
	finish, err := PrepareReload(c)
	if err != nil {
		t.Fatal(err)
	}
	config.Config.Store(c)
	finish(true)
}

func initMemory(t *testing.T, opts ...config.WriterOption) {
	t.Helper()
	old, prev, f := config.Config.Load(), writers, newWriterFunc
	newWriterFunc = func(opt config.WriterOption) (Writer, error) {
		w, err := newWriter(opt)
		if err == nil {
			isolateDial(t, &w)
		}
		return w, err
	}
	config.Config.Store(&config.ConfigType{Writers: opts, WriterOpt: config.WriterOpt{Batch: 10, ChanSize: 10000}})
	if err := InitWriters(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		writers.replaceMemory(nil, config.WriterOpt{}, time.Second)
		config.Config.Store(old)
		writers, newWriterFunc = prev, f
	})
}

func samples(from, to int) {
	var batch []*types.Sample
	for i := from; i < to; i++ {
		batch = append(batch, types.NewSample("", "m", i, map[string]string{"seq": strconv.Itoa(i)}))
	}
	WriteSamples(batch)
}

func checkSeries(t *testing.T, r *receiver, from, to int) {
	t.Helper()
	waitFor(t, 5*time.Second, func() bool { return len(r.got()) >= to-from })
	got := r.got()
	slices.Sort(got)
	if len(got) != to-from {
		t.Fatalf("got %d series want %d", len(got), to-from)
	}
	for i, n := range got {
		if n != from+i {
			t.Fatalf("seq %d: got %d want %d", i, n, from+i)
		}
	}
}

func TestReloadMemoryRetainAndDrain(t *testing.T) {
	a, b := newReceiver(t), newReceiver(t)
	wa, wb := config.WriterOption{Url: a.srv.URL}, config.WriterOption{Url: b.srv.URL}
	initMemory(t, wa)
	s := writers.memory[wa.Url]
	samples(0, 100)
	c := *config.Config.Load()
	c.Writers = []config.WriterOption{wa, wb}
	c.Writers[0].Timeout = 1000
	c.WriterOpt.Batch = 7
	c.WriterOpt.ChanSize = 150
	reloadWriters(t, &c)
	if writers.memory[wa.Url] != s || s.client.Load().Opts.Timeout != 1000 || s.batch.Load() != 7 || writers.capacity != 150 {
		t.Fatal("writer not updated in place")
	}
	samples(100, 140)
	next := c
	next.Writers = c.Writers[:1]
	next.WriterOpt.ChanSize = 10
	reloadWriters(t, &next)
	checkSeries(t, b, 100, 140)
	checkSeries(t, a, 0, 140)
	WriteTimeSeries(series(140, 145))
	checkSeries(t, a, 0, 145)
	if len(b.got()) != 40 || QueueMetrics().RemovedDropped != 0 {
		t.Fatal("incorrect drain")
	}
}

func TestReloadMemoryTimeout(t *testing.T) {
	logs := captureLog(t)
	a, b := newReceiver(t), newReceiver(t)
	b.hang.Store(true)
	wa := config.WriterOption{Url: a.srv.URL}
	initMemory(t, wa, config.WriterOption{Url: b.srv.URL + "?token=hidden-token"})
	samples(0, 25)
	waitFor(t, time.Second, func() bool { return b.reqs.Load() > 0 })
	done := make(chan struct{})
	go func() { WriteTimeSeries(series(25, 30)); close(done) }()
	waitFor(t, time.Second, func() bool { return b.reqs.Load() == 2 })
	list := []Writer{*writers.memory[wa.Url].client.Load()}
	writers.replaceMemory(list, config.Config.Load().WriterOpt, 50*time.Millisecond)
	<-done
	checkSeries(t, a, 0, 30)
	if n := QueueMetrics().RemovedDropped; n != 30 || !strings.Contains(logs.String(), "dropped_series=30") || strings.Contains(logs.String(), "hidden-token") {
		t.Fatalf("dropped=%d, logs=%s", n, logs.String())
	}
}

func TestReloadPersistReattach(t *testing.T) {
	logs := captureLog(t)
	a, b := newReceiver(t), newReceiver(t)
	b.hang.Store(true)
	if err := initForTest(t, t.TempDir(), config.WriterOption{Url: a.srv.URL}, config.WriterOption{Url: b.srv.URL}); err != nil {
		t.Fatal(err)
	}
	before := config.Config.Load()
	s := persist.senders[0]
	WriteTimeSeries(series(0, 20))
	waitFor(t, time.Second, func() bool { return b.reqs.Load() > 0 })
	samples(20, 30)
	c := *before
	c.Writers = before.Writers[:1]
	c.WriterOpt.Batch = 4
	c.WriterOpt.ChanSize = 200
	c.WriterOpt.Persist.FlushInterval = config.Duration(10 * time.Millisecond)
	reloadWriters(t, &c)
	if s != persist.senders[0] || persist.batch != 4 || persist.interval != 10*time.Millisecond || !strings.Contains(logs.String(), "no configured writer uses it now") {
		t.Fatalf("reload: %s", logs.String())
	}
	b.hang.Store(false)
	WriteTimeSeries(series(30, 35))
	reloadWriters(t, before)
	checkSeries(t, b, 0, 30)
	checkSeries(t, a, 0, 35)
	if strings.Contains(logs.String(), "register writer queue metric") {
		t.Fatal("stale collector")
	}
}

func TestReloadPersistIdentity(t *testing.T) {
	for _, id := range []string{"", "shared"} {
		t.Run("queue-"+id, func(t *testing.T) {
			a, b := newReceiver(t), newReceiver(t)
			a.hang.Store(true)
			if err := initForTest(t, t.TempDir(), config.WriterOption{Url: a.srv.URL, PersistQueueID: id}); err != nil {
				t.Fatal(err)
			}
			old := config.Config.Load()
			q := persist.senders[0].q
			WriteTimeSeries(series(0, 7))
			waitFor(t, time.Second, func() bool { return a.reqs.Load() > 0 })
			c := *old
			c.Writers = []config.WriterOption{{Url: b.srv.URL, Headers: []string{"X-Scope-OrgID", "second"}, BasicAuthUser: "new", BasicAuthPass: "hidden", PersistQueueID: id, PersistMaxDiskUsage: "5MiB"}}
			zero := 0
			c.WriterOpt.Persist.MaxInmemoryBlocks = &zero
			reloadWriters(t, &c)
			if (q == persist.senders[0].q) != (id != "") {
				t.Fatal("wrong queue ownership")
			}
			WriteTimeSeries(series(7, 10))
			if id != "" {
				checkSeries(t, b, 0, 10)
			} else {
				checkSeries(t, b, 7, 10)
				a.hang.Store(false)
				reloadWriters(t, old)
				checkSeries(t, a, 0, 7)
			}
			if b.auth.Load() != "new:hidden" {
				t.Error("new credentials missing")
			}
		})
	}
}

func TestReloadPersistAbort(t *testing.T) {
	a, b := newReceiver(t), newReceiver(t)
	if err := initForTest(t, t.TempDir(), config.WriterOption{Url: a.srv.URL}); err != nil {
		t.Fatal(err)
	}
	c := *config.Config.Load()
	c.Writers = append(slices.Clone(c.Writers), config.WriterOption{Url: b.srv.URL})
	finish, err := PrepareReload(&c)
	if err != nil {
		t.Fatal(err)
	}
	finish(false)
	bad := c
	bad.Writers = append(slices.Clone(c.Writers), config.WriterOption{Url: "http://invalid", PersistMaxDiskUsage: "bad"})
	if _, err := PrepareReload(&bad); err == nil {
		t.Error("bad disk limit accepted")
	}
	WriteTimeSeries(series(0, 10))
	reloadWriters(t, &c)
	WriteTimeSeries(series(10, 15))
	checkSeries(t, a, 0, 15)
	checkSeries(t, b, 10, 15)
}

func TestReloadConcurrent(t *testing.T) {
	for _, mode := range []string{"memory", "disk"} {
		t.Run(mode, func(t *testing.T) {
			r := newReceiver(t)
			w := config.WriterOption{Url: r.srv.URL}
			if mode == "memory" {
				initMemory(t, w)
			} else if err := initForTest(t, t.TempDir(), w); err != nil {
				t.Fatal(err)
			}
			var wg sync.WaitGroup
			for i := range 4 {
				wg.Go(func() {
					for j := range 20 {
						n := 100*i + 5*j
						samples(n, n+4)
						WriteTimeSeries(series(n+4, n+5))
					}
				})
			}
			for i := range 20 {
				c := *config.Config.Load()
				c.WriterOpt.Batch = 5 + i
				c.WriterOpt.ChanSize = 1000 + i
				reloadWriters(t, &c)
			}
			wg.Wait()
			checkSeries(t, r, 0, 400)
		})
	}
}
