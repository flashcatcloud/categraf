//go:build !no_logs

package agent

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/IBM/sarama"

	"flashcat.cloud/categraf/config"
)

type logFixture struct {
	t    *testing.T
	dir  string
	sink string
	got  chan string
}

func newLogFixture(t *testing.T) *logFixture {
	f := &logFixture{t: t, dir: t.TempDir(), got: make(chan string, 16)}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		f.got <- string(body)
	}))
	t.Cleanup(srv.Close)
	f.sink = strings.TrimPrefix(srv.URL, "http://")
	return f
}

func (f *logFixture) configure(output, items string) {
	f.t.Helper()
	body := fmt.Sprintf(`[logs]
enable=true
pipeline=1
batch_wait=1
run_path=%q
send_to=%q
%s
%s
`, filepath.Join(f.dir, "run"), f.sink, output, items)
	if err := os.WriteFile(filepath.Join(f.dir, "config.toml"), []byte(body), 0600); err != nil {
		f.t.Fatal(err)
	}
}

func (f *logFixture) start(items string) *Agent {
	f.t.Helper()
	f.configure("send_type='http'", items)
	prev, host := config.Config.Load(), config.HostInfo
	f.t.Cleanup(func() { config.Config.Store(prev); config.HostInfo = host })
	f.t.Setenv("HOSTIP", "127.0.0.1")
	if err := config.InitConfig(f.dir, 0, false, true, 0, "mem"); err != nil {
		f.t.Fatal(err)
	}
	a, err := NewAgent()
	if err != nil {
		f.t.Fatal(err)
	}
	a.Start()
	f.t.Cleanup(a.Stop)
	return a
}

func (f *logFixture) append(line string) {
	f.t.Helper()
	file, err := os.OpenFile(filepath.Join(f.dir, "input.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		f.t.Fatal(err)
	}
	defer file.Close()
	if _, err := file.WriteString(line); err != nil {
		f.t.Fatal(err)
	}
}

func (f *logFixture) expect(want, exclude string) {
	f.t.Helper()
	select {
	case body := <-f.got:
		if strings.Count(body, want) != 1 || (exclude != "" && strings.Contains(body, exclude)) {
			f.t.Fatalf("unexpected batch: %s", body)
		}
	case <-time.After(6 * time.Second):
		f.t.Fatalf("did not receive %q", want)
	}
}

func TestLogsReloadBeforeFirstAck(t *testing.T) {
	for _, initial := range []string{"", "old-content\n"} {
		t.Run(fmt.Sprintf("offset-%d", len(initial)), func(t *testing.T) {
			f := newLogFixture(t)
			f.append(initial)
			items := fmt.Sprintf("[[logs.items]]\ntype='file'\npath=%q", filepath.Join(f.dir, "input.log"))
			a := f.start(items)
			old := a.agents[logsModule].(*LogsAgent)
			src := old.sources.GetSources()[0]
			deadline := time.Now().Add(3 * time.Second)
			for len(src.GetInputs()) == 0 {
				if time.Now().After(deadline) {
					t.Fatal("first tailer did not open file")
				}
				time.Sleep(time.Millisecond)
			}
			// Append while the replacement is being prepared. The old tailer
			// must still own this file until the pipeline is ready.
			create := modules[logsModule].create
			defer func() { modules[logsModule].create = create }()
			modules[logsModule].create = func() AgentModule {
				if len(src.GetInputs()) == 0 || len(old.auditor.GetAllEntries()) != 0 {
					t.Fatal("expected active tailer without an acknowledgement")
				}
				f.append("first-line\n")
				return create()
			}
			f.configure("send_type='http'\napi_key='next'", items)
			if err := a.Reload(); err != nil {
				t.Fatal(err)
			}
			f.append("second-line\n")
			f.expect("first-line", "old-content")
		})
	}
}

func TestLogsReloadFailedPipelineResumes(t *testing.T) {
	f := newLogFixture(t)
	f.append("already-acknowledged\n")
	items := fmt.Sprintf("[[logs.items]]\ntype='file'\npath=%q\nstart_position='forceBeginning'", filepath.Join(f.dir, "input.log"))
	a := f.start(items)
	f.expect("already-acknowledged", "")
	previous := a.agents[logsModule]
	// Invalid SASL settings fail before the old pipeline is stopped.
	f.configure("send_type='kafka'\nsasl_enable=true", items)
	if err := a.Reload(); err == nil || a.agents[logsModule] != previous || config.ReloadMetrics().Degraded != 0 {
		t.Fatalf("failed to preserve active pipeline: %v", err)
	}
	f.append("after-rollback\n")
	f.expect("after-rollback", "already-acknowledged")
}

func reservePort(t *testing.T, network string) (int, io.Closer) {
	t.Helper()
	if network == "tcp" {
		l, err := net.Listen("tcp", ":0")
		if err != nil {
			t.Fatal(err)
		}
		return l.Addr().(*net.TCPAddr).Port, l
	}
	c, err := net.ListenPacket("udp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	return c.LocalAddr().(*net.UDPAddr).Port, c
}

func TestLogsStartupOccupiedPortKeepsFileInput(t *testing.T) {
	f := newLogFixture(t)
	busy, listener := reservePort(t, "tcp")
	defer listener.Close()
	f.append("startup-line\n")
	f.start(fmt.Sprintf(`[[logs.items]]
type='tcp'
port=%d
[[logs.items]]
type='file'
path=%q
start_position='beginning'`, busy, filepath.Join(f.dir, "input.log")))
	f.expect("startup-line", "")
}

func TestLogsReloadOccupiedPort(t *testing.T) {
	for _, network := range []string{"tcp", "udp"} {
		t.Run(network, func(t *testing.T) {
			f := newLogFixture(t)
			busy, listener := reservePort(t, network)
			defer listener.Close()
			port, old := reservePort(t, network)
			old.Close()
			item := func(p int) string { return fmt.Sprintf("[[logs.items]]\ntype=%q\nport=%d\n", network, p) }
			a := f.start(item(port))
			send := func(p int, line string) {
				t.Helper()
				conn, err := net.DialTimeout(network, fmt.Sprintf("127.0.0.1:%d", p), time.Second)
				if err != nil {
					t.Fatal(err)
				}
				defer conn.Close()
				if _, err := fmt.Fprintln(conn, line); err != nil {
					t.Fatal(err)
				}
				f.expect(line, "")
			}
			send(port, "before-reload")
			previous := config.Config.Load()
			failures := config.ReloadMetrics().Failure
			// First socket binds, second fails. Recovery needs the first port back.
			f.configure("send_type='http'", item(port)+item(busy))
			if err := a.Reload(); err == nil || config.Config.Load() != previous || config.ReloadMetrics().Failure != failures+1 || config.ReloadMetrics().Degraded != 0 {
				t.Fatalf("expected failed reload with recovery, got %v", err)
			}
			send(port, "recovered")
			listener.Close()
			f.configure("send_type='http'", item(busy))
			if err := a.Reload(); err != nil {
				t.Fatal(err)
			}
			send(busy, "new-port")
		})
	}
}

func TestUnavailableKafkaKeepsLogPipeline(t *testing.T) {
	f := newLogFixture(t)
	f.append("")
	items := fmt.Sprintf("[[logs.items]]\ntype='file'\npath=%q\nstart_position='beginning'", filepath.Join(f.dir, "input.log"))
	a := f.start(items)
	old := a.agents[logsModule]
	f.sink = "127.0.0.1:1"
	f.configure("send_type='kafka'\nscan_period=2", items)
	if err := a.Reload(); err == nil || a.agents[logsModule] != old || config.ReloadMetrics().Degraded != 0 {
		t.Fatalf("unavailable broker displaced the old pipeline: %v", err)
	}
	f.append("still-running\n")
	f.expect("still-running", "")
}

func TestKafkaOfflineDuringScanPeriodChange(t *testing.T) {
	f := newLogFixture(t)
	f.append("")
	items := fmt.Sprintf("[[logs.items]]\ntype='file'\npath=%q", filepath.Join(f.dir, "input.log"))
	broker := sarama.NewMockBroker(t, 0)
	broker.SetHandlerByMap(map[string]sarama.MockResponse{
		"ApiVersionsRequest": sarama.NewMockApiVersionsResponse(t),
		"MetadataRequest":    sarama.NewMockMetadataResponse(t).SetBroker(broker.Addr(), 0).SetLeader("logs", 0, 0),
	})
	f.sink = broker.Addr()
	f.configure("send_type='kafka'\nscan_period=3", items)
	a := startAgent(t, f.dir, "mem")
	old := a.agents[logsModule].(*LogsAgent)
	broker.Close()
	if !old.pipelineProvider.Ready() {
		t.Fatal("initial Kafka pipeline unavailable")
	}
	f.configure("send_type='kafka'\nscan_period=4", items)
	if err := a.Reload(); err == nil || a.agents[logsModule] != old || old.stopping() || config.ReloadMetrics().Degraded != 0 {
		t.Fatalf("offline broker stopped running pipeline: %v", err)
	}
}

func TestKafkaTopicDuringFailedReload(t *testing.T) {
	f := newLogFixture(t)
	f.append("")
	items := fmt.Sprintf("[[logs.items]]\ntype='file'\npath=%q\nstart_position='beginning'", filepath.Join(f.dir, "input.log"))
	broker := sarama.NewMockBroker(t, 0)
	t.Cleanup(broker.Close)
	// Make both topics writable on A so a misrouted record is observable.
	broker.SetHandlerByMap(map[string]sarama.MockResponse{
		"ApiVersionsRequest": sarama.NewMockApiVersionsResponse(t),
		"MetadataRequest": sarama.NewMockMetadataResponse(t).SetBroker(broker.Addr(), 0).
			SetLeader("X", 0, 0).SetLeader("Y", 0, 0),
		"ProduceRequest": sarama.NewMockProduceResponse(t),
	})
	f.sink = broker.Addr()
	f.configure("send_type='kafka'\ntopic='X'", items+"\n[global]\nhostname='original'")
	a := startAgent(t, f.dir, "mem")
	expectX := func(want int) {
		t.Helper()
		// MockProduceResponse mirrors the topics in each Produce request.
		deadline := time.Now().Add(6 * time.Second)
		for {
			count := 0
			for _, pair := range broker.History() {
				if res, ok := pair.Response.(*sarama.ProduceResponse); ok {
					for topic := range res.Blocks {
						if topic != "X" {
							t.Fatalf("broker A received topic %q, want X", topic)
						}
						count++
					}
				}
			}
			if count == want {
				return
			}
			if count > want || time.Now().After(deadline) {
				t.Fatalf("broker A received %d writes, want %d", count, want)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	f.append("before\n")
	expectX(1)

	// Accept B's connection but withhold the handshake until A has sent
	// the next line. Closing the listener also rejects subsequent retries.
	b, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	f.sink = b.Addr().String()
	f.configure("send_type='kafka'\ntopic='Y'", items+"\n[global]\nhostname='candidate'")
	result := make(chan error, 1)
	go func() { result <- a.Reload() }()
	b.SetDeadline(time.Now().Add(6 * time.Second))
	conn, err := b.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if config.Config.Load().GetHostname() != "candidate" || config.LogHostname() != "original" {
		t.Error("log hostname switched before commit")
	}
	f.append("during\n")
	expectX(2)
	b.Close()
	conn.Close()
	if err := <-result; err == nil {
		t.Fatal("reload with unavailable broker B succeeded")
	}
	f.append("after\n")
	expectX(3)
}

func TestLogShutdownStillInProgress(t *testing.T) {
	f := newLogFixture(t)
	f.append("")
	items := fmt.Sprintf("[[logs.items]]\ntype='file'\npath=%q", filepath.Join(f.dir, "input.log"))
	a := f.start(items)
	old := a.agents[logsModule].(*LogsAgent)
	// Simulate a previous stop that reached its deadline without closing done.
	old.stopDone = make(chan struct{})
	defer func() { old.stopDone = nil }()
	f.configure("send_type='http'\nscan_period=42", items)
	if err := a.Reload(); err == nil || a.agents[logsModule] != old || config.ReloadMetrics().Degraded != 1 {
		t.Fatalf("started a second pipeline while stopping: %v", err)
	}
	old.stopDone = nil
	if err := a.Reload(); err != nil || config.ReloadMetrics().Degraded != 0 {
		t.Fatalf("recovery: %v", err)
	}
}

func TestLogRecoveryAfterDelayedStop(t *testing.T) {
	f := newLogFixture(t)
	f.append("")
	items := fmt.Sprintf("[[logs.items]]\ntype='file'\npath=%q", filepath.Join(f.dir, "input.log"))
	a := f.start(items)
	old := a.agents[logsModule].(*LogsAgent)
	if err := old.Stop(); err != nil {
		t.Fatal(err)
	}
	// Delay only the completion notification, after the actual scanner has exited.
	delayed := make(chan struct{})
	old.stopDone = delayed
	f.configure("send_type='http'\nscan_period=42", items)
	for range 2 {
		if err := a.Reload(); err == nil || a.agents[logsModule] != old || !old.resumePending {
			t.Fatalf("unexpected reload during stop: %v", err)
		}
	}
	close(delayed)
	deadline := time.Now().Add(5 * time.Second)
	for {
		a.mu.Lock()
		next, _ := a.agents[logsModule].(*LogsAgent)
		a.mu.Unlock()
		if next != old && next != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("pipeline did not recover")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if config.Config.Load().Logs.ScanPeriod == 42 {
		t.Fatal("automatic recovery applied uncommitted configuration")
	}
	f.append("resumed\n")
	f.expect("resumed", "")
}
