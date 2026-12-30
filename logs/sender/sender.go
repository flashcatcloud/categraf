//go:build !no_logs

// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package sender

import (
	"context"
	"errors"
	"sync"
	"time"

	"flashcat.cloud/categraf/logs/client"
	"flashcat.cloud/categraf/logs/message"
	"flashcat.cloud/categraf/logs/util"
	"flashcat.cloud/categraf/pkg/logx"
)

// Strategy should contain all logic to send logs to a remote destination
// and forward them the next stage of the pipeline.
type Strategy interface {
	Send(inputChan chan *message.Message, outputChan chan *message.Message, send func([]byte) error)
	Flush(ctx context.Context)
	BeginShutdown()
	Failed() <-chan struct{}
}

// deliveryState separates an orderly shutdown from forced cancellation.
// Only a permanently failed strategy waits for stopping. Healthy strategies
// keep sending and committing through the normal input close.
type deliveryState struct {
	abort    <-chan struct{}
	failed   chan struct{}
	stopping chan struct{}
	begin    sync.Once
}

func newDeliveryState(abort <-chan struct{}) *deliveryState {
	return &deliveryState{abort: abort, failed: make(chan struct{}), stopping: make(chan struct{})}
}

func (s *deliveryState) BeginShutdown() {
	s.begin.Do(func() { close(s.stopping) })
}

func (s *deliveryState) Failed() <-chan struct{} { return s.failed }

// Called once by the commit owner. Stop accepting input until shutdown,
// but immediately release flush waiters, including the upstream processor.
func (s *deliveryState) pause(err error) {
	if errors.Is(err, context.Canceled) {
		return
	}
	sendErrors.WithLabelValues("non_retryable").Inc()
	logx.Error("log delivery failed permanently, suspending offset commits")
	if s.abort == nil {
		return
	}
	close(s.failed)
	select {
	case <-s.stopping:
	case <-s.abort:
	}
}

// Sender sends logs to different destinations.
type Sender struct {
	inputChan    chan *message.Message
	outputChan   chan *message.Message
	destinations *client.Destinations
	strategy     Strategy
	done         chan struct{}
	stop         chan struct{}
}

// NewSender returns a new sender.
func NewSender(inputChan chan *message.Message, outputChan chan *message.Message, destinations *client.Destinations, strategy Strategy) *Sender {
	return &Sender{
		inputChan:    inputChan,
		outputChan:   outputChan,
		destinations: destinations,
		strategy:     strategy,
		done:         make(chan struct{}),
		stop:         make(chan struct{}),
	}
}

// Start starts the sender.
func (s *Sender) Start() {
	util.SafeGoWithRestart("logs/sender", s.run, 5*time.Second, s.stop, func() {
		close(s.done)
	})
}

func (s *Sender) BeginShutdown() { s.strategy.BeginShutdown() }

func (s *Sender) Failed() <-chan struct{} { return s.strategy.Failed() }

// Stop stops the sender,
// this call blocks until inputChan is flushed
func (s *Sender) Stop() {
	s.BeginShutdown()
	close(s.stop)
	close(s.inputChan)
	<-s.done
	// A disk strategy owns its lazy replay clients and closes them before
	// releasing the queue lock.
	if s.destinations != nil {
		s.destinations.Close()
	}
}

// Flush sends synchronously the messages that this sender has to send.
func (s *Sender) Flush(ctx context.Context) {
	s.strategy.Flush(ctx)
}

func (s *Sender) run() {
	s.strategy.Send(s.inputChan, s.outputChan, s.send)
}

// send sends a payload to multiple destinations,
// it will forever retry for the main destination unless the error is not retryable
// and only try once for additionnal destinations.
func (s *Sender) send(payload []byte) error {
	for {
		err := s.destinations.Main.Send(payload)
		if err != nil {
			if client.IsRetryable(err) {
				// could not send the payload because of a client issue,
				// let's retry
				continue
			}
			return err
		}
		break
	}

	for _, destination := range s.destinations.Additionals {
		// send in the background so that the agent does not fall behind
		// for the main destination
		destination.SendAsync(payload)
	}

	return nil
}
