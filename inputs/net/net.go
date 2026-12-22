package net

import (
	"fmt"
	"net"

	"flashcat.cloud/categraf/config"
	"flashcat.cloud/categraf/inputs"
	"flashcat.cloud/categraf/inputs/system"
	"flashcat.cloud/categraf/pkg/filter"
	"flashcat.cloud/categraf/pkg/logx"
	"flashcat.cloud/categraf/types"
)

const inputName = "net"

type NetIOStats struct {
	ps system.PS

	config.PluginConfig
	CollectProtocolStats bool     `toml:"collect_protocol_stats"`
	Interfaces           []string `toml:"interfaces"`

	interfaceFilters filter.Filter

	EnableLoopbackStats bool `toml:"enable_loopback_stats"`
	EnableLinkDownStats bool `toml:"enable_link_down_stats"`
}

func init() {
	ps := system.NewSystemPS()
	inputs.Add(inputName, func() inputs.Input {
		return &NetIOStats{
			ps: ps,
		}
	})
}

func (s *NetIOStats) Clone() inputs.Input {
	return &NetIOStats{
		ps: system.NewSystemPS(),
	}
}

func (s *NetIOStats) Name() string {
	return inputName
}

func (s *NetIOStats) Init() error {
	var err error

	if len(s.Interfaces) > 0 {
		s.interfaceFilters, err = filter.Compile(s.Interfaces)
		if err != nil {
			return fmt.Errorf("error compiling interfaces filter: %s", err)
		}
	}

	return nil
}

func (s *NetIOStats) Gather(slist *types.SampleList) {
	netio, err := s.ps.NetIO()
	if err != nil {
		logx.Errorf("failed to get net io metrics: %v", err)
		return
	}

	interfaces, err := net.Interfaces()
	if err != nil {
		logx.Errorf("failed to list interfaces: %v", err)
		return
	}

	interfacesByName := map[string]net.Interface{}
	for _, iface := range interfaces {
		interfacesByName[iface.Name] = iface
	}

	for _, io := range netio {
		if len(s.Interfaces) > 0 {
			var found bool

			if s.interfaceFilters.Match(io.Name) {
				found = true
			}

			if !found {
				continue
			}
		}

		iface, ok := interfacesByName[io.Name]
		if !ok {
			continue
		}

		if !s.EnableLoopbackStats && (iface.Flags&net.FlagLoopback == net.FlagLoopback) {
			continue
		}

		if !s.EnableLinkDownStats && (iface.Flags&net.FlagUp == 0) {
			continue
		}

		tags := map[string]string{
			"interface": io.Name,
		}

		fields := map[string]interface{}{
			"bytes_sent":   io.BytesSent,
			"bits_sent":    io.BytesSent * 8,
			"bytes_recv":   io.BytesRecv,
			"bits_recv":    io.BytesRecv * 8,
			"packets_sent": io.PacketsSent,
			"packets_recv": io.PacketsRecv,
			"err_in":       io.Errin,
			"err_out":      io.Errout,
			"drop_in":      io.Dropin,
			"drop_out":     io.Dropout,
		}

		speed, err := Speed(iface.Name)
		if err == nil && speed >= 0 {
			fields["speed"] = speed
		} else {
			fields["speed"] = -2
		}

		slist.PushSamples(inputName, fields, tags)
	}
}
