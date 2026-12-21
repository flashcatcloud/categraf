package apache

import (
	"fmt"
	"strings"

	"github.com/go-kit/log"
	"github.com/go-kit/log/level"

	"flashcat.cloud/categraf/config"
	"flashcat.cloud/categraf/inputs"
	"flashcat.cloud/categraf/inputs/apache/exporter"
	"flashcat.cloud/categraf/pkg/logx"
	"flashcat.cloud/categraf/types"
)

const inputName = "apache"

type Apache struct {
	config.PluginConfig
	Instances []*Instance `toml:"instances"`
}

type Instance struct {
	config.InstanceConfig
	LogLevel string `toml:"log_level"`
	exporter.Config

	e *exporter.Exporter

	logger log.Logger
}

var _ inputs.Input = new(Apache)
var _ inputs.SampleGatherer = new(Instance)
var _ inputs.InstancesGetter = new(Apache)

func init() {
	inputs.Add(inputName, func() inputs.Input {
		return &Apache{}
	})
}

func (a *Apache) Clone() inputs.Input {
	return &Apache{}
}

func (a *Apache) Name() string {
	return inputName
}

func (a *Apache) GetInstances() []inputs.Instance {
	ret := make([]inputs.Instance, len(a.Instances))
	for i := 0; i < len(a.Instances); i++ {
		ret[i] = a.Instances[i]
	}
	return ret
}

func (a *Apache) Drop() {

	for _, i := range a.Instances {
		if i == nil {
			continue
		}

		if i.e != nil {
			i.e.Close()
		}
	}
}

// 根据字符串配置获取对应的日志级别过滤器
func getLevelFilter(logLevel string) level.Option {
	switch strings.ToLower(logLevel) {
	case "debug":
		return level.AllowDebug()
	case "info":
		return level.AllowInfo()
	case "warn":
		return level.AllowWarn()
	case "error":
		return level.AllowError()
	default:
		return level.AllowInfo() // 默认Info级别
	}
}

func (ins *Instance) Init() error {
	if len(ins.ScrapeURI) == 0 {
		return types.ErrInstancesEmpty
	}

	// log_level 只在配置时收紧进程级别，未配置时跟随 [log] level
	var logger log.Logger = logx.GoKit(logx.Plugin(inputName))
	if ins.LogLevel != "" {
		logger = level.NewFilter(logger, getLevelFilter(ins.LogLevel))
	}
	ins.logger = logger

	e, err := exporter.New(logger, &ins.Config, ins.FamilyPolicy())
	if err != nil {
		return fmt.Errorf("could not instantiate apache exporter: %v", err)
	}

	ins.e = e
	return nil

}

func (ins *Instance) Gather(slist *types.SampleList) {

	//  collect
	err := inputs.Collect(ins.e, slist)
	if err != nil {
		_ = level.Error(ins.logger).Log("msg", "failed to collect metrics", "err", err)
	}
}
