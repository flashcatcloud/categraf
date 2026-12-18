//go:build no_prometheus

package agent

const prometheusBuilt = false

type PrometheusAgent struct {
}

func NewPrometheusAgent() AgentModule {
	return nil
}

func (pa *PrometheusAgent) Start() error {
	return nil
}

func (pa *PrometheusAgent) Stop() error {
	return nil
}
