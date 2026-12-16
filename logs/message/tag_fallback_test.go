//go:build !no_logs

package message

import (
	"testing"

	logsconfig "flashcat.cloud/categraf/config/logs"
)

func TestOriginSourceAndServiceFallback(t *testing.T) {
	source := logsconfig.NewLogSource("test", &logsconfig.LogsConfig{
		Tags: []string{"source:item-source", "service:item-service"},
	})
	source.SetGlobalTags([]string{"source:global-source", "service:global-service"})
	origin := NewOrigin(source)
	if origin.Source() != "item-source" || origin.Service() != "item-service" {
		t.Fatalf("want item tags, got %q / %q", origin.Source(), origin.Service())
	}

	source = logsconfig.NewLogSource("file", &logsconfig.LogsConfig{})
	source.SetGlobalTags([]string{"source=global-source", "service:global-service"})
	origin = NewOrigin(source)
	origin.SetTags([]string{"source:runtime-tag"})
	if origin.Source() != "runtime-tag" || origin.Service() != "global-service" {
		t.Fatalf("want runtime and global tags, got %q / %q", origin.Source(), origin.Service())
	}

	origin = NewOrigin(logsconfig.NewLogSource("journal", &logsconfig.LogsConfig{}))
	origin.SetSource("runtime-source")
	origin.SetService("runtime-service")
	if origin.Source() != "runtime-source" || origin.Service() != "runtime-service" {
		t.Fatalf("want runtime defaults, got %q / %q", origin.Source(), origin.Service())
	}
}
