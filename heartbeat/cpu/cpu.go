// This file is licensed under the MIT License.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright © 2015 Kentaro Kuribayashi <kentarok@gmail.com>
// Copyright 2014-present Datadog, Inc.

package cpu

type Cpu struct{}

const name = "cpu"

func (c *Cpu) Name() string {
	return name
}

func (c *Cpu) Collect() (result any, err error) {
	result, err = getCpuInfo()
	return
}
