package agent

import (
	"errors"
	"net"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"flashcat.cloud/categraf/pkg/cfg"
)

func reserveUDP(t *testing.T) net.PacketConn {
	t.Helper()
	conn, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	return conn
}

func udpBound(t *testing.T, addr string) bool {
	t.Helper()
	conn, err := net.ListenPacket("udp4", addr)
	if err == nil {
		conn.Close()
		return false
	}
	if !errors.Is(err, syscall.EADDRINUSE) {
		t.Fatal(err)
	}
	return true
}

// A failed edit of an exclusive input is rolled back to a new reader with
// the old files. Later reloads offer the same broken files again and must
// not stop and restart the listener each time.
func TestFailedExclusiveEditNotRetried(t *testing.T) {
	free, busy, other := reserveUDP(t), reserveUDP(t), reserveUDP(t)
	defer busy.Close()
	defer other.Close()
	addr := free.LocalAddr().String()
	free.Close()
	dir := t.TempDir()
	main := filepath.Join(dir, "config.toml")
	file := filepath.Join(dir, "input.snmp_trap", "trap.toml")
	writeFile(t, main, "[global]\nhostname='a'")
	body := "[[instances]]\nservice_address='udp://" + addr + "'\n"
	writeFile(t, file, body)
	a := startAgent(t, dir, "snmp_trap")
	ma := a.agents[metricsModule].(*MetricsAgent)
	running := localReader(a, "snmp_trap")
	if running == nil || !udpBound(t, addr) {
		t.Fatal("trap not started")
	}
	attempt := func(want bool, reload func() error) {
		t.Helper()
		before := localReader(a, "snmp_trap")
		err := reload()
		after := localReader(a, "snmp_trap")
		if after == nil || after.checksum != running.checksum || !udpBound(t, addr) {
			t.Fatal("running trap configuration was not kept")
		}
		if attempted := after != before; attempted != want {
			t.Fatalf("edit attempted=%v, want %v (err=%v)", attempted, want, err)
		}
	}
	watch := func() error { return ma.reloadLocalInputs([]string{"snmp_trap"}) }
	broken := body + "[[instances]]\nservice_address='udp://" + busy.LocalAddr().String() + "'\n"

	writeFile(t, file, broken)
	attempt(true, func() error {
		if err := watch(); err == nil {
			t.Fatal("failed edit not reported")
		}
		return nil
	})
	for _, label := range []string{"x", "y"} {
		writeFile(t, main, "[global]\nhostname='a'\n[global.labels]\nk='"+label+"'")
		attempt(false, a.Reload)
	}
	attempt(false, watch)

	// A different edit is tried, and fails again.
	writeFile(t, file, body+"[[instances]]\nservice_address='udp://"+other.LocalAddr().String()+"'\n")
	attempt(true, watch)
	attempt(false, a.Reload)

	// Back to the running version: nothing to do, and the next try of the
	// first edit is attempted once more.
	writeFile(t, file, body)
	attempt(false, a.Reload)
	writeFile(t, file, broken)
	attempt(true, a.Reload)
	attempt(false, a.Reload)

	// A fixed edit applies.
	busy.Close()
	writeFile(t, file, broken+"# fixed\n")
	if err := watch(); err != nil {
		t.Fatal(err)
	}
	if r := localReader(a, "snmp_trap"); r == nil || r.checksum == running.checksum {
		t.Fatal("fixed edit not applied")
	}
}

// mtail with a socket log source binds it in Init: an edit must stop the
// running server first, or the new one fails with EADDRINUSE.
func TestMtailSocketEditApplies(t *testing.T) {
	free := reserveUDP(t)
	addr := free.LocalAddr().String()
	free.Close()
	dir := t.TempDir()
	progs := filepath.Join(dir, "progs")
	writeFile(t, filepath.Join(progs, "lines.mtail"), "counter lines\n/$/ {\n  lines++\n}\n")
	writeFile(t, filepath.Join(dir, "config.toml"), "[global]\n")
	file := filepath.Join(dir, "input.mtail", "mtail.toml")
	body := "[[instances]]\nprogs='" + progs + "'\nlogs=['udp://" + addr + "']\n"
	writeFile(t, file, body)
	a := startAgent(t, dir, "mtail")
	ma := a.agents[metricsModule].(*MetricsAgent)
	running := localReader(a, "mtail")
	if running == nil || !udpBound(t, addr) {
		t.Fatal("mtail not started")
	}
	writeFile(t, file, body+"# edited\n")
	if err := ma.reloadLocalInputs([]string{"mtail"}); err != nil {
		t.Fatal(err)
	}
	edited := localReader(a, "mtail")
	if edited == nil || edited.checksum == running.checksum || !udpBound(t, addr) {
		t.Fatal("edit not applied")
	}
	writeFile(t, filepath.Join(dir, "config.toml"), "[global]\n[global.labels]\nk='v'\n")
	if err := a.Reload(); err != nil || localReader(a, "mtail") != edited || !udpBound(t, addr) {
		t.Fatalf("unrelated reload restarted mtail: %v", err)
	}
}

// The HTTP provider replaces an exclusive input only with a configuration
// whose instances all start.
func TestTryRegisterInputAllOrNothing(t *testing.T) {
	free, busy := reserveUDP(t), reserveUDP(t)
	defer busy.Close()
	addr := free.LocalAddr().String()
	free.Close()
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "config.toml"), "[global]\n")
	writeFile(t, filepath.Join(dir, "input.mem", "mem.toml"), "interval=60")
	a := startAgent(t, dir, "mem:snmp_trap")
	ma := a.agents[metricsModule].(*MetricsAgent)
	good := "[[instances]]\nservice_address='udp://" + addr + "'\n"
	partial := cfg.ConfigWithFormat{Format: cfg.TomlFormat, Config: good + "[[instances]]\nservice_address='udp://" + busy.LocalAddr().String() + "'\n"}
	err := ma.TryRegisterInput("local.snmp_trap", []cfg.ConfigWithFormat{partial})
	if err == nil || !strings.HasPrefix(err.Error(), "initialization failed: ") {
		t.Fatalf("partial bind: %v", err)
	}
	if localReader(a, "snmp_trap") != nil || udpBound(t, addr) {
		t.Fatal("partial bind left a listener behind")
	}
	if err := ma.TryRegisterInput("local.snmp_trap", []cfg.ConfigWithFormat{{Format: cfg.TomlFormat, Config: good}}); err != nil {
		t.Fatal(err)
	}
	if localReader(a, "snmp_trap") == nil || !udpBound(t, addr) {
		t.Fatal("listener not started")
	}
}
