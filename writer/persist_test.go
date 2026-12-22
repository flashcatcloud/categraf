package writer

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang/snappy"
	"github.com/prometheus/client_golang/api"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/prometheus/prompb"

	"flashcat.cloud/categraf/config"
	"flashcat.cloud/categraf/pkg/logx"
	"flashcat.cloud/categraf/types"
	"flashcat.cloud/categraf/writer/persistqueue"
)

// receiver is a remote write endpoint recording the "seq" label of every
// series it accepts.
type receiver struct {
	srv *httptest.Server

	mu   sync.Mutex
	seqs []int
	orgs []string // X-Scope-OrgID of each accepted series

	// status returns the status code for the n-th request (0-based); set it
	// with setStatus.
	statusMu sync.Mutex
	status   func(n int) int
	// blockStatus, if set, returns the status code for a request by the
	// "seq" label of its first series; set it with setBlockStatus.
	blockStatus func(firstSeq int) int
	hang        atomic.Bool
	reqs        atomic.Int64
	auth        atomic.Value
}

func newReceiver(t *testing.T) *receiver {
	return startReceiver(t, httptest.NewUnstartedServer(nil))
}

func startReceiver(t *testing.T, srv *httptest.Server) *receiver {
	r := &receiver{srv: srv, status: func(int) int { return 200 }}
	srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		n := int(r.reqs.Add(1) - 1)
		if u, p, ok := req.BasicAuth(); ok {
			r.auth.Store(u + ":" + p)
		}
		body, _ := io.ReadAll(req.Body)
		if r.hang.Load() {
			// The body is consumed, so the server notices when the client
			// gives up and cancels the context.
			<-req.Context().Done()
			return
		}
		r.statusMu.Lock()
		code := r.status(n)
		r.statusMu.Unlock()
		if code != 200 {
			w.WriteHeader(code)
			return
		}
		raw, err := snappy.Decode(nil, body)
		if err != nil {
			t.Errorf("snappy: %v", err)
			w.WriteHeader(400)
			return
		}
		var wr prompb.WriteRequest
		if err := wr.Unmarshal(raw); err != nil {
			t.Errorf("unmarshal: %v", err)
			w.WriteHeader(400)
			return
		}
		r.statusMu.Lock()
		bs := r.blockStatus
		r.statusMu.Unlock()
		if bs != nil && len(wr.Timeseries) > 0 {
			first := -1
			for _, l := range wr.Timeseries[0].Labels {
				if l.Name == "seq" {
					first, _ = strconv.Atoi(l.Value)
				}
			}
			if code := bs(first); code != 200 {
				w.WriteHeader(code)
				return
			}
		}
		r.mu.Lock()
		for _, ts := range wr.Timeseries {
			for _, l := range ts.Labels {
				if l.Name == "seq" {
					v, _ := strconv.Atoi(l.Value)
					r.seqs = append(r.seqs, v)
					r.orgs = append(r.orgs, req.Header.Get("X-Scope-OrgID"))
				}
			}
		}
		r.mu.Unlock()
	})
	srv.Start()
	t.Cleanup(srv.Close)
	return r
}

// restart closes r once its in-flight requests have returned and starts a
// fresh receiver on the same address, so the writer keeps its queue
// directory. A request the previous sender gave up on is then never recorded
// by the new receiver, whatever status it would have read.
func (r *receiver) restart(t *testing.T) *receiver {
	t.Helper()
	addr := r.srv.Listener.Addr().String()
	r.srv.Close()
	var ln net.Listener
	var err error
	for i := 0; i < 50; i++ {
		if ln, err = net.Listen("tcp", addr); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("listen again on %s: %v", addr, err)
	}
	srv := httptest.NewUnstartedServer(nil)
	srv.Listener.Close()
	srv.Listener = ln
	return startReceiver(t, srv)
}

func (r *receiver) setStatus(f func(int) int) {
	r.statusMu.Lock()
	defer r.statusMu.Unlock()
	r.status = f
}

func (r *receiver) setBlockStatus(f func(firstSeq int) int) {
	r.statusMu.Lock()
	defer r.statusMu.Unlock()
	r.blockStatus = f
}

func (r *receiver) gotOrgs() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.orgs...)
}

func (r *receiver) got() []int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]int(nil), r.seqs...)
}

func series(from, to int) []prompb.TimeSeries {
	out := make([]prompb.TimeSeries, 0, to-from)
	for i := from; i < to; i++ {
		out = append(out, prompb.TimeSeries{
			Labels:  []prompb.Label{{Name: "seq", Value: strconv.Itoa(i)}, {Name: "__name__", Value: "m"}},
			Samples: []prompb.Sample{{Value: float64(i), Timestamp: int64(i)}},
		})
	}
	return out
}

// isolateDial swaps the writer transport for one whose dialer has its own
// resolver. Transports keep dialing on background goroutines after a request
// is canceled, and the nettest helpers in writer_test.go replace the global
// net.DefaultResolver, which the race detector would report.
func isolateDial(t *testing.T, w *Writer) {
	t.Helper()
	tr := &http.Transport{
		DialContext: (&net.Dialer{
			Timeout:  time.Duration(w.Opts.DialTimeout) * time.Millisecond,
			Resolver: &net.Resolver{},
		}).DialContext,
		ResponseHeaderTimeout: time.Duration(w.Opts.Timeout) * time.Millisecond,
	}
	if w.Opts.UseTLS {
		tc, err := w.Opts.TLSConfig()
		if err != nil {
			t.Fatal(err)
		}
		tr.TLSClientConfig = tc
	}
	cli, err := api.NewClient(api.Config{Address: w.Opts.Url, RoundTripper: tr})
	if err != nil {
		t.Fatal(err)
	}
	w.Client = cli
	t.Cleanup(tr.CloseIdleConnections)
}

func noSleep(stop <-chan struct{}, _ time.Duration) bool {
	select {
	case <-stop:
		return false
	default:
		time.Sleep(time.Millisecond)
		return true
	}
}

func newTestPersist(t *testing.T, dataDir string, urls ...string) *persistState {
	t.Helper()
	opts := make([]config.WriterOption, 0, len(urls))
	for _, u := range urls {
		opts = append(opts, config.WriterOption{Url: u})
	}
	return newTestPersistOpts(t, dataDir, opts...)
}

func newTestPersistOpts(t *testing.T, dataDir string, opts ...config.WriterOption) *persistState {
	t.Helper()
	p, err := tryTestPersist(t, dataDir, opts...)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func tryTestPersist(t *testing.T, dataDir string, opts ...config.WriterOption) (*persistState, error) {
	t.Helper()
	return tryTestPersistCfg(t, testPersistConfig(dataDir), 10, opts...)
}

func testPersistConfig(dataDir string) config.WriterPersist {
	mem := 4
	return config.WriterPersist{
		Enable:            true,
		DataDir:           dataDir,
		MaxDiskUsageBytes: 64 << 20,
		MaxInmemoryBlocks: &mem,
		FlushInterval:     config.Duration(20 * time.Millisecond),
	}
}

func tryTestPersistCfg(t *testing.T, cfg config.WriterPersist, batch int, opts ...config.WriterOption) (*persistState, error) {
	t.Helper()
	var m []Writer
	for _, o := range opts {
		o.DialTimeout, o.Timeout, o.MaxIdleConnsPerHost = 500, 500, 2
		w, err := newWriter(o)
		if err != nil {
			t.Fatal(err)
		}
		isolateDial(t, &w)
		m = append(m, w)
	}
	p, err := newPersistState(m, cfg, batch)
	if err != nil {
		return nil, err
	}
	for _, s := range p.senders {
		s.sleep = noSleep
	}
	return p, nil
}

func waitFor(t *testing.T, d time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("condition not met in time")
}

func isSeq(got []int, from, to int) bool {
	if len(got) != to-from {
		return false
	}
	for i, v := range got {
		if v != from+i {
			return false
		}
	}
	return true
}

func TestRetryable(t *testing.T) {
	cases := map[error]bool{
		errors.New("dial tcp: i/o timeout"): true,
		&statusError{code: 500}:             true,
		&statusError{code: 503}:             true,
		&statusError{code: 429}:             true,
		&statusError{code: 408}:             true,
		&statusError{code: 400}:             false,
		&statusError{code: 409}:             false,
		&statusError{code: 401}:             false,
		&statusError{code: 413}:             false,
	}
	for err, want := range cases {
		if got := retryable(err); got != want {
			t.Errorf("retryable(%v) = %v, want %v", err, got, want)
		}
	}
}

func TestWriterLabelRedacts(t *testing.T) {
	got := writerLabel("https://user:secret@n9e.example.com:8443/prometheus/v1/write?token=abc#x")
	if got != "https://n9e.example.com:8443/prometheus/v1/write" {
		t.Fatalf("got %q", got)
	}
	if strings.Contains(queueDirName("https://user:secret@h/", config.WriterOption{BasicAuthPass: "secret"}, ""), "secret") {
		t.Fatal("dir name leaks credentials")
	}
	if writerLabel("::bad") == "" {
		t.Fatal("empty label")
	}
}

func TestPersistRetriesUntilSuccessInOrder(t *testing.T) {
	r := newReceiver(t)
	r.setStatus(func(n int) int {
		if n < 5 {
			return 503
		}
		return 200
	})
	p := newTestPersist(t, t.TempDir(), r.srv.URL)
	p.start()
	p.enqueue(series(0, 95))
	waitFor(t, 5*time.Second, func() bool { return len(r.got()) == 95 })
	if got := r.got(); !isSeq(got, 0, 95) {
		t.Fatalf("got %v", got)
	}
	s := p.senders[0]
	if s.failures.Load() != 5 || s.retries.Load() != 5 || s.droppedBlocks.Load() != 0 {
		t.Fatalf("failures=%d retries=%d dropped=%d", s.failures.Load(), s.retries.Load(), s.droppedBlocks.Load())
	}
	p.close()
}

func TestPersistDropsNonRetryable(t *testing.T) {
	r := newReceiver(t)
	r.setStatus(func(n int) int {
		if n == 0 {
			return 400
		}
		if n == 1 {
			return 409
		}
		return 200
	})
	p := newTestPersist(t, t.TempDir(), r.srv.URL)
	p.start()
	p.enqueue(series(0, 50))
	waitFor(t, 5*time.Second, func() bool { return len(r.got()) == 30 })
	if got := r.got(); !isSeq(got, 20, 50) {
		t.Fatalf("got %v", got)
	}
	if d := p.senders[0].droppedBlocks.Load(); d != 2 {
		t.Fatalf("dropped %d", d)
	}
	p.close()
}

// A block the remote keeps rejecting with 429 is retried until the disk limit
// drops it. The sender must then move on to the oldest remaining block instead
// of retrying the dropped one until the process restarts.
func TestPersistRetriedBlockDroppedByDiskLimit(t *testing.T) {
	logs := captureLog(t)
	r := newReceiver(t)
	var rejected atomic.Int64
	r.setBlockStatus(func(first int) int {
		if first == 0 {
			rejected.Add(1)
			return 429
		}
		return 200
	})
	cfg := testPersistConfig(t.TempDir())
	cfg.MaxInmemoryBlocks = nil // default number of in-memory blocks
	cfg.MaxDiskUsageBytes = 128 << 10
	p, err := tryTestPersistCfg(t, cfg, 100, config.WriterOption{Url: r.srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	p.start()
	defer p.close()

	// The first block is in flight and being retried before the rest arrives.
	p.enqueue(series(0, 100))
	waitFor(t, 5*time.Second, func() bool { return rejected.Load() >= 2 })
	const n = 60000
	p.enqueue(series(100, n))

	waitFor(t, 20*time.Second, func() bool {
		got := r.got()
		return len(got) > 0 && got[len(got)-1] == n-1
	})
	s := p.senders[0]
	if st := s.q.Stats(); st.DiskDroppedChunks == 0 {
		t.Fatalf("expected the disk limit to drop the oldest chunks: %+v", st)
	}
	got := r.got()
	if got[0] < 100 {
		t.Fatalf("the rejected first block was accepted: got %v...", got[:10])
	}
	for i := 1; i < len(got); i++ {
		if got[i] <= got[i-1] {
			t.Fatalf("out of order or duplicate at %d: %d after %d", i, got[i], got[i-1])
		}
	}
	retried := rejected.Load()
	time.Sleep(50 * time.Millisecond)
	if rejected.Load() != retried {
		t.Fatal("the dropped block is still being retried")
	}
	// The failed attempts belong to the dropped block: every later block was
	// accepted at once, so nothing may be reported as a recovery.
	out := logs.String()
	if !strings.Contains(out, "dropped from the queue after") {
		t.Fatalf("expected a log for the dropped block:\n%s", out)
	}
	if strings.Contains(out, "recovered after") {
		t.Fatalf("attempts of the dropped block were carried over to the next block:\n%s", out)
	}
}

// One writer hangs; the other must keep receiving and enqueue must not block.
func TestPersistWriterIsolation(t *testing.T) {
	good := newReceiver(t)
	bad := newReceiver(t)
	bad.hang.Store(true)
	p := newTestPersist(t, t.TempDir(), good.srv.URL, bad.srv.URL)
	p.start()
	for i := 0; i < 20; i++ {
		start := time.Now()
		p.enqueue(series(i*10, i*10+10))
		if d := time.Since(start); d > 100*time.Millisecond {
			t.Fatalf("enqueue blocked for %s", d)
		}
	}
	waitFor(t, 5*time.Second, func() bool { return len(good.got()) == 200 })
	if !isSeq(good.got(), 0, 200) {
		t.Fatalf("good writer got %v", good.got())
	}
	var badSender *persistSender
	for _, s := range p.senders {
		if s.label == writerLabel(bad.srv.URL) {
			badSender = s
		}
	}
	if st := badSender.q.Stats(); st.DiskPendingBytes == 0 {
		t.Fatalf("expected blocks of the hanging writer to spill to disk: %+v", st)
	}
	start := time.Now()
	p.close()
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("close took %s", d)
	}
}

// Data queued while the writer is down survives Close and is sent after a
// restart, in order.
func TestPersistCloseAndResume(t *testing.T) {
	dir := t.TempDir()
	r := newReceiver(t)
	r.setStatus(func(int) int { return 503 })
	p := newTestPersist(t, dir, r.srv.URL)
	p.start()
	p.enqueue(series(0, 137)) // last 7 stay in the batch buffer until close
	waitFor(t, 2*time.Second, func() bool { return p.senders[0].failures.Load() > 3 })
	p.close()
	if len(r.got()) != 0 {
		t.Fatal("nothing should have been accepted")
	}

	r = r.restart(t)
	p2 := newTestPersist(t, dir, r.srv.URL)
	p2.start()
	p2.enqueue(series(137, 150))
	waitFor(t, 5*time.Second, func() bool { return len(r.got()) == 150 })
	if !isSeq(r.got(), 0, 150) {
		t.Fatalf("got %v", r.got())
	}
	p2.close()
}

func TestPersistDirPermissionsAndNoSecrets(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "q")
	r := newReceiver(t)
	r.setStatus(func(int) int { return 503 })
	u := strings.Replace(r.srv.URL, "http://", "http://alice:s3cr3t-pass@", 1)
	var m []Writer
	w, err := newWriter(config.WriterOption{
		Url: u, BasicAuthUser: "bob", BasicAuthPass: "basic-pass-xyz",
		Headers: []string{"Authorization-Token", "header-secret-123"}, DialTimeout: 500, Timeout: 500,
	})
	if err != nil {
		t.Fatal(err)
	}
	isolateDial(t, &w)
	m = append(m, w)
	mem := 0
	p, err := newPersistState(m, config.WriterPersist{
		Enable: true, DataDir: dir, MaxDiskUsageBytes: 1 << 20, MaxInmemoryBlocks: &mem,
	}, 10)
	if err != nil {
		t.Fatal(err)
	}
	p.senders[0].sleep = noSleep
	p.start()
	p.enqueue(series(0, 30))
	waitFor(t, 2*time.Second, func() bool { return p.senders[0].failures.Load() > 0 })
	p.close()

	err = filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if path == dir {
			return nil
		}
		if info.IsDir() {
			if info.Mode().Perm() != 0o700 {
				t.Errorf("%s mode %v", path, info.Mode().Perm())
			}
			return nil
		}
		if info.Mode().Perm() != 0o600 {
			t.Errorf("%s mode %v", path, info.Mode().Perm())
		}
		data, _ := os.ReadFile(path)
		for _, secret := range []string{"s3cr3t-pass", "basic-pass-xyz", "header-secret-123", "alice"} {
			if strings.Contains(string(data), secret) {
				t.Errorf("%s contains %q", path, secret)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestPersistMetricsRegistered(t *testing.T) {
	r := newReceiver(t)
	p := newTestPersist(t, t.TempDir(), r.srv.URL)
	reg := prometheus.NewRegistry()
	p.registerMetrics(reg)
	p.start()
	p.enqueue(series(0, 20))
	waitFor(t, 2*time.Second, func() bool { return len(r.got()) == 20 })
	mfs, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	for _, mf := range mfs {
		names[mf.GetName()] = true
		for _, m := range mf.Metric {
			if labelValue(m.GetLabel(), "writer") != writerLabel(r.srv.URL) || labelValue(m.GetLabel(), "queue") != queueDirName(r.srv.URL, config.WriterOption{}, "") {
				t.Fatalf("bad labels %v", m.GetLabel())
			}
		}
	}
	for _, n := range []string{
		"categraf_writer_queue_disk_pending_bytes",
		"categraf_writer_queue_disk_dropped_bytes_total",
		"categraf_writer_queue_disk_read_errors_total",
		"categraf_writer_send_failures_total",
		"categraf_writer_send_retries_total",
		"categraf_writer_send_dropped_blocks_total",
		"categraf_writer_send_blocks_total",
	} {
		if !names[n] {
			t.Errorf("metric %s missing", n)
		}
	}
	p.close()
}

func labelValue(labels []*dto.LabelPair, name string) string {
	for _, l := range labels {
		if l.GetName() == name {
			return l.GetValue()
		}
	}
	return ""
}

func captureLog(t *testing.T) *lockedBuffer {
	t.Helper()
	buf := &lockedBuffer{}
	logx.SetOutput(buf)
	t.Cleanup(func() { logx.SetOutput(os.Stderr) })
	return buf
}

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func TestDescribeSendErrRedacts(t *testing.T) {
	raw := "http://alice:pw-secret-1@127.0.0.1:1/write?token=tok-secret-2&x=1"
	opt := config.WriterOption{BasicAuthPass: "basic-secret-3", Headers: []string{"Authorization", "Bearer hdr-secret-4"}}
	secrets := writerSecrets(raw, opt)
	errs := []error{
		&url.Error{Op: "Post", URL: raw, Err: errors.New("dial tcp 127.0.0.1:1: connect: connection refused")},
		fmt.Errorf("wrapped: %w", &url.Error{Op: "Post", URL: raw, Err: errors.New("x")}),
		errors.New("odd error mentioning " + raw + " and Bearer hdr-secret-4 and basic-secret-3"),
		&statusError{code: 401, body: "echo Authorization: Bearer hdr-secret-4 token=tok-secret-2"},
	}
	for _, err := range errs {
		msg := describeSendErr(err, secrets)
		for _, sec := range []string{"pw-secret-1", "tok-secret-2", "basic-secret-3", "hdr-secret-4"} {
			if strings.Contains(msg, sec) {
				t.Errorf("%q leaks %s", msg, sec)
			}
		}
	}
	if got := describeSendErr(&statusError{code: 503, body: "x"}, secrets); got != "remote returned status code 503" {
		t.Fatalf("got %q", got)
	}
	if got := describeSendErr(errs[0], secrets); !strings.Contains(got, "connection refused") {
		t.Fatalf("cause lost: %q", got)
	}
}

// Real send failures, both transport errors and error responses echoing the
// request, must not put query credentials or auth headers into the log.
func TestPersistSendLogsHaveNoSecrets(t *testing.T) {
	logs := captureLog(t)
	echo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		_, _ = io.ReadAll(req.Body)
		w.WriteHeader(400)
		fmt.Fprintf(w, "rejected %s auth=%s hdr=%s", req.URL.String(), req.Header.Get("Authorization"), req.Header.Get("X-Token"))
	}))
	defer echo.Close()
	dead, _ := net.Listen("tcp", "127.0.0.1:0")
	deadURL := "http://" + dead.Addr().String()
	dead.Close()

	var m []Writer
	for _, u := range []string{
		echo.URL + "/write?token=tok-secret-2",
		strings.Replace(deadURL, "http://", "http://alice:pw-secret-1@", 1) + "/write?token=tok-secret-2",
	} {
		w, err := newWriter(config.WriterOption{
			Url: u, BasicAuthUser: "bob", BasicAuthPass: "basic-secret-3",
			Headers: []string{"X-Token", "hdr-secret-4"}, DialTimeout: 500, Timeout: 500,
		})
		if err != nil {
			t.Fatal(err)
		}
		isolateDial(t, &w)
		m = append(m, w)
	}
	mem := 2
	p, err := newPersistState(m, config.WriterPersist{
		Enable: true, DataDir: t.TempDir(), MaxDiskUsageBytes: 1 << 20, MaxInmemoryBlocks: &mem,
	}, 10)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range p.senders {
		s.sleep = noSleep
	}
	p.start()
	p.enqueue(series(0, 30))
	waitFor(t, 5*time.Second, func() bool {
		var dropped, failed int64
		for _, s := range p.senders {
			dropped += s.droppedBlocks.Load()
			failed += s.failures.Load()
		}
		return dropped >= 3 && failed >= 6
	})
	p.close()
	out := logs.String()
	if !strings.Contains(out, "status code 400") || !strings.Contains(out, "connection refused") {
		t.Fatalf("expected both failure kinds in log:\n%s", out)
	}
	for _, sec := range []string{"pw-secret-1", "tok-secret-2", "basic-secret-3", "hdr-secret-4", "YmFzaWMtc2VjcmV0LTM"} {
		if strings.Contains(out, sec) {
			t.Errorf("log leaks %s:\n%s", sec, out)
		}
	}
}

// Writers that differ only in query string or userinfo must get separate
// metric series.
func TestPersistMetricsDistinctForSameAddress(t *testing.T) {
	logs := captureLog(t)
	r := newReceiver(t)
	u1 := r.srv.URL + "?tenant=a"
	u2 := strings.Replace(r.srv.URL, "http://", "http://bob:x@", 1) + "?tenant=b"
	p := newTestPersist(t, t.TempDir(), u1, u2)
	reg := prometheus.NewRegistry()
	p.registerMetrics(reg)
	p.start()
	defer p.close()
	if strings.Contains(logs.String(), "register writer queue metric") {
		t.Fatalf("registration failed:\n%s", logs.String())
	}
	mfs, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, mf := range mfs {
		if mf.GetName() != "categraf_writer_send_blocks_total" {
			continue
		}
		queues := map[string]bool{}
		for _, m := range mf.Metric {
			if labelValue(m.GetLabel(), "writer") != writerLabel(r.srv.URL) {
				t.Fatalf("writer label %v", m.GetLabel())
			}
			queues[labelValue(m.GetLabel(), "queue")] = true
		}
		if len(queues) != 2 || !queues[queueDirName(u1, config.WriterOption{}, "")] || !queues[queueDirName(u2, config.WriterOption{}, "")] {
			t.Fatalf("queues %v", queues)
		}
		return
	}
	t.Fatal("metric not found")
}

func TestQueueDirIdentity(t *testing.T) {
	const u = "https://n9e.example.com/prometheus/v1/write"
	sum := sha256.Sum256([]byte(u))
	if got := queueDirName(u, config.WriterOption{}, ""); got != hex.EncodeToString(sum[:8]) {
		t.Fatalf("a writer with only a url must keep the url hash, got %s", got)
	}
	base := queueDirName(u, config.WriterOption{Headers: []string{"X-Scope-OrgID", "a"}}, "")
	differ := []config.WriterOption{
		{Headers: []string{"X-Scope-OrgID", "b"}},
		{Headers: []string{"X-Scope-OrgID", "a", "X-Extra", "1"}},
		{Headers: []string{"X-Scope-OrgID", "a"}, BasicAuthUser: "tenant-a"},
		{Headers: []string{"X-Scope-OrgID", "a"}, BasicAuthPass: "p"},
		{},
	}
	for _, o := range differ {
		if queueDirName(u, o, "") == base {
			t.Errorf("%+v should get its own queue dir", o)
		}
	}
	if queueDirName(u, config.WriterOption{BasicAuthUser: "ab", BasicAuthPass: "c"}, "") ==
		queueDirName(u, config.WriterOption{BasicAuthUser: "a", BasicAuthPass: "bc"}, "") {
		t.Error("basic auth fields must not be ambiguous")
	}
	// Header order and name case do not change where data is routed.
	same := queueDirName(u, config.WriterOption{Headers: []string{"x-extra", "1", "x-scope-orgid", "a"}}, "")
	if same != queueDirName(u, config.WriterOption{Headers: []string{"X-Scope-OrgID", "a", "X-Extra", "1"}}, "") {
		t.Error("header order or case changed the queue dir")
	}

	if d, err := queueDir(u, config.WriterOption{PersistQueueID: "tenant-a_1.q", Headers: []string{"X-Scope-OrgID", "b"}}, ""); err != nil || d != "tenant-a_1.q" {
		t.Fatalf("explicit id: %q %v", d, err)
	}
	for _, bad := range []string{".", "..", "a/b", "../x", "a b", strings.Repeat("x", 65)} {
		if _, err := queueDir(u, config.WriterOption{PersistQueueID: bad}, ""); err == nil {
			t.Errorf("persist_queue_id %q should be rejected", bad)
		}
	}

	_, err := tryTestPersist(t, t.TempDir(),
		config.WriterOption{Url: "http://127.0.0.1:1/a", PersistQueueID: "same"},
		config.WriterOption{Url: "http://127.0.0.1:1/b", PersistQueueID: "same"})
	if err == nil || !strings.Contains(err.Error(), "same queue dir") {
		t.Fatalf("duplicate persist_queue_id: %v", err)
	}
}

// A backlog written for one tenant must not be sent after the tenant header
// changes; it stays in its directory until persist_queue_id adopts it.
func TestPersistTenantChangeIsolatesBacklog(t *testing.T) {
	logs := captureLog(t)
	dir := t.TempDir()
	r := newReceiver(t)
	r.setStatus(func(int) int { return 503 })
	optA := config.WriterOption{Url: r.srv.URL, Headers: []string{"X-Scope-OrgID", "tenant-a"}}
	p := newTestPersistOpts(t, dir, optA)
	p.start()
	p.enqueue(series(0, 50))
	waitFor(t, 2*time.Second, func() bool { return p.senders[0].failures.Load() > 2 })
	p.close()
	dirA := queueDirName(optA.Url, optA, "")

	r = r.restart(t)
	optB := config.WriterOption{Url: r.srv.URL, Headers: []string{"X-Scope-OrgID", "tenant-b"}}
	p2 := newTestPersistOpts(t, dir, optB)
	if p2.senders[0].queue == dirA {
		t.Fatal("tenant b reuses the queue of tenant a")
	}
	p2.start()
	p2.enqueue(series(50, 60))
	waitFor(t, 2*time.Second, func() bool { return len(r.got()) >= 10 })
	time.Sleep(100 * time.Millisecond)
	p2.close()
	if !isSeq(r.got(), 50, 60) {
		t.Fatalf("tenant b got %v, the backlog of tenant a leaked", r.got())
	}
	for _, org := range r.gotOrgs() {
		if org != "tenant-b" {
			t.Fatalf("writer of tenant b sent as %q", org)
		}
	}
	want := fmt.Sprintf(`persist_queue_id = \"%s\"`, dirA)
	if !strings.Contains(logs.String(), want) {
		t.Fatalf("orphan warning should tell how to adopt the backlog (%s):\n%s", want, logs.String())
	}
	if persistqueue.ChunkBytes(filepath.Join(dir, dirA)) == 0 {
		t.Fatal("backlog of tenant a was removed")
	}

	// The operator decides the backlog belongs to tenant b and adopts it.
	optB.PersistQueueID = dirA
	p3 := newTestPersistOpts(t, dir, optB)
	p3.start()
	waitFor(t, 2*time.Second, func() bool { return len(r.got()) >= 60 })
	p3.close()
	got := r.got()
	if !isSeq(got[10:], 0, 50) {
		t.Fatalf("adopted backlog: %v", got)
	}
	for _, org := range r.gotOrgs() {
		if org != "tenant-b" {
			t.Fatalf("data sent to %q", org)
		}
	}
}

// --test must neither replay an existing backlog nor fail because a running
// instance holds the queue lock.
func TestPersistSkippedInTestMode(t *testing.T) {
	dataDir := t.TempDir()
	r := newReceiver(t)
	r.setStatus(func(int) int { return 503 })
	p := newTestPersist(t, dataDir, r.srv.URL)
	p.start()
	p.enqueue(series(0, 30))
	waitFor(t, 2*time.Second, func() bool { return p.senders[0].failures.Load() > 0 })
	p.close()
	qdir := filepath.Join(dataDir, queueDirName(r.srv.URL, config.WriterOption{}, ""))
	backlog := persistqueue.ChunkBytes(qdir)
	if backlog == 0 {
		t.Fatal("no backlog to protect")
	}

	// A running instance holds the lock.
	running, err := persistqueue.Open(persistqueue.Options{Dir: qdir, Name: "running", MaxDiskBytes: 64 << 20})
	if err != nil {
		t.Fatal(err)
	}
	defer running.Close()

	r = r.restart(t)
	prev := config.Config.Load()
	t.Cleanup(func() { config.Config.Store(prev) })
	config.Config.Store(&config.ConfigType{
		TestMode: true,
		WriterOpt: config.WriterOpt{Batch: 10, ChanSize: 100, Persist: config.WriterPersist{
			Enable: true, DataDir: dataDir, MaxDiskUsageBytes: 64 << 20,
		}},
	})
	w, err := newWriter(config.WriterOption{Url: r.srv.URL, DialTimeout: 500, Timeout: 500})
	if err != nil {
		t.Fatal(err)
	}
	before := r.reqs.Load()
	got, err := setupPersist([]Writer{w})
	if err != nil || got != nil {
		t.Fatalf("test mode opened the queues: %v %v", got, err)
	}
	time.Sleep(100 * time.Millisecond)
	if n := r.reqs.Load() - before; n != 0 {
		t.Fatalf("test mode sent %d requests", n)
	}
	if persistqueue.ChunkBytes(qdir) != backlog {
		t.Fatal("test mode changed the backlog")
	}

	// Outside test mode the same setup reports the held lock, on platforms
	// that lock the queue directory.
	if !persistqueue.LockSupported {
		return
	}
	config.Config.Load().TestMode = false
	if _, err := setupPersist([]Writer{w}); err == nil {
		t.Fatal("expected the lock held by the running instance to be reported")
	}
}

// Packing must be linear in the number of series even when one call carries
// many batches.
func TestPersistEnqueueLargeInputIsLinear(t *testing.T) {
	p, err := newPersistState(nil, config.WriterPersist{
		Enable: true, DataDir: t.TempDir(), MaxDiskUsageBytes: 1 << 20,
	}, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer p.closeQueues()
	start := time.Now()
	p.enqueue(series(0, 200000))
	if d := time.Since(start); d > 10*time.Second {
		t.Fatalf("enqueue of 200000 series took %s", d)
	}
	if len(p.pending) != 0 {
		t.Fatalf("%d series left pending", len(p.pending))
	}
}

func BenchmarkPersistEnqueue(b *testing.B) {
	p, err := newPersistState(nil, config.WriterPersist{
		Enable: true, DataDir: b.TempDir(), MaxDiskUsageBytes: 1 << 20,
	}, 1000)
	if err != nil {
		b.Fatal(err)
	}
	defer p.closeQueues()
	ts := series(0, 100000)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		in := append([]prompb.TimeSeries(nil), ts...)
		p.enqueue(in)
	}
}

// A status line followed by a body shorter than Content-Length still decides
// retry: 400 is dropped, 429 and 503 are retried.
func TestPersistShortBodyUsesStatus(t *testing.T) {
	var n atomic.Int64
	codes := []int{400, 429, 503, 200}
	var got atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		_, _ = io.ReadAll(req.Body)
		i := int(n.Add(1) - 1)
		code := 200
		if i < len(codes) {
			code = codes[i]
		}
		if code == 200 {
			got.Add(1)
			return
		}
		hj, ok := w.(http.Hijacker)
		if !ok {
			t.Error("no hijacker")
			return
		}
		conn, buf, err := hj.Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		fmt.Fprintf(buf, "HTTP/1.1 %d X\r\nContent-Length: 100\r\nConnection: close\r\n\r\nshort", code)
		_ = buf.Flush()
		_ = conn.Close()
	}))
	defer srv.Close()

	p := newTestPersist(t, t.TempDir(), srv.URL)
	p.start()
	defer p.close()
	p.enqueue(series(0, 20))
	waitFor(t, 5*time.Second, func() bool { return got.Load() == 1 })
	s := p.senders[0]
	if d := s.droppedBlocks.Load(); d != 1 {
		t.Fatalf("dropped %d blocks, want only the 400", d)
	}
	if r := s.retries.Load(); r != 2 {
		t.Fatalf("retried %d times, want 429 and 503", r)
	}
}

// Every sample written while the queues close is either persisted or counted
// as dropped; none is left behind in the shared queue.
func TestPersistCloseAccountsForConcurrentWriteSamples(t *testing.T) {
	dir := t.TempDir()
	r := newReceiver(t)
	r.setStatus(func(int) int { return 503 })

	prevW, prevP, prevC := writers, persist, config.Config.Load()
	t.Cleanup(func() { writers, persist = prevW, prevP; config.Config.Store(prevC) })
	config.Config.Store(&config.ConfigType{WriterOpt: config.WriterOpt{Batch: 50, ChanSize: 1 << 20}})
	config.Config.Load().Global.Precision = "ms"
	writers = &Writers{queue: types.NewSafeListLimited[*prompb.TimeSeries](1 << 20)}
	p := newTestPersist(t, dir, r.srv.URL)
	persist = p
	p.start()
	go writers.LoopRead()

	const producers, per = 8, 400
	var wg sync.WaitGroup
	for g := 0; g < producers; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < per; i++ {
				id := g*per + i
				s := types.NewSample("", "m", id, map[string]string{"seq": strconv.Itoa(id)})
				s.Timestamp = time.Now()
				WriteSamples([]*types.Sample{s})
			}
		}(g)
	}
	time.Sleep(5 * time.Millisecond)
	p.close()
	wg.Wait()
	dropped := int(p.droppedAfterClose.Load())
	if n := writers.queue.Len(); n != 0 {
		t.Fatalf("%d series stranded in the shared queue", n)
	}
	// wait for the snapshot goroutines spawned by WriteSamples
	waitFor(t, 2*time.Second, func() bool { return int(QueueMetrics().TotalCount) == producers*per-dropped })
	persist, writers = nil, nil

	r = r.restart(t)
	p2 := newTestPersist(t, dir, r.srv.URL)
	p2.start()
	waitFor(t, 5*time.Second, func() bool { return len(r.got())+dropped >= producers*per })
	time.Sleep(50 * time.Millisecond)
	p2.close()
	seen := map[int]bool{}
	for _, id := range r.got() {
		if seen[id] {
			t.Fatalf("series %d sent twice", id)
		}
		seen[id] = true
	}
	if len(seen)+dropped != producers*per {
		t.Fatalf("persisted %d + dropped %d != written %d", len(seen), dropped, producers*per)
	}
	t.Logf("persisted %d, dropped after close %d", len(seen), dropped)
}
