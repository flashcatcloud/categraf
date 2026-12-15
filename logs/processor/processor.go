//go:build !no_logs

// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package processor

import (
	"context"
	"log"
	"maps"
	"slices"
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
	if msg.Origin == nil || msg.Origin.LogSource == nil || msg.Origin.LogSource.Config == nil {
		return redactedMsg
	}
	source := msg.Origin.LogSource
	if source.Config.LogFormat == "" {
		return redactedMsg
	}
	parsed := parser.ParseStructuredForSource(source, redactedMsg)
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

// filterMDCFields handles already mapped fields. File sources filter original
// keys during parsing so MDC aliases cannot bypass the deny list.
func filterMDCFields(fields map[string]string, allow, deny []string) map[string]string {
	if len(allow) == 0 && len(deny) == 0 {
		return fields
	}
	filter := logsconfig.NewMDCFilter(allow, deny)
	out := make(map[string]string, len(fields))
	for key, value := range fields {
		if _, standard := standardStructuredFields[key]; standard || filter.Allows(key) {
			out[key] = value
		}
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
		// Unchanged keys win. For multiple aliases the first key in
		// lexical order wins, independent of map traversal order.
		for _, key := range slices.Sorted(maps.Keys(msg.ExtraFields)) {
			value := msg.ExtraFields[key]
			newKey := applyReplaceKeyRules(replaceRules, key)
			if newKey == "" {
				newKey = key
			}
			if _, exists := renamed[newKey]; exists && newKey != key {
				continue
			}
			renamed[newKey] = value
		}
		msg.ExtraFields = renamed
	}

	msg.Origin.RenameTagKeys(func(key string) string {
		return applyReplaceKeyRules(replaceRules, key)
	})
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
