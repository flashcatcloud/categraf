//go:build !no_logs

package sender

import (
	"context"
	"errors"
	"testing"
	"time"

	"flashcat.cloud/categraf/logs/message"
)

func event(data, offset string) *message.Message {
	return &message.Message{Content: []byte(data), Dropped: data == "", Origin: &message.Origin{Identifier: "file:test", FileID: "dev:1", Generation: 1, Offset: offset}}
}

func TestBatchMarkers(t *testing.T) {
	in, out := make(chan *message.Message, 5), make(chan *message.Message, 5)
	in <- event("A", "10")
	in <- event("", "20")
	in <- event("C", "30")
	in <- event("big", "40")
	in <- event("", "50")
	close(in)
	var payloads []string
	NewBatchStrategy(ArraySerializer, time.Hour, 1, 3, 2, "test").Send(in, out, func(b []byte) error { payloads = append(payloads, string(b)); return nil })
	if len(payloads) != 1 || payloads[0] != "[A,C]" || len(out) != 3 || (<-out).Origin.Offset != "30" || !(<-out).Dropped || (<-out).Origin.Offset != "50" {
		t.Fatal(payloads, len(out))
	}
}

func TestBlockedBatch(t *testing.T) {
	for _, err := range []error{nil, errors.New("403"), context.Canceled} {
		in, out := make(chan *message.Message, 5), make(chan *message.Message, 5)
		for _, s := range []string{"A", "C", "", "D"} {
			in <- event(s, s)
		}
		close(in)
		release, second, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
		go func() {
			defer close(done)
			NewBatchStrategy(ArraySerializer, time.Hour, 3, 1, 10, "test").Send(in, out, func(b []byte) error {
				switch string(b) {
				case "[A]":
					<-release
					return err
				case "[C]":
					close(second)
				}
				return nil
			})
		}()
		<-second
		if len(out) != 0 || len(in) < 1 {
			t.Fatal("passed pending head")
		}
		close(release)
		<-done
		if err != nil {
			if len(out) != 0 {
				t.Fatal("committed after failure")
			}
			continue
		}
		for _, s := range []string{"A", "C", "", "D"} {
			if len(out) == 0 || (<-out).Origin.Offset != s {
				t.Fatal(s)
			}
		}
	}
}

func TestAsyncReceipts(t *testing.T) {
	in, out := make(chan *message.Message, 4), make(chan *message.Message, 4)
	for _, s := range []string{"A", "", "C"} {
		in <- event(s, s)
	}
	close(in)
	first, third := make(chan error, 1), make(chan error, 1)
	submitted, retry, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	strategy := NewAsyncStrategy(3, func(seq uint64, b []byte) <-chan error {
		switch seq {
		case 1:
			return first
		case 3:
			close(submitted)
			return third
		}
		panic("marker submitted")
	}, nil)
	go func() {
		defer close(done)
		strategy.Send(in, out, func(b []byte) error {
			if string(b) != "A" {
				panic("wrong retry")
			}
			<-retry
			return nil
		})
	}()
	<-submitted
	third <- nil
	first <- errors.New("broker")
	if len(out) > 0 {
		t.Fatal("premature ACK")
	}
	close(retry)
	<-done
	for _, s := range []string{"A", "", "C"} {
		if len(out) == 0 || (<-out).Origin.Offset != s {
			t.Fatal(s)
		}
	}
}
