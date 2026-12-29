//go:build !no_logs

package processor

import "github.com/prometheus/client_golang/prometheus"

var (
	events   = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "categraf_logs_processor_events_total", Help: "Events by final processor result."}, []string{"result"})
	failures = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "categraf_logs_processor_errors_total", Help: "Errors while compiling or running log processors."}, []string{"kind"})
	drops    = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "categraf_logs_processor_dropped_total", Help: "Log events dropped before sending."}, []string{"reason"})
)

func init()          { prometheus.MustRegister(events, failures, drops) }
func ConfigInvalid() { failures.WithLabelValues("config_invalid").Inc() }
