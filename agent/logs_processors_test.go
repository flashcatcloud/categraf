//go:build !no_logs

package agent

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"flashcat.cloud/categraf/logs/status"
)

func TestLogsProcessorsReloadAndFilteredEOF(t *testing.T) {
	f := newLogFixture(t)
	const records = "{\"msg\":\"kept\",\"token\":\"SECRET\"}\n{\"msg\":\"health\",\"token\":\"SECRET\"}\n"
	f.append(records)
	path := filepath.Join(f.dir, "input.log")
	good := fmt.Sprintf(`[[logs.items]]
type="file"
name="app"
start_position="beginning"
path=%q
pipeline="secure"
[logs.pipelines.secure]
sensitive=true
[[logs.pipelines.secure.processors]]
type="json"
[[logs.pipelines.secure.processors]]
type="drop"
when={field="msg",eq="health"}
[[logs.pipelines.secure.processors]]
type="standard"
message="msg"
`, path)
	a := f.start(good)
	f.expect("kept", "SECRET")
	current := func() *LogsAgent { return a.agents[logsModule].(*LogsAgent) }
	deadline := time.Now().Add(3 * time.Second)
	for current().auditor.GetOffset("file:"+path) != strconv.Itoa(len(records)) {
		if time.Now().After(deadline) {
			t.Fatalf("dropped EOF not committed: %+v", current().auditor.GetAllEntries())
		}
		time.Sleep(time.Millisecond * 10)
	}
	reload := func(items string) {
		f.configure("send_type='http'", items)
		if err := a.Reload(); err != nil {
			t.Fatal(err)
		}
	}
	bad := strings.Replace(good, `message="msg"`, `message="@raw"`, 1)
	extra := fmt.Sprintf("[[logs.items]]\ntype='file'\npath=%q\npipeline='missing'\n", filepath.Join(f.dir, "extra.log"))
	reload(extra + bad)
	if len(current().active) != 1 || len(status.Get().Errors) == 0 {
		t.Fatal("expected only last valid app snapshot")
	}
	f.append("{\"msg\":\"reloaded\",\"token\":\"SECRET\"}\n")
	f.expect("reloaded", "SECRET")
	reload(strings.Replace(good, `pipeline="secure"`, `pipeline="missing"`, 1))
	if len(current().sources.GetSources()) != 0 {
		t.Fatal("unresolved reference must pause")
	}
	reload(good)
	f.append("{\"msg\":\"resumed\",\"token\":\"SECRET\"}\n")
	f.expect("resumed", "SECRET")
	if len(status.Get().Errors) != 0 {
		t.Fatal("stale errors after recovery")
	}
}

func TestLogsReloadAfterForbidden(t *testing.T) {
	f := newLogFixture(t)
	healthy := f.sink
	rejected := make(chan struct{}, 1)
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 1 {
			return
		}
		w.WriteHeader(http.StatusForbidden)
		select {
		case rejected <- struct{}{}:
		default:
		}
	}))
	t.Cleanup(srv.Close)
	f.sink = strings.TrimPrefix(srv.URL, "http://")
	path := filepath.Join(f.dir, "input.log")
	items := fmt.Sprintf(`chan_size=1
batch_max_size=1
[[logs.items]]
type="file"
start_position="beginning"
path=%q
[[logs.items.log_processing_rules]]
type="exclude_at_match"
name="health"
pattern="^health$"
`, path)
	const prefix = "accepted\n"
	f.append(prefix + "rejected\nhealth\n" + strings.Repeat("later\n", 8))
	a := f.start(items)
	old := a.agents[logsModule].(*LogsAgent)
	select {
	case <-rejected:
	case <-time.After(5 * time.Second):
		t.Fatal("expected HTTP 403")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	old.Flush(ctx)
	if ctx.Err() != nil {
		t.Fatal("flush blocked on paused sender")
	}

	// The input, processor and sender can all be backed up. A repaired
	// destination must resume at the first failure without forced cancellation.
	f.sink = healthy
	f.configure("send_type='http'", items)
	start := time.Now()
	if err := a.Reload(); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("reload took %s", elapsed)
	} else {
		t.Logf("reload after 403 took %s", elapsed)
	}
	if got := old.auditor.GetOffset("file:" + path); got != strconv.Itoa(len(prefix)) || requests.Load() != 2 {
		t.Fatalf("old offset=%s, requests=%d", got, requests.Load())
	}
	f.expect("rejected", "accepted")
	for range 8 {
		f.expect("later", "health")
	}
}

func TestLogsResumePausedSourceBeforeFirstACK(t *testing.T) {
	f := newLogFixture(t)
	healthy := f.sink
	reject := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		select {
		case reject <- struct{}{}:
		default:
		}
	}))
	t.Cleanup(srv.Close)
	f.sink = strings.TrimPrefix(srv.URL, "http://")
	path := filepath.Join(f.dir, "input.log")
	// Batch size is bounded below by chan_size. Observe one request per line.
	good := fmt.Sprintf(`chan_size=1
batch_max_size=1
batch_max_concurrence=1
[[logs.items]]
name="app"
type="file"
path=%q
pipeline="secure"
[logs.pipelines.secure]
sensitive=true
[[logs.pipelines.secure.processors]]
type="json"
[[logs.pipelines.secure.processors]]
type="standard"
message="msg"
`, path)
	f.append("{\"msg\":\"preexisting\"}\n")
	a := f.start(good)
	current := func() *LogsAgent { return a.agents[logsModule].(*LogsAgent) }
	ready := func() {
		t.Helper()
		sources := current().sources.GetSources()
		if len(sources) != 1 {
			t.Fatalf("expected one active source, got %d", len(sources))
		}
		src := sources[0]
		deadline := time.Now().Add(3 * time.Second)
		for len(src.GetInputs()) == 0 {
			if time.Now().After(deadline) {
				t.Fatal("not open")
			}
			time.Sleep(time.Millisecond)
		}
	}
	ready()
	f.append("{\"msg\":\"unconfirmed\"}\n")
	select {
	case <-reject:
	case <-time.After(4 * time.Second):
		t.Fatal("no HTTP 403")
	}
	reload := func(items string) {
		t.Helper()
		f.configure("send_type='http'", items)
		if err := a.Reload(); err != nil {
			t.Fatal(err)
		}
	}
	old := current()
	f.sink = healthy
	reload(strings.Replace(good, `pipeline="secure"`, `pipeline="missing"`, 1))
	if len(current().sources.GetSources()) > 0 || old.auditor.GetOffset("file:"+path) != "" {
		t.Fatal("not paused or unexpectedly acked")
	}
	f.append("{\"msg\":\"paused\"}\n")
	reload(good)
	ready()
	f.append("{\"msg\":\"after\"}\n")
	f.expect("unconfirmed", "preexisting")
	f.expect("paused", "")
	f.expect("after", "")
}

func TestLogsFragmentReloadAndSampledEOF(t *testing.T) {
	f := newLogFixture(t)
	path := filepath.Join(f.dir, "input.log")
	good := fmt.Sprintf(`[[logs.items]]
type="file"
name="app"
start_position="beginning"
path=%q
pipelines=["app"]
sensitive=true
[logs.fragments.app]
processors=[
  {type="use",fragment="parse"},
  {type="sample",mode="hash",key_field="id",rate=0.5},
  {type="standard",message="msg"},
]
[logs.fragments.parse]
sensitive=true
processors=[{type="logfmt"}]
`, path)
	const input = "id=42 msg=first token=SECRET\nid=1 msg=SECRET\n"
	f.append(input)
	a := f.start(good)
	f.expect("first", "SECRET")
	current := func() *LogsAgent { return a.agents[logsModule].(*LogsAgent) }
	deadline := time.Now().Add(4 * time.Second)
	for current().auditor.GetOffset("file:"+path) != strconv.Itoa(len(input)) {
		if time.Now().After(deadline) {
			t.Fatal("sampled EOF did not reach the auditor")
		}
		time.Sleep(10 * time.Millisecond)
	}
	reload := func(text string) {
		t.Helper()
		f.configure("send_type='http'", text)
		if err := a.Reload(); err != nil {
			t.Fatal(err)
		}
	}
	old := current().active["app"].Pipeline
	reload(strings.Replace(good, `type="logfmt"`, `type="bad"`, 1))
	if len(status.Get().Errors) == 0 || current().active["app"] == nil || current().active["app"].Pipeline != old {
		t.Fatal("invalid nested fragment lost the last valid snapshot")
	}
	f.append("id=42 msg=continued token=SECRET\n")
	f.expect("continued", "SECRET")
	reload(strings.Replace(good, `type="logfmt"`, `type="json"`, 1))
	if len(status.Get().Errors) != 0 || current().active["app"] == nil || current().active["app"].Pipeline == old {
		t.Fatal("repaired fragment did not replace snapshot")
	}
	f.append("{\"id\":42,\"msg\":\"repaired\",\"token\":\"SECRET\"}\n")
	f.expect("repaired", "SECRET")
}
