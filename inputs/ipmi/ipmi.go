package ipmi

import (
	"flashcat.cloud/categraf/config"
	"flashcat.cloud/categraf/inputs"
)

const (
	inputName = "ipmi"
)

type Ipmi struct {
	config.PluginConfig
	Instances []*Instance `toml:"instances"`
}

func init() {
	inputs.Add(inputName, func() inputs.Input {
		return &Ipmi{}
	})
}

func (i *Ipmi) Clone() inputs.Input {
	return &Ipmi{}
}

func (c *Ipmi) Name() string {
	return inputName
}

func (c *Ipmi) GetInstances() []inputs.Instance {
	ret := make([]inputs.Instance, len(c.Instances))
	for i := range c.Instances {
		ret[i] = c.Instances[i]
	}
	return ret
}

func (c *Ipmi) Drop() {
	for i := range c.Instances {
		c.Instances[i].Drop()
	}
}
