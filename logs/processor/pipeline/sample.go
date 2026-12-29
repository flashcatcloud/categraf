//go:build !no_logs

package pipeline

import (
	"encoding/json"
	"errors"
	"math"
	"math/big"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/cespare/xxhash/v2"
)

// SampleState belongs to one LogSource, never to the shared pipeline.
// Allocate counters only when a counter step (or hash fallback) runs.
type SampleState struct {
	counts atomic.Pointer[[maxSteps]atomic.Uint64]
}

func (s *SampleState) advance(index int, increment uint64) bool {
	if s == nil {
		return false
	}
	counts := s.counts.Load()
	if counts == nil {
		counts = new([maxSteps]atomic.Uint64)
		if !s.counts.CompareAndSwap(nil, counts) {
			counts = s.counts.Load()
		}
	}
	return counts[index].Add(increment) < increment
}

// Round the configured decimal rate up to a 64-bit fraction once. Each
// atomic wrap keeps one event. In particular, 0.29 keeps 29 of the first
// 100 matches instead of losing one to rounding in float64(100)*0.29.
func sampleIncrement(rate float64) uint64 {
	r, _ := new(big.Rat).SetString(strconv.FormatFloat(rate, 'g', -1, 64))
	n := new(big.Int).Lsh(r.Num(), 64)
	n.Add(n, r.Denom())
	n.Sub(n, big.NewInt(1))
	return n.Quo(n, r.Denom()).Uint64()
}

func sampleKey(v any) (string, bool) {
	// Preserve integer precision, including JSON integers outside int64.
	// Normalize decimal and exponent forms just like converted floats.
	if n, ok := v.(json.Number); ok && strings.ContainsAny(n.String(), ".eE") {
		f, err := n.Float64()
		if err != nil {
			return "", false
		}
		return strconv.FormatFloat(f, 'g', -1, 64), true
	}
	return scalar(v)
}

func (p *Pipeline) sample(c stepConfig) (func(*event) string, error) {
	rate := c.Rate
	if !(rate > 0 && rate <= 1) {
		return nil, errors.New("sample rate must be in (0, 1]")
	}
	var key path
	switch c.Mode {
	case "", "counter":
	case "hash":
		var err error
		key, err = parsePath(c.KeyField)
		if err != nil || p.Sensitive && key.root == "@raw" {
			return nil, errPath
		}
		switch c.OnMissingKey {
		case "", "keep", "drop", "fallback_counter":
		default:
			return nil, errors.New("invalid on_missing_key")
		}
	default:
		return nil, errors.New("invalid sample mode")
	}
	if rate == 1 {
		return func(*event) string { return "" }, nil
	}
	// Scale the rate, never the hash: converting a 64-bit hash to float64
	// would discard low bits at the boundary. 2^64 itself is handled above.
	threshold := uint64(math.Ldexp(rate, 64))
	index := len(p.steps)
	hash, missing := c.Mode == "hash", c.OnMissingKey
	var increment uint64
	if !hash || missing == "fallback_counter" {
		increment = sampleIncrement(rate)
	}
	return func(e *event) string {
		if hash {
			v, _ := e.get(key)
			if text, ok := sampleKey(v); ok {
				if xxhash.Sum64String(text) < threshold {
					return ""
				}
				return "sampled"
			}
			switch missing {
			case "", "keep":
				return ""
			case "drop":
				return "sampled"
			}
		}
		// Count only events that reached this step and matched its condition.
		if e.samples.advance(index, increment) {
			return ""
		}
		return "sampled"
	}, nil
}
