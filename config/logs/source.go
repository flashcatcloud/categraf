//go:build !no_logs

// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package logs

import (
	"expvar"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"flashcat.cloud/categraf/logs/processor/pipeline"
)

// SourceType used for log line parsing logic.
// TODO: remove this logic.
type SourceType string

const (
	// DockerSourceType docker source type
	DockerSourceType SourceType = "docker"
	// KubernetesSourceType kubernetes source type
	KubernetesSourceType SourceType = "kubernetes"
)

// LogSource holds a reference to an integration name and a log configuration, and allows to track errors and
// successful operations on it. Both name and configuration are static for now and determined at creation time.
// Changing the status is designed to be thread safe.
type LogSource struct {
	// Put expvar Int first because it's modified with sync/atomic, so it needs to
	// be 64-bit aligned on 32-bit systems. See https://golang.org/pkg/sync/atomic/#pkg-note-BUG
	BytesRead expvar.Int

	Pipeline *pipeline.Pipeline
	Samples  pipeline.SampleState
	Name     string
	Config   *LogsConfig
	Status   *LogStatus
	inputs   map[string]bool
	lock     *sync.Mutex
	Messages *Messages
	// sourceType is the type of the source that we are tailing whereas Config.Type is the type of the tailer
	// that reads log lines for this source. E.g, a sourceType == containerd and Config.Type == file means that
	// the agent is tailing a file to read logs of a containerd container
	sourceType SourceType
	retired    atomic.Bool
	info       map[string]InfoProvider
	// In the case that the source is overridden, keep a reference to the parent for bubbling up information about the child
	ParentSource *LogSource
	// LatencyStats tracks internal stats on the time spent by messages from this source in a processing pipeline, i.e.
	// the duration between when a message is decoded by the tailer/listener/decoder and when the message is handled by a sender
	LatencyStats *StatsTracker
	// Determine if it is a containerd CRI environment, if yes , containerdFlg is Y
	containerdFlg string
	globalTags    []string
	mdcFilter     MDCFilter
}

// NewLogSource creates a new log source.
func NewLogSource(name string, config *LogsConfig) *LogSource {
	source := &LogSource{
		Name:         name,
		Config:       config,
		Status:       NewLogStatus(),
		inputs:       make(map[string]bool),
		lock:         &sync.Mutex{},
		Messages:     NewMessages(),
		BytesRead:    expvar.Int{},
		info:         make(map[string]InfoProvider),
		LatencyStats: NewStatsTracker(time.Hour*24, time.Hour),
	}
	if config != nil {
		source.mdcFilter = NewMDCFilter(config.MDCAllowKeys, config.MDCDenyKeys)
	}
	return source
}

// MDCFilter is an immutable selection of allowed and denied MDC keys.
type MDCFilter struct {
	allow, deny map[string]struct{}
}

// NewMDCFilter normalizes the lists once per source.
func NewMDCFilter(allow, deny []string) MDCFilter {
	return MDCFilter{allow: mdcKeySet(allow), deny: mdcKeySet(deny)}
}

func mdcKeySet(keys []string) map[string]struct{} {
	if len(keys) == 0 {
		return nil
	}
	set := make(map[string]struct{}, len(keys))
	for _, key := range keys {
		if key = strings.TrimSpace(key); key != "" {
			set[key] = struct{}{}
		}
	}
	return set
}

// AllowsMDCKey checks an original MDC key before output aliases are applied.
func (s *LogSource) AllowsMDCKey(key string) bool {
	return s.mdcFilter.Allows(key)
}

// Allows gives the deny list priority over the allow list.
func (f MDCFilter) Allows(key string) bool {
	_, allowed := f.allow[key]
	_, denied := f.deny[key]
	return !denied && (len(f.allow) == 0 || allowed)
}

// SetGlobalTags sets global [logs].tags captured once at source creation.
func (s *LogSource) SetGlobalTags(tags []string) {
	s.globalTags = append([]string(nil), tags...)
}

// GlobalTags returns the global [logs].tags associated with this source.
func (s *LogSource) GlobalTags() []string {
	return s.globalTags
}

// RetirePod prevents tailers from using a removed pod configuration. Messages
// already handed to a processor retain their original configuration.
func (s *LogSource) RetirePod() {
	if s.GetSourceType() == KubernetesSourceType {
		s.retired.Store(true)
	}
}

func (s *LogSource) PodRetired() bool { return s.retired.Load() }

// AddInput registers an input as being handled by this source.
func (s *LogSource) AddInput(input string) {
	s.lock.Lock()
	s.inputs[input] = true
	s.lock.Unlock()
}

// RemoveInput removes an input from this source.
func (s *LogSource) RemoveInput(input string) {
	s.lock.Lock()
	delete(s.inputs, input)
	s.lock.Unlock()
}

// GetInputs returns the inputs handled by this source.
func (s *LogSource) GetInputs() []string {
	s.lock.Lock()
	defer s.lock.Unlock()
	inputs := make([]string, 0, len(s.inputs))
	for input := range s.inputs {
		inputs = append(inputs, input)
	}
	return inputs
}

// SetSourceType sets a format that give information on how the source lines should be parsed
func (s *LogSource) SetSourceType(sourceType SourceType) {
	s.lock.Lock()
	s.sourceType = sourceType
	s.lock.Unlock()
}

// GetSourceType returns the sourceType used by this source
func (s *LogSource) GetSourceType() SourceType {
	s.lock.Lock()
	defer s.lock.Unlock()
	return s.sourceType
}

// SetcontainerdFlg sets a format that give information on Determine if it is a containerd CRI environment, if yes , containerdFlg is Y
func (s *LogSource) SetcontainerdFlg(containerdFlg string) {
	s.lock.Lock()
	s.containerdFlg = containerdFlg
	s.lock.Unlock()
}

// GetcontainerdFlg returns the containerdFlg used by this source
func (s *LogSource) GetcontainerdFlg() string {
	s.lock.Lock()
	defer s.lock.Unlock()
	return s.containerdFlg
}

// RegisterInfo registers some info to display on the status page
func (s *LogSource) RegisterInfo(i InfoProvider) {
	s.lock.Lock()
	defer s.lock.Unlock()
	s.info[i.InfoKey()] = i
}

// GetInfo gets an InfoProvider instance by the key
func (s *LogSource) GetInfo(key string) InfoProvider {
	s.lock.Lock()
	defer s.lock.Unlock()
	return s.info[key]
}

// GetInfoStatus returns a primitive representation of the info for the status page
func (s *LogSource) GetInfoStatus() map[string][]string {
	s.lock.Lock()
	defer s.lock.Unlock()
	info := make(map[string][]string)

	for _, v := range s.info {
		if len(v.Info()) == 0 {
			continue
		}
		info[v.InfoKey()] = v.Info()
	}
	return info
}
