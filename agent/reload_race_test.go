package agent

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang/snappy"
	"github.com/prometheus/prometheus/prompb"

	"flashcat.cloud/categraf/api"
	"flashcat.cloud/categraf/config"
	"flashcat.cloud/categraf/writer"
)

// The writer loop lives for the lifetime of the process. Isolate it from other
// tests and exercise the real HTTP listener, gather loop and remote-write queue.
func TestReloadRace(t *testing.T) {
	if os.Getenv("CATEGRAF_RELOAD_CHILD") != "1" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestReloadRace$", "-test.timeout=45s")
		cmd.Env = append(os.Environ(), "CATEGRAF_RELOAD_CHILD=1", "HOSTIP=127.0.0.1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		return
	}
	var gathered, pushed, probes atomic.Int64
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		raw, err := snappy.Decode(nil, data)
		if err != nil {
			t.Error(err)
			return
		}
		var req prompb.WriteRequest
		if err := req.Unmarshal(raw); err != nil {
			t.Error(err)
			return
		}
		for _, ts := range req.Timeseries {
			labels := map[string]string{}
			for _, l := range ts.Labels {
				labels[l.Name] = l.Value
			}
			if labels["Region"] == "" || labels["Region"] != labels["agent_hostname"] {
				t.Error("mixed configuration snapshots")
			}
			if labels["Region"] == "node-99" || labels["agent_hostname"] == "node-99" {
				t.Error("rejected provider snapshot reached the writer")
			}
			switch labels["__name__"] {
			case "reload_probe":
				if labels["Region"] != "node-0" || labels["agent_hostname"] != "node-0" {
					t.Error("push lost original hostname or labels")
				}
				probes.Add(1)
			case "mem_total":
				gathered.Add(1)
			case "push_probe":
				pushed.Add(1)
			}
		}
	}))
	defer sink.Close()
	fetching, release := make(chan struct{}), make(chan struct{})
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(fetching)
		select {
		case <-release:
			w.WriteHeader(http.StatusServiceUnavailable)
		case <-r.Context().Done():
		}
	}))
	defer remote.Close()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "input.mem"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "input.mem", "mem.toml"), []byte("collect_platform_fields=true"), 0600); err != nil {
		t.Fatal(err)
	}
	write := func(i int, provider string) {
		body := fmt.Sprintf(`[global]
interval="10ms"
providers=[%[4]q]
hostname="node-%[1]d"
[global.labels]
Region="node-%[1]d"
[http_provider]
remote_url=%[5]q
[http]
enable=true
address="%[2]s"
run_mode="release"
[[writers]]
url="%[3]s"
[writer_opt]
chan_size=100000
`, i, addr, sink.URL, provider, remote.URL)
		if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(0, "local")
	if err := config.InitConfig(dir, 0, false, false, 0, "mem"); err != nil {
		t.Fatal(err)
	}
	if err := writer.InitWriters(); err != nil {
		t.Fatal(err)
	}
	a, err := NewAgent()
	if err != nil {
		t.Fatal(err)
	}
	a.Start()
	defer func() { a.Stop(); a.WaitStopped(time.Second) }()
	go api.Start()
	defer api.Shutdown(time.Second)
	url := "http://" + addr
	client := http.Client{Timeout: 2 * time.Second}
	deadline := time.Now().Add(5 * time.Second)
	for {
		resp, err := client.Get(url + "/ping")
		if err == nil {
			resp.Body.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatal(err)
		}
		time.Sleep(time.Millisecond * 10)
	}
	// Hold the first fetch open while pushing through the real HTTP handler.
	write(99, "http")
	result := make(chan error, 1)
	go func() { result <- a.Reload() }()
	select {
	case <-fetching:
	case err := <-result:
		t.Fatalf("reload returned before first fetch: %v", err)
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("provider fetch did not start")
	}
	pushProbe := func() {
		resp, err := client.Post(url+"/api/push/pushgateway", "text/plain", strings.NewReader("reload_probe 1\n"))
		if err != nil {
			t.Error(err)
			return
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Errorf("probe status %d", resp.StatusCode)
		}
	}
	pushProbe()
	close(release)
	if err := <-result; err == nil {
		t.Fatal("expected provider failure")
	}
	pushProbe()
	const requests = 100
	var wg sync.WaitGroup
	wg.Go(func() {
		for range requests {
			resp, err := client.Post(url+"/api/push/pushgateway", "text/plain", strings.NewReader("push_probe 1\n"))
			if err != nil {
				t.Error(err)
				return
			}
			resp.Body.Close()
			if resp.StatusCode != 200 {
				t.Errorf("push status %d", resp.StatusCode)
				return
			}
		}
	})
	for i := 1; i <= 30; i++ {
		write(i, "local")
		if err := a.Reload(); err != nil {
			t.Fatal(err)
		}
	}
	wg.Wait()
	deadline = time.Now().Add(5 * time.Second)
	for pushed.Load() < requests || gathered.Load() < 2 || probes.Load() < 2 {
		if time.Now().After(deadline) {
			t.Fatalf("pushed %d, gathered %d, probes %d", pushed.Load(), gathered.Load(), probes.Load())
		}
		time.Sleep(10 * time.Millisecond)
	}
}
