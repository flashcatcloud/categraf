//go:build !no_logs

// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package processor

import (
	"context"
	"sync"
	"time"

	logsconfig "flashcat.cloud/categraf/config/logs"
	"flashcat.cloud/categraf/logs/diagnostic"
	"flashcat.cloud/categraf/logs/message"
	"flashcat.cloud/categraf/logs/parser"
	"flashcat.cloud/categraf/logs/util"
	"flashcat.cloud/categraf/pkg/logx"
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

	p.diagnosticMessageReceiver.HandleMessage(*msg, redactedMsg)

	// Encode the message to its final format
	content, err := p.encoder.Encode(msg, redactedMsg)
	if err != nil {
		logx.Errorf("unable to encode msg %v", err)
		return
	}
	logx.Debugf("log item: %s", content)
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
