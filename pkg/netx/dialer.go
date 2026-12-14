package netx

import (
	"context"
	"net"
	"os"
	"time"
)

// PreferIPv4 reports whether the process opted into IPv4-only address selection.
func PreferIPv4() bool { return os.Getenv("PREFER_IPV4_STACK") == "true" }

// NetworkFromEnv preserves explicit address families and non-IP networks.
// Use it before resolution as well as dialing; filtering resolved results is too late.
func NetworkFromEnv(network string) string {
	return EnvPolicy().Network(network)
}

// Dialer captures the address-family policy while retaining the caller's dialer.
// It also implements the Dial and DialContext interfaces used by SDKs and proxies.
type Dialer struct {
	dialer *net.Dialer
	policy FamilyPolicy
}

// NewDialer captures PREFER_IPV4_STACK. Use FamilyPolicy.Dialer for a resolved policy.
func NewDialer(dialer *net.Dialer) *Dialer {
	return EnvPolicy().Dialer(dialer)
}

func (d *Dialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	return d.policy.WrapDial(d.dialer.DialContext)(ctx, network, addr)
}

func (d *Dialer) Dial(network, addr string) (net.Conn, error) {
	return d.DialContext(context.Background(), network, addr)
}

func Dial(network, addr string) (net.Conn, error) {
	return NewDialer(&net.Dialer{}).Dial(network, addr)
}

func DialTimeout(network, addr string, timeout time.Duration) (net.Conn, error) {
	return NewDialer(&net.Dialer{Timeout: timeout}).Dial(network, addr)
}

// DialContextFromEnv wraps a non-nil dialer, using IPv4 for ordinary TCP/UDP
// connections when PREFER_IPV4_STACK is exactly "true". The environment is
// captured when the wrapper is created; explicitly selected networks are kept.
func DialContextFromEnv(dialer *net.Dialer) func(context.Context, string, string) (net.Conn, error) {
	return NewDialer(dialer).DialContext
}

// DialFuncFromEnv decorates an SDK's existing callback without replacing its
// timeout, local address or connection setup. The policy is captured once.
func DialFuncFromEnv(dial func(context.Context, string, string) (net.Conn, error)) func(context.Context, string, string) (net.Conn, error) {
	return EnvPolicy().WrapDial(dial)
}

// NetworkPolicyFromEnv captures the family policy for a client's future dials.
func NetworkPolicyFromEnv() func(string) string {
	return EnvPolicy().Network
}
