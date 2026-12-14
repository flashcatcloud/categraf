// Package kafkax adapts Sarama clients without depending on log collection.
package kafkax

import (
	"context"
	"fmt"
	"net"
	"strings"

	"flashcat.cloud/categraf/pkg/netx"
	"github.com/IBM/sarama"
)

// PrepareIPv4Config keeps shared configuration intact: each destination must
// canonicalize its own bootstrap addresses, including after a client rebuild.
// It captures PREFER_IPV4_STACK; PrepareConfig accepts a resolved policy.
func PrepareIPv4Config(cfg *sarama.Config, brokers []string) (*sarama.Config, []string, error) {
	return PrepareConfig(cfg, brokers, netx.EnvPolicy())
}

// PrepareConfig applies an address-family policy to a private copy of cfg.
// Policies which do not fix a family return cfg and brokers unchanged.
func PrepareConfig(cfg *sarama.Config, brokers []string, policy netx.FamilyPolicy) (*sarama.Config, []string, error) {
	if !policy.Fixed() {
		return cfg, brokers, nil
	}
	if cfg == nil {
		cfg = sarama.NewConfig()
	}
	return prepareConfig(cfg, brokers, policy, newDialer(cfg, policy))
}

// NewClientFactory captures the policy once and repeats bootstrap discovery for
// each rebuilt client without modifying the SDK's shared configuration.
func NewClientFactory(cfg *sarama.Config, brokers []string) func() (sarama.Client, error) {
	return NewClientFactoryWithPolicy(cfg, brokers, netx.EnvPolicy())
}

// NewClientFactoryWithPolicy is NewClientFactory for a resolved policy.
func NewClientFactoryWithPolicy(cfg *sarama.Config, brokers []string, policy netx.FamilyPolicy) func() (sarama.Client, error) {
	if cfg == nil {
		cfg = sarama.NewConfig()
	}
	dialer := newDialer(cfg, policy)
	brokers = append([]string(nil), brokers...)
	return func() (sarama.Client, error) {
		prepared, addresses, err := prepareConfig(cfg, brokers, policy, dialer)
		if err != nil {
			return nil, err
		}
		return sarama.NewClient(addresses, prepared)
	}
}

func newDialer(cfg *sarama.Config, policy netx.FamilyPolicy) *netx.Dialer {
	return policy.Dialer(&net.Dialer{Timeout: cfg.Net.DialTimeout, KeepAlive: cfg.Net.KeepAlive, LocalAddr: cfg.Net.LocalAddr})
}

func prepareConfig(cfg *sarama.Config, brokers []string, policy netx.FamilyPolicy, dialer *netx.Dialer) (*sarama.Config, []string, error) {
	if !policy.Fixed() {
		return cfg, brokers, nil
	}
	copy := *cfg
	copy.Net.SASL.GSSAPI.NetworkPolicy = policy.Network
	if copy.Net.ResolveCanonicalBootstrapServers {
		// A custom proxy may own remote DNS resolution. Do not replace that
		// policy with local lookups or silently fall back to Sarama's LookupHost.
		if copy.Net.Proxy.Enable {
			return nil, nil, fmt.Errorf("ip_family %s with ResolveCanonicalBootstrapServers and a custom proxy dialer is unsupported", policy)
		}
		ctx := context.Background()
		if cfg.Net.DialTimeout > 0 {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, cfg.Net.DialTimeout)
			defer cancel()
		}
		var err error
		brokers, err = canonicalBrokers(ctx, brokers, policy)
		if err != nil {
			return nil, nil, err
		}
		// Canonicalization is complete, with the same PTR-based names used by
		// Sarama for TLS/GSSAPI. Disable only its duplicate, dual-stack lookup.
		copy.Net.ResolveCanonicalBootstrapServers = false
	}
	configureDialer(&copy, dialer)
	return &copy, brokers, nil
}

func canonicalBrokers(ctx context.Context, brokers []string, policy netx.FamilyPolicy) ([]string, error) {
	var canonical []string
	seen := make(map[string]bool)
	for _, broker := range brokers {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		host, port, err := net.SplitHostPort(broker)
		if err != nil {
			return nil, fmt.Errorf("bootstrap broker %q: %w", broker, err)
		}
		ips, err := policy.LookupIPAddr(ctx, net.DefaultResolver, host)
		if err != nil {
			return nil, fmt.Errorf("bootstrap broker %q: %w", broker, err)
		}
		for _, ip := range ips {
			names, err := net.DefaultResolver.LookupAddr(ctx, ip.IP.String())
			if err != nil {
				return nil, fmt.Errorf("canonical name for %s: %w", ip, err)
			}
			if len(names) == 0 {
				return nil, fmt.Errorf("no canonical name for %s", ip)
			}
			address := net.JoinHostPort(strings.TrimSuffix(names[0], "."), port)
			if !seen[address] {
				seen[address] = true
				canonical = append(canonical, address)
			}
		}
	}
	if len(canonical) == 0 {
		return nil, fmt.Errorf("no %s bootstrap brokers", policy.Family())
	}
	return canonical, nil
}

// configureDialer uses Sarama's dialer hook without changing its TCP options
// or TLS setup. Existing custom proxy dialers retain their own policy.
func configureDialer(cfg *sarama.Config, dialer *netx.Dialer) {
	if cfg.Net.Proxy.Enable {
		return
	}
	cfg.Net.Proxy.Dialer = dialer
	cfg.Net.Proxy.Enable = true
}
