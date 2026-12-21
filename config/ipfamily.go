package config

import (
	"fmt"
	"sort"
	"strings"
	"sync/atomic"

	"flashcat.cloud/categraf/pkg/logx"
	"flashcat.cloud/categraf/pkg/netx"
)

// Standalone modules accepted in global.network_overrides. agent.prometheus is
// the embedded Prometheus agent only and does not affect input.prometheus.
const (
	ModuleAgentWriter       = "agent.writer"
	ModuleAgentHeartbeat    = "agent.heartbeat"
	ModuleAgentHTTPProvider = "agent.http_provider"
	ModuleAgentIbex         = "agent.ibex"
	ModuleAgentUpgrade      = "agent.upgrade"
	ModuleAgentPrometheus   = "agent.prometheus"
	ModuleLogsHTTP          = "logs.http"
	ModuleLogsTCP           = "logs.tcp"
	ModuleLogsKafka         = "logs.kafka"
	ModuleLogsDocker        = "logs.docker"
	ModuleLogsKubelet       = "logs.kubelet"
)

// NetworkModules lists the valid global.network_overrides keys in a stable order.
var NetworkModules = []string{
	ModuleAgentWriter,
	ModuleAgentHeartbeat,
	ModuleAgentHTTPProvider,
	ModuleAgentIbex,
	ModuleAgentUpgrade,
	ModuleAgentPrometheus,
	ModuleLogsHTTP,
	ModuleLogsTCP,
	ModuleLogsKafka,
	ModuleLogsDocker,
	ModuleLogsKubelet,
}

type networkFamilyState struct {
	env       netx.FamilyPolicy
	global    *string
	strict    bool
	overrides map[string]string
}

// networkFamily holds the settings of the active configuration snapshot.
// PREFER_IPV4_STACK is captured once at start-up; a reload replaces the
// global and module settings together with the snapshot.
var networkFamily atomic.Pointer[networkFamilyState]

func isNetworkModule(name string) bool {
	for _, m := range NetworkModules {
		if m == name {
			return true
		}
	}
	return false
}

// FreezeNetworkFamily validates the global address-family settings and
// captures them together with PREFER_IPV4_STACK. Later environment changes do
// not affect policies resolved afterwards.
func FreezeNetworkFamily(g Global) error {
	state, err := networkSettings(g)
	if err == nil {
		networkFamily.Store(state)
	}
	return err
}
func networkSettings(g Global) (*networkFamilyState, error) {
	return networkSettingsWith(g, netx.EnvPolicy())
}

func networkSettingsWith(g Global, env netx.FamilyPolicy) (*networkFamilyState, error) {
	state := &networkFamilyState{env: env, strict: true}
	if g.IPFamily != nil {
		if _, err := netx.ParseFamily(*g.IPFamily); err != nil {
			return nil, fmt.Errorf("global.ip_family: %w", err)
		}
		v := *g.IPFamily
		state.global = &v
	}
	if g.IPFamilyStrict != nil {
		state.strict = *g.IPFamilyStrict
	}
	if len(g.NetworkOverrides) != 0 {
		state.overrides = make(map[string]string, len(g.NetworkOverrides))
		var unknown []string
		for name, value := range g.NetworkOverrides {
			if !isNetworkModule(name) {
				unknown = append(unknown, name)
				continue
			}
			if _, err := netx.ParseFamily(value); err != nil {
				return nil, fmt.Errorf("global.network_overrides[%q]: %w", name, err)
			}
			state.overrides[name] = value
		}
		if len(unknown) != 0 {
			sort.Strings(unknown)
			return nil, fmt.Errorf("global.network_overrides: unknown module(s) %s; valid modules: %s",
				strings.Join(unknown, ", "), strings.Join(NetworkModules, ", "))
		}
	}
	return state, nil
}

// frozenNetworkFamily returns the active state. Tools and tests which never
// call InitConfig get the current environment and no configuration.
func frozenNetworkFamily() *networkFamilyState {
	if s := networkFamily.Load(); s != nil {
		return s
	}
	return &networkFamilyState{env: netx.EnvPolicy(), strict: true}
}

// NetworkFamily is the address-family settings of one configuration.
type NetworkFamily struct{ s *networkFamilyState }

// CurrentNetworkFamily returns the settings of the active snapshot.
func CurrentNetworkFamily() NetworkFamily { return NetworkFamily{frozenNetworkFamily()} }

// NetworkFamilyOf resolves the settings of a candidate configuration with the
// PREFER_IPV4_STACK value captured at start-up, without activating them.
func NetworkFamilyOf(g Global) (NetworkFamily, error) {
	s, err := networkSettingsWith(g, frozenNetworkFamily().env)
	return NetworkFamily{s}, err
}

// Strict reports global.ip_family_strict, which defaults to true.
func (n NetworkFamily) Strict() bool { return n.s.strict }

// Resolve resolves a plugin policy. scopes are the plugin's own levels in
// priority order (instance, then plugin root); global.ip_family,
// PREFER_IPV4_STACK and the original behavior follow.
func (n NetworkFamily) Resolve(scopes ...netx.FamilyScope) (netx.FamilyPolicy, error) {
	all := make([]netx.FamilyScope, 0, len(scopes)+1)
	all = append(all, scopes...)
	all = append(all, netx.FamilyScope{Source: netx.SourceGlobal, Value: n.s.global})
	return netx.ResolveFamily(n.s.env, all...)
}

// Module resolves a standalone module policy: global.network_overrides[name],
// global.ip_family, PREFER_IPV4_STACK, then the original behavior. name must
// be one of NetworkModules.
func (n NetworkFamily) Module(name string) (netx.FamilyPolicy, error) {
	if !isNetworkModule(name) {
		return netx.FamilyPolicy{}, fmt.Errorf("unknown network module %q", name)
	}
	var module *string
	if v, ok := n.s.overrides[name]; ok {
		module = &v
	}
	return n.Resolve(netx.FamilyScope{Source: netx.SourceModule, Value: module})
}

// MustModule is Module for the fixed module constants.
func (n NetworkFamily) MustModule(name string) netx.FamilyPolicy {
	p, err := n.Module(name)
	if err != nil {
		panic(err)
	}
	return p
}

// IPFamilyStrict reports global.ip_family_strict, which defaults to true.
func IPFamilyStrict() bool { return CurrentNetworkFamily().Strict() }

// ResolveFamily resolves a plugin policy with the active settings.
func ResolveFamily(scopes ...netx.FamilyScope) (netx.FamilyPolicy, error) {
	return CurrentNetworkFamily().Resolve(scopes...)
}

// ModuleFamily resolves a standalone module policy with the active settings.
func ModuleFamily(name string) (netx.FamilyPolicy, error) {
	return CurrentNetworkFamily().Module(name)
}

// MustModuleFamily is ModuleFamily for the fixed module constants, whose
// values were validated by FreezeNetworkFamily.
func MustModuleFamily(name string) netx.FamilyPolicy {
	return CurrentNetworkFamily().MustModule(name)
}

// LogNetworkFamilies prints the effective module policies at start-up and
// after a reload when any address-family setting is present.
func LogNetworkFamilies() {
	s := frozenNetworkFamily()
	if s.global == nil && len(s.overrides) == 0 && !s.env.Fixed() {
		return
	}
	parts := make([]string, 0, len(NetworkModules))
	for _, name := range NetworkModules {
		parts = append(parts, name+"="+MustModuleFamily(name).String())
	}
	logx.Infof("ip_family strict=%t modules: %s", s.strict, strings.Join(parts, ", "))
}

// ModuleFamilyChanged reports whether the policy of a standalone module
// differs between two configurations. Both must have passed validation.
func ModuleFamilyChanged(old, next *ConfigType, name string) bool {
	a, errA := NetworkFamilyOf(old.Global)
	b, errB := NetworkFamilyOf(next.Global)
	if errA != nil || errB != nil {
		return true
	}
	return a.MustModule(name) != b.MustModule(name)
}

// PluginFamilyChanged reports whether plugin policies may resolve differently:
// a plugin inherits global.ip_family and is checked against
// global.ip_family_strict.
func PluginFamilyChanged(old, next *ConfigType) bool {
	a, errA := NetworkFamilyOf(old.Global)
	b, errB := NetworkFamilyOf(next.Global)
	if errA != nil || errB != nil {
		return true
	}
	ga, gb := a.s.global, b.s.global
	return a.s.strict != b.s.strict || (ga == nil) != (gb == nil) || ga != nil && *ga != *gb
}

// ResetNetworkFamily discards the frozen settings so that the next resolution
// captures the current environment again. Production code freezes once in
// InitConfig; this exists for tests in other packages.
func ResetNetworkFamily() { networkFamily.Store(nil) }
