//go:build no_logs

package agent

import "flashcat.cloud/categraf/config"

type LogsAgent struct {
}

func NewLogsAgent() AgentModule {
	return nil
}

func (la *LogsAgent) Start() error {
	return nil
}

func (la *LogsAgent) Stop() error {
	return nil
}

func validateLogs(*config.ConfigType) error { return nil }
func (*LogsAgent) prepareReload(*LogsAgent) {}
