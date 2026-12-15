//go:build !no_logs

package agent

import (
	"testing"

	coreconfig "flashcat.cloud/categraf/config"
	logsconfig "flashcat.cloud/categraf/config/logs"
)

func TestNewLogSourceSetsGlobalTags(t *testing.T) {
	old := coreconfig.Config
	t.Cleanup(func() { coreconfig.Config = old })
	coreconfig.Config = &coreconfig.ConfigType{}
	coreconfig.Config.Logs.Tags = []string{"env:pre"}

	src := newLogSource("test", &logsconfig.LogsConfig{Type: logsconfig.FileType, Path: "/tmp/a.log"})
	tags := src.GlobalTags()
	if len(tags) != 1 || tags[0] != "env:pre" {
		t.Fatalf("GlobalTags() = %v, want [env:pre]", tags)
	}
}

func TestNewLogSourceNilConfig(t *testing.T) {
	old := coreconfig.Config
	t.Cleanup(func() { coreconfig.Config = old })
	coreconfig.Config = nil

	src := newLogSource("test", &logsconfig.LogsConfig{Type: logsconfig.FileType, Path: "/tmp/a.log"})
	if tags := src.GlobalTags(); len(tags) != 0 {
		t.Fatalf("GlobalTags() = %v, want empty", tags)
	}
}
