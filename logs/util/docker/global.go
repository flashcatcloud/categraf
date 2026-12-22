//go:build !no_logs

// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package docker

import (
	"context"
	"sync"
	"time"

	"flashcat.cloud/categraf/config"
	"flashcat.cloud/categraf/logs/util/containers"
	"flashcat.cloud/categraf/pkg/logx"
	"flashcat.cloud/categraf/pkg/netx"
	"flashcat.cloud/categraf/pkg/retry"
)

var (
	globalDockerUtil      *DockerUtil
	globalDockerUtilMutex sync.Mutex
	globalFamily          netx.FamilyPolicy
	invalidationInterval  = 5 * time.Minute
)

// GetDockerUtilWithRetrier returns a ready to use DockerUtil or a retrier
func GetDockerUtilWithRetrier() (*DockerUtil, *retry.Retrier) {
	globalDockerUtilMutex.Lock()
	defer globalDockerUtilMutex.Unlock()
	family := config.MustModuleFamily(config.ModuleLogsDocker)
	if globalDockerUtil == nil || family != globalFamily {
		if globalDockerUtil != nil && globalDockerUtil.cli != nil {
			_ = globalDockerUtil.cli.Close()
		}
		globalFamily = family
		globalDockerUtil = &DockerUtil{}
		globalDockerUtil.initRetry.SetupRetrier(&retry.Config{ //nolint:errcheck
			Name:              "dockerutil",
			AttemptMethod:     globalDockerUtil.init,
			Strategy:          retry.Backoff,
			InitialRetryDelay: 1 * time.Second,
			MaxRetryDelay:     5 * time.Minute,
		})
	}
	if err := globalDockerUtil.initRetry.TriggerRetry(); err != nil {
		logx.Debugf("Docker init error: %s", err)
		return nil, &globalDockerUtil.initRetry
	}
	return globalDockerUtil, nil
}

// GetDockerUtil returns a ready to use DockerUtil. It is backed by a shared singleton.
func GetDockerUtil() (*DockerUtil, error) {
	util, retirer := GetDockerUtilWithRetrier()
	if retirer != nil {
		return nil, retirer.LastError()
	}
	return util, nil
}

// EnableTestingMode creates a "mocked" DockerUtil you can use for unit
// tests that will hit on the docker inspect cache. Please note that all
// calls to the docker server will result in nil pointer exceptions.
func EnableTestingMode() {
	globalDockerUtilMutex.Lock()
	defer globalDockerUtilMutex.Unlock()
	globalFamily = config.MustModuleFamily(config.ModuleLogsDocker)
	globalDockerUtil = &DockerUtil{}
	globalDockerUtil.initRetry.SetupRetrier(&retry.Config{ //nolint:errcheck
		Name:     "dockerutil",
		Strategy: retry.JustTesting,
	})
}

// HostnameProvider docker implementation for the hostname provider
func HostnameProvider(ctx context.Context, options map[string]interface{}) (string, error) {
	du, err := GetDockerUtil()
	if err != nil {
		return "", err
	}
	return du.GetHostname(ctx)
}

// Config is an exported configuration object that is used when
// initializing the DockerUtil.
type Config struct {
	// CacheDuration is the amount of time we will cache the active docker
	// containers and cgroups. The actual raw metrics (e.g. MemRSS) will _not_
	// be cached but will be re-calculated on all calls to AllContainers.
	CacheDuration time.Duration
	// CollectNetwork enables network stats collection. This requires at least
	// one call to container.Inspect for new containers and reads from the
	// procfs for stats.
	CollectNetwork bool
	// Whitelist is a slice of filter strings in the form of key:regex where key
	// is either 'image' or 'name' and regex is a valid regular expression.
	Whitelist []string
	// Blacklist is the same as whitelist but for exclusion.
	Blacklist []string

	// internal use only
	filter *containers.Filter
}
