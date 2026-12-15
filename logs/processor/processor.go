//go:build !no_logs

// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package processor

import (
	"context"
	"log"
	"strings"
	"sync"
	"time"

	logsconfig "flashcat.cloud/categraf/config/logs"
	"flashcat.cloud/categraf/logs/diagnostic"
	"flashcat.cloud/categraf/logs/message"
	"flashcat.cloud/categraf/logs/parser"
	"flashcat.cloud/categraf/logs/util"
)

// A Processor updates messages from an inputChan and pushes
// in an outputChan.
type Processor struct {
	inputChan                 chan *message.Message
	outputChan                chan *message.Message
	processingRules           []*logsconfig.ProcessingRule
	encoder                   Encoder
	done                      chan struct{}
	stop                      chan struct{}
	diagnosticMessageReceiver diagnostic.MessageReceiver
	mu                        sync.Mutex
}

// New returns an initialized Processor.
func New(inputChan, outputChan chan *message.Message, processingRules []*logsconfig.ProcessingRule, encoder Encoder, diagnosticMessageReceiver diagnostic.MessageReceiver) *Processor {
	return &Processor{
		inputChan:                 inputChan,
		outputChan:                outputChan,
		processingRules:           processingRules,
		encoder:                   encoder,
		done:                      make(chan struct{}),
		stop:                      make(chan struct{}),
		diagnosticMessageReceiver: diagnosticMessageReceiver,
	}
}

// Start starts the Processor.
func (p *Processor) Start() {
	util.SafeGoWithRestart("logs/processor", p.run, 5*time.Second, p.stop, func() {
		close(p.done)
	})
}

// Stop stops the Processor,
// this call blocks until inputChan is flushed
func (p *Processor) Stop() {
	close(p.stop)
	close(p.inputChan)
	<-p.done
}

// Flush processes synchronously the messages that this processor has to process.
func (p *Processor) Flush(ctx context.Context) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for {
		select {
		case <-ctx.Done():
			return
		default:
			if len(p.inputChan) == 0 {
				return
			}
			msg := <-p.inputChan
			p.processMessage(msg)
		}
	}
}

// run starts the processing of the inputChan
func (p *Processor) run() {
	for msg := range p.inputChan {
		p.processMessage(msg)
		p.mu.Lock() // block here if we're trying to flush synchronously
		p.mu.Unlock()
	}
}

func (p *Processor) processMessage(msg *message.Message) {
	shouldProcess, redactedMsg := p.applyRedactingRules(msg)
	if !shouldProcess {
		return
	}

	redactedMsg = p.applyStructuredParsing(msg, redactedMsg)
	p.applyKeyReplaceRules(msg)

	p.diagnosticMessageReceiver.HandleMessage(*msg, redactedMsg)

	// Encode the message to its final format
	content, err := p.encoder.Encode(msg, redactedMsg)
	if err != nil {
		log.Println("unable to encode msg ", err)
		return
	}
	if util.Debug() {
		log.Println("D! log item:", string(content))
	}
	msg.Content = content
	p.outputChan <- msg
}

// applyRedactingRules returns given a message if we should process it or not,
// and a copy of the message with some fields redacted, depending on logsconfig
func (p *Processor) applyRedactingRules(msg *message.Message) (bool, []byte) {
	content := msg.Content
	rules := append(p.processingRules, msg.Origin.LogSource.Config.ProcessingRules...)
	for _, rule := range rules {
		switch rule.Type {
		case logsconfig.ExcludeAtMatch:
			if rule.Regex.Match(content) {
				return false, nil
			}
		case logsconfig.IncludeAtMatch:
			if !rule.Regex.Match(content) {
				return false, nil
			}
		case logsconfig.MaskSequences:
			content = rule.Regex.ReplaceAll(content, rule.Placeholder)
		}
	}
	return true, content
}

func (p *Processor) applyStructuredParsing(msg *message.Message, redactedMsg []byte) []byte {
	format := ""
	keepRawContent := true
	var mdcAllow, mdcDeny []string
	if msg.Origin != nil && msg.Origin.LogSource != nil && msg.Origin.LogSource.Config != nil {
		cfg := msg.Origin.LogSource.Config
		format = cfg.LogFormat
		keepRawContent = cfg.KeepRawContentEnabled()
		mdcAllow = cfg.MDCAllowKeys
		mdcDeny = cfg.MDCDenyKeys
	}
	if format == "" {
		return redactedMsg
	}

	parsed := parser.ParseStructured(format, redactedMsg)
	if parsed == nil {
		return redactedMsg
	}
	if parsed.Status != "" {
		msg.SetStatus(parsed.Status)
	}
	if !parsed.Timestamp.IsZero() {
		msg.Timestamp = parsed.Timestamp
	}
	if len(parsed.Fields) > 0 {
		if !keepRawContent {
			delete(parsed.Fields, "content")
		}
		parsed.Fields = filterMDCFields(parsed.Fields, mdcAllow, mdcDeny)
		msg.ExtraFields = parsed.Fields
	}
	return parsed.Content
}

var standardStructuredFields = map[string]struct{}{
	"level":    {},
	"logger":   {},
	"thread":   {},
	"trace_id": {},
	"span_id":  {},
	"content":  {},
}

func filterMDCFields(fields map[string]string, allow, deny []string) map[string]string {
	if len(allow) == 0 && len(deny) == 0 {
		return fields
	}
	allowSet := make(map[string]struct{}, len(allow))
	for _, k := range allow {
		if k = strings.TrimSpace(k); k != "" {
			allowSet[k] = struct{}{}
		}
	}
	denySet := make(map[string]struct{}, len(deny))
	for _, k := range deny {
		if k = strings.TrimSpace(k); k != "" {
			denySet[k] = struct{}{}
		}
	}
	out := make(map[string]string, len(fields))
	for k, v := range fields {
		if _, ok := standardStructuredFields[k]; ok {
			out[k] = v
			continue
		}
		if len(allowSet) > 0 {
			if _, ok := allowSet[k]; !ok {
				continue
			}
		}
		if _, denied := denySet[k]; denied {
			continue
		}
		out[k] = v
	}
	return out
}

func (p *Processor) applyKeyReplaceRules(msg *message.Message) {
	rules := append(p.processingRules, msg.Origin.LogSource.Config.ProcessingRules...)
	var replaceRules []*logsconfig.ProcessingRule
	for _, rule := range rules {
		if rule.Type == logsconfig.ReplaceKey {
			replaceRules = append(replaceRules, rule)
		}
	}
	if len(replaceRules) == 0 {
		return
	}

	if len(msg.ExtraFields) > 0 {
		renamed := make(map[string]string, len(msg.ExtraFields))
		for key, value := range msg.ExtraFields {
			newKey := applyReplaceKeyRules(replaceRules, key)
			if newKey == "" {
				newKey = key
			}
			if existing, exists := renamed[newKey]; exists && existing != "" && value == "" {
				continue
			}
			renamed[newKey] = value
		}
		msg.ExtraFields = renamed
	}

	msg.Origin.SetTags(replaceTagKeys(replaceRules, msg.Origin.RuntimeTags()))
}

func replaceTagKeys(rules []*logsconfig.ProcessingRule, tags []string) []string {
	if len(tags) == 0 {
		return tags
	}
	out := make([]string, 0, len(tags))
	for _, tag := range tags {
		out = append(out, replaceTagKey(rules, tag))
	}
	return out
}

func replaceTagKey(rules []*logsconfig.ProcessingRule, tag string) string {
	if tag == "" {
		return tag
	}
	idx := strings.IndexAny(tag, "=:")
	if idx <= 0 {
		return tag
	}
	key := tag[:idx]
	newKey := applyReplaceKeyRules(rules, key)
	if newKey == "" || newKey == key {
		return tag
	}
	return newKey + tag[idx:]
}

func applyReplaceKeyRules(rules []*logsconfig.ProcessingRule, key string) string {
	out := key
	for _, rule := range rules {
		if rule.Regex == nil {
			continue
		}
		out = rule.Regex.ReplaceAllString(out, rule.ReplacePlaceholder)
	}
	return out
}
