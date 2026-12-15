//go:build !no_prometheus

package agent

import (
	"log"

	coreconfig "flashcat.cloud/categraf/config"
	"flashcat.cloud/categraf/prometheus"
)

type PrometheusAgent struct {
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
	if err := prometheus.Start(); err != nil {
		return err
	}
	log.Println("I! prometheus scraping started!")
	return nil
}

func (pa *PrometheusAgent) Stop() error {
	prometheus.Stop()
	log.Println("I! prometheus scraping stopped!")
	return nil
}
