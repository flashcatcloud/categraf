// Package dockerx contains shared Docker SDK connection options.
package dockerx

import (
	"net/http"

	"flashcat.cloud/categraf/pkg/netx"
	"github.com/docker/go-connections/sockets"
	"github.com/moby/moby/client"
)

// IPv4Options captures PREFER_IPV4_STACK; see Options.
func IPv4Options(host string) ([]client.Opt, error) {
	return Options(netx.EnvPolicy(), host)
}

// Options must be appended after host and TLS options: WithHost replaces
// the dial callback. Local sockets keep Docker's platform-specific transport.
func Options(policy netx.FamilyPolicy, host string) ([]client.Opt, error) {
	if !policy.Fixed() || host == "" {
		return nil, nil
	}
	u, err := client.ParseHostURL(host)
	if err != nil {
		return nil, err
	}
	if u.Scheme == "unix" || u.Scheme == "npipe" {
		return nil, nil
	}
	transport := &http.Transport{}
	if err := sockets.ConfigureTransport(transport, u.Scheme, u.Host); err != nil {
		return nil, err
	}
	return []client.Opt{client.WithDialContext(policy.HTTPTransport(transport).DialContext)}, nil
}
