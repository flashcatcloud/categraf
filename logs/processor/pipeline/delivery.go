//go:build !no_logs

package pipeline

import (
	"encoding/json"
	"errors"
	"slices"
)

// OutputPolicy is the credential-free view of a sender's ordered registry.
// The first entry is always main.
type OutputPolicy struct {
	Name   string
	Topics TopicSet
}

// WithDelivery is only called for named entries, after fragment expansion.
func (p *Pipeline) WithDelivery(raw any, outputs []OutputPolicy) (*Pipeline, error) {
	var rules map[string][]string
	b, err := json.Marshal(raw)
	if err != nil || json.Unmarshal(b, &rules) != nil || len(rules) == 0 || p.allowed == nil {
		return nil, errors.New("delivery requires a non-empty topic map and allowed_topics")
	}
	if len(outputs) == 0 || len(outputs) > 8 || outputs[0].Name != "main" {
		return nil, errors.New("delivery requires an async Kafka output registry")
	}
	table := make(map[string]uint8, len(rules))
	for topic, names := range rules {
		if !p.allowed[topic] || len(names) == 0 || len(names) > len(outputs) {
			return nil, errors.New("invalid delivery topic or output count")
		}
		var mask uint8
		for _, name := range names {
			i := slices.IndexFunc(outputs, func(o OutputPolicy) bool { return o.Name == name })
			if i < 0 || mask&(1<<i) != 0 || i != 0 && !outputs[i].Topics[topic] {
				return nil, errors.New("unknown, repeated or unauthorized delivery output")
			}
			mask |= 1 << i
		}
		table[topic] = mask
	}
	for _, topic := range p.routeTopics {
		if table[topic] == 0 || topic == p.dlqTopic {
			return nil, errors.New("route requires delivery separate from dead_letter")
		}
	}
	if p.dlqTopic != "" && len(rules[p.dlqTopic]) != 1 {
		return nil, errors.New("dead_letter requires exactly one delivery output")
	}
	bound := *p
	bound.delivery = table
	return &bound, nil
}

func (p *Pipeline) HasDelivery() bool { return p != nil && p.delivery != nil }

// WithDefaultTopic freezes the effective item or global topic per source.
func (p *Pipeline) WithDefaultTopic(topic string) (*Pipeline, error) {
	if p.delivery[topic] == 0 || topic == p.dlqTopic {
		return nil, errors.New("default topic requires delivery separate from dead_letter")
	}
	bound := *p
	bound.defaultTopic = topic
	return &bound, nil
}

// DeliveryMask consumes only the internal routing result, never wire data.
func (p *Pipeline) DeliveryMask(target string, dead bool) uint8 {
	if !p.HasDelivery() {
		return 0
	}
	if target == "" {
		target = p.defaultTopic
	}
	if dead != (target == p.dlqTopic) {
		return 0
	}
	return p.delivery[target]
}

// DeliveryTopics lists only reachable routes of a bound source. Removing
// a route must revoke old batches even if its table row still exists.
func (p *Pipeline) DeliveryTopics() (normal []string, dead string) {
	if !p.HasDelivery() || p.defaultTopic == "" {
		return nil, ""
	}
	return append([]string{p.defaultTopic}, p.routeTopics...), p.dlqTopic
}
