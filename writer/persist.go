package writer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/golang/snappy"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/prometheus/prompb"

	"flashcat.cloud/categraf/config"
	"flashcat.cloud/categraf/writer/persistqueue"
)

const (
	retryMinInterval = time.Second
	retryMaxInterval = 30 * time.Second
	failureLogEvery  = time.Minute
	dropLogEvery     = 10 * time.Second
	maxLoggedErr     = 384
)

// persist is non-nil when writer_opt.persist.enable is true. It is set once in
// InitWriters before any producer starts and never changes afterwards.
var persist *persistState

// persistState batches time series into snappy encoded remote write blocks and
// hands every block to the queue of each writer.
type persistState struct {
	batch    int
	interval time.Duration

	mu      sync.Mutex
	pending []prompb.TimeSeries
	closed  bool

	senders []*persistSender

	ticker    *time.Ticker
	stopFlush chan struct{}
	flushDone chan struct{}

	loopStop atomic.Bool
	loopDone chan struct{}

	// intake guards the shared queue against WriteSamples calls racing with
	// close: once intakeClosed is set under the write lock, close drains the
	// shared queue and later calls are counted as dropped instead of being
	// left in a queue nobody reads.
	intake       sync.RWMutex
	intakeClosed bool

	closeOnce sync.Once

	droppedAfterClose atomic.Int64
	lastCloseDropLog  atomic.Int64
	encodeErrors      atomic.Int64
}

// persistSender drains one writer's queue in FIFO order.
type persistSender struct {
	options    persistqueue.Options
	collectors []prometheus.Collector
	registry   prometheus.Registerer
	w          Writer
	q          *persistqueue.Queue
	label      string // redacted writer address, metric label "writer"
	queue      string // queue directory name, metric label "queue"
	name       string // label plus queue id, used in logs

	// secrets are redacted from error messages before they are logged.
	secrets []string

	stop   chan struct{}
	done   chan struct{}
	ctx    context.Context
	cancel context.CancelFunc

	requestTimeout time.Duration
	sleep          func(stop <-chan struct{}, d time.Duration) bool

	sentBlocks    atomic.Int64
	failures      atomic.Int64
	retries       atomic.Int64
	droppedBlocks atomic.Int64

	lastPushErrLog time.Time
	pushErrMu      sync.Mutex
}

// writerLabel returns the writer address without credentials, query string or
// fragment, for logs, metric labels and metainfo.
func writerLabel(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		sum := sha256.Sum256([]byte(raw))
		return "writer-" + hex.EncodeToString(sum[:4])
	}
	u.User = nil
	u.RawQuery = ""
	u.ForceQuery = false
	u.Fragment = ""
	u.RawFragment = ""
	return u.String()
}

// writerSecrets lists configuration values that must never reach logs: the
// full URL, its userinfo and query values, basic auth password and header
// values. Longer values come first so overlapping ones are fully replaced.
func writerSecrets(raw string, opt config.WriterOption) []string {
	var out []string
	add := func(v string) {
		if v != "" {
			out = append(out, v)
		}
	}
	add(raw)
	if u, err := url.Parse(raw); err == nil {
		add(u.RawQuery)
		for _, vs := range u.Query() {
			for _, v := range vs {
				add(v)
				add(url.QueryEscape(v))
			}
		}
		if u.User != nil {
			add(u.User.String())
			add(u.User.Username())
			if pw, ok := u.User.Password(); ok {
				add(pw)
				add(url.QueryEscape(pw))
			}
		}
		u.User = nil
		add(u.String())
	}
	add(opt.BasicAuthPass)
	for i := 1; i < len(opt.Headers); i += 2 {
		add(opt.Headers[i])
	}
	sort.Slice(out, func(i, j int) bool { return len(out[i]) > len(out[j]) })
	return out
}

// describeSendErr turns a send error into a log-safe message. Status errors
// only report the code because response bodies are not under our control and
// may echo request headers; transport errors drop the request URL, which may
// carry query credentials, and any remaining configured secret is redacted.
func describeSendErr(err error, secrets []string) string {
	var se *statusError
	if errors.As(err, &se) {
		return fmt.Sprintf("remote returned status code %d", se.code)
	}
	msg := err.Error()
	var ue *url.Error
	if errors.As(err, &ue) && ue.Err != nil {
		msg = ue.Op + " request failed: " + ue.Err.Error()
	}
	for _, v := range secrets {
		msg = strings.ReplaceAll(msg, v, "<redacted>")
	}
	if len(msg) > maxLoggedErr {
		msg = msg[:maxLoggedErr] + "..."
	}
	return msg
}

// queueDirName derives a stable directory name from everything that decides
// where the data lands: the full URL, basic auth, every header and the TLS
// client identity (a tenant is often chosen by a header such as
// X-Scope-OrgID, by the credentials or by the client certificate). Changing
// any of them moves the writer to a new directory, so a backlog is never sent
// to a different tenant; the old directory is reported as an orphan. Only a
// hash is used because the inputs may carry credentials.
//
// A writer with only a URL keeps the directory name of the URL hash.
func queueDirName(raw string, opt config.WriterOption, tlsID string) string {
	// Field encoding: "\x00tag" then "\x00<len>:<value>" per value, so
	// directories created by earlier releases keep their names.
	h := sha256.New()
	_, _ = h.Write([]byte(raw)) // hash.Hash.Write never fails
	field := func(tag string, vals ...string) {
		_, _ = h.Write([]byte("\x00" + tag))
		for _, v := range vals {
			_, _ = h.Write([]byte("\x00" + strconv.Itoa(len(v)) + ":" + v))
		}
	}
	if opt.BasicAuthUser != "" || opt.BasicAuthPass != "" {
		field("basic_auth", opt.BasicAuthUser, opt.BasicAuthPass)
	}
	type header struct{ k, v string }
	var hs []header
	for i := 0; i+1 < len(opt.Headers); i += 2 {
		hs = append(hs, header{http.CanonicalHeaderKey(strings.TrimSpace(opt.Headers[i])), opt.Headers[i+1]})
	}
	sort.SliceStable(hs, func(i, j int) bool { return hs[i].k < hs[j].k })
	for _, x := range hs {
		field("header", x.k, x.v)
	}
	if tlsID != "" {
		field("tls", tlsID)
	}
	sum := h.Sum(nil)
	return hex.EncodeToString(sum[:8])
}

var queueIDPattern = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,64}$`)

// queueDir returns the queue directory name of a writer: persist_queue_id if
// set, otherwise the hash from queueDirName.
func queueDir(raw string, opt config.WriterOption, tlsID string) (string, error) {
	id := opt.PersistQueueID
	if id == "" {
		return queueDirName(raw, opt, tlsID), nil
	}
	if !queueIDPattern.MatchString(id) || id == "." || id == ".." {
		return "", fmt.Errorf("persist_queue_id %q must be 1-64 characters of letters, digits, '.', '_' or '-'", id)
	}
	return id, nil
}

func requestTimeoutFor(opt config.WriterOption) time.Duration {
	d := time.Duration(opt.DialTimeout+opt.Timeout) * time.Millisecond
	if d <= 0 {
		d = 50 * time.Second
	}
	return d + 10*time.Second
}

// newPersistState opens one queue per writer. list holds every configured
// writer in config order, including writers that share a URL (e.g. one per
// tenant header), which the URL-keyed writer map would collapse.
func newPersistState(list []Writer, cfg config.WriterPersist, batch int) (*persistState, error) {
	p, err := preparePersist(list, cfg, batch, nil)
	if err != nil {
		return nil, err
	}
	used := map[string]bool{}
	for _, s := range p.senders {
		used[s.queue] = true
	}
	reportOrphanQueues(cfg.DataDir, used)
	return p, nil
}

func preparePersist(list []Writer, cfg config.WriterPersist, batch int, existing map[string]*persistSender) (*persistState, error) {
	if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		return nil, fmt.Errorf("create writer queue dir %s: %w", cfg.DataDir, err)
	}
	memBlocks := config.DefaultPersistMaxInmemoryBlocks
	if cfg.MaxInmemoryBlocks != nil {
		memBlocks = *cfg.MaxInmemoryBlocks
	}
	interval := time.Duration(cfg.FlushInterval)
	if interval <= 0 {
		interval = config.DefaultPersistFlushInterval
	}

	p := &persistState{
		batch:     batch,
		interval:  interval,
		stopFlush: make(chan struct{}),
		flushDone: make(chan struct{}),
		loopDone:  make(chan struct{}),
	}
	type entry struct {
		w   Writer
		dir string
	}
	var entries []entry
	owner := make(map[string]Writer, len(list))
	for _, w := range list {
		label := writerLabel(w.Opts.Url)
		d, err := queueDir(w.Opts.Url, w.Opts, w.tlsIdentity)
		if err != nil {
			return nil, fmt.Errorf("writer %s: %w", label, err)
		}
		if other, dup := owner[d]; dup {
			if other.Opts.PersistQueueID == "" && w.Opts.PersistQueueID == "" {
				// Same url, basic auth, headers and TLS identity: the same
				// destination configured twice. Send once, as without
				// persistence.
				log.Printf("W! writer %s is configured more than once with the same url, basic auth, headers and TLS identity; using one queue (dir %s)", label, d)
				continue
			}
			return nil, fmt.Errorf("writers %s and %s use the same queue dir %s, set a distinct persist_queue_id", writerLabel(other.Opts.Url), label, d)
		}
		owner[d] = w
		entries = append(entries, entry{w: w, dir: d})
	}

	for _, e := range entries {
		w := e.w
		key := w.Opts.Url
		label := writerLabel(key)
		limit := cfg.MaxDiskUsageBytes
		if w.Opts.PersistMaxDiskUsage != "" {
			n, err := config.ParseByteSize(w.Opts.PersistMaxDiskUsage)
			if err != nil {
				p.discard(existing)
				return nil, fmt.Errorf("writer %s persist_max_disk_usage: %w", label, err)
			}
			limit = n
		}
		dirName := e.dir
		dir := filepath.Join(cfg.DataDir, dirName)
		name := fmt.Sprintf("%s [queue %s]", label, dirName)
		options := persistqueue.Options{Dir: dir, Name: name, MaxDiskBytes: limit, MaxInmemoryBlocks: memBlocks}
		var q *persistqueue.Queue
		if prev := existing[dirName]; prev != nil {
			if reflect.DeepEqual(w.Opts, prev.w.Opts) && options == prev.options {
				p.senders = append(p.senders, prev)
				continue
			}
			q = prev.q
		} else {
			if prev, ok := persistqueue.ReadMetainfoWriter(dir); ok && prev != name {
				log.Printf("W! writer queue %s: dir was last used by %s, its pending data will be sent to %s", name, prev, label)
			}
			var err error
			q, err = persistqueue.Open(options)
			if err != nil {
				p.discard(existing)
				return nil, fmt.Errorf("open writer queue for %s: %w", name, err)
			}
		}
		ctx, cancel := context.WithCancel(context.Background())
		s := &persistSender{
			options:        options,
			w:              w,
			q:              q,
			label:          label,
			queue:          dirName,
			name:           name,
			secrets:        writerSecrets(key, w.Opts),
			stop:           make(chan struct{}),
			done:           make(chan struct{}),
			ctx:            ctx,
			cancel:         cancel,
			requestTimeout: requestTimeoutFor(w.Opts),
			sleep:          sleepOrStop,
		}
		p.senders = append(p.senders, s)
		st := q.Stats()
		log.Printf("I! writer queue %s: enabled, dir=%s max_disk_usage=%d bytes, pending on disk=%d bytes",
			name, dir, limit, st.DiskPendingBytes)
	}
	return p, nil
}

// reportOrphanQueues warns about queue directories no configured writer uses,
// e.g. after the URL, basic auth or a header of a writer changed. Their data
// is kept but never sent.
func reportOrphanQueues(dataDir string, used map[string]bool) {
	entries, err := os.ReadDir(dataDir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if !e.IsDir() || used[e.Name()] {
			continue
		}
		dir := filepath.Join(dataDir, e.Name())
		name, ok := persistqueue.ReadMetainfoWriter(dir)
		if !ok {
			continue
		}
		size := persistqueue.ChunkBytes(dir)
		if size == 0 {
			log.Printf("I! writer queue dir %s was written by %s, no configured writer uses it and it holds no data; it can be removed", dir, name)
			continue
		}
		log.Printf("W! writer queue dir %s (%d bytes of chunks) was written by %s and no configured writer uses it now, "+
			"because the writer was removed or its url, basic auth, headers or TLS client certificate changed. Its data will not be sent. "+
			"To send it with a writer, add persist_queue_id = %q to that writer only if the data belongs to the writer's current tenant; "+
			"otherwise remove the directory",
			dir, size, name, e.Name())
	}
}

func (p *persistState) start() {
	for _, s := range p.senders {
		go s.run()
	}
	p.ticker = time.NewTicker(p.interval)
	go p.flushLoop()
}

func (p *persistState) flushLoop() {
	defer close(p.flushDone)
	defer p.ticker.Stop()
	for {
		select {
		case <-p.stopFlush:
			return
		case <-p.ticker.C:
			p.mu.Lock()
			p.flushAllLocked()
			p.mu.Unlock()
		}
	}
}

// enqueue takes ownership of ts; labels must already be normalized.
func (p *persistState) enqueue(ts []prompb.TimeSeries) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		p.dropClosed(len(ts))
		return
	}
	p.pending = append(p.pending, ts...)
	off := 0
	for len(p.pending)-off >= p.batch {
		p.packLocked(p.pending[off : off+p.batch])
		off += p.batch
	}
	p.consumeLocked(off)
}

// dropClosed counts series written after the queues were closed, e.g. by an
// input still gathering when the shutdown timeout expired.
func (p *persistState) dropClosed(n int) {
	total := p.droppedAfterClose.Add(int64(n))
	now := time.Now().UnixNano()
	last := p.lastCloseDropLog.Load()
	if (last == 0 || now-last >= int64(dropLogEvery)) && p.lastCloseDropLog.CompareAndSwap(last, now) {
		log.Printf("W! writer queues are closed, dropped series written too late (%d in total)", total)
	}
}

func (p *persistState) flushAllLocked() {
	off := 0
	for off < len(p.pending) {
		end := min(off+p.batch, len(p.pending))
		p.packLocked(p.pending[off:end])
		off = end
	}
	p.consumeLocked(off)
}

// packLocked encodes ts into one block and hands it to every writer queue.
func (p *persistState) packLocked(ts []prompb.TimeSeries) {
	req := prompb.WriteRequest{Timeseries: ts}
	data, err := req.Marshal()
	if err != nil {
		p.encodeErrors.Add(1)
		log.Printf("E! marshal %d series for writer queues failed: %v", len(ts), err)
		return
	}
	block := snappy.Encode(nil, data)
	for _, s := range p.senders {
		s.push(block)
	}
}

// consumeLocked removes the first n pending series, which were packed. It
// runs once per enqueue or flush, so the remainder (less than one batch after
// enqueue) is moved once instead of once per block.
func (p *persistState) consumeLocked(n int) {
	if n == 0 {
		return
	}
	rest := copy(p.pending, p.pending[n:])
	clear(p.pending[rest:])
	p.pending = p.pending[:rest]
	if rest == 0 && cap(p.pending) > 4*p.batch {
		p.pending = nil
	}
}

func (s *persistSender) push(block []byte) {
	err := s.q.Push(block)
	if err == nil {
		return
	}
	s.pushErrMu.Lock()
	defer s.pushErrMu.Unlock()
	if time.Since(s.lastPushErrLog) >= dropLogEvery {
		s.lastPushErrLog = time.Now()
		log.Printf("E! writer queue %s: drop block of %d bytes: %v", s.name, len(block), err)
	}
}

func sleepOrStop(stop <-chan struct{}, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-stop:
		return false
	case <-t.C:
		return true
	}
}

// retryable reports whether a failed request should be retried. Network
// errors, 408, 429 and 5xx are retried; other 4xx mean the remote will never
// accept the block, so it is dropped to unblock the queue.
func retryable(err error) bool {
	var se *statusError
	if errors.As(err, &se) {
		return se.code == 408 || se.code == 429 || se.code >= 500
	}
	return true
}

func (s *persistSender) send(data []byte) error {
	ctx, cancel := context.WithTimeout(s.ctx, s.requestTimeout)
	defer cancel()
	return s.w.postCtx(ctx, data, false)
}

func (s *persistSender) run() {
	defer close(s.done)
	var (
		failingSince time.Time
		streak       int64
		lastFailLog  time.Time
		lastDropLog  time.Time
	)
	for {
		it, ok := s.q.Peek(s.stop)
		if !ok {
			return
		}
		backoff := retryMinInterval
		for {
			err := s.send(it.Data)
			if err == nil {
				s.q.Ack(it)
				s.sentBlocks.Add(1)
				if streak > 0 {
					st := s.q.Stats()
					log.Printf("I! writer %s: recovered after %d failed attempts in %s, pending on disk %d bytes",
						s.name, streak, time.Since(failingSince).Round(time.Second), st.DiskPendingBytes)
					streak = 0
				}
				break
			}
			if s.ctx.Err() != nil {
				// shutting down; the block stays in the queue
				return
			}
			s.failures.Add(1)
			if !retryable(err) {
				s.q.Ack(it)
				s.droppedBlocks.Add(1)
				if time.Since(lastDropLog) >= dropLogEvery {
					lastDropLog = time.Now()
					log.Printf("W! writer %s: dropped block of %d bytes, remote rejected it with a non-retryable error: %s (total dropped %d)",
						s.name, len(it.Data), describeSendErr(err, s.secrets), s.droppedBlocks.Load())
				}
				break
			}
			if streak == 0 {
				failingSince = time.Now()
			}
			streak++
			if streak == 1 || time.Since(lastFailLog) >= failureLogEvery {
				lastFailLog = time.Now()
				st := s.q.Stats()
				log.Printf("W! writer %s: send failed (%d attempts so far), will retry in %s: %s; pending on disk %d bytes, in memory %d blocks",
					s.name, streak, backoff, describeSendErr(err, s.secrets), st.DiskPendingBytes, st.MemoryBlocks)
			}
			if !s.sleep(s.stop, backoff) {
				return
			}
			if !s.q.IsHead(it) {
				// The disk limit (or a failed spill) removed the block while it
				// was being retried. Its loss is already logged and counted by
				// the queue; move on to the oldest remaining block. The failed
				// attempts belong to that block, so the next block starts a
				// new streak and a later "recovered" log does not count them.
				log.Printf("I! writer %s: block being retried was dropped from the queue after %d failed attempts in %s, continue with the oldest remaining block",
					s.name, streak, time.Since(failingSince).Round(time.Second))
				streak = 0
				break
			}
			s.retries.Add(1)
			backoff *= 2
			if backoff > retryMaxInterval {
				backoff = retryMaxInterval
			}
		}
	}
}

// stopLoopRead stops the shared-queue reader, used only when persistence is
// enabled so that Close can drain the shared queue itself.
func (p *persistState) stopLoopRead() {
	if writers == nil {
		return
	}
	p.loopStop.Store(true)
	select {
	case <-p.loopDone:
	case <-time.After(5 * time.Second):
		log.Println("W! timed out waiting for the writer queue reader to stop")
	}
}

func (p *persistState) close() {
	p.closeOnce.Do(p.doClose)
}

func (p *persistState) doClose() {
	p.intake.Lock()
	p.intakeClosed = true
	p.intake.Unlock()

	p.stopLoopRead()

	if writers != nil {
		for {
			series := writers.queue.PopBackN(p.batch)
			if len(series) == 0 {
				break
			}
			items := make([]prompb.TimeSeries, len(series))
			for i := range series {
				items[i] = *series[i]
			}
			normalizeTimeSeriesLabels(items)
			p.enqueue(items)
		}
	}

	p.mu.Lock()
	p.flushAllLocked()
	p.closed = true
	p.mu.Unlock()

	close(p.stopFlush)
	<-p.flushDone

	for _, s := range p.senders {
		close(s.stop)
		s.cancel()
	}
	for _, s := range p.senders {
		<-s.done
	}
	p.closeQueues()
}

func (p *persistState) closeQueues() {
	for _, s := range p.senders {
		s.unregisterMetrics()
		s.w.closeIdle()
		s.closeQueue()
	}
}

func (s *persistSender) closeQueue() {
	st := s.q.Stats()
	if err := s.q.Close(); err != nil {
		log.Printf("W! writer queue %s: close: %v", s.name, err)
	}
	log.Printf("I! writer queue %s: closed, pending on disk %d bytes", s.name, st.DiskPendingBytes+st.MemoryBytes)
}

// registerMetrics exposes per-writer queue metrics through the default
// registry, which the self_metrics input gathers.
func (p *persistState) registerMetrics(reg prometheus.Registerer) {
	for _, s := range p.senders {
		s.registerMetrics(reg)
	}
}

func (s *persistSender) unregisterMetrics() {
	for _, c := range s.collectors {
		s.registry.Unregister(c)
	}
	s.collectors = nil
}

func (s *persistSender) registerMetrics(reg prometheus.Registerer) {
	s.registry = reg
	// Writers that differ only in credentials or query string share the
	// redacted address; the queue id keeps their series apart.
	labels := prometheus.Labels{"writer": s.label, "queue": s.queue}
	stat := func(f func(persistqueue.Stats) int64) func() float64 {
		return func() float64 { return float64(f(s.q.Stats())) }
	}
	collectors := []prometheus.Collector{
		prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Name: "categraf_writer_queue_disk_pending_bytes", Help: "Bytes waiting on disk to be sent to the writer.", ConstLabels: labels,
		}, stat(func(st persistqueue.Stats) int64 { return st.DiskPendingBytes })),
		prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Name: "categraf_writer_queue_disk_usage_bytes", Help: "Bytes of queue chunk files on disk.", ConstLabels: labels,
		}, stat(func(st persistqueue.Stats) int64 { return st.DiskBytes })),
		prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Name: "categraf_writer_queue_memory_pending_blocks", Help: "Blocks waiting in memory to be sent to the writer.", ConstLabels: labels,
		}, stat(func(st persistqueue.Stats) int64 { return st.MemoryBlocks })),
		prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Name: "categraf_writer_queue_memory_pending_bytes", Help: "Bytes waiting in memory to be sent to the writer.", ConstLabels: labels,
		}, stat(func(st persistqueue.Stats) int64 { return st.MemoryBytes })),
		prometheus.NewCounterFunc(prometheus.CounterOpts{
			Name: "categraf_writer_queue_disk_dropped_bytes_total", Help: "Unsent bytes dropped because the disk usage limit was reached.", ConstLabels: labels,
		}, stat(func(st persistqueue.Stats) int64 { return st.DiskDroppedBytes })),
		prometheus.NewCounterFunc(prometheus.CounterOpts{
			Name: "categraf_writer_queue_corrupted_bytes_total", Help: "Bytes skipped because queue files were truncated or corrupted.", ConstLabels: labels,
		}, stat(func(st persistqueue.Stats) int64 { return st.CorruptedBytes })),
		prometheus.NewCounterFunc(prometheus.CounterOpts{
			Name: "categraf_writer_queue_disk_read_errors_total", Help: "Disk reads that failed and keep the read position for a retry.", ConstLabels: labels,
		}, stat(func(st persistqueue.Stats) int64 { return st.DiskReadErrors })),
		prometheus.NewCounterFunc(prometheus.CounterOpts{
			Name: "categraf_writer_queue_push_dropped_blocks_total", Help: "Blocks dropped before reaching the queue because of disk write errors or shutdown.", ConstLabels: labels,
		}, stat(func(st persistqueue.Stats) int64 { return st.PushDroppedBlocks })),
		prometheus.NewCounterFunc(prometheus.CounterOpts{
			Name: "categraf_writer_send_blocks_total", Help: "Blocks sent to the writer successfully.", ConstLabels: labels,
		}, func() float64 { return float64(s.sentBlocks.Load()) }),
		prometheus.NewCounterFunc(prometheus.CounterOpts{
			Name: "categraf_writer_send_failures_total", Help: "Failed send attempts.", ConstLabels: labels,
		}, func() float64 { return float64(s.failures.Load()) }),
		prometheus.NewCounterFunc(prometheus.CounterOpts{
			Name: "categraf_writer_send_retries_total", Help: "Send attempts retried after a retryable failure.", ConstLabels: labels,
		}, func() float64 { return float64(s.retries.Load()) }),
		prometheus.NewCounterFunc(prometheus.CounterOpts{
			Name: "categraf_writer_send_dropped_blocks_total", Help: "Blocks dropped because the writer rejected them with a non-retryable status code.", ConstLabels: labels,
		}, func() float64 { return float64(s.droppedBlocks.Load()) }),
	}
	for _, c := range collectors {
		if err := reg.Register(c); err != nil {
			log.Printf("W! register writer queue metric for %s: %v", s.name, err)
		} else {
			s.collectors = append(s.collectors, c)
		}
	}
}

// PersistEnabled reports whether writer_opt.persist is active.
func PersistEnabled() bool {
	return persist != nil
}

// Close flushes buffered series and in-memory blocks of the writer queues to
// disk. It is a no-op when persistence is disabled.
func Close() {
	if persist == nil {
		return
	}
	persist.close()
}
