package categraf

import (
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"

	"flashcat.cloud/categraf/config"
	"flashcat.cloud/categraf/inputs"
	"flashcat.cloud/categraf/pkg/logx"
	"flashcat.cloud/categraf/pkg/metrics"
	"flashcat.cloud/categraf/types"
	"flashcat.cloud/categraf/writer"
)

const (
	inputName     = `self_metrics`
	defaultPrefix = "categraf"
)

type Categraf struct {
	config.PluginConfig
}

func init() {
	inputs.Add(inputName, func() inputs.Input {
		return &Categraf{}
	})
}

func (pt *Categraf) Clone() inputs.Input {
	return &Categraf{}
}

func (pt *Categraf) Name() string {
	return inputName
}

func (ins *Categraf) Gather(slist *types.SampleList) {
	mfs, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		logx.Errorf("%v", err)
		return
	}
	vTag := map[string]string{
		"version": config.Version,
	}
	slist.PushSample(defaultPrefix, "info", 1, vTag)

	reload := config.ReloadMetrics()
	slist.PushSample(defaultPrefix, "config_reload_success_total", reload.Success)
	slist.PushSample(defaultPrefix, "config_reload_failure_total", reload.Failure)
	slist.PushSample(defaultPrefix, "config_reload_last_success_timestamp_seconds", reload.LastSuccess)
	slist.PushSample(defaultPrefix, "config_reload_degraded", reload.Degraded)

	// queue metrics
	ss := writer.QueueMetrics()
	slist.PushSample(defaultPrefix, "writer_removed_dropped_series_total", ss.RemovedDropped)
	slist.PushSample(defaultPrefix, "metrics_enqueue_sum", ss.TotalCount, vTag)
	slist.PushSample(defaultPrefix, "metrics_enqueue_failed_sum", ss.FailTotal, vTag)
	slist.PushSample(defaultPrefix, "metrics_enqueue_failed_count", ss.FailCount, vTag)
	slist.PushSample(defaultPrefix, "current_queue_size", ss.QueueSize, vTag)

	for _, mf := range mfs {
		metricName := mf.GetName()
		for _, m := range mf.Metric {
			tags := metrics.MakeLabels(m, vTag)

			if mf.GetType() == dto.MetricType_SUMMARY {
				metrics.HandleSummary(defaultPrefix, m, tags, metricName, nil, slist)
			} else if mf.GetType() == dto.MetricType_HISTOGRAM {
				metrics.HandleHistogram(defaultPrefix, m, tags, metricName, nil, slist)
			} else {
				metrics.HandleGaugeCounter(defaultPrefix, m, tags, metricName, nil, slist)
			}
		}
	}

	gatherLogMetrics(slist)
}
