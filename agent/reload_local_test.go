package agent

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"flashcat.cloud/categraf/config"
	"flashcat.cloud/categraf/inputs"
	"flashcat.cloud/categraf/inputs/cadvisor"
	"flashcat.cloud/categraf/types"
)

func localReader(a *Agent, name string) *InputReader {
	ma := a.agents[metricsModule].(*MetricsAgent)
	readers, _ := ma.InputReaders.GetInput("local." + name)
	return readers["default"]
}

func TestEmptyLocalInstances(t *testing.T) {
	for _, tc := range []struct{ name, target string }{
		{"snmp", "agents=['udp://127.0.0.1:161']"},
		{"cadvisor", "url='http://127.0.0.1:8080/metrics'\ntype='cadvisor'"},
		{"prometheus", "urls=['http://127.0.0.1:9090/metrics']"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join("input."+tc.name, tc.name+".toml")
			sample, err := os.ReadFile(filepath.Join("..", "conf", path))
			if err != nil {
				t.Fatal(err)
			}
			writeFile(t, filepath.Join(dir, "config.toml"), "[global]\n")
			writeFile(t, filepath.Join(dir, "input.mem", "mem.toml"), "interval=60")
			path = filepath.Join(dir, path)
			writeFile(t, path, string(sample))
			a := startAgent(t, dir, "mem:"+tc.name)
			mem := localReader(a, "mem")
			if mem == nil || localReader(a, tc.name) != nil {
				t.Fatal("empty sample should start only mem")
			}

			ma := a.agents[metricsModule].(*MetricsAgent)
			for _, reload := range []func() error{a.Reload, func() error {
				return ma.reloadLocalInputs([]string{tc.name})
			}} {
				// Keep the empty instance alongside a live one. Skip network I/O on the first gather.
				writeFile(t, path, string(sample)+"\n[[instances]]\ninterval_times=100\n"+tc.target)
				if err := reload(); err != nil {
					t.Fatal(err)
				}
				active := localReader(a, tc.name)
				if active == nil {
					t.Fatal("valid instance did not start")
				}
				writeFile(t, path, string(sample))
				if err := reload(); err != nil {
					t.Fatal(err)
				}
				if localReader(a, tc.name) != nil || localReader(a, "mem") != mem {
					t.Fatal("clearing the last target should stop only its input")
				}
				select {
				case <-active.done:
				case <-time.After(time.Second):
					t.Fatal("old reader did not exit")
				}
			}
		})
	}
}

func TestReloadLabelsKeepsTrapListener(t *testing.T) {
	socket, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := socket.LocalAddr().String()
	socket.Close()
	dir := t.TempDir()
	main := filepath.Join(dir, "config.toml")
	path := filepath.Join(dir, "input.snmp_trap", "trap.toml")
	writeFile(t, main, "[global.labels]\nRegion='east'")
	writeFile(t, path, "[[instances]]\nservice_address='udp://"+addr+"'")
	a := startAgent(t, dir, "snmp_trap")
	reader := localReader(a, "snmp_trap")
	if reader == nil {
		t.Fatal("trap listener did not start")
	}
	writeFile(t, main, "[global.labels]\nRegion='west'")
	if err := a.Reload(); err != nil {
		t.Fatal(err)
	}
	if localReader(a, "snmp_trap") != reader {
		t.Fatal("label change restarted trap reader")
	}
	if conn, err := net.ListenPacket("udp4", addr); err == nil {
		conn.Close()
		t.Fatal("trap listener released its address")
	} else if !errors.Is(err, syscall.EADDRINUSE) {
		t.Fatal(err)
	}
	samples := types.NewSampleList()
	samples.PushSample("snmp_trap", "test", 1)
	instance := inputs.MayGetInstances(reader.input)[0]
	if got := instance.Process(samples).PopBackAll(); len(got) != 1 || got[0].Labels["Region"] != "west" {
		t.Fatal("reused instance did not pick up new labels")
	}

	writeFile(t, path, "[[instances]]\n")
	if err := a.Reload(); err != nil {
		t.Fatal(err)
	}
	conn, err := net.ListenPacket("udp4", addr)
	if err != nil {
		t.Fatalf("disabled trap listener still holds its address: %v", err)
	}
	conn.Close()
}

func TestTrapStartupKeepsAvailableListener(t *testing.T) {
	free, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := free.LocalAddr().String()
	busy, err := net.ListenPacket("udp4", "127.0.0.1:0")
	free.Close()
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "config.toml"), "[global]\n")
	writeFile(t, filepath.Join(dir, "input.snmp_trap", "trap.toml"),
		"[[instances]]\nservice_address='udp://"+addr+"'\n[[instances]]\nservice_address='udp://"+busy.LocalAddr().String()+"'")
	a := startAgent(t, dir, "snmp_trap")
	if localReader(a, "snmp_trap") == nil {
		t.Fatal("busy port prevented startup of the available listener")
	}
	if conn, err := net.ListenPacket("udp4", addr); err == nil {
		conn.Close()
		t.Fatal("available listener was closed during startup")
	} else if !errors.Is(err, syscall.EADDRINUSE) {
		t.Fatal(err)
	}
}

func TestReloadExclusiveTrap(t *testing.T) {
	reserve := func() net.PacketConn {
		t.Helper()
		conn, err := net.ListenPacket("udp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		return conn
	}
	free, busy := reserve(), reserve()
	defer busy.Close()
	addr := free.LocalAddr().String()
	free.Close()
	dir := t.TempDir()
	main := filepath.Join(dir, "config.toml")
	file := filepath.Join(dir, "input.snmp_trap", "trap.toml")
	writeFile(t, main, "[global]\nhostname='before'")
	body := "[[instances]]\nservice_address='udp://" + addr + "'\n"
	writeFile(t, file, body)
	a := startAgent(t, dir, "snmp_trap")
	original := localReader(a, "snmp_trap")
	if original == nil {
		t.Fatal("trap not started")
	}
	writeFile(t, main, "[global]\nhostname='after'\nip_family='ipv4'")
	if err := a.Reload(); err != nil || config.Config.Load().GetHostname() != "after" || localReader(a, "snmp_trap") != original {
		t.Fatalf("unrelated changes interrupted listener: %v", err)
	}
	ma := a.agents[metricsModule].(*MetricsAgent)
	writeFile(t, file, body+"# edited\n")
	if err := ma.reloadLocalInputs([]string{"snmp_trap"}); err != nil {
		t.Fatal(err)
	}
	writeFile(t, file, body+"version='1'\n")
	if err := a.Reload(); err != nil {
		t.Fatal(err)
	}
	check := func() {
		t.Helper()
		r := localReader(a, "snmp_trap")
		if r == nil || r.checksum == original.checksum {
			t.Fatal("edited trap config is not active")
		}
		if conn, err := net.ListenPacket("udp4", addr); err == nil {
			conn.Close()
			t.Fatal("trap listener missing")
		} else if !errors.Is(err, syscall.EADDRINUSE) {
			t.Fatal(err)
		}
	}
	check()
	// A partial bind must release every candidate socket before restoration.
	writeFile(t, file, body+"[[instances]]\nservice_address='udp://"+busy.LocalAddr().String()+"'")
	if err := ma.reloadLocalInputs([]string{"snmp_trap"}); err == nil {
		t.Fatal("partial bind accepted")
	}
	check()
	writeFile(t, main, "[global]\nhostname='last'\nip_family='ipv4'")
	if err := a.Reload(); err != nil || config.Config.Load().GetHostname() != "last" {
		t.Fatalf("plugin rolled back main: %v", err)
	}
	check()
}

func TestReloadSkipsInvalidLocalInput(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "config.toml"), "[global]\n")
	path := filepath.Join(dir, "input.cpu", "cpu.toml")
	mem := filepath.Join(dir, "input.mem", "mem.toml")
	writeFile(t, path, "interval=5")
	writeFile(t, mem, "interval=5")
	a := startAgent(t, dir, "cpu:mem")
	cpu := localReader(a, "cpu")
	writeFile(t, path, "interval=")
	writeFile(t, mem, "interval=10")
	writeFile(t, filepath.Join(dir, "config.toml"), "[global]\nhostname='new'\n[global.labels]\nRegion='north'")
	if err := a.Reload(); err != nil {
		t.Fatal(err)
	}
	c := config.Config.Load()
	if cpu == nil || localReader(a, "cpu") != cpu || localReader(a, "mem").input.GetInterval() != config.Duration(10*time.Second) || c.Global.Labels["Region"] != "north" || c.GetHostname() != "new" {
		t.Fatal("invalid cpu interfered with healthy inputs or main")
	}
}

func TestReloadLocalHostIP(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "config.toml"), "[global]\n")
	writeFile(t, filepath.Join(dir, "input.cadvisor", "cadvisor.toml"), "[[instances]]\nurl='http://$ip/metrics'\ntype='cadvisor'\ninterval_times=100")
	a := startAgent(t, dir, "cadvisor")
	config.HostInfo.SetIP("127.0.0.2")
	if err := a.Reload(); err != nil {
		t.Fatal(err)
	}
	if got := localReader(a, "cadvisor").input.(*cadvisor.Cadvisor).Instances[0].URL; got != "http://127.0.0.2/metrics" {
		t.Fatal(got)
	}
}

// reloadLocalInputs reloads keys without scheduling retries.
func (ma *MetricsAgent) reloadLocalInputs(keys []string) error {
	return ma.reloadInputs(keys, nil)
}
