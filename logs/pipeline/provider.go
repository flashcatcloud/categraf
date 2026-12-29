//go:build !no_logs

// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package pipeline

import (
	"context"
	"sync"
	"sync/atomic"

	"flashcat.cloud/categraf/logs/diagnostic"

	config "flashcat.cloud/categraf/config/logs"
	"flashcat.cloud/categraf/logs/auditor"
	"flashcat.cloud/categraf/logs/client"
	"flashcat.cloud/categraf/logs/message"
	"flashcat.cloud/categraf/logs/restart"
	"flashcat.cloud/categraf/logs/util"
	"flashcat.cloud/categraf/pkg/logx"
)

// Provider provides message channels
type Provider interface {
	Ready() bool
	BeginShutdown()
	Start()
	Stop()
	NextPipelineChan() chan *message.Message
	// Flush flushes all pipeline contained in this Provider
	Flush(ctx context.Context)
}

// provider implements providing logic
type provider struct {
	numberOfPipelines         int
	auditor                   auditor.Auditor
	diagnosticMessageReceiver diagnostic.MessageReceiver
	outputChan                chan *message.Message
	processingRules           []*config.ProcessingRule
	endpoints                 *config.Endpoints

	mu                   sync.Mutex // protects the pipeline list during concurrent Flush and Stop
	pipelines            []*Pipeline
	currentPipelineIndex atomic.Int32
	destinationsContext  *client.DestinationsContext

	serverless bool
	dropChan   chan *message.Message
}

// NewProvider returns a new Provider
func NewProvider(numberOfPipelines int, auditor auditor.Auditor, diagnosticMessageReceiver diagnostic.MessageReceiver, processingRules []*config.ProcessingRule, endpoints *config.Endpoints, destinationsContext *client.DestinationsContext) Provider {
	return newProvider(numberOfPipelines, auditor, diagnosticMessageReceiver, processingRules, endpoints, destinationsContext, false)
}

// NewServerlessProvider returns a new Provider in serverless mode
func NewServerlessProvider(numberOfPipelines int, auditor auditor.Auditor, processingRules []*config.ProcessingRule, endpoints *config.Endpoints, destinationsContext *client.DestinationsContext) Provider {
	return newProvider(numberOfPipelines, auditor, &diagnostic.NoopMessageReceiver{}, processingRules, endpoints, destinationsContext, true)
}

func newProvider(numberOfPipelines int, auditor auditor.Auditor, diagnosticMessageReceiver diagnostic.MessageReceiver, processingRules []*config.ProcessingRule, endpoints *config.Endpoints, destinationsContext *client.DestinationsContext, serverless bool) Provider {
	return &provider{
		numberOfPipelines:         numberOfPipelines,
		auditor:                   auditor,
		diagnosticMessageReceiver: diagnosticMessageReceiver,
		processingRules:           processingRules,
		endpoints:                 endpoints,
		pipelines:                 []*Pipeline{},
		destinationsContext:       destinationsContext,
		serverless:                serverless,
	}
}

// Start initializes the pipelines
func (p *provider) Start() {
	// This requires the auditor to be started before.
	p.outputChan = p.auditor.Channel()

	for i := range p.numberOfPipelines {
		pipeline, err := NewPipeline(p.outputChan, p.processingRules, p.endpoints, p.destinationsContext, p.diagnosticMessageReceiver, p.serverless)
		if err != nil {
			logx.Errorf("failed to create pipeline %d: %v", i, err)
			continue
		}
		pipeline.Start()
		p.pipelines = append(p.pipelines, pipeline)
	}
	if len(p.pipelines) == 0 {
		logx.Errorf("all %d pipelines failed to initialize, log collection is disabled", p.numberOfPipelines)
		p.dropChan = make(chan *message.Message, 1000)
		drop := p.dropChan
		util.SafeGo("logs/provider/drop", func() {
			for range drop {
			}
		}, nil)
	}
}

// Ready reports whether initialization produced a working pipeline.
func (p *provider) Ready() bool { return len(p.pipelines) > 0 }

// BeginShutdown wakes failed senders before input shutdown can wait on
// blocked processors. It leaves healthy senders and network requests alone.
func (p *provider) BeginShutdown() {
	for _, pipeline := range p.pipelines {
		pipeline.sender.BeginShutdown()
	}
}

// Stop stops all pipelines in parallel,
// this call blocks until all pipelines are stopped
func (p *provider) Stop() {
	stopper := restart.NewParallelStopper()
	for _, pipeline := range p.pipelines {
		stopper.Add(pipeline)
	}
	stopper.Stop()
	p.mu.Lock()
	p.pipelines = nil
	p.mu.Unlock()
	p.outputChan = nil
	if p.dropChan != nil {
		close(p.dropChan)
		p.dropChan = nil
	}
}

// NextPipelineChan returns the next pipeline input channel
func (p *provider) NextPipelineChan() chan *message.Message {
	pipelinesLen := len(p.pipelines)
	if pipelinesLen == 0 {
		return p.dropChan
	}
	index := uint32(p.currentPipelineIndex.Add(1)) % uint32(pipelinesLen)
	nextPipeline := p.pipelines[index]
	return nextPipeline.InputChan
}

// Flush flushes synchronously all the contained pipeline of this provider.
func (p *provider) Flush(ctx context.Context) {
	p.mu.Lock()
	pipelines := p.pipelines
	p.mu.Unlock()
	for _, p := range pipelines {
		select {
		case <-ctx.Done():
			return
		default:
			p.Flush(ctx)
		}
	}
}
