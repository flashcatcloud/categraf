//go:build !no_logs

package file

import (
	"errors"

	"github.com/prometheus/client_golang/prometheus"

	"flashcat.cloud/categraf/pkg/logx"
)

var (
	tailerForceStopTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "categraf_logs_file_force_stop_total",
			Help: "Total number of file tailers that hit the close timeout and forced cleanup.",
		},
		[]string{"reason"},
	)

	tailerDroppedMessagesTotal = prometheus.NewCounter(
		prometheus.CounterOpts{
			Name: "categraf_logs_file_dropped_messages_total",
			Help: "Total number of non-empty decoded log messages dropped after file tailer close timeout.",
		},
	)

	tailerDroppedBytesTotal = prometheus.NewCounter(
		prometheus.CounterOpts{
			Name: "categraf_logs_file_dropped_bytes_total",
			Help: "Total raw input bytes of non-empty log messages dropped after file tailer close timeout.",
		},
	)

	tailerUnhandedBytesTotal = prometheus.NewCounter(
		prometheus.CounterOpts{
			Name: "categraf_logs_file_unhanded_bytes_total",
			Help: "Total raw bytes read from file that were not handed off to decoder before tailer force-stop.",
		},
	)

	scannerStoppingTailers = prometheus.NewGauge(
		prometheus.GaugeOpts{
			Name: "categraf_logs_file_stopping_tailers",
			Help: "Current number of file tailers tracked in stopping state.",
		},
	)
)

func init() {
	tailerForceStopTotal = registerCollector(prometheus.DefaultRegisterer, tailerForceStopTotal)
	tailerDroppedMessagesTotal = registerCollector(prometheus.DefaultRegisterer, tailerDroppedMessagesTotal)
	tailerDroppedBytesTotal = registerCollector(prometheus.DefaultRegisterer, tailerDroppedBytesTotal)
	tailerUnhandedBytesTotal = registerCollector(prometheus.DefaultRegisterer, tailerUnhandedBytesTotal)
	scannerStoppingTailers = registerCollector(prometheus.DefaultRegisterer, scannerStoppingTailers)
}

func registerCollector[T prometheus.Collector](reg prometheus.Registerer, c T) T {
	if err := reg.Register(c); err != nil {
		if are, ok := errors.AsType[prometheus.AlreadyRegisteredError](err); ok {
			if existing, ok := are.ExistingCollector.(T); ok {
				return existing
			}
			logx.Warnf("collector already registered with mismatched type: %T", are.ExistingCollector)
			return c
		}
		logx.Warnf("failed to register file logs metric: %v", err)
	}
	return c
}
