//go:build !no_ibex && !no_prometheus

package agent

import (
	"fmt"
	"net"
	"net/http"
	"net/rpc"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ugorji/go/codec"

	"flashcat.cloud/categraf/config"
	"flashcat.cloud/categraf/ibex/types"
)

type ibexServer struct{ reports atomic.Int64 }

func (s *ibexServer) Ping(_ string, reply *string) error { *reply = "pong"; return nil }

func (s *ibexServer) Report(_ types.ReportRequest, _ *types.ReportResponse) error {
	s.reports.Add(1)
	return nil
}

func startIbexServer(t *testing.T) (string, *ibexServer) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	s := &ibexServer{}
	srv := rpc.NewServer()
	if err := srv.RegisterName("Server", s); err != nil {
		t.Fatal(err)
	}
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			go srv.ServeCodec(codec.MsgpackSpecRpc.ServerCodec(conn, &codec.MsgpackHandle{}))
		}
	}()
	return l.Addr().String(), s
}

func listenAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().String()
}

func ready(addr string) bool {
	resp, err := http.Get("http://" + addr + "/-/ready")
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// A reload that removes [ibex] and fails to restart the embedded prometheus
// rolls back from the state each module actually reached: prometheus serves
// its old address again and ibex keeps reporting.
func TestReloadRollbackFromPartialApply(t *testing.T) {
	ibexAddr, server := startIbexServer(t)
	otherAddr, other := startIbexServer(t)
	dir := t.TempDir()
	scrape := filepath.Join(dir, "scrape.yaml")
	writeFile(t, scrape, "global:\n  scrape_interval: 15s\n")
	prom := func(addr string) string {
		return fmt.Sprintf("[prometheus]\nenable=true\nlog_level='error'\nscrape_config_file=%q\nwal_storage_path=%q\nweb_address=%q\n", scrape, filepath.Join(dir, "wal"), addr)
	}
	ibex := fmt.Sprintf("[ibex]\nenable=true\ninterval='20ms'\nmeta_dir=%q\nservers=[%q]\n", filepath.Join(dir, "meta"), ibexAddr)
	first := listenAddr(t)
	writeFile(t, filepath.Join(dir, "config.toml"), "[global]\n"+prom(first)+ibex)
	a := startAgent(t, dir, "mem")
	waitFor(t, "initial prometheus readiness", func() bool { return ready(first) })
	waitFor(t, "ibex reports", func() bool { return server.reports.Load() >= 2 })
	before := config.Config.Load()

	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	writeFile(t, filepath.Join(dir, "config.toml"), "[global]\n"+prom(busy.Addr().String()))
	if a.Reload() == nil {
		t.Fatal("reload succeeded with prometheus on an address in use")
	}
	if config.Config.Load() != before || config.ReloadMetrics().Degraded != 0 {
		t.Fatal("rollback did not restore the previous configuration")
	}
	waitFor(t, "prometheus on the old address", func() bool { return ready(first) })
	reports := server.reports.Load()
	waitFor(t, "ibex reports after rollback", func() bool { return server.reports.Load() >= reports+3 })

	// Moving ibex to another server in a reload that fails never reaches it.
	writeFile(t, filepath.Join(dir, "config.toml"), "[global]\n"+prom(busy.Addr().String())+strings.Replace(ibex, ibexAddr, otherAddr, 1))
	if a.Reload() == nil {
		t.Fatal("reload succeeded with prometheus on an address in use")
	}
	reports = server.reports.Load()
	waitFor(t, "ibex reports after the second rollback", func() bool { return server.reports.Load() >= reports+3 })
	if other.reports.Load() != 0 {
		t.Fatalf("rolled back server received %d reports", other.reports.Load())
	}

	// A scrape configuration that cannot be loaded also fails the reload.
	writeFile(t, filepath.Join(dir, "config.toml"), "[global]\n"+strings.Replace(prom(first), scrape, filepath.Join(dir, "missing.yaml"), 1)+ibex)
	if a.Reload() == nil {
		t.Fatal("reload succeeded without a scrape configuration")
	}
	waitFor(t, "prometheus restored after a load failure", func() bool { return ready(first) })
}
