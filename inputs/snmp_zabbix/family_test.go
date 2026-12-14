package snmp_zabbix

import (
	"net"
	"testing"
	"time"

	"flashcat.cloud/categraf/internal/nettest"
	"flashcat.cloud/categraf/pkg/netx"
)

func TestAgentFamily(t *testing.T) {
	t.Setenv("PREFER_IPV4_STACK", "false")
	nettest.ObserveDNS(t, "switch.example.com.", net.IPv4(127, 0, 0, 1), net.IPv6loopback)
	ipv4 := netx.NewFamilyPolicy(netx.FamilyIPv4, netx.SourceInstance)
	ipv6 := netx.NewFamilyPolicy(netx.FamilyIPv6, netx.SourceInstance)
	compat := netx.NewFamilyPolicy(netx.FamilyIPv4, netx.SourceEnv)
	for _, tc := range []struct {
		policy    netx.FamilyPolicy
		agent     string
		transport string
		err       bool
	}{
		{netx.FamilyPolicy{}, "switch.example.com.", "udp", false},
		{ipv6, "switch.example.com.:161", "udp6", false},
		{ipv4, "udp6://switch.example.com.:161", "", true},
		{ipv4, "[2001:db8::1]:161", "", true},
		{ipv6, "192.0.2.0/30", "", true},
		{compat, "udp6://[::1]:161", "udp6", false},
		{compat, "switch.example.com.", "udp4", false},
	} {
		ins := &Instance{Agents: []string{tc.agent}, Port: 161, Version: 2, Timeout: time.Second}
		ins.SetFamilyPolicy(tc.policy)
		cfg, err := NewConfig(ins)
		if tc.err != (err != nil) {
			t.Fatalf("%v %s: err=%v", tc.policy, tc.agent, err)
		}
		if err != nil {
			continue
		}
		m := &SNMPClientManager{config: cfg}
		client, err := m.createClient(cfg.GetAgentAddress(cfg.Agents[0]))
		if err != nil || client.Transport != tc.transport {
			t.Fatalf("%v %s: transport=%v err=%v", tc.policy, tc.agent, client, err)
		}
	}
}
