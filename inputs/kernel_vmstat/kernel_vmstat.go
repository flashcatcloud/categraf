//go:build linux
// +build linux

package kernel_vmstat

import (
	"bytes"
	"fmt"
	"os"
	"strconv"

	"flashcat.cloud/categraf/config"
	"flashcat.cloud/categraf/inputs"
	"flashcat.cloud/categraf/pkg/logx"
	"flashcat.cloud/categraf/types"
)

const inputName = "kernel_vmstat"

type KernelVmstat struct {
	config.PluginConfig
	WhiteList map[string]int `toml:"white_list"`

	statFile string
}

func init() {
	inputs.Add(inputName, func() inputs.Input {
		return &KernelVmstat{
			statFile: "/proc/vmstat",
		}
	})
}

func (s *KernelVmstat) Clone() inputs.Input {
	return &KernelVmstat{
		statFile: "/proc/vmstat",
	}
}

func (s *KernelVmstat) Name() string {
	return inputName
}

func (s *KernelVmstat) Gather(slist *types.SampleList) {
	data, err := s.getProcVmstat()
	if err != nil {
		logx.Errorf("failed to gather vmstat: %v", err)
		return
	}

	fields := make(map[string]interface{})

	dataFields := bytes.Fields(data)
	for i, field := range dataFields {
		// dataFields is an array of {"stat1_name", "stat1_value", "stat2_name",
		// "stat2_value", ...}
		// We only want the even number index as that contain the stat name.
		if i%2 == 0 {
			// Convert the stat value into an integer.
			m, err := strconv.ParseInt(string(dataFields[i+1]), 10, 64)
			if err != nil {
				logx.Debugf("failed to parse vmstat field: %v", string(dataFields[i]))
				continue
			}

			key := string(field)
			if need, has := s.WhiteList[key]; has && need == 1 {
				fields[key] = m
			}
		}
	}

	slist.PushSamples(inputName, fields)
}

func (s *KernelVmstat) getProcVmstat() ([]byte, error) {
	if _, err := os.Stat(s.statFile); os.IsNotExist(err) {
		return nil, fmt.Errorf("%s does not exist", s.statFile)
	} else if err != nil {
		return nil, err
	}

	data, err := os.ReadFile(s.statFile)
	if err != nil {
		return nil, err
	}

	return data, nil
}
