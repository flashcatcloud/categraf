//go:build !no_logs

// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package message

import (
	"encoding/json"
	"fmt"
	"log"
	"strings"

	logsconfig "flashcat.cloud/categraf/config/logs"
)

// Origin represents the Origin of a message
type Origin struct {
	Identifier               string
	LogSource                *logsconfig.LogSource
	Offset                   string
	service                  string
	source                   string
	runtimeStart, runtimeEnd int
	mergedTags               []string
}

// NewOrigin returns a new Origin
func NewOrigin(source *logsconfig.LogSource) *Origin {
	o := &Origin{
		LogSource: source,
	}
	o.SetTags(nil)
	return o
}

// Tags returns the tags of the origin.
func (o *Origin) Tags() []string {
	return o.tagsToStringArray()
}

// TagsPayload returns the raw tag payload of the origin.
func (o *Origin) TagsPayload() []byte {
	var tagsPayload []byte

	source := o.Source()
	if source != "" {
		tagsPayload = append(tagsPayload, []byte("[fc fcsource=\""+source+"\"]")...)
	}
	sourceCategory := o.LogSource.Config.SourceCategory
	if sourceCategory != "" {
		tagsPayload = append(tagsPayload, []byte("[fc fcsourcecategory=\""+sourceCategory+"\"]")...)
	}

	tags := o.mergedTags

	if len(tags) > 0 {
		tagsPayload = append(tagsPayload, []byte("[fc fctags=\""+strings.Join(tags, ",")+"\"]")...)
	}
	if len(tagsPayload) == 0 {
		tagsPayload = []byte{}
	}
	return tagsPayload
}

func (o *Origin) TagsToJsonString() string {
	tagsMap := make(map[string]string)
	for _, tag := range o.mergedTags {
		key, value, ok := splitTag(tag)
		if !ok {
			continue
		}
		tagsMap[key] = value
	}

	ret := ""
	if len(tagsMap) != 0 {
		data, err := json.Marshal(tagsMap)
		if err != nil {
			log.Println("marshal tags error:", err)
			return ret
		}
		ret = string(data)
	}
	return ret
}

// TagsToString encodes tags to a single string, in a comma separated format
func (o *Origin) TagsToString() string {
	tags := o.tagsToStringArray()

	if tags == nil {
		return ""
	}

	return strings.Join(tags, ",")
}

func (o *Origin) tagsToStringArray() []string {
	tags := append([]string(nil), o.mergedTags...)

	sourceCategory := o.LogSource.Config.SourceCategory
	if sourceCategory != "" {
		tags = append(tags, "sourcecategory"+":"+sourceCategory)
	}

	return tags
}

func tagKey(tag string) (string, int) {
	idx := strings.IndexAny(tag, "=:")
	if idx <= 0 {
		return "", -1
	}
	return strings.TrimSpace(tag[:idx]), idx
}

func splitTag(tag string) (string, string, bool) {
	key, idx := tagKey(tag)
	if key == "" {
		return "", "", false
	}
	return key, strings.TrimSpace(tag[idx+1:]), true
}

// SetTags captures all three tag layers for this message.
func (o *Origin) SetTags(runtime []string) {
	var global, item []string
	if o.LogSource != nil {
		global = o.LogSource.GlobalTags()
		if o.LogSource.Config != nil {
			item = o.LogSource.Config.Tags
		}
	}
	o.runtimeStart = len(global)
	o.runtimeEnd = len(global) + len(runtime)
	o.mergedTags = append(o.mergedTags[:0], global...)
	o.mergedTags = append(o.mergedTags, runtime...)
	o.mergedTags = append(o.mergedTags, item...)
}

// RuntimeTags returns a copy of runtime tags.
func (o *Origin) RuntimeTags() []string {
	return append([]string(nil), o.mergedTags[o.runtimeStart:o.runtimeEnd]...)
}

// RenameTagKeys applies a per-message transformation without modifying shared
// global or item tags. The merged slice retains its original priority order.
func (o *Origin) RenameTagKeys(rename func(string) string) {
	tags := o.mergedTags
	runtime := tags[o.runtimeStart:o.runtimeEnd]
	item := tags[o.runtimeEnd:]
	out := appendRenamedTags(tags[:0], tags[:o.runtimeStart], rename)
	o.runtimeStart = len(out)
	out = appendRenamedTags(out, runtime, rename)
	o.runtimeEnd = len(out)
	o.mergedTags = appendRenamedTags(out, item, rename)
}

// Resolve collisions independently in each layer. An unchanged key wins,
// then the lexically first alias. Repeated identical keys retain the last value.
func appendRenamedTags(out, tags []string, rename func(string) string) []string {
	type winner struct {
		key   string
		index int
	}
	seen := make(map[string]winner, len(tags))
	for _, tag := range tags {
		key, idx := tagKey(tag)
		if key == "" {
			out = append(out, tag)
			continue
		}
		target := rename(key)
		if target == "" {
			target = key
		}
		if target != key {
			tag = target + tag[idx:]
		}
		if old, ok := seen[target]; ok {
			if key == target || (old.key != target && key <= old.key) {
				out[old.index] = tag
				seen[target] = winner{key, old.index}
			}
			continue
		}
		seen[target] = winner{key, len(out)}
		out = append(out, tag)
	}
	return out
}

// SetSource sets the source of the origin.
func (o *Origin) SetSource(source string) {
	o.source = source
}

// tagValue follows the same last-key-wins order as TagsToJsonString.
func (o *Origin) tagValue(name string) string {
	for i := len(o.mergedTags) - 1; i >= 0; i-- {
		if key, value, ok := splitTag(o.mergedTags[i]); ok && key == name {
			return value
		}
	}
	return ""
}

// Source prefers explicit configuration, then a runtime value, then tags.
func (o *Origin) Source() string {
	if o.LogSource != nil && o.LogSource.Config != nil && o.LogSource.Config.Source != "" {
		return o.LogSource.Config.Source
	}
	if o.source != "" {
		return o.source
	}
	return o.tagValue("source")
}

// SetService sets the service of the origin.
func (o *Origin) SetService(service string) {
	o.service = service
}

// Service prefers explicit configuration, then a runtime value, then tags.
func (o *Origin) Service() string {
	if o.LogSource != nil && o.LogSource.Config != nil && o.LogSource.Config.Service != "" {
		return o.LogSource.Config.Service
	}
	if o.service != "" {
		return o.service
	}
	return o.tagValue("service")
}

func (o *Origin) GetIdentifier() string {
	switch o.LogSource.GetSourceType() {
	case logsconfig.DockerType, logsconfig.KubernetesSourceType:
		return o.LogSource.Config.Identifier
	case logsconfig.FileType:
		return o.LogSource.Config.Path
	case logsconfig.TCPType, logsconfig.UDPType:
		return fmt.Sprintf("%d", o.LogSource.Config.Port)
	}
	return ""
}
