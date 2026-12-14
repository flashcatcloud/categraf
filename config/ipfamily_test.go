package config

import (
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"flashcat.cloud/categraf/internal/nettest"
	"flashcat.cloud/categraf/pkg/cfg"
	"flashcat.cloud/categraf/pkg/netx"
)

func strPtr(s string) *string { return &s }

func resetNetworkFamily(t *testing.T) {
	t.Helper()
	original := networkFamily.Load()
	networkFamily.Store(nil)
	t.Cleanup(func() { networkFamily.Store(original) })
}

func TestFreezeNetworkFamilyValidation(t *testing.T) {
	resetNetworkFamily(t)
	f := false
	for _, tc := range []struct {
		name string
		g    Global
		err  string
	}{
		{"unset", Global{}, ""},
		{"valid", Global{IPFamily: strPtr("ipv6"), IPFamilyStrict: &f, NetworkOverrides: map[string]string{"agent.writer": "ipv4", "logs.kafka": "auto"}}, ""},
		{"empty global", Global{IPFamily: strPtr("")}, "global.ip_family"},
		{"upper case", Global{IPFamily: strPtr("IPv4")}, "global.ip_family"},
		{"unknown module", Global{NetworkOverrides: map[string]string{"input.prometheus": "ipv4", "agent.writer": "ipv4"}}, "unknown module(s) input.prometheus"},
		{"bad override", Global{NetworkOverrides: map[string]string{"logs.http": ""}}, `global.network_overrides["logs.http"]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := FreezeNetworkFamily(tc.g)
			if tc.err == "" && err != nil {
				t.Fatal(err)
			}
			if tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err)) {
				t.Fatalf("err = %v, want %q", err, tc.err)
			}
		})
	}
}

func TestModuleFamilyPrecedence(t *testing.T) {
	resetNetworkFamily(t)
	t.Setenv("PREFER_IPV4_STACK", "true")
	f := false
	if err := FreezeNetworkFamily(Global{
		IPFamily:         strPtr("ipv6"),
		IPFamilyStrict:   &f,
		NetworkOverrides: map[string]string{ModuleAgentPrometheus: "ipv4", ModuleLogsKafka: "auto"},
	}); err != nil {
		t.Fatal(err)
	}
	// The environment is captured at freeze time.
	t.Setenv("PREFER_IPV4_STACK", "false")
	for name, want := range map[string]struct {
		family netx.Family
		source netx.Source
	}{
		ModuleAgentWriter:     {netx.FamilyIPv6, netx.SourceGlobal},
		ModuleAgentPrometheus: {netx.FamilyIPv4, netx.SourceModule},
		ModuleLogsKafka:       {netx.FamilyAuto, netx.SourceModule},
	} {
		p, err := ModuleFamily(name)
		if err != nil || p.Family() != want.family || p.Source() != want.source {
			t.Fatalf("%s: %v %v", name, p, err)
		}
	}
	if p := MustModuleFamily(ModuleLogsKafka); !p.ShieldsEnv() {
		t.Fatalf("auto override should shield the captured environment: %v", p)
	}
	if IPFamilyStrict() {
		t.Fatal("strict should be false")
	}
	if _, err := ModuleFamily("input.prometheus"); err == nil {
		t.Fatal("unknown module accepted")
	}
	p, err := ResolveFamily(netx.FamilyScope{Source: netx.SourceInstance}, netx.FamilyScope{Source: netx.SourcePlugin, Value: strPtr("ipv4")})
	if err != nil || p.Family() != netx.FamilyIPv4 || p.Source() != netx.SourcePlugin {
		t.Fatalf("plugin policy: %v %v", p, err)
	}
	p, _ = ResolveFamily(netx.FamilyScope{Source: netx.SourceInstance})
	if p.Family() != netx.FamilyIPv6 || p.Source() != netx.SourceGlobal {
		t.Fatalf("inherit global: %v", p)
	}
}

func TestModuleFamilyEnvOnly(t *testing.T) {
	resetNetworkFamily(t)
	t.Setenv("PREFER_IPV4_STACK", "true")
	if err := FreezeNetworkFamily(Global{}); err != nil {
		t.Fatal(err)
	}
	p := MustModuleFamily(ModuleAgentHeartbeat)
	if !p.Compatibility() || p.Family() != netx.FamilyIPv4 || !IPFamilyStrict() {
		t.Fatalf("env policy: %v strict=%t", p, IPFamilyStrict())
	}
}

func TestLoadIPFamilyFromTOML(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		family     *string
		err        bool
	}{
		{"missing", "[global]\nhostname = \"x\"\n", nil, false},
		{"set", "[global]\nip_family = \"ipv4\"\nip_family_strict = false\n[global.network_overrides]\n\"agent.writer\" = \"ipv6\"\n", strPtr("ipv4"), false},
		{"empty", "[global]\nip_family = \"\"\n", strPtr(""), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetNetworkFamily(t)
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte(tc.body), 0o600); err != nil {
				t.Fatal(err)
			}
			var c ConfigType
			if err := cfg.LoadConfigByDir(dir, &c); err != nil {
				t.Fatal(err)
			}
			if (c.Global.IPFamily == nil) != (tc.family == nil) || (tc.family != nil && *c.Global.IPFamily != *tc.family) {
				t.Fatalf("IPFamily = %v", c.Global.IPFamily)
			}
			err := FreezeNetworkFamily(c.Global)
			if (err != nil) != tc.err {
				t.Fatalf("freeze: %v", err)
			}
			if tc.name == "set" && (MustModuleFamily(ModuleAgentWriter).Family() != netx.FamilyIPv6 || IPFamilyStrict()) {
				t.Fatalf("overrides not loaded: %v", c.Global)
			}
		})
	}
}

func TestOutboundIPFollowsWriterFamily(t *testing.T) {
	original := Config
	t.Cleanup(func() { Config = original })
	t.Setenv("PREFER_IPV4_STACK", "")
	for _, tc := range []struct {
		name    string
		g       Global
		a, aaaa int64
	}{
		{"global ipv4", Global{IPFamily: strPtr("ipv4")}, 3, 0},
		{"writer override ipv4", Global{IPFamily: strPtr("ipv6"), NetworkOverrides: map[string]string{ModuleAgentWriter: "ipv4"}}, 3, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetNetworkFamily(t)
			if err := FreezeNetworkFamily(tc.g); err != nil {
				t.Fatal(err)
			}
			counts := nettest.ObserveDNS(t, "probe.invalid.", net.IPv4(127, 0, 0, 1), net.IPv6loopback)
			Config = &ConfigType{Writers: []WriterOption{{Url: "http://probe.invalid.:18080/write"}}}
			for i := 0; i < 3; i++ {
				ip, err := GetOutboundIP()
				if err != nil || !ip.Equal(net.IPv4(127, 0, 0, 1)) {
					t.Fatalf("GetOutboundIP = %v, %v", ip, err)
				}
			}
			if a, aaaa := counts(); a != tc.a || aaaa != tc.aaaa {
				t.Fatalf("A=%d AAAA=%d, want A=%d AAAA=%d", a, aaaa, tc.a, tc.aaaa)
			}
		})
	}
	t.Run("global ipv6", func(t *testing.T) {
		resetNetworkFamily(t)
		if err := FreezeNetworkFamily(Global{IPFamily: strPtr("ipv6")}); err != nil {
			t.Fatal(err)
		}
		if l, err := net.ListenPacket("udp6", "[::1]:0"); err != nil {
			t.Skipf("IPv6 loopback unavailable: %v", err)
		} else {
			l.Close()
		}
		counts := nettest.ObserveDNS(t, "probe.invalid.", net.IPv4(127, 0, 0, 1), net.IPv6loopback)
		Config = &ConfigType{Writers: []WriterOption{{Url: "http://probe.invalid.:18080/write"}}}
		ip, err := GetOutboundIP()
		if err != nil || !ip.Equal(net.IPv6loopback) {
			t.Fatalf("GetOutboundIP = %v, %v", ip, err)
		}
		if a, aaaa := counts(); a != 0 || aaaa != 1 {
			t.Fatalf("A=%d AAAA=%d, want AAAA only", a, aaaa)
		}
	})
	t.Run("probe failure does not cross family", func(t *testing.T) {
		resetNetworkFamily(t)
		if err := FreezeNetworkFamily(Global{IPFamily: strPtr("ipv4")}); err != nil {
			t.Fatal(err)
		}
		// Only an AAAA record exists, so the IPv4 probe fails and falls back
		// to local interfaces without a dual-stack retry.
		counts := nettest.ObserveDNS(t, "probe.invalid.", nil, net.IPv6loopback)
		Config = &ConfigType{Writers: []WriterOption{{Url: "http://probe.invalid.:18080/write"}}}
		ip, err := GetOutboundIP()
		if err == nil && ip.To4() == nil {
			t.Fatalf("fallback returned non-IPv4 address %v", ip)
		}
		if a, aaaa := counts(); a != 1 || aaaa != 0 {
			t.Fatalf("A=%d AAAA=%d, want A=1 AAAA=0", a, aaaa)
		}
	})
}

func TestPickLocalIP(t *testing.T) {
	addrs := []net.Addr{
		&net.IPAddr{IP: net.IPv4(10, 9, 9, 9)}, // not *net.IPNet: must be skipped, not panic
		&net.IPNet{IP: net.IPv4(127, 0, 0, 1), Mask: net.CIDRMask(8, 32)},
		&net.IPNet{IP: net.IPv6loopback, Mask: net.CIDRMask(128, 128)},
		&net.IPNet{IP: net.IPv4(169, 254, 1, 2), Mask: net.CIDRMask(16, 32)},
		&net.IPNet{IP: net.ParseIP("fe80::1"), Mask: net.CIDRMask(64, 128)},
		&net.IPNet{IP: net.ParseIP("2001:db8::10"), Mask: net.CIDRMask(64, 128)},
		&net.IPNet{IP: net.IPv4(192, 168, 1, 10), Mask: net.CIDRMask(24, 32)},
	}
	iter := func(list []net.Addr) func(func(net.Addr) bool) {
		return func(yield func(net.Addr) bool) {
			for _, a := range list {
				if !yield(a) {
					return
				}
			}
		}
	}
	for _, tc := range []struct {
		policy netx.FamilyPolicy
		want   string
	}{
		{netx.FamilyPolicy{}, "192.168.1.10"},
		{netx.NewFamilyPolicy(netx.FamilyAuto, netx.SourceGlobal), "192.168.1.10"},
		{netx.NewFamilyPolicy(netx.FamilyIPv4, netx.SourceGlobal), "192.168.1.10"},
		{netx.NewFamilyPolicy(netx.FamilyIPv6, netx.SourceGlobal), "2001:db8::10"},
	} {
		ip, err := pickLocalIP(tc.policy, iter(addrs))
		if err != nil || ip.String() != tc.want {
			t.Fatalf("%v: %v %v", tc.policy, ip, err)
		}
	}
	if _, err := pickLocalIP(netx.NewFamilyPolicy(netx.FamilyIPv6, netx.SourceGlobal), iter(addrs[:5])); err == nil {
		t.Fatal("link-local IPv6 must not be used as identity")
	}
}

func TestCheckModuleSupport(t *testing.T) {
	f := false
	for _, tc := range []struct {
		name   string
		env    string
		g      Global
		reject bool
	}{
		{"unset", "", Global{}, false},
		{"env compatibility is supported", "true", Global{}, false},
		{"global ipv6 strict", "", Global{IPFamily: strPtr("ipv6")}, true},
		{"global ipv6 relaxed", "", Global{IPFamily: strPtr("ipv6"), IPFamilyStrict: &f}, false},
		{"module ipv6 ignores relaxed", "", Global{IPFamilyStrict: &f, NetworkOverrides: map[string]string{ModuleAgentPrometheus: "ipv6"}}, true},
		{"ipv4 honored by env path", "true", Global{IPFamily: strPtr("ipv4")}, false},
		{"global ipv4 without env", "", Global{IPFamily: strPtr("ipv4")}, true},
		{"auto without env", "", Global{IPFamily: strPtr("auto")}, false},
		{"global auto cannot shield env", "true", Global{IPFamily: strPtr("auto")}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetNetworkFamily(t)
			t.Setenv("PREFER_IPV4_STACK", tc.env)
			if err := FreezeNetworkFamily(tc.g); err != nil {
				t.Fatal(err)
			}
			err := CheckModuleSupport(ModuleAgentPrometheus, "test")
			if (err != nil) != tc.reject {
				t.Fatalf("err = %v, reject = %t", err, tc.reject)
			}
		})
	}
}
