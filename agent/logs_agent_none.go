//go:build no_logs

package agent

import "flashcat.cloud/categraf/config"

const logsBuilt = false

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

func (*LogsAgent) connect() error      { return nil }
func (*LogsAgent) discard()            {}
func (*LogsAgent) retryDelivery() bool { return false }
func (*LogsAgent) stopping() bool      { return false }

func validateSpoolTransition(*config.ConfigType, *config.ConfigType) error { return nil }
func validateLogs(*config.ConfigType) error                                { return nil }
func (*LogsAgent) prepareReload(*LogsAgent)                                {}

func (*LogsAgent) resumeAfterStop(*Agent) {}
