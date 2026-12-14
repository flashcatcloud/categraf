// Package grpcx applies address-family policies without replacing gRPC's proxy,
// DNS service configuration, balancers or native keepalive behavior.
package grpcx

import (
	"context"
	"flashcat.cloud/categraf/pkg/netx"
	"google.golang.org/grpc"
	"google.golang.org/grpc/resolver/dns"
	"net"
)

// DialOptionsFromEnv captures PREFER_IPV4_STACK; see DialOptions.
func DialOptionsFromEnv() []grpc.DialOption {
	return DialOptions(netx.EnvPolicy())
}

// DialOptions captures the policy for one ClientConn. Explicit custom
// resolvers and custom dialers retain their own contracts; they are not replaced.
func DialOptions(policy netx.FamilyPolicy) []grpc.DialOption {
	if !policy.Fixed() {
		return nil
	}
	builder := dns.NewBuilderWithLookupHost(func(ctx context.Context, resolver *net.Resolver, host string) ([]string, error) {
		return policy.LookupHost(resolver)(ctx, host)
	})
	return []grpc.DialOption{grpc.WithNetworkPolicy(policy.Network), grpc.WithResolvers(builder), grpc.WithProxyResolverBuilder(builder)}
}
