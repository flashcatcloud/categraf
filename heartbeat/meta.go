package heartbeat

import (
	"flashcat.cloud/categraf/heartbeat/cpu"
	"flashcat.cloud/categraf/heartbeat/filesystem"
	"flashcat.cloud/categraf/heartbeat/memory"
	"flashcat.cloud/categraf/heartbeat/network"
	"flashcat.cloud/categraf/heartbeat/platform"

	"github.com/elastic/go-sysinfo"
)

type (
	SystemInfo struct {
		CPU        any `json:"cpu"`
		Memory     any `json:"memory"`
		Network    any `json:"network"`
		Platform   any `json:"platform"`
		Filesystem any `json:"filesystem"`
	}
)

func collectSystemInfo() (*SystemInfo, error) {
	return collect()
}

func collect() (*SystemInfo, error) {
	si := &SystemInfo{}
	cpuInfo, err := new(cpu.Cpu).Collect()
	if err == nil {
		si.CPU = cpuInfo
	}

	memInfo, err := new(memory.Memory).Collect()
	if err == nil {
		si.Memory = memInfo
	}
	fs, err := new(filesystem.FileSystem).Collect()
	if err == nil {
		si.Filesystem = fs
	}
	net, err := new(network.Network).Collect()
	if err == nil {
		si.Network = net
	}
	pl, err := new(platform.Platform).Collect()
	if err == nil {
		si.Platform = pl

		// 为了不修改 platform 的结构体，这里直接修改 platform 的 map, platform 是复制的外部的 pkg
		if platformMap, ok := pl.(map[string]any); ok {
			if host, hostErr := sysinfo.Host(); hostErr == nil {
				info := host.Info()
				if info.OS != nil {
					platformMap["os_name"] = info.OS.Name
					platformMap["os_version"] = info.OS.Version
				}
			}
		}
	}

	return si, nil
}
