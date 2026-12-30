//go:build !no_logs

package processor

import (
	"github.com/prometheus/client_golang/prometheus"

	"flashcat.cloud/categraf/logs/util"
)

var (
	routed      = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "categraf_logs_processor_routed_total", Help: "Normal events encoded by chains with routing."}, []string{"outcome"})
	deadLetters = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "categraf_logs_processor_dlq_total", Help: "Metadata-only events prepared for dead-letter delivery."}, []string{"reason"})
	events      = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "categraf_logs_processor_events_total", Help: "Events from sources with a processor chain, by final result."}, []string{"result"})
	failures    = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "categraf_logs_processor_errors_total", Help: "Errors while compiling or running log processors."}, []string{"kind"})
	drops       = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "categraf_logs_processor_dropped_total", Help: "Dropped events from sources with a processor chain."}, []string{"reason"})
)

func init() {
	routed = util.RegisterCollector(prometheus.DefaultRegisterer, routed)
	deadLetters = util.RegisterCollector(prometheus.DefaultRegisterer, deadLetters)
	events = util.RegisterCollector(prometheus.DefaultRegisterer, events)
	failures = util.RegisterCollector(prometheus.DefaultRegisterer, failures)
	drops = util.RegisterCollector(prometheus.DefaultRegisterer, drops)
}

func ConfigInvalid() { failures.WithLabelValues("config_invalid").Inc() }
