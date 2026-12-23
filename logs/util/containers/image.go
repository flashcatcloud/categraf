//go:build !no_logs

// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package containers

import (
	"errors"
	"strings"
)

var (
	// ErrEmptyImage is returned when image name argument is empty
	ErrEmptyImage = errors.New("empty image name")
	// ErrImageIsSha256 is returned when image name argument is a sha256
	ErrImageIsSha256 = errors.New("invalid image name (is a sha256)")
)

// SplitImageName splits a valid image name (from ResolveImageName) and returns:
//   - the "long image name" with registry and prefix, without tag
//   - the "short image name", without registry, prefix nor tag
//   - the image tag if present
//   - an error if parsing failed
func SplitImageName(image string) (string, string, string, error) {
	// See TestSplitImageName for supported formats (number 6 will surprise you!)
	if image == "" {
		return "", "", "", ErrEmptyImage
	}
	if strings.HasPrefix(image, "sha256:") {
		return "", "", "", ErrImageIsSha256
	}
	long := image
	if name, _, ok := strings.CutLast(long, "@sha"); ok && name != "" {
		// Remove @sha suffix when orchestrator is sha-pinning
		long = name
	}

	var tag string
	// A colon before the last slash belongs to the registry port
	if name, after, ok := strings.CutLast(long, ":"); ok && !strings.Contains(after, "/") {
		long, tag = name, after
	}
	short := long
	if _, base, ok := strings.CutLast(long, "/"); ok {
		// we have a prefix / registry
		short = base
	}
	return long, short, tag, nil
}
