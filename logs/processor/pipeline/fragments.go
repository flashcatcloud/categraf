//go:build !no_logs

package pipeline

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
)

const (
	maxFragmentDepth = 8
	maxSteps         = 64
)

// Only the builder sees the fragment registry. Each occurrence is compiled
// in the enclosing entry, with its own step index and sampling state slot.
type chainBuilder struct {
	pipeline  *Pipeline
	fragments map[string]Spec
	body      bool
}

func (b *chainBuilder) add(steps []json.RawMessage, stack []string, prefix string) error {
	for i, raw := range steps {
		var c stepConfig
		err := strict(raw, &c)
		path := fmt.Sprintf("step[%d](id=%s)", i, c.ID)
		if err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		if c.Type == "use" {
			if err := b.use(raw, c.Fragment, stack, prefix+path); err != nil {
				return fmt.Errorf("%s/use(%s)/%w", path, c.Fragment, err)
			}
			continue
		}
		if len(b.pipeline.steps) >= maxSteps {
			return fmt.Errorf("%s: more than %d expanded steps", path, maxSteps)
		}
		s, err := b.pipeline.compileStep(raw, c)
		if err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		if c.Type == "standard" && (c.Message != "" || c.Empty != nil && *c.Empty) {
			b.body = true
			s.bodyPolicy = true
		}
		s.path = prefix + path
		b.pipeline.steps = append(b.pipeline.steps, s)
	}
	return nil
}

func (b *chainBuilder) use(raw json.RawMessage, name string, stack []string, path string) error {
	var opts map[string]json.RawMessage
	if err := json.Unmarshal(raw, &opts); err != nil {
		return err
	}
	for k, v := range opts {
		if k != "type" && k != "id" && k != "fragment" || string(v) == "null" {
			return fmt.Errorf("invalid use option %q", k)
		}
	}
	if i := slices.Index(stack, name); i >= 0 {
		return fmt.Errorf("cycle: fragment.%s", strings.Join(append(stack[i:], name), " -> fragment."))
	}
	if len(stack) >= maxFragmentDepth {
		return fmt.Errorf("fragment depth exceeds %d", maxFragmentDepth)
	}
	spec := b.fragments[name]
	if strings.TrimSpace(name) == "" || spec == nil {
		return errors.New("unknown fragment")
	}
	for k := range spec {
		if k != "processors" && k != "sensitive" {
			return fmt.Errorf("invalid fragment option %q", k)
		}
	}
	if flag, set := spec["sensitive"]; set {
		sensitive, ok := flag.(bool)
		if !ok || sensitive && !b.pipeline.Sensitive {
			return errors.New("fragment sensitive must be boolean and cannot exceed entry sensitivity")
		}
	}
	data, err := json.Marshal(spec["processors"])
	if err != nil {
		return err
	}
	var steps []json.RawMessage
	if err := json.Unmarshal(data, &steps); err != nil || len(steps) == 0 {
		return errors.New("fragment requires non-empty processors")
	}
	return b.add(steps, append(stack, name), path+"/use("+name+")/")
}

// StepPath resolves a trace index to its definition, including nested uses.
func (p *Pipeline) StepPath(i int) string { return p.steps[i].path }
