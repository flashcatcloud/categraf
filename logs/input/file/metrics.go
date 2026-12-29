//go:build !no_logs

package file

import (
	"github.com/prometheus/client_golang/prometheus"

	"flashcat.cloud/categraf/logs/util"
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
	tailerForceStopTotal = util.RegisterCollector(prometheus.DefaultRegisterer, tailerForceStopTotal)
	tailerDroppedMessagesTotal = util.RegisterCollector(prometheus.DefaultRegisterer, tailerDroppedMessagesTotal)
	tailerDroppedBytesTotal = util.RegisterCollector(prometheus.DefaultRegisterer, tailerDroppedBytesTotal)
	tailerUnhandedBytesTotal = util.RegisterCollector(prometheus.DefaultRegisterer, tailerUnhandedBytesTotal)
	scannerStoppingTailers = util.RegisterCollector(prometheus.DefaultRegisterer, scannerStoppingTailers)
}
