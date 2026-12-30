//go:build !no_logs

package pipeline

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// TopicSet is nil for a legacy entry with no topic restrictions.
type TopicSet map[string]bool

// ParseTopics is independent of step compilation. A broken fragment must
// not prevent a reload from revoking destinations in the previous snapshot.
func ParseTopics(spec Spec) (TopicSet, error) {
	for k := range spec {
		if strings.EqualFold(k, "allowed_topics") && k != "allowed_topics" {
			return nil, errors.New("invalid allowed_topics key")
		}
	}
	raw, ok := spec["allowed_topics"]
	if !ok {
		return nil, nil
	}
	data, err := json.Marshal(raw)
	var names []string
	if err != nil || json.Unmarshal(data, &names) != nil || len(names) == 0 {
		return nil, errors.New("allowed_topics requires a non-empty string list")
	}
	set := make(TopicSet, len(names))
	for _, name := range names {
		if name == "" || strings.TrimSpace(name) != name {
			return nil, errors.New("invalid allowed_topics entry")
		}
		set[name] = true
	}
	return set, nil
}

// An empty static topic selects the trusted cluster default.
func (p *Pipeline) AllowsTopic(topic string) bool {
	return topic == "" || p.allowed == nil || p.allowed[topic]
}

// CanReuse checks what the old entry can actually send, not every unused
// permission in its old allowlist. Removing an existing list fails closed.
func (p *Pipeline) CanReuse(next TopicSet, static string) bool {
	if next == nil {
		return p.allowed == nil
	}
	if static != "" && !next[static] || p.dlqTopic != "" && !next[p.dlqTopic] {
		return false
	}
	for _, topic := range p.routeTopics {
		if !next[topic] {
			return false
		}
	}
	return true
}

type routeRule struct {
	When  json.RawMessage
	Topic string
}

func (p *Pipeline) route(rules []routeRule) (func(*event) string, error) {
	if len(rules) == 0 || p.routeTopics != nil {
		return nil, errors.New("only one route with non-empty rules is allowed")
	}
	tests := make([]predicate, len(rules))
	for i, rule := range rules {
		if !p.allowed[rule.Topic] {
			return nil, fmt.Errorf("route rule[%d] topic is not in allowed_topics", i)
		}
		test, err := condition(rule.When, p.Sensitive, 0)
		if err != nil {
			return nil, fmt.Errorf("route rule[%d]: %w", i, err)
		}
		tests[i] = test
		p.routeTopics = append(p.routeTopics, rule.Topic)
	}
	return func(e *event) string {
		for i, test := range tests {
			if test(e) {
				e.targetTopic = p.routeTopics[i]
				break
			}
		}
		return ""
	}, nil
}

func (p *Pipeline) HasRoute() bool   { return len(p.routeTopics) > 0 }
func (r Result) TargetTopic() string { return r.targetTopic }

type deadLetter struct {
	Enable  *bool
	Topic   string
	Mode    string
	Include []string `json:"include_errors"`
}

func (p *Pipeline) configureDLQ(raw json.RawMessage) error {
	if raw == nil {
		return nil
	}
	var cfg deadLetter
	if err := strict(raw, &cfg); err != nil {
		return fmt.Errorf("dead_letter: %w", err)
	}
	if cfg.Enable == nil {
		return errors.New("dead_letter requires enable")
	}
	var opts map[string]json.RawMessage
	if err := json.Unmarshal(raw, &opts); err != nil {
		return err
	}
	for k, v := range opts {
		if !slices.Contains([]string{"enable", "topic", "mode", "include_errors"}, k) || string(v) == "null" {
			return fmt.Errorf("invalid dead_letter option %q", k)
		}
	}
	if opts["mode"] != nil && cfg.Mode != "metadata_only" {
		return errors.New("dead_letter only supports metadata_only")
	}
	if (*cfg.Enable || opts["topic"] != nil) && !p.allowed[cfg.Topic] {
		return errors.New("dead_letter topic is not in allowed_topics")
	}
	if cfg.Include == nil {
		cfg.Include = []string{"parse_error", "convert_error", "limit_exceeded"}
	}
	if len(cfg.Include) == 0 {
		return errors.New("empty dead_letter include_errors")
	}
	for _, kind := range cfg.Include {
		switch kind {
		case "parse_error", "convert_error", "limit_exceeded", "missing_safe_body":
		default:
			return fmt.Errorf("invalid dead_letter error %q", kind)
		}
	}
	if *cfg.Enable {
		p.dlqTopic, p.dlqErrors = cfg.Topic, cfg.Include
	}
	return nil
}

func (p *Pipeline) DeadLetterTopic(reason string) string {
	if slices.Contains(p.dlqErrors, reason) {
		return p.dlqTopic
	}
	return ""
}
