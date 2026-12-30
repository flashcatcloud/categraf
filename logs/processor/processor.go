//go:build !no_logs

// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package processor

import (
	"context"
	"sync/atomic"
	"time"

	logsconfig "flashcat.cloud/categraf/config/logs"
	"flashcat.cloud/categraf/logs/diagnostic"
	"flashcat.cloud/categraf/logs/message"
	"flashcat.cloud/categraf/logs/parser"
	"flashcat.cloud/categraf/logs/processor/pipeline"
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
	started                   atomic.Bool
	flush                     chan chan struct{}
}

// New returns an initialized Processor.
func New(inputChan, outputChan chan *message.Message, processingRules []*logsconfig.ProcessingRule, encoder Encoder, diagnosticMessageReceiver diagnostic.MessageReceiver) *Processor {
	return &Processor{
		flush:                     make(chan chan struct{}),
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
	p.started.Store(true)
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

// Flush requests a barrier from the only consumer. Offline callers also
// use Flush before Start, when there is no concurrent reader.
func (p *Processor) Flush(ctx context.Context) {
	p.FlushUntil(ctx, nil)
}

// FlushUntil also unblocks when the downstream sender has paused. The
// processor may itself be blocked on a full output channel at that point.
func (p *Processor) FlushUntil(ctx context.Context, failed <-chan struct{}) {
	if !p.started.Load() {
		p.drain(ctx)
		return
	}
	done := make(chan struct{})
	select {
	case p.flush <- done:
	case <-failed:
		return
	case <-p.done:
		return
	case <-ctx.Done():
		return
	}
	select {
	case <-done:
	case <-failed:
		return
	case <-p.done:
	case <-ctx.Done():
	}
}

func (p *Processor) drain(ctx context.Context) {
	for range len(p.inputChan) {
		select {
		case <-ctx.Done():
			return
		case m, ok := <-p.inputChan:
			if !ok {
				return
			}
			p.processMessage(m)
		}
	}
}

func (p *Processor) run() {
	for {
		select {
		case m, ok := <-p.inputChan:
			if !ok {
				return
			}
			p.processMessage(m)
		case done := <-p.flush:
			p.drain(context.Background())
			close(done)
		}
	}
}

func (p *Processor) processMessage(msg *message.Message) {
	p.Process(msg, nil)
	p.outputChan <- msg
}

// Process is shared by live ingestion and offline preview. Dropped messages
// retain only delivery metadata and never reach diagnostics or the encoder.
func (p *Processor) Process(msg *message.Message, trace pipeline.Trace) string {
	if msg.DLQ != nil {
		return "dlq"
	}
	chain := msg.Origin.LogSource.Pipeline
	drop := func(reason, cause, path string) string {
		if chain != nil {
			events.WithLabelValues("dropped").Inc()
			drops.WithLabelValues(reason).Inc()
			if topic := chain.DeadLetterTopic(cause); topic != "" {
				// The original event is dropped. Its replacement owns the same
				// offset, but inherits no body, fields, status or event timestamp.
				replacement := message.NewMessage(nil, msg.Origin, message.StatusError, msg.IngestionTimestamp)
				replacement.TargetTopic = topic
				replacement.DLQ = &message.DeadLetter{Kind: cause, Path: path}
				content, err := p.encoder.Encode(replacement, nil)
				if err == nil {
					// max_output_bytes applies to business events. The sender
					// checks the final metadata record against the transport limit.
					replacement.Content = content
					*msg = *replacement
					deadLetters.WithLabelValues(cause).Inc()
					return "dlq"
				}
				logx.Error("unable to encode log dead letter")
			}
		}
		msg.TargetTopic = ""
		msg.Dropped = true
		msg.Content = nil
		msg.ExtraFields = nil
		msg.Exported = nil
		return reason
	}
	keep, body := p.applyRedactingRules(msg)
	if !keep {
		return drop("filtered", "", "")
	}
	result := "kept"
	if chain == nil {
		body = p.applyStructuredParsing(msg, body)
	} else {
		r := chain.RunWithState(body, msg.GetStatus(), msg.Timestamp, trace, &msg.Origin.LogSource.Samples)
		if r.Error != "" {
			failures.WithLabelValues(r.Error).Inc()
		}
		if r.Drop != "" {
			return drop(r.Drop, r.Error, r.ErrorPath)
		}
		if r.Unmatched {
			result = "unmatched"
		}
		if level := parser.StatusFromLevel(r.Status); level != "" {
			msg.SetStatus(level)
		}
		msg.Timestamp = r.Timestamp
		msg.TargetTopic = r.TargetTopic()
		msg.Exported = r.Fields
		msg.ExtraFields = nil
		body = r.Body
	}
	content, err := p.encoder.Encode(msg, body)
	if err != nil || chain != nil && len(content) > chain.MaxBytes {
		kind := "limit_exceeded"
		if err != nil {
			kind = "convert_error"
			logx.Error("unable to encode log message")
		}
		if chain != nil {
			failures.WithLabelValues(kind).Inc()
			if chain.Sensitive {
				return drop("sensitive_guard", kind, "encode")
			}
		}
		return drop(kind, kind, "encode")
	}
	safe := *msg
	safe.Content = body
	p.diagnosticMessageReceiver.HandleMessage(safe, body)
	msg.Content = content
	msg.Exported = nil
	if chain != nil {
		events.WithLabelValues(result).Inc()
		if chain.HasRoute() {
			outcome := "default"
			if msg.TargetTopic != "" {
				outcome = "matched"
			}
			routed.WithLabelValues(outcome).Inc()
		}
	}
	return result
}

// applyRedactingRules returns given a message if we should process it or not,
// and a copy of the message with some fields redacted, depending on logsconfig
func (p *Processor) applyRedactingRules(msg *message.Message) (bool, []byte) {
	content := msg.Content
	for _, rules := range [][]*logsconfig.ProcessingRule{p.processingRules, msg.Origin.LogSource.Config.ProcessingRules} {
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
