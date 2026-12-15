//go:build !no_logs

// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package listener

import (
	"fmt"

	logsconfig "flashcat.cloud/categraf/config/logs"
	"flashcat.cloud/categraf/logs/pipeline"
	"flashcat.cloud/categraf/logs/restart"
)

// Bind reserves the configured socket synchronously. The agent starts
// accepting traffic only after all sockets have been bound successfully.
func Bind(provider pipeline.Provider, source *logsconfig.LogSource, frameSize int) (restart.Restartable, error) {
	switch source.Config.Type {
	case logsconfig.TCPType:
		l := newTCPListener(provider, source, frameSize)
		if err := l.startListener(); err != nil {
			return nil, err
		}
		return l, nil
	case logsconfig.UDPType:
		l := &UDPListener{pipelineProvider: provider, source: source, frameSize: frameSize}
		conn, err := l.newUDPConnection()
		if err != nil {
			return nil, err
		}
		l.conn = conn
		return l, nil
	default:
		return nil, fmt.Errorf("unsupported log listener type")
	}
}
