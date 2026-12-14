package proxy

import (
	"fmt"
	"net"
	"net/http"
	"net/url"

	"flashcat.cloud/categraf/pkg/netx"

	"golang.org/x/net/proxy"
)

type HTTPProxy struct {
	UseSystemProxy bool   `toml:"use_system_proxy"`
	HTTPProxyURL   string `toml:"http_proxy_url"`
}

type proxyFunc func(req *http.Request) (*url.URL, error)

func (p *HTTPProxy) Proxy() (proxyFunc, error) {
	if p.UseSystemProxy {
		return http.ProxyFromEnvironment, nil
	} else if len(p.HTTPProxyURL) > 0 {
		address, err := url.Parse(p.HTTPProxyURL)
		if err != nil {
			return nil, fmt.Errorf("error parsing proxy url %q: %w", p.HTTPProxyURL, err)
		}
		return http.ProxyURL(address), nil
	}

	return nil, nil
}

type TCPProxy struct {
	UseProxy bool   `toml:"use_proxy"`
	ProxyURL string `toml:"proxy_url"`
}

// Proxy captures PREFER_IPV4_STACK. Use ProxyWithPolicy for a resolved policy.
func (p *TCPProxy) Proxy() (*ProxiedDialer, error) {
	return p.ProxyWithPolicy(netx.EnvPolicy())
}

// ProxyWithPolicy returns a dialer whose direct connections, or connections
// to the proxy, follow the address-family policy. Targets resolved by the
// proxy are not restricted.
func (p *TCPProxy) ProxyWithPolicy(policy netx.FamilyPolicy) (*ProxiedDialer, error) {
	direct := policy.Dialer(&net.Dialer{})
	var dialer proxy.Dialer
	if p.UseProxy {
		if len(p.ProxyURL) > 0 {
			parsed, err := url.Parse(p.ProxyURL)
			if err != nil {
				return nil, fmt.Errorf("error parsing proxy url %q: %w", p.ProxyURL, err)
			}

			if dialer, err = proxy.FromURL(parsed, direct); err != nil {
				return nil, err
			}
		} else {
			dialer = proxy.FromEnvironmentUsing(direct)
		}
	} else {
		dialer = direct
	}

	return &ProxiedDialer{dialer}, nil
}
