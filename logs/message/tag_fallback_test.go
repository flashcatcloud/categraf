//go:build !no_logs

package message

import (
	"strings"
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

func TestOriginRenameUsesCapturedTags(t *testing.T) {
	source := logsconfig.NewLogSource("app", &logsconfig.LogsConfig{Tags: []string{"item:value"}})
	origin := NewOrigin(source)
	origin.SetTags([]string{"filename:app.log"})
	source.SetGlobalTags([]string{"env:next"})
	origin.RenameTagKeys(strings.ToUpper)
	if got := origin.RuntimeTags(); len(got) != 1 || got[0] != "FILENAME:app.log" {
		t.Fatalf("runtime tags changed with the shared source: %v", got)
	}
}

func TestOriginRenameCollisionsRespectLayersAndOriginalKeys(t *testing.T) {
	for _, tags := range [][]string{
		{"z_env:second", "a_env:first", "id:original", "a_id:other"},
		{"a_id:other", "id:original", "a_env:first", "z_env:second"},
	} {
		src := logsconfig.NewLogSource("app", &logsconfig.LogsConfig{Tags: tags})
		src.SetGlobalTags([]string{"env:global"})
		origin := NewOrigin(src)
		origin.SetTags([]string{"env:runtime"})
		origin.RenameTagKeys(func(key string) string {
			return strings.TrimPrefix(strings.TrimPrefix(key, "a_"), "z_")
		})
		if got := origin.TagsToJsonString(); got != `{"env":"first","id":"original"}` {
			t.Fatalf("unstable tag collision output: %s", got)
		}
	}
}
