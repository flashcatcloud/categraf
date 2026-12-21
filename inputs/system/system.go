package system

import (
	"os"
	"strings"

	"flashcat.cloud/categraf/config"
	"flashcat.cloud/categraf/inputs"
	"flashcat.cloud/categraf/pkg/logx"
	"flashcat.cloud/categraf/types"
	"github.com/shirou/gopsutil/v4/cpu"
	"github.com/shirou/gopsutil/v4/host"
	"github.com/shirou/gopsutil/v4/load"
)

const inputName = "system"

type SystemStats struct {
	config.PluginConfig
	CollectUserNumber bool `toml:"collect_user_number"`
}

func init() {
	inputs.Add(inputName, func() inputs.Input {
		return &SystemStats{}
	})
}

func (s *SystemStats) Clone() inputs.Input {
	return &SystemStats{}
}

func (s *SystemStats) Name() string {
	return inputName
}

func (s *SystemStats) Gather(slist *types.SampleList) {
	loadavg, err := load.Avg()
	if err != nil && !strings.Contains(err.Error(), "not implemented") {
		logx.Errorf("failed to gather system load: %v", err)
		return
	}

	numCPUs, err := cpu.Counts(true)
	if err != nil {
		logx.Errorf("failed to gather cpu number: %v", err)
		return
	}

	fields := map[string]interface{}{
		"load1":        loadavg.Load1,
		"load5":        loadavg.Load5,
		"load15":       loadavg.Load15,
		"n_cpus":       numCPUs,
		"load_norm_1":  loadavg.Load1 / float64(numCPUs),
		"load_norm_5":  loadavg.Load5 / float64(numCPUs),
		"load_norm_15": loadavg.Load15 / float64(numCPUs),
	}

	uptime, err := host.Uptime()
	if err != nil {
		logx.Errorf("failed to get host uptime: %v", err)
	} else {
		fields["uptime"] = uptime
	}

	if s.CollectUserNumber {
		users, err := host.Users()
		if err == nil {
			fields["n_users"] = len(users)
		} else if os.IsNotExist(err) {
			logx.Warnf("reading os users: %v", err)
		} else if os.IsPermission(err) {
			logx.Warnf("reading os users: %v", err)
		}
	}

	hostInfo, err := host.Info()
	if err != nil {
		logx.Errorf("failed to gather host info: %v", err)
	} else {
		slist.PushSample(inputName, "info", 1, map[string]string{
			"kernel_version": hostInfo.KernelVersion,
			"os_name":        hostInfo.Platform,
			"os_version":     hostInfo.PlatformVersion,
			"hostname":       hostInfo.Hostname,
			"host_ip":        config.Config.Load().GetHostIP(),
		})
	}

	slist.PushSamples(inputName, fields)
}
