//go:build !no_ibex

package ibex

import (
	"net"
	"net/rpc"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ugorji/go/codec"

	"flashcat.cloud/categraf/config"
	"flashcat.cloud/categraf/ibex/client"
	"flashcat.cloud/categraf/ibex/types"
)

type reportServer struct{ reports atomic.Int64 }

func (s *reportServer) Ping(_ string, reply *string) error { *reply = "pong"; return nil }

func (s *reportServer) Report(_ types.ReportRequest, _ *types.ReportResponse) error {
	s.reports.Add(1)
	return nil
}

func startReportServer(t *testing.T) (string, *reportServer) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	s := &reportServer{}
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

func useIbex(t *testing.T, servers ...string) *config.ConfigType {
	c := &config.ConfigType{Ibex: &config.IbexConfig{Enable: true, Interval: config.Duration(20 * time.Millisecond), MetaDir: t.TempDir(), Servers: servers}}
	config.Config.Store(c)
	return c
}

func waitReports(t *testing.T, s *reportServer, n int64) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for s.reports.Load() < n {
		if time.Now().After(deadline) {
			t.Fatalf("got %d reports, want %d", s.reports.Load(), n)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// Re-enabling ibex with other servers, or changing them while running,
// connects to the new servers and stops reporting to the old ones.
func TestReportsFollowServers(t *testing.T) {
	prev, host := config.Config.Load(), config.HostInfo
	config.HostInfo = &config.HostInfoCache{}
	t.Cleanup(func() { Stop(); config.Config.Store(prev); config.HostInfo = host })
	a, sa := startReportServer(t)
	b, sb := startReportServer(t)
	c, sc := startReportServer(t)

	useIbex(t, a)
	Start()
	waitReports(t, sa, 2)
	Stop()
	config.Config.Store(&config.ConfigType{})
	useIbex(t, b)
	Start()
	before := sa.reports.Load()
	waitReports(t, sb, 3)
	if sa.reports.Load() != before {
		t.Fatal("re-enabled ibex still reports to the old server")
	}

	old := config.Config.Load()
	next := useIbex(t, c)
	Reconfigure(old, next)
	before = sb.reports.Load()
	waitReports(t, sc, 3)
	if sb.reports.Load() > before+1 {
		t.Fatal("reconfigured ibex still reports to the old server")
	}
	// A section removed by a failed reload being rolled back must not crash.
	Reconfigure(&config.ConfigType{}, next)
}

// Stopping ibex while a server accepts but never answers Ping returns
// promptly instead of blocking the reload.
func TestStopDuringPing(t *testing.T) {
	prev, host := config.Config.Load(), config.HostInfo
	config.HostInfo = &config.HostInfoCache{}
	t.Cleanup(func() { Stop(); config.Config.Store(prev); config.HostInfo = host })
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	accepted := make(chan net.Conn, 4)
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			accepted <- c
		}
	}()
	useIbex(t, l.Addr().String())
	Start()
	select {
	case c := <-accepted:
		defer c.Close()
	case <-time.After(5 * time.Second):
		t.Fatal("no connection")
	}
	stopped := make(chan struct{})
	go func() { Stop(); close(stopped) }()
	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("Stop blocked on a server that never answers Ping")
	}
}

// A reload publishes its candidate snapshot before ibex applies it. Until
// Reconfigure runs, and after the reload rolls back, ibex keeps the servers it
// applied, even when it has to reconnect meanwhile.
func TestCandidateSnapshotNotUsedBeforeApply(t *testing.T) {
	prev, host := config.Config.Load(), config.HostInfo
	config.HostInfo = &config.HostInfoCache{}
	t.Cleanup(func() { Stop(); config.Config.Store(prev); config.HostInfo = host })
	a, sa := startReportServer(t)
	b, sb := startReportServer(t)
	old := useIbex(t, a)
	Start()
	waitReports(t, sa, 2)
	useIbex(t, b) // published, not applied
	client.CloseCli()
	before := sa.reports.Load()
	waitReports(t, sa, before+3)
	config.Config.Store(old) // rolled back
	if sb.reports.Load() != 0 {
		t.Fatalf("candidate server received %d reports", sb.reports.Load())
	}
}
