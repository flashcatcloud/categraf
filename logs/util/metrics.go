//go:build !no_logs

package util

import (
	"errors"

	"github.com/prometheus/client_golang/prometheus"

	"flashcat.cloud/categraf/pkg/logx"
)

// RegisterCollector reuses an existing metric so that updates still reach
// the collector exposed by the registry.
func RegisterCollector[T prometheus.Collector](reg prometheus.Registerer, c T) T {
	if err := reg.Register(c); err != nil {
		if are, ok := errors.AsType[prometheus.AlreadyRegisteredError](err); ok {
			if existing, ok := are.ExistingCollector.(T); ok {
				return existing
			}
			logx.Warnf("collector already registered with mismatched type: %T", are.ExistingCollector)
			return c
		}
		logx.Warnf("failed to register logs metric: %v", err)
	}
	return c
}
