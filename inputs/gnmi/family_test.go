package gnmi

import (
	"context"
	"strings"
	"testing"
	"time"

	"flashcat.cloud/categraf/pkg/netx"
)

func TestConfiguredFamilyConflicts(t *testing.T) {
	ipv4 := netx.NewFamilyPolicy(netx.FamilyIPv4, netx.SourceInstance)
	for _, tc := range []struct {
		policy  netx.FamilyPolicy
		address string
		err     bool
	}{
		{ipv4, "[2001:db8::1]:57400", true},
		{netx.NewFamilyPolicy(netx.FamilyIPv6, netx.SourcePlugin), "192.0.2.1:57400", true},
		{ipv4, "192.0.2.1:57400", false},
		{ipv4, "device.example.com:57400", false},
		{netx.NewFamilyPolicy(netx.FamilyIPv4, netx.SourceEnv), "[2001:db8::1]:57400", false},
	} {
		c := &Instance{Addresses: []string{tc.address}}
		c.SetFamilyPolicy(tc.policy)
		err := c.Init()
		if tc.err != (err != nil && strings.Contains(err.Error(), "conflicts with ip_family")) {
			t.Fatalf("%v %s: err=%v", tc.policy, tc.address, err)
		}
		if err == nil {
			if c.icmpSettings().options.Family != tc.policy {
				t.Fatalf("ICMP options do not carry the policy")
			}
		}
	}
}

func TestICMPProbeRejectsOtherFamilyLiteral(t *testing.T) {
	o := icmpOptions{Count: 1, Timeout: time.Second, PacketInterval: time.Millisecond, Family: netx.NewFamilyPolicy(netx.FamilyIPv4, netx.SourceInstance)}
	if _, err := (nativeICMPProbe{}).Probe(context.Background(), "::1", o); err == nil || !strings.Contains(err.Error(), "conflicts with ip_family") {
		t.Fatalf("err=%v", err)
	}
}
