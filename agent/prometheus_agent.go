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
	if coreconfig.Config == nil ||
		coreconfig.Config.Prometheus == nil ||
		!coreconfig.Config.Prometheus.Enable {
		log.Println("I! prometheus scraping disabled!")
		return nil
	}
	if err := coreconfig.CheckModuleSupport(coreconfig.ModuleAgentPrometheus, "IPv6 and non-environment IPv4 policies"); err != nil {
		log.Println("E! prometheus scraping not started:", err)
		return nil
	}
	return &PrometheusAgent{}
}

func (pa *PrometheusAgent) Start() error {
	go prometheus.Start()
	log.Println("I! prometheus scraping started!")
	return nil
}

func (pa *PrometheusAgent) Stop() error {
	prometheus.Stop()
	log.Println("I! prometheus scraping stopped!")
	return nil
}
