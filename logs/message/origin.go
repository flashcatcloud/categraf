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
	Identifier string
	LogSource  *logsconfig.LogSource
	Offset     string
	service    string
	source     string
	tags       []string
	mergedTags []string
}

// NewOrigin returns a new Origin
func NewOrigin(source *logsconfig.LogSource) *Origin {
	o := &Origin{
		LogSource: source,
	}
	o.refreshTags()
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

func (o *Origin) refreshTags() {
	var tags []string
	if o.LogSource != nil {
		tags = append(tags, o.LogSource.GlobalTags()...)
		tags = append(tags, o.tags...)
		if o.LogSource.Config != nil {
			tags = append(tags, o.LogSource.Config.Tags...)
		}
	} else {
		tags = append(tags, o.tags...)
	}
	o.mergedTags = tags
}

func splitTag(tag string) (string, string, bool) {
	idx := strings.IndexAny(tag, "=:")
	if idx < 0 {
		return "", "", false
	}

	key := strings.TrimSpace(tag[:idx])
	value := strings.TrimSpace(tag[idx+1:])
	if key == "" {
		return "", "", false
	}
	return key, value, true
}

// SetTags sets the runtime tags of the origin.
func (o *Origin) SetTags(tags []string) {
	o.tags = append([]string(nil), tags...)
	o.refreshTags()
}

// RuntimeTags returns a copy of runtime tags.
func (o *Origin) RuntimeTags() []string {
	return append([]string(nil), o.tags...)
}

// RenameTagKeys applies a per-message transformation without modifying shared
// global or item tags. The merged slice retains its original priority order.
func (o *Origin) RenameTagKeys(rename func(string) string) {
	for i, tag := range o.mergedTags {
		idx := strings.IndexAny(tag, "=:")
		if idx <= 0 {
			continue
		}
		key := strings.TrimSpace(tag[:idx])
		if key == "" {
			continue
		}
		if newKey := rename(key); newKey != "" && newKey != key {
			o.mergedTags[i] = newKey + tag[idx:]
		}
	}
	start := 0
	if o.LogSource != nil {
		start = len(o.LogSource.GlobalTags())
	}
	copy(o.tags, o.mergedTags[start:])
}

// SetSource sets the source of the origin.
func (o *Origin) SetSource(source string) {
	o.source = source
}

// tagOrDefault follows the same last-key-wins order as TagsToJsonString.
func (o *Origin) tagOrDefault(name, fallback string) string {
	for i := len(o.mergedTags) - 1; i >= 0; i-- {
		if key, value, ok := splitTag(o.mergedTags[i]); ok && key == name {
			if value != "" {
				return value
			}
			break
		}
	}
	return fallback
}

// Source prefers explicit configuration, then tags, then the runtime default.
func (o *Origin) Source() string {
	if o.LogSource != nil && o.LogSource.Config != nil && o.LogSource.Config.Source != "" {
		return o.LogSource.Config.Source
	}
	return o.tagOrDefault("source", o.source)
}

// SetService sets the service of the origin.
func (o *Origin) SetService(service string) {
	o.service = service
}

// Service prefers explicit configuration, then tags, then the runtime default.
func (o *Origin) Service() string {
	if o.LogSource != nil && o.LogSource.Config != nil && o.LogSource.Config.Service != "" {
		return o.LogSource.Config.Service
	}
	return o.tagOrDefault("service", o.service)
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
