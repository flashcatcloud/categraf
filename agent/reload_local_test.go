package agent

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"flashcat.cloud/categraf/inputs"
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
