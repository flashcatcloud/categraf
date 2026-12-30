//go:build !no_logs

// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package sender

import (
	"context"

	"flashcat.cloud/categraf/logs/message"
)

// StreamStrategy is a shared stream strategy.
var StreamStrategy Strategy = NewStreamStrategy(nil, 0)

// streamStrategy contains all the logic to send one log at a time.
type streamStrategy struct {
	*deliveryState
	maxBytes int
}

func NewStreamStrategy(abort <-chan struct{}, maxBytes int) Strategy {
	return &streamStrategy{newDeliveryState(abort), maxBytes}
}

func (s *streamStrategy) Flush(ctx context.Context) {
	// nothing to do
}

// Send sends one message at a time and forwards them to the next stage of the pipeline.
func (s *streamStrategy) Send(inputChan chan *message.Message, outputChan chan *message.Message, send func([]byte) error) {
	for m := range inputChan {
		if m.Origin != nil && m.Origin.LogSource != nil {
			m.Origin.LogSource.LatencyStats.Add(m.GetLatency())
		}
		checkSize(m, s.maxBytes)
		if !m.Dropped {
			if err := send(m.Content); err != nil {
				s.pause(err)
				for range inputChan {
				}
				return
			}
		}
		outputChan <- m
	}
}
