package inputs

import (
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"flashcat.cloud/categraf/config"
	"flashcat.cloud/categraf/internal/nettest"
)

func TestHTTPProviderDNSAddressFamily(t *testing.T) {
	originalConfig, originalHostInfo := config.Config.Load(), config.HostInfo
	config.Config.Store(&config.ConfigType{})
	config.HostInfo = &config.HostInfoCache{}
	t.Cleanup(func() { config.Config.Store(originalConfig); config.HostInfo = originalHostInfo })
	ipv4, ipv6, auto := "ipv4", "ipv6", "auto"
	for _, tc := range []struct {
		name, env string
		global    config.Global
		noAAAA    bool
	}{
		{"false", "false", config.Global{}, false},
		{"true", "true", config.Global{}, true},
		{"global-ipv4", "false", config.Global{IPFamily: &ipv4}, true},
		{"module-ipv4-over-global-ipv6", "false", config.Global{IPFamily: &ipv6, NetworkOverrides: map[string]string{config.ModuleAgentHTTPProvider: ipv4}}, true},
		{"module-auto-shields-env", "true", config.Global{NetworkOverrides: map[string]string{config.ModuleAgentHTTPProvider: auto}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("PREFER_IPV4_STACK", tc.env)
			if err := config.FreezeNetworkFamily(tc.global); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(config.ResetNetworkFamily)
			counts := nettest.ObserveDNS(t, "provider.invalid.", net.IPv4(127, 0, 0, 1), nil)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("X-Test") != "preserved" {
					t.Error("lost configured headers")
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"version":"test","configs":{}}`))
			}))
			defer server.Close()
			provider := &HTTPProvider{RemoteUrl: strings.Replace(server.URL, "127.0.0.1", "provider.invalid.", 1), Headers: []string{"X-Test", "preserved"}}
			if err := provider.check(); err != nil {
				t.Fatal(err)
			}
			defer provider.client.CloseIdleConnections()
			if _, err := provider.doReq(config.Config.Load()); err != nil {
				t.Fatal(err)
			}
			a, aaaa := counts()
			wantAAAA := int64(1)
			if tc.noAAAA {
				wantAAAA = 0
			}
			if a != 1 || aaaa != wantAAAA {
				t.Fatalf("A=%d AAAA=%d", a, aaaa)
			}
		})
	}
}
