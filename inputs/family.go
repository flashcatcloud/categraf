package inputs

import (
	"fmt"
	"strings"

	"flashcat.cloud/categraf/config"
	"flashcat.cloud/categraf/pkg/cfg"
	"flashcat.cloud/categraf/pkg/logx"
	"flashcat.cloud/categraf/pkg/netx"
)

// FamilyConfigurer is implemented by config.InternalConfig, which every plugin
// and instance embeds through config.PluginConfig or config.InstanceConfig.
type FamilyConfigurer interface {
	FamilyValue() *string
	SetFamilyPolicy(netx.FamilyPolicy)
	FamilyPolicy() netx.FamilyPolicy
}

// FamilyMode describes how a plugin's outbound connections follow ip_family.
type FamilyMode uint8

const (
	// FamilyUnregistered marks a plugin missing from FamilyCapabilities.
	FamilyUnregistered FamilyMode = iota
	// FamilyLocal plugins open no outbound network connections.
	FamilyLocal
	// FamilySupported plugins apply the resolved policy to every outbound path.
	FamilySupported
	// FamilyEnvOnly plugins honor only the PREFER_IPV4_STACK compatibility path.
	FamilyEnvOnly
	// FamilyExternal plugins delegate connections to an external program or a
	// library without an address-family hook.
	FamilyExternal
)

func (m FamilyMode) String() string {
	switch m {
	case FamilyLocal:
		return "local"
	case FamilySupported:
		return "supported"
	case FamilyEnvOnly:
		return "PREFER_IPV4_STACK only"
	case FamilyExternal:
		return "external boundary"
	}
	return "unregistered"
}

// FamilyCapability registers a plugin's address-family support. Missing
// names what is not controllable, for error messages.
type FamilyCapability struct {
	Mode    FamilyMode
	Missing string
}

// LookupFamilyCapability returns the registered capability of a plugin.
func LookupFamilyCapability(inputKey string) FamilyCapability {
	if c, ok := FamilyCapabilities[inputKey]; ok {
		return c
	}
	return FamilyCapability{Mode: FamilyUnregistered, Missing: "capability registration"}
}

// PrepareInputFamily resolves the plugin and instance policies of an input
// whose configuration has been decoded, before InitInternalConfig and Init.
// It performs only static checks: values, inheritance and capability. No DNS
// lookup or dial happens here. A non-nil error means the input must not start.
func PrepareInputFamily(name string, input Input) error {
	return prepareInputFamily(name, input, config.CurrentNetworkFamily(), true)
}

// CheckInputFamily runs the checks of PrepareInputFamily against candidate
// address-family settings without logging, for a reload to reject settings
// that would stop a plugin.
func CheckInputFamily(name string, input Input, n config.NetworkFamily) error {
	return prepareInputFamily(name, input, n, false)
}

// FamilyTargetChecker checks literal addresses and explicit transports without
// dialing, resolving names or allocating the resources normally owned by Init.
type FamilyTargetChecker interface {
	FamilyConfigurer
	CheckFamilyTargets(netx.FamilyPolicy) error
}

// RejectsFamilyChange works on a fresh decode, never on a running reader.
// A pre-existing plugin error is isolated unless the change introduces
// a new incompatibility for an input that is already collecting.
func RejectsFamilyChange(name string, input Input, current, candidate config.NetworkFamily, running bool) bool {
	if CheckInputFamily(name, input, candidate) != nil {
		return CheckInputFamily(name, input, current) == nil
	}
	if !running || !candidate.Strict() {
		return false
	}
	// Compare each scope separately so an already invalid instance cannot
	// hide a new conflict in a working sibling.
	previous, _ := current.Resolve()
	rejects := func(v any) bool {
		c, ok := v.(FamilyTargetChecker)
		if !ok {
			return false
		}
		next := c.FamilyPolicy()
		// Instance and plugin overrides do not inherit the global change.
		return !next.Source().Local() && c.CheckFamilyTargets(next) != nil && c.CheckFamilyTargets(previous) == nil
	}
	if rejects(input) {
		return true
	}
	for _, ins := range MayGetInstances(input) {
		if rejects(ins) {
			return true
		}
	}
	return false
}

func prepareInputFamily(name string, input Input, n config.NetworkFamily, verbose bool) error {
	_, inputKey := ParseInputName(name)
	capability := LookupFamilyCapability(inputKey)
	var pluginValue *string
	plugin, _ := input.(FamilyConfigurer)
	if plugin != nil {
		pluginValue = plugin.FamilyValue()
	}
	pluginScope := netx.FamilyScope{Source: netx.SourcePlugin, Value: pluginValue}
	pluginPolicy, err := n.Resolve(pluginScope)
	if err != nil {
		return fmt.Errorf("ip_family: %w", err)
	}
	if plugin != nil {
		plugin.SetFamilyPolicy(pluginPolicy)
	}

	var rejected, warned []string
	localReject := false
	check := func(scope string, p netx.FamilyPolicy) {
		switch familyAction(capability, p, n.Strict()) {
		case netx.UnsupportedReject:
			rejected = append(rejected, scope+"="+p.String())
			localReject = localReject || p.Source().Local()
		case netx.UnsupportedWarn:
			warned = append(warned, scope+"="+p.String())
		}
	}
	check("plugin", pluginPolicy)
	if verbose && pluginPolicy.Effective() {
		logx.Infof("input: %s ip_family %s", name, pluginPolicy)
	}

	for i, ins := range MayGetInstances(input) {
		fc, ok := ins.(FamilyConfigurer)
		if !ok {
			continue
		}
		p, err := n.Resolve(netx.FamilyScope{Source: netx.SourceInstance, Value: fc.FamilyValue()}, pluginScope)
		if err != nil {
			return fmt.Errorf("instances[%d] ip_family: %w", i, err)
		}
		fc.SetFamilyPolicy(p)
		if p.Source() == netx.SourceInstance {
			check(fmt.Sprintf("instances[%d]", i), p)
			if verbose && p.Effective() {
				logx.Infof("input: %s instances[%d] ip_family %s", name, i, p)
			}
		}
	}

	if len(rejected) != 0 {
		hint := "remove the setting"
		if !localReject {
			hint += " or set global.ip_family_strict = false to keep the original behavior"
		}
		return fmt.Errorf("ip_family not supported by %s (mode: %s, missing: %s): %s; %s",
			inputKey, capability.Mode, capability.Missing, strings.Join(rejected, ", "), hint)
	}
	if verbose && len(warned) != 0 {
		logx.Warnf("input: %s does not support ip_family (mode: %s, missing: %s), keeping the original behavior: %s", name, capability.Mode, capability.Missing, strings.Join(warned, ", "))
	}
	return nil
}

// familyAction applies the rules in the strict section of docs/ip-family.md.
func familyAction(c FamilyCapability, p netx.FamilyPolicy, strict bool) netx.UnsupportedAction {
	switch c.Mode {
	case FamilyLocal, FamilySupported:
		return netx.UnsupportedAllow
	case FamilyEnvOnly:
		// The compatibility path is implemented, and an IPv4 setting is
		// already honored by it while PREFER_IPV4_STACK=true is captured.
		if p.Compatibility() || (p.Family() == netx.FamilyIPv4 && p.EnvIPv4()) {
			return netx.UnsupportedAllow
		}
	}
	return p.Unsupported(strict)
}

// checkRootFamily rejects a root-level ip_family when a plugin directory has
// more than one configuration file: files are concatenated before decoding,
// so a root setting would silently apply to the instances of other files.
func checkRootFamily(configs []cfg.ConfigWithFormat) error {
	if len(configs) <= 1 {
		return nil
	}
	for i, c := range configs {
		keys, err := cfg.RootKeys(c)
		if err != nil {
			return fmt.Errorf("configuration file %d: %w", i+1, err)
		}
		if _, ok := keys["ip_family"]; ok {
			return fmt.Errorf("root ip_family is not allowed when a plugin has %d configuration files; set ip_family on each [[instances]] instead", len(configs))
		}
	}
	return nil
}
