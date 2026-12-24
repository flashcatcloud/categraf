//go:build !no_logs

// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package kubelet

import (
	"slices"
	"time"
	"unsafe"

	jsoniter "github.com/json-iterator/go"
	"github.com/modern-go/reflect2"

	"flashcat.cloud/categraf/pkg/kubernetes"
)

// jsoniterConfig mirrors jsoniter.ConfigFastest
var jsonConfig = jsoniter.Config{
	EscapeHTML:                    false,
	MarshalFloatWith6Digits:       true,
	ObjectFieldMustBeSimpleString: true,
}

// podUnmarshaller handles unmarshalling the podlist contents, filtering
// out pods terminated for longer than podExpirationDuration. It uses jsoniter
// under the hood, with a custom decoder.
type podUnmarshaller struct {
	jsonConfig            jsoniter.API
	podExpirationDuration time.Duration
	timeNowFunction       func() time.Time // Allows to mock time in tests
}

// newPodUnmarshaller keeps all terminated pods when podExpirationDuration is zero
func newPodUnmarshaller(podExpirationDuration time.Duration) *podUnmarshaller {
	pu := &podUnmarshaller{
		jsonConfig:            jsonConfig.Froze(),
		podExpirationDuration: podExpirationDuration,
		timeNowFunction:       time.Now,
	}
	// Bind to the Go type rather than its name, so a moved or renamed type
	// cannot silently bypass the filter.
	pu.jsonConfig.RegisterExtension(jsoniter.DecoderExtension{
		reflect2.TypeOf(kubernetes.PodList{}): podListDecoder(pu.filteringDecoder),
	})

	return pu
}

// podListDecoder adapts a function to jsoniter.ValDecoder
type podListDecoder func(ptr unsafe.Pointer, iter *jsoniter.Iterator)

func (d podListDecoder) Decode(ptr unsafe.Pointer, iter *jsoniter.Iterator) {
	d(ptr, iter)
}

// unmarshal is a drop-in replacement for json.Unmarshall
func (pu *podUnmarshaller) unmarshal(data []byte, v any) error {
	return pu.jsonConfig.Unmarshal(data, v)
}

func (pu *podUnmarshaller) filteringDecoder(ptr unsafe.Pointer, iter *jsoniter.Iterator) {
	p := (*kubernetes.PodList)(ptr)
	cutoffTime := pu.timeNowFunction().Add(-1 * pu.podExpirationDuration)

	podCallback := func(iter *jsoniter.Iterator) bool {
		pod := &kubernetes.Pod{}
		iter.ReadVal(pod)

		if pu.podExpirationDuration == 0 || !isExpired(&pod.Status, cutoffTime) {
			p.Items = append(p.Items, pod)
		}
		return true
	}

	iter.ReadObjectCB(func(iter *jsoniter.Iterator, field string) bool {
		if field == "items" {
			// Reject a null pod list on purpose: the kubelet may return it
			// transiently, and accepting it would stop every running tailer.
			// On a node that really has no pods, the sources of removed pods
			// are kept until a pod shows up again.
			if iter.WhatIsNext() == jsoniter.NilValue {
				return false
			}
			iter.ReadArrayCB(podCallback)
		} else {
			iter.Skip()
		}
		return true
	})
}

// isExpired reports whether a pod is over and all its containers, including
// init containers and native sidecars, terminated before the cutoffTime.
func isExpired(status *kubernetes.Status, cutoffTime time.Time) bool {
	if status.Phase == "Running" || status.Phase == "Pending" {
		return false
	}
	// AllContainers is only filled in after decoding
	for _, ctr := range slices.Concat(status.InitContainers, status.Containers) {
		// A container that never started has no logs to collect. It stays
		// waiting forever when an init container fails.
		if ctr.IsPending() {
			continue
		}
		if ctr.State.Terminated == nil ||
			ctr.State.Terminated.FinishedAt.IsZero() ||
			ctr.State.Terminated.FinishedAt.After(cutoffTime) {
			return false
		}
	}
	return true
}
