package config

import (
	"fmt"
	"log"
	"sort"
	"strings"
	"sync/atomic"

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

// networkFamily is frozen once at start-up. Global and module settings
// require a restart; plugin settings follow the input reload flow.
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
	state := &networkFamilyState{env: netx.EnvPolicy(), strict: true}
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

// frozenNetworkFamily returns the start-up state. Tools and tests which never
// call InitConfig get the current environment and no configuration.
func frozenNetworkFamily() *networkFamilyState {
	if s := networkFamily.Load(); s != nil {
		return s
	}
	return &networkFamilyState{env: netx.EnvPolicy(), strict: true}
}

// IPFamilyStrict reports global.ip_family_strict, which defaults to true.
func IPFamilyStrict() bool { return frozenNetworkFamily().strict }

// ResolveFamily resolves a plugin policy. scopes are the plugin's own levels
// in priority order (instance, then plugin root); global.ip_family,
// PREFER_IPV4_STACK and the original behavior follow.
func ResolveFamily(scopes ...netx.FamilyScope) (netx.FamilyPolicy, error) {
	s := frozenNetworkFamily()
	all := make([]netx.FamilyScope, 0, len(scopes)+1)
	all = append(all, scopes...)
	all = append(all, netx.FamilyScope{Source: netx.SourceGlobal, Value: s.global})
	return netx.ResolveFamily(s.env, all...)
}

// ModuleFamily resolves a standalone module policy:
// global.network_overrides[name], global.ip_family, PREFER_IPV4_STACK, then
// the original behavior. name must be one of NetworkModules.
func ModuleFamily(name string) (netx.FamilyPolicy, error) {
	if !isNetworkModule(name) {
		return netx.FamilyPolicy{}, fmt.Errorf("unknown network module %q", name)
	}
	s := frozenNetworkFamily()
	var module *string
	if v, ok := s.overrides[name]; ok {
		module = &v
	}
	return ResolveFamily(netx.FamilyScope{Source: netx.SourceModule, Value: module})
}

// MustModuleFamily is ModuleFamily for the fixed module constants, whose
// values were validated by FreezeNetworkFamily.
func MustModuleFamily(name string) netx.FamilyPolicy {
	p, err := ModuleFamily(name)
	if err != nil {
		panic(err)
	}
	return p
}

// LogNetworkFamilies prints the effective module policies once at start-up
// when any address-family setting is present.
func LogNetworkFamilies() {
	s := frozenNetworkFamily()
	if s.global == nil && len(s.overrides) == 0 && !s.env.Fixed() {
		return
	}
	parts := make([]string, 0, len(NetworkModules))
	for _, name := range NetworkModules {
		parts = append(parts, name+"="+MustModuleFamily(name).String())
	}
	log.Printf("I! ip_family strict=%t modules: %s", s.strict, strings.Join(parts, ", "))
}

// ResetNetworkFamily discards the frozen settings so that the next resolution
// captures the current environment again. Production code freezes once in
// InitConfig; this exists for tests in other packages.
func ResetNetworkFamily() { networkFamily.Store(nil) }
