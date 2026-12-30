//go:build !no_logs

// Package spooling binds the private on-disk protocol to compiled Kafka
// routes. Compilation is pure and is shared with the offline preview.
package spooling

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"time"

	"flashcat.cloud/categraf/config"
	logsconfig "flashcat.cloud/categraf/config/logs"
	"flashcat.cloud/categraf/logs/internal/spool"
	"flashcat.cloud/categraf/logs/message"
)

type settings struct {
	Enable       bool              `json:"enable"`
	MaxBytes     int64             `json:"max_bytes"`
	BatchBytes   int               `json:"batch_bytes"`
	BatchRecords int               `json:"batch_records"`
	LingerMS     int               `json:"linger_ms"`
	Sources      map[string]string `json:"sources"`
	Targets      map[string]string `json:"targets"`
}

type route struct {
	source, topic string
	dead          bool
}
type binding struct {
	topic   string
	indexes []int
	targets []spool.ID
}

// Plan contains no credentials or live producer handles.
type Plan struct {
	Limit                                 int64
	BatchBytes, BatchRecords, RecordBytes int
	Linger                                time.Duration
	routes                                map[route]spool.ID
	bindings                              map[spool.ID]binding
}

var (
	token       = regexp.MustCompile("^[a-zA-Z0-9_][a-zA-Z0-9_.-]{0,127}$")
	domain      = regexp.MustCompile("^[a-zA-Z0-9_][a-zA-Z0-9_.-]{0,127}/[a-zA-Z0-9_][a-zA-Z0-9_.-]{0,127}$")
	errSettings = errors.New("logs.spool requires enable=true, valid capacity and batch limits, named sources and cluster/domain targets")
	errSource   = errors.New("logs.spool requires a unique named file source and policy version for every delivery binding")
)

func identity(fields ...string) spool.ID {
	// String arrays are unambiguous even for paths containing delimiters.
	data, _ := json.Marshal(fields)
	return sha256.Sum256(data)
}

func Compile(l config.Logs, chains *logsconfig.Pipelines) (*Plan, error) {
	if l.Spool == nil {
		return nil, nil
	}
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		return nil, errors.ErrUnsupported
	}
	if chains == nil || chains.Outputs == nil || chains.OutputError != nil || l.SendType != "kafka" || l.BatchConcurrence <= 0 {
		return nil, errors.New("logs.spool requires asynchronous Kafka delivery")
	}
	cfg := settings{BatchBytes: spool.MaxBatchBytes, BatchRecords: 256, LingerMS: 100}
	for k, v := range l.Spool {
		switch k {
		case "enable", "max_bytes", "batch_bytes", "batch_records", "linger_ms", "sources", "targets":
			if v == nil {
				return nil, errSettings
			}
		default:
			return nil, errSettings
		}
	}
	raw, err := json.Marshal(l.Spool)
	if err != nil || json.Unmarshal(raw, &cfg) != nil || !cfg.Enable || cfg.BatchBytes < 1 || cfg.BatchBytes > spool.MaxBatchBytes ||
		cfg.MaxBytes < int64(cfg.BatchBytes) || cfg.BatchRecords < 1 || cfg.BatchRecords > spool.MaxRecords ||
		cfg.LingerMS < 1 || cfg.LingerMS > 60000 || len(cfg.Sources) == 0 {
		return nil, errSettings
	}
	limit := l.BatchMaxContentSize
	if limit == 0 {
		limit = 1000000
	}
	p := &Plan{
		Limit: cfg.MaxBytes, BatchBytes: cfg.BatchBytes, BatchRecords: cfg.BatchRecords,
		RecordBytes: limit, Linger: time.Duration(cfg.LingerMS) * time.Millisecond,
		routes: make(map[route]spool.ID), bindings: make(map[spool.ID]binding),
	}
	names := chains.Outputs.Names(255)
	if len(names) != len(cfg.Targets) {
		return nil, errSettings
	}
	ids := make([]spool.ID, len(names))
	for i, name := range names {
		if !domain.MatchString(cfg.Targets[name]) {
			return nil, errSettings
		}
		// A broker address change is conservative: drain before migration.
		// Passwords, keys and their digests never participate in identity.
		addr, tls, sasl, user, auth := l.SendTo, l.SendWithTLS, l.SaslEnable, l.SaslUser, l.SaslAuthIdentity
		if i > 0 {
			o := chains.Outputs.Additional[i-1]
			addr, tls, sasl, user, auth = o.SendTo, o.SendWithTLS, o.SaslEnable, o.SaslUser, o.SaslAuthIdentity
		}
		ids[i] = identity("target-v1", name, cfg.Targets[name], addr, strconv.FormatBool(tls), strconv.FormatBool(sasl), user, auth)
	}
	seen := make(map[string]bool)
	for _, item := range l.Items {
		if item == nil {
			continue
		}
		version, listed := cfg.Sources[item.Name]
		chain, err := chains.Bind(item)
		if !listed && !chain.HasDelivery() {
			continue
		}
		if err != nil || !chain.HasDelivery() || !listed || !token.MatchString(item.Name) || !token.MatchString(version) || seen[item.Name] || item.Type != logsconfig.FileType || item.Path == "" {
			return nil, errSource
		}
		seen[item.Name] = true
		normal, dead := chain.DeliveryTopics()
		if len(normal) == 0 {
			return nil, errSource
		}
		topics := normal
		if dead != "" {
			topics = append(topics, dead)
		}
		for _, topic := range topics {
			mask := chain.DeliveryMask(topic, topic == dead)
			b := binding{topic: topic}
			fields := []string{"policy-v1", item.Name, filepath.Clean(item.Path), item.Pipeline, version,
				normal[0], topic, strconv.FormatBool(topic == dead), strconv.FormatBool(chain.Sensitive)}
			for i, id := range ids {
				if mask&(1<<i) != 0 {
					b.indexes = append(b.indexes, i)
					b.targets = append(b.targets, id)
					fields = append(fields, hex.EncodeToString(id[:]))
				}
			}
			if len(b.targets) == 0 || limit <= 0 || limit > cfg.BatchBytes-spool.HeaderSize(len(b.targets))-4 {
				return nil, errSettings
			}
			policy := identity(fields...)
			p.bindings[policy] = b
			p.routes[route{item.Name, topic, topic == dead}] = policy
			if topic == normal[0] {
				p.routes[route{source: item.Name}] = policy
			}
		}
	}
	if len(seen) != len(cfg.Sources) {
		return nil, errSource
	}
	return p, nil
}

func (p *Plan) Select(m *message.Message) (spool.ID, []spool.ID) {
	if m.Origin == nil || m.Origin.LogSource == nil || m.Origin.LogSource.Config == nil {
		return spool.ID{}, nil
	}
	id := p.routes[route{m.Origin.LogSource.Config.Name, m.TargetTopic, m.DLQ != nil}]
	return id, p.bindings[id].targets
}

func (p *Plan) Allows(policy spool.ID, targets []spool.ID) bool {
	b, ok := p.bindings[policy]
	return ok && slices.Equal(b.targets, targets)
}

// Resolve returns the current registry position only for a still-authorized
// target within that exact policy. The persisted bit is never a live index.
func (p *Plan) Resolve(policy, target spool.ID) (int, string, bool) {
	b := p.bindings[policy]
	i := slices.Index(b.targets, target)
	if i < 0 {
		return 0, "", false
	}
	return b.indexes[i], b.topic, true
}
