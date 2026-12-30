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
			switch k {
			case "pipeline", "pipelines", "processors", "sensitive", "export", "allowed_topics", "dead_letter":
				if key != k || v == nil || k == "pipeline" && strings.TrimSpace(item.Pipeline) == "" ||
					k == "pipelines" && len(item.Pipelines) == 0 {
					item.InvalidProcessorKey = key
				}
			}
			if known[k] {
				continue
			}
			if item.HasProcessors() || resemblesProcessorKey(k) {
				item.InvalidProcessorKey = key
			}
		}
	}
	return nil
}

// Catch a single insertion, deletion, replacement or transposition even when
// the misspelled option is the only processor key on a legacy source.
func resemblesProcessorKey(key string) bool {
	for _, option := range []string{"pipeline", "pipelines", "fragments", "delivery", "outputs", "spool", "allowed_topics", "dead_letter", "processors", "sensitive", "max_depth", "max_fields", "max_output_bytes", "export"} {
		a, b := key, option
		if len(a) > len(b) {
			a, b = b, a
		}
		if len(b)-len(a) > 1 {
			continue
		}
		for len(a) > 0 && a[0] == b[0] {
			a, b = a[1:], b[1:]
		}
		switch {
		case len(a) == 0:
			return true
		case len(a) < len(b):
			if a == b[1:] {
				return true
			}
		case a[1:] == b[1:]:
			return true
		case len(a) > 1 && a[0] == b[1] && a[1] == b[0] && a[2:] == b[2:]:
			return true
		}
	}
	return false
}
