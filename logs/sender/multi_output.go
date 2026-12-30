//go:build !no_logs

package sender

import (
	"context"
	"errors"
	"math/bits"
	"slices"

	"flashcat.cloud/categraf/logs/client"
	"flashcat.cloud/categraf/logs/message"
)

// OutputMask selects entries in a fixed registry. Bit i selects outputs[i].
type OutputMask uint8

// AsyncOutput submits an immutable record and returns a distinct buffered
// receipt containing one result. Send retries only this output, synchronously
// and with backoff. Both methods must honor the strategy's cancellation.
type AsyncOutput interface {
	IsAsync() bool
	Submit(sequence uint64, payload []byte) <-chan error
	Send(payload []byte) error
}

type multiOutput struct {
	outputs       []AsyncOutput
	selectOutputs func(*message.Message) OutputMask
}

type outputReceipt struct {
	output AsyncOutput
	done   <-chan error
}

// NewMultiOutputStrategy requires all selected outputs to acknowledge the
// same encoded record. The selector reads trusted, precompiled routing data.
// The caller owns the outputs and closes them after Send returns.
func NewMultiOutputStrategy(limit, maxBytes int, outputs []AsyncOutput, selectOutputs func(*message.Message) OutputMask, abort <-chan struct{}) (Strategy, error) {
	if limit <= 0 || maxBytes <= 0 || len(outputs) == 0 || len(outputs) > 8 || selectOutputs == nil || abort == nil {
		return nil, errors.New("invalid multi-output configuration")
	}
	for _, output := range outputs {
		if output == nil || !output.IsAsync() {
			return nil, errors.New("log output requires asynchronous receipts")
		}
	}
	return &batchStrategy{
		limit: limit, bytes: maxBytes, deliveryState: newDeliveryState(abort),
		multi: &multiOutput{outputs: slices.Clone(outputs), selectOutputs: selectOutputs},
		flush: make(chan chan struct{}), stopped: make(chan struct{}),
	}, nil
}

var errMissingReceipt = errors.New("missing log delivery receipt")

func firstReceipt(copies []outputReceipt) <-chan error {
	if len(copies) > 0 {
		return copies[0].done
	}
	done := make(chan error, 1)
	done <- errMissingReceipt
	return done
}

// Submit all copies before waiting for any one of them. Only the queue
// owner consumes receipts, so no goroutines are needed per record or copy.
func (m *multiOutput) submit(sequence uint64, msg *message.Message) []outputReceipt {
	mask := m.selectOutputs(msg)
	if mask == 0 || mask>>len(m.outputs) != 0 {
		return nil
	}
	pending := make([]outputReceipt, 0, bits.OnesCount8(uint8(mask)))
	for i, output := range m.outputs {
		if mask&(1<<i) == 0 {
			continue
		}
		done := output.Submit(sequence, msg.Content)
		if done == nil {
			return nil
		}
		pending = append(pending, outputReceipt{output, done})
	}
	return pending
}

// A retry through Sender.send would replay successful copies and could
// even deliver to an unselected main destination.
func (r outputReceipt) retry(err error, payload []byte, abort <-chan struct{}) error {
	for err != nil && client.IsRetryable(err) {
		select {
		case <-abort:
			return context.Canceled
		default:
			retried.Inc()
			err = r.output.Send(payload)
		}
	}
	// A single output losing its context must not put a live sender
	// into the forced-shutdown drain path.
	if errors.Is(err, context.Canceled) {
		select {
		case <-abort:
		default:
			return errMissingReceipt
		}
	}
	return err
}
