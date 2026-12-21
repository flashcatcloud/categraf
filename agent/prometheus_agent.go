//go:build !no_prometheus

package agent

import (
	coreconfig "flashcat.cloud/categraf/config"
	"flashcat.cloud/categraf/pkg/logx"
	"flashcat.cloud/categraf/prometheus"
)

const prometheusBuilt = true

type PrometheusAgent struct {
	stopPending bool
}

func NewPrometheusAgent() AgentModule {
	c := coreconfig.Config.Load()
	if c == nil || c.Prometheus == nil || !c.Prometheus.Enable {
		logx.Info("prometheus scraping disabled!")
		return nil
	}
	return &PrometheusAgent{}
}

func (pa *PrometheusAgent) Start() error {
	return prometheus.StartAsync()
}

func (pa *PrometheusAgent) StartForReload() error {
	return prometheus.StartForReload()
}

// stopping reports an instance that is not running: it failed to start, has
// exited, or a stop timed out and it still holds the WAL.
func (pa *PrometheusAgent) stopping() bool { return pa.stopPending || prometheus.Exited() }

// replaying reports an instance that cannot be stopped before its WAL replay
// ends.
func (pa *PrometheusAgent) replaying() bool { return !pa.stopPending && prometheus.Replaying() }

func (pa *PrometheusAgent) Stop() error {
	if prometheus.Exited() {
		// Never started, or already exited: nothing to stop or report.
		err := prometheus.Stop()
		pa.stopPending = err != nil
		return err
	}
	if err := prometheus.Stop(); err != nil {
		pa.stopPending = true
		return err
	}
	logx.Info("prometheus scraping stopped!")
	return nil
}
