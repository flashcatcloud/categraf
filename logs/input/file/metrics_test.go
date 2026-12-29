//go:build !no_logs

package file

import (
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"flashcat.cloud/categraf/logs/util"
)

func TestRegisterCollectorReusesExistingOnDuplicate(t *testing.T) {
	reg := prometheus.NewRegistry()

	first := prometheus.NewCounter(prometheus.CounterOpts{
		Name: "test_reuse_counter_total",
		Help: "first counter",
	})
	gotFirst := util.RegisterCollector(reg, first)
	if gotFirst != first {
		t.Fatalf("expected first registration to return original collector")
	}

	second := prometheus.NewCounter(prometheus.CounterOpts{
		Name: "test_reuse_counter_total",
		Help: "first counter",
	})
	gotSecond := util.RegisterCollector(reg, second)
	if gotSecond != first {
		t.Fatalf("expected duplicate registration to return existing collector")
	}

	gotSecond.Add(3)
	if val := testutil.ToFloat64(first); val != 3 {
		t.Fatalf("expected updates on returned collector to reflect in registered collector, got %v", val)
	}
}
