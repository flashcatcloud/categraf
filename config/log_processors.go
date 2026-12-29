//go:build !no_logs

package config

import (
	"fmt"
	"reflect"
	"strings"

	logsconfig "flashcat.cloud/categraf/config/logs"
)

// InspectConfigKeys retains source-local errors for fields which the legacy
// configuration decoder otherwise silently ignores.
func (c *ConfigType) InspectConfigKeys(decode func(any) error) error {
	for name, s := range c.Logs.Pipelines {
		for _, key := range []string{"sensitive", "keep_raw_content"} {
			if v, set := s[key]; set {
				if _, ok := v.(bool); !ok {
					return fmt.Errorf("pipeline.%s.%s requires a boolean", name, key)
				}
			}
		}
	}
	if len(c.Logs.Items) == 0 {
		return nil
	}
	var raw struct {
		Logs struct{ Items []map[string]any }
	}
	if err := decode(&raw); err != nil {
		return err
	}
	if len(raw.Logs.Items) != len(c.Logs.Items) {
		return fmt.Errorf("inconsistent logs.items count")
	}
	known := map[string]bool{}
	for _, f := range reflect.VisibleFields(reflect.TypeOf(logsconfig.LogsConfig{})) {
		name := f.Tag.Get("toml")
		if name == "" {
			name = strings.ToLower(f.Name)
		}
		known[name] = true
	}
	for i, keys := range raw.Logs.Items {
		item := c.Logs.Items[i]
		if item == nil {
			continue
		}
		for key, v := range keys {
			k := strings.ToLower(key)
			if k == "pipeline" && strings.TrimSpace(item.Pipeline) == "" || (k == "processors" || k == "sensitive" || k == "export") && v == nil {
				item.InvalidProcessorKey = key
			}
			if known[k] {
				continue
			}
			if item.HasProcessors() || strings.HasPrefix(k, "sens") || strings.HasPrefix(k, "pip") || strings.HasPrefix(k, "proc") || strings.HasPrefix(k, "exp") || strings.HasPrefix(k, "max_") {
				item.InvalidProcessorKey = key
			}
		}
	}
	return nil
}
