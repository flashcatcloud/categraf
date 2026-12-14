package netx

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strings"
)

// Family is a configured address family. FamilyUnset means the scope inherits.
type Family uint8

const (
	FamilyUnset Family = iota
	// FamilyAuto stops inheritance and keeps the client's native dual-stack logic.
	FamilyAuto
	FamilyIPv4
	FamilyIPv6
)

// ParseFamily accepts only the lower-case values documented for ip_family.
// Callers represent a missing field separately; an empty string is invalid.
func ParseFamily(value string) (Family, error) {
	switch value {
	case "auto":
		return FamilyAuto, nil
	case "ipv4":
		return FamilyIPv4, nil
	case "ipv6":
		return FamilyIPv6, nil
	}
	return FamilyUnset, fmt.Errorf("invalid ip_family %q: must be one of \"auto\", \"ipv4\" or \"ipv6\"", value)
}

func (f Family) String() string {
	switch f {
	case FamilyAuto:
		return "auto"
	case FamilyIPv4:
		return "ipv4"
	case FamilyIPv6:
		return "ipv6"
	}
	return "unset"
}

// Source records which setting produced a policy.
type Source uint8

const (
	// SourceNone keeps the original behavior: no setting selected a family.
	SourceNone Source = iota
	// SourceEnv is the PREFER_IPV4_STACK=true compatibility source.
	SourceEnv
	SourceGlobal
	SourceModule
	SourcePlugin
	SourceInstance
)

func (s Source) String() string {
	switch s {
	case SourceEnv:
		return "PREFER_IPV4_STACK"
	case SourceGlobal:
		return "global.ip_family"
	case SourceModule:
		return "global.network_overrides"
	case SourcePlugin:
		return "plugin ip_family"
	case SourceInstance:
		return "instance ip_family"
	}
	return "default"
}

// Local reports whether the source is an explicit module, plugin or instance setting.
func (s Source) Local() bool { return s >= SourceModule }

// FamilyPolicy is an immutable address-family decision for one component scope.
// The zero value keeps the original behavior. It never reads the environment
// or global configuration; callers capture those once and resolve a policy.
type FamilyPolicy struct {
	family Family
	source Source
	// envIPv4 records that PREFER_IPV4_STACK=true was captured, so an explicit
	// auto policy is known to shield it.
	envIPv4 bool
}

// NewFamilyPolicy returns a policy for a family selected by source. It is
// mainly useful for tests and SDK adapters; configuration uses ResolveFamily.
func NewFamilyPolicy(family Family, source Source) FamilyPolicy {
	if family == FamilyUnset {
		return FamilyPolicy{}
	}
	if source == SourceEnv {
		return FamilyPolicy{family: FamilyIPv4, source: SourceEnv, envIPv4: true}
	}
	return FamilyPolicy{family: family, source: source}
}

// IPv4Policy is the fixed IPv4 policy used by a client that has already captured
// an IPv4 decision from its owner.
func IPv4Policy() FamilyPolicy { return NewFamilyPolicy(FamilyIPv4, SourceEnv) }

// EnvPolicy captures PREFER_IPV4_STACK. Only the exact value "true" selects the
// IPv4 compatibility source; every other value keeps the original behavior.
func EnvPolicy() FamilyPolicy {
	if PreferIPv4() {
		return IPv4Policy()
	}
	return FamilyPolicy{}
}

// FamilyScope is one inheritance level. A nil Value means the level is unset.
type FamilyScope struct {
	Source Source
	Value  *string
}

// ResolveFamily returns the first set scope in priority order, falling back to
// the captured environment policy and then to the original behavior. Explicit
// auto stops inheritance and shields PREFER_IPV4_STACK.
func ResolveFamily(env FamilyPolicy, scopes ...FamilyScope) (FamilyPolicy, error) {
	for _, scope := range scopes {
		if scope.Value == nil {
			continue
		}
		family, err := ParseFamily(*scope.Value)
		if err != nil {
			return FamilyPolicy{}, fmt.Errorf("%s: %w", scope.Source, err)
		}
		return FamilyPolicy{family: family, source: scope.Source, envIPv4: env.envIPv4}, nil
	}
	return env, nil
}

func (p FamilyPolicy) Family() Family { return p.family }
func (p FamilyPolicy) Source() Source { return p.source }

// Compatibility reports whether the policy comes only from PREFER_IPV4_STACK.
// Compatibility policies keep explicitly selected tcp6/udp6 networks.
func (p FamilyPolicy) Compatibility() bool { return p.source == SourceEnv }

// Fixed reports whether connections are restricted to one address family.
func (p FamilyPolicy) Fixed() bool { return p.family == FamilyIPv4 || p.family == FamilyIPv6 }

// ShieldsEnv reports whether an explicit auto policy overrides a captured
// PREFER_IPV4_STACK=true. Components unable to undo their legacy IPv4 rule must
// treat this like a fixed policy they do not support.
func (p FamilyPolicy) ShieldsEnv() bool { return p.family == FamilyAuto && p.envIPv4 }

// EnvIPv4 reports whether PREFER_IPV4_STACK=true was captured when the
// policy was resolved, whichever scope selected it.
func (p FamilyPolicy) EnvIPv4() bool { return p.envIPv4 }

// Effective reports whether the policy changes connection behavior.
func (p FamilyPolicy) Effective() bool { return p.Fixed() || p.ShieldsEnv() }

func (p FamilyPolicy) String() string {
	if p.source == SourceNone {
		return "default"
	}
	return p.family.String() + " (" + p.source.String() + ")"
}

// UnsupportedAction is what a component without address-family support must do.
type UnsupportedAction uint8

const (
	// UnsupportedAllow keeps the original behavior silently.
	UnsupportedAllow UnsupportedAction = iota
	// UnsupportedWarn keeps the original behavior and logs a warning.
	UnsupportedWarn
	// UnsupportedReject refuses to start the component.
	UnsupportedReject
)

// Unsupported returns the strict-mode decision for a component which cannot
// apply this policy. strict is global.ip_family_strict. Explicit local settings
// are always strict; PREFER_IPV4_STACK never adds new start-up failures.
func (p FamilyPolicy) Unsupported(strict bool) UnsupportedAction {
	if !p.Effective() {
		return UnsupportedAllow
	}
	switch {
	case p.source == SourceEnv:
		return UnsupportedWarn
	case p.source.Local():
		return UnsupportedReject
	case strict:
		return UnsupportedReject
	}
	return UnsupportedWarn
}

func (p FamilyPolicy) suffix() string {
	switch p.family {
	case FamilyIPv4:
		return "4"
	case FamilyIPv6:
		return "6"
	}
	return ""
}

// Network converts ordinary tcp/udp/ip networks to the fixed family. Explicit
// families and non-IP networks such as unix are returned unchanged; a fixed
// policy rejects explicit conflicts in DialContext and CheckNetwork.
func (p FamilyPolicy) Network(network string) string {
	if !p.Fixed() {
		return network
	}
	switch network {
	case "tcp", "udp", "ip":
		return network + p.suffix()
	}
	return network
}

// CheckNetwork rejects an explicit network of the other family under a fixed,
// non-compatibility policy. It is suitable for static configuration checks.
func (p FamilyPolicy) CheckNetwork(network string) error {
	if !p.Fixed() || p.Compatibility() {
		return nil
	}
	if family := explicitFamily(network); family != "" && family != p.suffix() {
		return fmt.Errorf("network %q conflicts with ip_family %s", network, p)
	}
	return nil
}

// explicitFamily returns "4" or "6" for networks naming a family, else "".
func explicitFamily(network string) string {
	switch network {
	case "tcp4", "udp4", "ip4":
		return "4"
	case "tcp6", "udp6", "ip6":
		return "6"
	}
	switch {
	case strings.HasPrefix(network, "ip4:"):
		return "4"
	case strings.HasPrefix(network, "ip6:"):
		return "6"
	}
	return ""
}

// LookupNetwork is the resolver network for SDK lookup hooks: ip4, ip6 or ip.
func (p FamilyPolicy) LookupNetwork() string {
	return p.Network("ip")
}

// AllowsIP reports whether an IP literal may be used under the policy.
func (p FamilyPolicy) AllowsIP(ip net.IP) bool {
	switch p.family {
	case FamilyIPv4:
		return ip.To4() != nil
	case FamilyIPv6:
		return ip.To4() == nil && ip.To16() != nil
	}
	return true
}

// WrapDial decorates an existing dial callback, keeping its timeouts, local
// address and connection setup.
func (p FamilyPolicy) WrapDial(dial func(context.Context, string, string) (net.Conn, error)) func(context.Context, string, string) (net.Conn, error) {
	if !p.Fixed() {
		return dial
	}
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		if err := p.CheckNetwork(network); err != nil {
			return nil, err
		}
		return dial(ctx, p.Network(network), addr)
	}
}

// DialContext wraps a non-nil dialer with the policy.
func (p FamilyPolicy) DialContext(dialer *net.Dialer) func(context.Context, string, string) (net.Conn, error) {
	return p.WrapDial(dialer.DialContext)
}

// Dialer returns a dialer implementing both Dial and DialContext.
func (p FamilyPolicy) Dialer(dialer *net.Dialer) *Dialer {
	return &Dialer{dialer: dialer, policy: p}
}

// LookupIPAddr queries only A or AAAA records under a fixed policy. Otherwise
// it keeps the resolver's standard lookup, including IPv6 zones and order.
func (p FamilyPolicy) LookupIPAddr(ctx context.Context, resolver *net.Resolver, host string) ([]net.IPAddr, error) {
	if resolver == nil {
		resolver = net.DefaultResolver
	}
	if !p.Fixed() {
		return resolver.LookupIPAddr(ctx, host)
	}
	// IP literals, including IPv6 zones, are checked locally: resolver
	// lookups drop the zone.
	if addr, err := netip.ParseAddr(host); err == nil {
		ip := net.IP(addr.Unmap().AsSlice())
		if !p.AllowsIP(ip) {
			return nil, &net.AddrError{Err: "address does not match ip_family " + p.family.String(), Addr: host}
		}
		return []net.IPAddr{{IP: ip, Zone: addr.Zone()}}, nil
	}
	ips, err := resolver.LookupIP(ctx, p.LookupNetwork(), host)
	if err != nil {
		return nil, err
	}
	out := make([]net.IPAddr, len(ips))
	for i, ip := range ips {
		out[i] = net.IPAddr{IP: ip}
	}
	return out, nil
}

// LookupHost returns an SDK lookup hook which keeps every same-family address.
func (p FamilyPolicy) LookupHost(resolver *net.Resolver) func(context.Context, string) ([]string, error) {
	if resolver == nil {
		resolver = net.DefaultResolver
	}
	if !p.Fixed() {
		return resolver.LookupHost
	}
	return func(ctx context.Context, host string) ([]string, error) {
		addrs, err := p.LookupIPAddr(ctx, resolver, host)
		if err != nil {
			return nil, err
		}
		out := make([]string, len(addrs))
		for i, addr := range addrs {
			out[i] = addr.String()
		}
		return out, nil
	}
}

// ConfigureHTTPTransport configures a fresh, exclusively owned transport in
// place. Call it before the first request, never on a shared transport.
func (p FamilyPolicy) ConfigureHTTPTransport(transport *http.Transport) {
	if !p.Fixed() {
		return
	}
	configured := httpTransportWithPolicy(transport, p)
	transport.DialContext = configured.DialContext
	transport.DialTLSContext = configured.DialTLSContext
	transport.ForceAttemptHTTP2 = configured.ForceAttemptHTTP2
}

// HTTPTransportConfigurer captures the policy for SDKs which construct or
// clone their final transport lazily, including credential refresh clients.
func (p FamilyPolicy) HTTPTransportConfigurer() func(*http.Transport) {
	return p.ConfigureHTTPTransport
}

// HTTPTransport returns a private transport under a fixed policy, retaining
// TLS, proxy, timeout and protocol settings; otherwise the source unchanged.
func (p FamilyPolicy) HTTPTransport(transport *http.Transport) *http.Transport {
	return httpTransportWithPolicy(transport, p)
}

// HTTPClient preserves client settings and wraps standard transports. Custom
// RoundTrippers must apply the policy to their underlying dialer instead.
func (p FamilyPolicy) HTTPClient(client *http.Client) *http.Client {
	if !p.Fixed() {
		return client
	}
	c := *client
	transport := c.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	if t, ok := transport.(*http.Transport); ok {
		c.Transport = p.HTTPTransport(t)
	}
	return &c
}
