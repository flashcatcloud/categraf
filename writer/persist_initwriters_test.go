package writer

import (
	"strings"
	"testing"
	"time"

	"flashcat.cloud/categraf/config"
)

// initForTest runs InitWriters with the given writers and persistence on,
// and restores the globals afterwards.
func initForTest(t *testing.T, dataDir string, opts ...config.WriterOption) error {
	t.Helper()
	prevW, prevP, prevC, prevNew := writers, persist, config.Config.Load(), newWriterFunc
	t.Cleanup(func() {
		Close() // stops LoopRead before the config is restored
		writers, persist, newWriterFunc = prevW, prevP, prevNew
		config.Config.Store(prevC)
	})
	newWriterFunc = func(o config.WriterOption) (Writer, error) {
		w, err := newWriter(o)
		if err == nil {
			isolateDial(t, &w)
		}
		return w, err
	}
	for i := range opts {
		opts[i].DialTimeout, opts[i].Timeout = 500, 500
	}
	persist = nil
	config.Config.Store(&config.ConfigType{
		Writers: opts,
		WriterOpt: config.WriterOpt{Batch: 1000, ChanSize: 10000, Persist: config.WriterPersist{
			Enable: true, DataDir: dataDir, MaxDiskUsageBytes: 64 << 20,
			FlushInterval: config.Duration(20 * time.Millisecond),
		}},
	})
	return InitWriters()
}

// Two writers with the same URL and different tenant headers each get their
// own queue and all of their data.
func TestInitWritersSameURLDifferentTenants(t *testing.T) {
	r := newReceiver(t)
	err := initForTest(t, t.TempDir(),
		config.WriterOption{Url: r.srv.URL, Headers: []string{"X-Scope-OrgID", "tenant-a"}, PersistQueueID: "writer-a"},
		config.WriterOption{Url: r.srv.URL, Headers: []string{"X-Scope-OrgID", "tenant-b"}, PersistQueueID: "writer-b"},
	)
	if err != nil {
		t.Fatal(err)
	}
	if n := len(persist.senders); n != 2 {
		t.Fatalf("%d senders, want 2", n)
	}
	WriteTimeSeries(series(0, 10))
	waitFor(t, 5*time.Second, func() bool { return len(r.got()) >= 20 })
	time.Sleep(50 * time.Millisecond)
	count := map[string]int{}
	for _, org := range r.gotOrgs() {
		count[org]++
	}
	if count["tenant-a"] != 10 || count["tenant-b"] != 10 || len(count) != 2 {
		t.Fatalf("per tenant: %v", count)
	}

	// Without persist_queue_id the tenant headers alone keep them apart.
	r2 := newReceiver(t)
	Close()
	if err := initForTest(t, t.TempDir(),
		config.WriterOption{Url: r2.srv.URL, Headers: []string{"X-Scope-OrgID", "tenant-a"}},
		config.WriterOption{Url: r2.srv.URL, Headers: []string{"X-Scope-OrgID", "tenant-b"}},
	); err != nil {
		t.Fatal(err)
	}
	if n := len(persist.senders); n != 2 {
		t.Fatalf("%d senders without persist_queue_id, want 2", n)
	}
}

// The same destination configured twice is sent once, as without
// persistence; two writers forced into one queue dir are rejected.
func TestInitWritersDuplicates(t *testing.T) {
	logs := captureLog(t)
	r := newReceiver(t)
	same := config.WriterOption{Url: r.srv.URL, Headers: []string{"X-Scope-OrgID", "tenant-a"}}
	if err := initForTest(t, t.TempDir(), same, same); err != nil {
		t.Fatal(err)
	}
	if n := len(persist.senders); n != 1 {
		t.Fatalf("%d senders for an identical duplicate, want 1", n)
	}
	if !strings.Contains(logs.String(), "configured more than once") {
		t.Fatalf("duplicate not logged:\n%s", logs.String())
	}
	Close()

	err := initForTest(t, t.TempDir(),
		config.WriterOption{Url: r.srv.URL, Headers: []string{"X-Scope-OrgID", "tenant-a"}, PersistQueueID: "q"},
		config.WriterOption{Url: r.srv.URL, Headers: []string{"X-Scope-OrgID", "tenant-b"}, PersistQueueID: "q"},
	)
	if err == nil || !strings.Contains(err.Error(), "same queue dir") {
		t.Fatalf("conflicting persist_queue_id: %v", err)
	}
}
