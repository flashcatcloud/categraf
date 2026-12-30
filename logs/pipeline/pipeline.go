//go:build !no_logs

// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package pipeline

import (
	"context"
	"fmt"

	coreconfig "flashcat.cloud/categraf/config"
	logsconfig "flashcat.cloud/categraf/config/logs"
	"flashcat.cloud/categraf/logs/client"
	"flashcat.cloud/categraf/logs/client/http"
	"flashcat.cloud/categraf/logs/client/kafka"
	"flashcat.cloud/categraf/logs/client/tcp"
	"flashcat.cloud/categraf/logs/diagnostic"
	"flashcat.cloud/categraf/logs/message"
	"flashcat.cloud/categraf/logs/processor"
	"flashcat.cloud/categraf/logs/sender"
	"flashcat.cloud/categraf/pkg/logx"
)

// Pipeline processes and sends messages to the backend
type Pipeline struct {
	InputChan chan *message.Message
	processor *processor.Processor
	sender    *sender.Sender
}

// NewPipeline returns a new Pipeline
func NewPipeline(outputChan chan *message.Message, processingRules []*logsconfig.ProcessingRule, endpoints *logsconfig.Endpoints, destinationsContext *client.DestinationsContext, diagnosticMessageReceiver diagnostic.MessageReceiver, serverless bool) (*Pipeline, error) {
	var (
		destinations *client.Destinations
		strategy     sender.Strategy
		encoder      processor.Encoder
	)
	switch endpoints.Type {
	case "http":
		main := http.NewDestination(endpoints.Main, http.JSONContentType, destinationsContext, endpoints.BatchMaxConcurrentSend)
		additionals := []client.Destination{}
		for _, endpoint := range endpoints.Additionals {
			additionals = append(additionals, http.NewDestination(endpoint, http.JSONContentType, destinationsContext, endpoints.BatchMaxConcurrentSend))
		}
		destinations = client.NewDestinations(main, additionals)
		strategy = sender.NewBatchStrategy(sender.ArraySerializer, endpoints.BatchWait, endpoints.BatchMaxConcurrentSend, endpoints.BatchMaxSize, endpoints.BatchMaxContentSize, "logs", destinationsContext.Context().Done())
		encoder = processor.NewJSONEncoder(coreconfig.Config.Load().Logs)
	case "kafka":
		main, err := kafka.NewDestination(endpoints.Main, http.JSONContentType, destinationsContext, endpoints.BatchMaxConcurrentSend)
		if err != nil {
			return nil, fmt.Errorf("kafka main destination: %w", err)
		}
		additionals := []client.Destination{}
		for _, endpoint := range endpoints.Additionals {
			d, err := kafka.NewDestination(endpoint, http.JSONContentType, destinationsContext, endpoints.BatchMaxConcurrentSend)
			if err != nil {
				logx.Errorf("kafka additional destination: %v (topic: %s) failed to initialize: %v", endpoint.Addr, endpoint.Topic, err)
				continue
			}
			additionals = append(additionals, d)
		}
		destinations = client.NewDestinations(main, additionals)
		strategy = sender.NewStreamStrategy(destinationsContext.Context().Done(), endpoints.BatchMaxContentSize)
		if main.IsAsync() && len(additionals) == 0 {
			strategy = sender.NewAsyncStrategy(max(256, endpoints.BatchMaxSize), endpoints.BatchMaxContentSize, main.Submit, destinationsContext.Context().Done())
		}
		encoder = processor.NewJSONEncoder(coreconfig.Config.Load().Logs)
	case "tcp":
		main := tcp.NewDestination(endpoints.Main, endpoints.UseProto, destinationsContext)
		additionals := []client.Destination{}
		for _, endpoint := range endpoints.Additionals {
			additionals = append(additionals, tcp.NewDestination(endpoint, endpoints.UseProto, destinationsContext))
		}
		destinations = client.NewDestinations(main, additionals)
		strategy = sender.NewStreamStrategy(destinationsContext.Context().Done(), 0)
		encoder = processor.RawEncoder
	default:
		return nil, fmt.Errorf("unsupported endpoint type: %s", endpoints.Type)
	}

	senderChan := make(chan *message.Message, coreconfig.ChanSize())
	sender := sender.NewSender(senderChan, outputChan, destinations, strategy)

	if endpoints.UseProto {
		encoder = processor.ProtoEncoder
	}

	inputChan := make(chan *message.Message, coreconfig.ChanSize())
	processor := processor.New(inputChan, senderChan, processingRules, encoder, diagnosticMessageReceiver)

	return &Pipeline{
		InputChan: inputChan,
		processor: processor,
		sender:    sender,
	}, nil
}

// Start launches the pipeline
func (p *Pipeline) Start() {
	p.sender.Start()
	p.processor.Start()
}

// Failed reports a permanent rejection requiring a fresh sender.
func (p *Pipeline) Failed() bool {
	select {
	case <-p.sender.Failed():
		return true
	default:
		return false
	}
}

// BeginShutdown unblocks failed senders before the file readers stop.
func (p *Pipeline) BeginShutdown() { p.sender.BeginShutdown() }

// Stop stops the pipeline
func (p *Pipeline) Stop() {
	p.sender.BeginShutdown()
	p.processor.Stop()
	p.sender.Stop()
}

// Flush flushes synchronously the processor and sender managed by this pipeline.
func (p *Pipeline) Flush(ctx context.Context) {
	p.processor.FlushUntil(ctx, p.sender.Failed()) // flush messages in the processor into the sender
	p.sender.Flush(ctx)                            // flush the sender
}
