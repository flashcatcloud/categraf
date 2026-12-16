package config

import (
	"net"
	"testing"

	"flashcat.cloud/categraf/internal/nettest"
)

func TestOutboundIPWithoutActiveConfig(t *testing.T) {
	previous := Config.Swap(nil)
	t.Cleanup(func() { Config.Store(previous) })
	if ip, err := GetOutboundIP(); err == nil || ip != nil {
		t.Fatalf("GetOutboundIP without config = %v, %v", ip, err)
	}
}

func TestOutboundIPDNSAddressFamily(t *testing.T) {
	original := Config.Load()
	t.Cleanup(func() { Config.Store(original) })
	for _, value := range []string{"", "false", "TRUE", "true"} {
		t.Run("env="+value, func(t *testing.T) {
			// InitConfig in other tests freezes the environment; capture it afresh.
			resetNetworkFamily(t)
			t.Setenv("PREFER_IPV4_STACK", value)
			counts := nettest.ObserveDNS(t, "probe.invalid.", net.IPv4(127, 0, 0, 1), nil)
			Config.Store(&ConfigType{Writers: []WriterOption{{Url: "http://probe.invalid.:18080/write"}}})
			// Exercise startup and repeated refreshes, independently of HTTP pools.
			for i := 0; i < 5; i++ {
				ip, err := GetOutboundIP()
				if err != nil || !ip.Equal(net.IPv4(127, 0, 0, 1)) {
					t.Fatalf("GetOutboundIP = %v, %v", ip, err)
				}
			}
			a, aaaa := counts()
			wantAAAA := int64(5)
			if value == "true" {
				wantAAAA = 0
			}
			if a != 5 || aaaa != wantAAAA {
				t.Fatalf("A=%d AAAA=%d, want A=5 AAAA=%d", a, aaaa, wantAAAA)
			}
		})
	}
}
