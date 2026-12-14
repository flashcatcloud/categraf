package snmp

import (
	"testing"

	"github.com/gosnmp/gosnmp"

	"flashcat.cloud/categraf/pkg/netx"
)

func TestAgentFamily(t *testing.T) {
	ipv4 := netx.NewFamilyPolicy(netx.FamilyIPv4, netx.SourceInstance)
	ipv6 := netx.NewFamilyPolicy(netx.FamilyIPv6, netx.SourcePlugin)
	compat := netx.NewFamilyPolicy(netx.FamilyIPv4, netx.SourceEnv)
	for _, tc := range []struct {
		policy    netx.FamilyPolicy
		agent     string
		transport string
		err       bool
	}{
		{netx.FamilyPolicy{}, "switch.example.com", "udp", false},
		{ipv6, "switch.example.com", "udp6", false},
		{ipv6, "tcp://switch.example.com:161", "tcp6", false},
		{ipv4, "udp6://switch.example.com:161", "", true},
		{ipv4, "[2001:db8::1]:161", "", true},
		{ipv6, "192.0.2.1", "", true},
		{compat, "udp6://[2001:db8::1]:161", "udp6", false},
		{compat, "switch.example.com", "udp4", false},
	} {
		err := checkAgentFamily(tc.policy, tc.agent)
		if tc.err != (err != nil) {
			t.Fatalf("%v %s: err=%v", tc.policy, tc.agent, err)
		}
		if err != nil {
			continue
		}
		gs := &GosnmpWrapper{GoSNMP: &gosnmp.GoSNMP{}}
		if err := gs.SetAgent(tc.agent, tc.policy); err != nil || gs.Transport != tc.transport {
			t.Fatalf("%v %s: transport=%q err=%v", tc.policy, tc.agent, gs.Transport, err)
		}
	}
}
