//go:build !no_prometheus

package prometheus

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"flashcat.cloud/categraf/internal/nettest"
	"flashcat.cloud/categraf/pkg/netx"
	commonconfig "github.com/prometheus/common/config"
	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/storage/remote"
)

// A configured IPv6 agent.prometheus policy covers remote write and its OAuth
// token refresh, querying only AAAA even with PREFER_IPV4_STACK=true.
func TestRemoteWriteIPv6Policy(t *testing.T) {
	for _, key := range []string{"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy"} {
		t.Setenv(key, "")
	}
	t.Setenv("PREFER_IPV4_STACK", "true")
	for _, roundRobin := range []bool{false, true} {
		t.Run(fmt.Sprint(roundRobin), func(t *testing.T) {
			counts := nettest.ObserveDNS(t, "example.com.", net.IPv4(127, 0, 0, 1), net.IPv6loopback)
			var tokens, writes atomic.Int32
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/token" {
					tokens.Add(1)
					w.Header().Set("Content-Type", "application/json")
					fmt.Fprint(w, `{"access_token":"fixture","token_type":"Bearer","expires_in":1}`)
					return
				}
				writes.Add(1)
				w.WriteHeader(204)
			}))
			l, err := net.Listen("tcp6", "[::1]:0")
			if err != nil {
				t.Skipf("IPv6 loopback unavailable: %v", err)
			}
			server.Listener.Close()
			server.Listener = l
			server.Start()
			defer server.Close()
			port := server.Listener.Addr().(*net.TCPAddr).Port
			endpoint := fmt.Sprintf("http://example.com.:%d", port)
			policy, closePolicy := newNetworkPolicyFor(netx.NewFamilyPolicy(netx.FamilyIPv6, netx.SourceModule))
			defer closePolicy()
			httpConfig := commonconfig.DefaultHTTPClientConfig
			httpConfig.OAuth2 = &commonconfig.OAuth2{ClientID: "fixture", ClientSecret: "secret", TokenURL: endpoint + "/token"}
			parsed, _ := url.Parse(endpoint + "/write")
			client, err := remote.NewWriteClient("fixture", &remote.ClientConfig{URL: &commonconfig.URL{URL: parsed}, Timeout: model.Duration(time.Second), HTTPClientConfig: httpConfig, RoundRobinDNS: roundRobin, NetworkPolicy: policy})
			if err != nil {
				t.Fatal(err)
			}
			for i := 0; i < 2; i++ {
				if _, err := client.Store(context.Background(), nil, i); err != nil {
					t.Fatal(err)
				}
			}
			a, aaaa := counts()
			if writes.Load() != 2 || tokens.Load() == 0 || a != 0 || aaaa == 0 {
				t.Fatalf("writes=%d refreshes=%d A=%d AAAA=%d", writes.Load(), tokens.Load(), a, aaaa)
			}
		})
	}
}

func TestNetworkPolicyForAutoKeepsDefaults(t *testing.T) {
	policy, closePolicy := newNetworkPolicyFor(netx.NewFamilyPolicy(netx.FamilyAuto, netx.SourceModule))
	defer closePolicy()
	if policy != nil {
		t.Fatal("auto policy must keep SDK defaults")
	}
}
