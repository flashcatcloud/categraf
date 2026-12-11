package writer

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang/snappy"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/prometheus/prompb"

	"flashcat.cloud/categraf/config"
)

// receiver is a remote write endpoint recording the "seq" label of every
// series it accepts.
type receiver struct {
	srv *httptest.Server

	mu   sync.Mutex
	seqs []int

	// status returns the status code for the n-th request (0-based).
	status func(n int) int
	hang   atomic.Bool
	reqs   atomic.Int64
	auth   atomic.Value
}

func newReceiver(t *testing.T) *receiver {
	r := &receiver{status: func(int) int { return 200 }}
	r.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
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
		code := r.status(n)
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
		r.mu.Lock()
		for _, ts := range wr.Timeseries {
			for _, l := range ts.Labels {
				if l.Name == "seq" {
					v, _ := strconv.Atoi(l.Value)
					r.seqs = append(r.seqs, v)
				}
			}
		}
		r.mu.Unlock()
	}))
	t.Cleanup(r.srv.Close)
	return r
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
	m := map[string]Writer{}
	for _, u := range urls {
		w, err := newWriter(config.WriterOption{Url: u, DialTimeout: 500, Timeout: 500, MaxIdleConnsPerHost: 2})
		if err != nil {
			t.Fatal(err)
		}
		m[u] = w
	}
	mem := 4
	p, err := newPersistState(m, config.WriterPersist{
		Enable:            true,
		DataDir:           dataDir,
		MaxDiskUsageBytes: 64 << 20,
		MaxInmemoryBlocks: &mem,
		FlushInterval:     config.Duration(20 * time.Millisecond),
	}, 10)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range p.senders {
		s.sleep = noSleep
	}
	return p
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
	if strings.Contains(queueDirName("https://user:secret@h/"), "secret") {
		t.Fatal("dir name leaks credentials")
	}
	if writerLabel("::bad") == "" {
		t.Fatal("empty label")
	}
}

func TestPersistRetriesUntilSuccessInOrder(t *testing.T) {
	r := newReceiver(t)
	r.status = func(n int) int {
		if n < 5 {
			return 503
		}
		return 200
	}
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
	r.status = func(n int) int {
		if n == 0 {
			return 400
		}
		if n == 1 {
			return 409
		}
		return 200
	}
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
	r.status = func(int) int { return 503 }
	p := newTestPersist(t, dir, r.srv.URL)
	p.start()
	p.enqueue(series(0, 137)) // last 7 stay in the batch buffer until close
	waitFor(t, 2*time.Second, func() bool { return p.senders[0].failures.Load() > 3 })
	p.close()
	if len(r.got()) != 0 {
		t.Fatal("nothing should have been accepted")
	}

	r.status = func(int) int { return 200 }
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
	r.status = func(int) int { return 503 }
	u := strings.Replace(r.srv.URL, "http://", "http://alice:s3cr3t-pass@", 1)
	m := map[string]Writer{}
	w, err := newWriter(config.WriterOption{
		Url: u, BasicAuthUser: "bob", BasicAuthPass: "basic-pass-xyz",
		Headers: []string{"Authorization-Token", "header-secret-123"}, DialTimeout: 500, Timeout: 500,
	})
	if err != nil {
		t.Fatal(err)
	}
	m[u] = w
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
			if m.GetLabel()[0].GetValue() != writerLabel(r.srv.URL) {
				t.Fatalf("bad writer label %v", m.GetLabel())
			}
		}
	}
	for _, n := range []string{
		"categraf_writer_queue_disk_pending_bytes",
		"categraf_writer_queue_disk_dropped_bytes_total",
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
