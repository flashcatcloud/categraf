//go:build linux

package ethtool

import (
	"runtime"
	"testing"
	"time"

	"flashcat.cloud/categraf/inputs"
)

// Each replaced input must release its namespace goroutines, which hold a
// locked OS thread and an ethtool socket, and a late gather must not panic.
func TestDropStopsNamespaceGoroutines(t *testing.T) {
	before := runtime.NumGoroutine()
	for i := 0; i < 3; i++ {
		ins := &Instance{}
		if err := ins.Init(); err != nil {
			t.Skip("ethtool unavailable:", err)
		}
		ins.SetInitialized()
		ifaces, err := ins.command.Interfaces(false)
		if err != nil || len(ifaces) == 0 {
			t.Fatalf("interfaces=%d err=%v", len(ifaces), err)
		}
		input := &Ethtool{Instances: []*Instance{ins, {}}}
		inputs.MayDrop(input)
		inputs.MayDrop(input)
		if _, err := ins.command.Interfaces(false); err == nil {
			t.Fatal("stopped command still lists interfaces")
		}
		if _, err := ins.command.DriverName(ifaces[0]); err == nil {
			t.Fatal("stopped namespace still runs commands")
		}
	}
	deadline := time.Now().Add(5 * time.Second)
	for runtime.NumGoroutine() > before {
		if time.Now().After(deadline) {
			t.Fatalf("goroutines leaked: %d before, %d after", before, runtime.NumGoroutine())
		}
		time.Sleep(10 * time.Millisecond)
	}
}
