//go:build !no_ibex

package agent

import (
	"log"

	coreconfig "flashcat.cloud/categraf/config"
	"flashcat.cloud/categraf/ibex"
)

const ibexBuilt = true

type IbexAgent struct {
}

func NewIbexAgent() AgentModule {
	c := coreconfig.Config.Load()
	if c == nil || c.Ibex == nil || !c.Ibex.Enable {
		log.Println("I! ibex agent disabled!")
		return nil
	}
	return &IbexAgent{}
}

func (ia *IbexAgent) Start() error {
	ibex.Start()
	return nil
}

func (ia *IbexAgent) Stop() error {
	ibex.Stop()
	return nil
}

func (ia *IbexAgent) Reconfigure(old, next *coreconfig.ConfigType) {
	ibex.Reconfigure(old, next)
}
