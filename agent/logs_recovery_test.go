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
			// Append deterministically between the two scanners, without relying
			// on scheduling or on the size of the reload window.
			create := modules[logsModule].create
			defer func() { modules[logsModule].create = create }()
			modules[logsModule].create = func() AgentModule {
				if len(src.GetInputs()) != 0 || len(old.auditor.GetAllEntries()) != 0 {
					t.Fatal("expected stopped tailer without an acknowledgement")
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
	// Invalid SASL settings make the real Kafka producer fail locally during
	// initialization, after the previous logs agent has stopped.
	f.configure("send_type='kafka'\nsasl_enable=true", items)
	if err := a.Reload(); err == nil || a.agents[logsModule] == previous || a.agents[logsModule] == nil || config.ReloadMetrics().Degraded != 0 {
		t.Fatalf("failed to exercise pipeline recovery: %v", err)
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
