package netx

import (
	"context"
	"net"
)

// LookupIPAddr resolves only A records when IPv4-only mode is enabled. Keep the
// standard lookup otherwise, including its IPv6 zone handling and address order.
func LookupIPAddr(ctx context.Context, host string) ([]net.IPAddr, error) {
	return EnvPolicy().LookupIPAddr(ctx, net.DefaultResolver, host)
}

// LookupHostFromEnv captures the policy before an SDK's pre-dial resolution.
// It returns every IPv4 address, retaining the resolver's context and errors.
func LookupHostFromEnv(resolver *net.Resolver) func(context.Context, string) ([]string, error) {
	return EnvPolicy().LookupHost(resolver)
}

// LookupHostIPv4 resolves all IPv4 addresses through the supplied resolver.
func LookupHostIPv4(resolver *net.Resolver) func(context.Context, string) ([]string, error) {
	return IPv4Policy().LookupHost(resolver)
}
