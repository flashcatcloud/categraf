//go:build !no_logs

package sender

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"flashcat.cloud/categraf/logs/util"
)

var (
	deliveryEvents = util.RegisterCollector(prometheus.DefaultRegisterer, prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "categraf_logs_delivery_total", Help: "Multi-output deliveries by logical outcome, including individual retry attempts.",
	}, []string{"outcome"}))
	delivered = deliveryEvents.WithLabelValues("committed")
	retried   = deliveryEvents.WithLabelValues("retry")
	paused    = deliveryEvents.WithLabelValues("paused")
	inFlight  = util.RegisterCollector(prometheus.DefaultRegisterer, prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "categraf_logs_delivery_inflight", Help: "Occupied multi-output slots, including ordered local completions.",
	}))
	headWait = util.RegisterCollector(prometheus.DefaultRegisterer, prometheus.NewHistogram(prometheus.HistogramOpts{
		Name: "categraf_logs_delivery_head_wait_seconds", Help: "Time spent at the ordered delivery head until completion or shutdown.",
		Buckets: prometheus.ExponentialBuckets(0.0001, 4, 12),
	}))
)

// Only the queue owner updates these fields. Account for abandoned slots
// on shutdown without marking their messages committed.
type deliveryWindow struct {
	start time.Time
	count int
}

func (w *deliveryWindow) push() {
	if w.count == 0 {
		w.start = time.Now()
	}
	w.count++
	inFlight.Inc()
}

func (w *deliveryWindow) pop() {
	headWait.Observe(time.Since(w.start).Seconds())
	w.count--
	inFlight.Dec()
	if w.count != 0 {
		w.start = time.Now()
	}
}

func (w *deliveryWindow) close() {
	if w.count != 0 {
		headWait.Observe(time.Since(w.start).Seconds())
		inFlight.Sub(float64(w.count))
	}
}
