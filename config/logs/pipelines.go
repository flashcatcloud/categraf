//go:build !no_logs

package logs

import (
	"fmt"
	"maps"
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
	return c.AllowedTopics != nil || c.DeadLetter != nil || c.Pipelines != nil || c.Processors != nil || c.Sensitive != nil || c.Export != nil || c.MaxDepth != 0 || c.MaxFields != 0 || c.MaxOutputBytes != 0
}

func (c *LogsConfig) HasProcessors() bool {
	return c.Pipeline != "" || c.inline() || c.InvalidProcessorKey != ""
}

type Pipelines struct {
	Outputs     *OutputRegistry
	OutputError error
	transport   string
	limit       int
	chains      map[string]*pipeline.Pipeline
	fragments   map[string]pipeline.Spec
	specs       map[string]pipeline.Spec
	Errors      map[string]error
}

func NewPipelines(specs map[string]pipeline.Spec, transport string, proto bool, limit int) *Pipelines {
	return NewPipelinesWithFragments(specs, nil, transport, proto, limit)
}

func NewPipelinesWithFragments(specs, fragments map[string]pipeline.Spec, transport string, proto bool, limit int) *Pipelines {
	return NewDeliveryPipelines(specs, fragments, transport, proto, limit, nil, nil)
}

func NewDeliveryPipelines(specs, fragments map[string]pipeline.Spec, transport string, proto bool, limit int, outputs *OutputRegistry, outputErr error) *Pipelines {
	if proto {
		transport = "proto"
	}
	r := &Pipelines{specs: specs, fragments: fragments, transport: transport, limit: limit, chains: make(map[string]*pipeline.Pipeline), Errors: make(map[string]error)}
	r.Outputs, r.OutputError = outputs, outputErr
	for name, s := range specs {
		delivery, enabled := s["delivery"]
		if enabled {
			s = maps.Clone(s)
			delete(s, "delivery")
		}
		p, err := pipeline.CompileWithFragments(s, fragments, limit)
		if enabled && err == nil {
			if outputs == nil || outputErr != nil || transport != "kafka" {
				err = fmt.Errorf("delivery requires valid async Kafka outputs")
			} else {
				p, err = p.WithDelivery(delivery, outputs.policies)
			}
		}
		if _, exists := fragments[name]; exists {
			err = fmt.Errorf("pipeline and fragment cannot share a name")
		}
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
	p, err := r.bind(c)
	if err == nil && p != nil && !p.AllowsTopic(c.Topic) {
		return nil, fmt.Errorf("item.topic is not in allowed_topics")
	}
	if err == nil && p.HasDelivery() {
		topic := c.Topic
		if topic == "" {
			topic = r.Outputs.defaultTopic
		}
		return p.WithDefaultTopic(topic)
	}
	return p, err
}

func (r *Pipelines) bind(c *LogsConfig) (*pipeline.Pipeline, error) {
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
		if _, exists := r.fragments[c.Pipeline]; exists {
			return nil, fmt.Errorf("fragment.%s cannot be bound as a pipeline", c.Pipeline)
		}
		p := r.chains[c.Pipeline]
		if p == nil {
			return nil, fmt.Errorf("pipeline.%s not found", c.Pipeline)
		}
		return p.WithRaw(c.KeepRawContent)
	}
	s := pipeline.Spec{"processors": c.Processors, "max_depth": c.MaxDepth, "max_fields": c.MaxFields, "max_output_bytes": c.MaxOutputBytes}
	if c.Pipelines != nil {
		if len(c.Pipelines) == 0 || c.Processors != nil {
			return nil, fmt.Errorf("pipelines requires a non-empty list and conflicts with processors")
		}
		steps := make([]pipeline.Spec, len(c.Pipelines))
		for i, name := range c.Pipelines {
			steps[i] = pipeline.Spec{"type": "use", "fragment": name}
		}
		s["processors"] = steps
	}
	if c.AllowedTopics != nil {
		s["allowed_topics"] = c.AllowedTopics
	}
	if c.DeadLetter != nil {
		s["dead_letter"] = c.DeadLetter
	}
	if c.Sensitive != nil {
		s["sensitive"] = *c.Sensitive
	}
	if c.Export != nil {
		s["export"] = c.Export
	}
	if c.KeepRawContent != nil {
		s["keep_raw_content"] = *c.KeepRawContent
	}
	return pipeline.CompileWithFragments(s, r.fragments, r.limit)
}

// Fallback is called only after Bind fails. Missing references and ambiguous
// changes in sensitivity must never revive a plaintext source.
func (r *Pipelines) Fallback(c *LogsConfig, old *LogSource) *LogSource {
	if old == nil || old.Pipeline == nil || c.Type != FileType || filepath.Clean(old.Config.Path) != filepath.Clean(c.Path) || r.limit > 0 && old.Pipeline.MaxBytes > r.limit {
		return nil
	}
	if old.Pipeline.HasDelivery() {
		return nil
	}
	for key := range r.specs[c.Pipeline] {
		if strings.EqualFold(key, "delivery") {
			return nil
		}
	}
	if c.Pipeline != "" && r.chains[c.Pipeline] == nil && r.Errors[c.Pipeline] == nil {
		return nil
	}
	// Parse the new entry policy even if a referenced fragment failed.
	if r.transport != "http" && r.transport != "kafka" || c.InvalidProcessorKey != "" {
		return nil
	}
	spec := pipeline.Spec{}
	if c.Pipeline != "" {
		if c.inline() {
			return nil
		}
		spec = r.specs[c.Pipeline]
	} else if c.AllowedTopics != nil {
		spec["allowed_topics"] = c.AllowedTopics
	}
	next, err := pipeline.ParseTopics(spec)
	if err != nil || !old.Pipeline.CanReuse(next, old.Config.Topic) {
		return nil
	}
	// A failed composition may hide a newly sensitive dependency. Never
	// resume plaintext when the expanded policy could not be verified.
	if !old.Pipeline.Sensitive {
		if c.Pipelines != nil {
			return nil
		}
		for _, step := range c.Processors {
			if step["type"] == "use" {
				return nil
			}
		}
	}
	if !old.Pipeline.Sensitive && (c.Sensitive != nil && *c.Sensitive || c.Pipeline != "" && (r.Errors[c.Pipeline] != nil || r.chains[c.Pipeline].Sensitive)) {
		return nil
	}
	snapshot := NewLogSource(old.Name, old.Config)
	snapshot.SetGlobalTags(old.GlobalTags())
	snapshot.Pipeline = old.Pipeline
	return snapshot
}
