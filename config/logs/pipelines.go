//go:build !no_logs

package logs

import (
	"fmt"
	"path/filepath"
	"strings"

	"flashcat.cloud/categraf/logs/processor/pipeline"
)

func (c *LogsConfig) StableID() string {
	if c.Name != "" {
		return c.Name
	}
	return c.Type + ":" + filepath.Clean(c.Path)
}

func (c *LogsConfig) inline() bool {
	return c.Processors != nil || c.Sensitive != nil || c.Export != nil || c.MaxDepth != 0 || c.MaxFields != 0 || c.MaxOutputBytes != 0
}

func (c *LogsConfig) HasProcessors() bool {
	return c.Pipeline != "" || c.inline() || c.InvalidProcessorKey != ""
}

type Pipelines struct {
	transport string
	limit     int
	chains    map[string]*pipeline.Pipeline
	Errors    map[string]error
}

func NewPipelines(specs map[string]pipeline.Spec, transport string, proto bool, limit int) *Pipelines {
	if proto {
		transport = "proto"
	}
	r := &Pipelines{transport: transport, limit: limit, chains: make(map[string]*pipeline.Pipeline), Errors: make(map[string]error)}
	for name, s := range specs {
		p, err := pipeline.Compile(s, limit)
		if strings.TrimSpace(name) == "" {
			err = fmt.Errorf("empty pipeline name")
		}
		if err != nil {
			r.Errors[name] = fmt.Errorf("pipeline.%s: %w", name, err)
			continue
		}
		r.chains[name] = p
	}
	return r
}

func (r *Pipelines) Bind(c *LogsConfig) (*pipeline.Pipeline, error) {
	if !c.HasProcessors() {
		return nil, nil
	}
	if c.InvalidProcessorKey != "" {
		return nil, fmt.Errorf("invalid or unknown processor key %q", c.InvalidProcessorKey)
	}
	if c.Type != FileType || r == nil || r.transport != "http" && r.transport != "kafka" {
		return nil, fmt.Errorf("processors require a file source and HTTP/Kafka JSON output")
	}
	if c.LogFormat != "" {
		return nil, fmt.Errorf("log_format conflicts with pipeline or processors")
	}
	if c.Pipeline != "" {
		if c.inline() {
			return nil, fmt.Errorf("pipeline conflicts with inline options")
		}
		if err := r.Errors[c.Pipeline]; err != nil {
			return nil, err
		}
		p := r.chains[c.Pipeline]
		if p == nil {
			return nil, fmt.Errorf("pipeline.%s not found", c.Pipeline)
		}
		return p.WithRaw(c.KeepRawContent)
	}
	s := pipeline.Spec{"processors": c.Processors, "max_depth": c.MaxDepth, "max_fields": c.MaxFields, "max_output_bytes": c.MaxOutputBytes}
	if c.Sensitive != nil {
		s["sensitive"] = *c.Sensitive
	}
	if c.Export != nil {
		s["export"] = c.Export
	}
	if c.KeepRawContent != nil {
		s["keep_raw_content"] = *c.KeepRawContent
	}
	return pipeline.Compile(s, r.limit)
}

// Fallback is called only after Bind fails. Missing references and ambiguous
// changes in sensitivity must never revive a plaintext source.
func (r *Pipelines) Fallback(c *LogsConfig, old *LogSource) *LogSource {
	if old == nil || old.Pipeline == nil || c.Type != FileType || filepath.Clean(old.Config.Path) != filepath.Clean(c.Path) || r.limit > 0 && old.Pipeline.MaxBytes > r.limit {
		return nil
	}
	if c.Pipeline != "" && r.chains[c.Pipeline] == nil && r.Errors[c.Pipeline] == nil {
		return nil
	}
	if !old.Pipeline.Sensitive && (c.InvalidProcessorKey != "" || c.Sensitive != nil && *c.Sensitive || c.Pipeline != "" && (r.Errors[c.Pipeline] != nil || r.chains[c.Pipeline].Sensitive)) {
		return nil
	}
	snapshot := NewLogSource(old.Name, old.Config)
	snapshot.SetGlobalTags(old.GlobalTags())
	snapshot.Pipeline = old.Pipeline
	return snapshot
}
