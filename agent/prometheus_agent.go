//go:build !no_prometheus

package agent

import (
	"log"

	coreconfig "flashcat.cloud/categraf/config"
	"flashcat.cloud/categraf/prometheus"
)

type PrometheusAgent struct {
	stopPending bool
}

func NewPrometheusAgent() AgentModule {
	c := coreconfig.Config.Load()
	if c == nil || c.Prometheus == nil || !c.Prometheus.Enable {
		log.Println("I! prometheus scraping disabled!")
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

func (pa *PrometheusAgent) stopping() bool { return pa.stopPending || prometheus.Exited() }

func (pa *PrometheusAgent) Stop() error {
	if err := prometheus.Stop(); err != nil {
		pa.stopPending = true
		return err
	}
	log.Println("I! prometheus scraping stopped!")
	return nil
}
