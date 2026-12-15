package agent

import (
	"sort"
	"testing"
	"time"

	"flashcat.cloud/categraf/config"
	"flashcat.cloud/categraf/inputs"
	"flashcat.cloud/categraf/pkg/cfg"
	"flashcat.cloud/categraf/types"
)

// TestFamilyCapabilitiesComplete keeps the address-family capability registry
// consistent with every plugin compiled into the agent.
func TestFamilyCapabilitiesComplete(t *testing.T) {
	var missing, stale []string
	for name := range inputs.InputCreators {
		if _, ok := inputs.FamilyCapabilities[name]; !ok {
			missing = append(missing, name)
		}
	}
	// Plugins behind build tags (arppacket, dcgm) or not imported by the agent.
	optional := map[string]bool{"amd_rocm_smi": true, "arp_packet": true, "dcgm": true, "tpl": true}
	for name := range inputs.FamilyCapabilities {
		if _, ok := inputs.InputCreators[name]; !ok && !optional[name] {
			stale = append(stale, name)
		}
	}
	sort.Strings(missing)
	sort.Strings(stale)
	if len(missing) != 0 || len(stale) != 0 {
		t.Fatalf("FamilyCapabilities out of date: missing %v, stale %v", missing, stale)
	}
}

type fragmentInstance struct {
	config.InstanceConfig
}

type fragmentInput struct {
	config.PluginConfig
	Instances []*fragmentInstance `toml:"instances"`
}

func (f *fragmentInput) Clone() inputs.Input          { return &fragmentInput{} }
func (f *fragmentInput) Name() string                 { return "family_fragment_test" }
func (f *fragmentInput) Gather(*types.SampleList)     {}
func (f *fragmentInput) GetInterval() config.Duration { return config.Duration(time.Hour) }
func (f *fragmentInput) GetInstances() []inputs.Instance {
	out := make([]inputs.Instance, len(f.Instances))
	for i := range f.Instances {
		out[i] = f.Instances[i]
	}
	return out
}

func fragment(body, sum string) cfg.ConfigWithFormat {
	c := cfg.ConfigWithFormat{Config: body, Format: cfg.TomlFormat}
	c.SetCheckSum(sum)
	return c
}

// An invalid HTTP provider fragment is rejected alone, like a decode error,
// and a corrected fragment with a new checksum starts normally.
func TestHTTPProviderFragmentFamilyValidation(t *testing.T) {
	prev := config.Config.Load()
	t.Cleanup(func() { config.Config.Store(prev) })
	config.Config.Store(&config.ConfigType{TestMode: true})
	t.Setenv("PREFER_IPV4_STACK", "")
	if err := config.FreezeNetworkFamily(config.Global{}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(config.ResetNetworkFamily)
	const key = "family_fragment_test"
	inputs.InputCreators[key] = func() inputs.Input { return &fragmentInput{} }
	inputs.FamilyCapabilities[key] = inputs.FamilyCapability{Mode: inputs.FamilySupported}
	t.Cleanup(func() { delete(inputs.InputCreators, key); delete(inputs.FamilyCapabilities, key) })

	ma := &MetricsAgent{InputReaders: NewReaders(), InputProviders: []inputs.Provider{&inputs.HTTPProvider{}}}
	t.Cleanup(func() {
		// Stop only the readers: this provider's reloader was never started.
		for name, readers := range ma.InputReaders.Iter() {
			for sum, r := range readers {
				r.Stop()
				<-r.done
				ma.InputReaders.Del(name, sum)
			}
		}
	})
	name := inputs.FormatInputName("http", key)
	ma.RegisterInput(name, []cfg.ConfigWithFormat{
		fragment("[[instances]]\nip_family = \"ipv6\"\n", "valid"),
		fragment("[[instances]]\nip_family = \"ipv7\"\n", "invalid"),
	})
	readers, _ := ma.InputReaders.GetInput(name)
	if _, ok := readers["valid"]; !ok || len(readers) != 1 {
		t.Fatalf("readers = %v, want only the valid fragment", keys(readers))
	}
	ma.RegisterInput(name, []cfg.ConfigWithFormat{fragment("[[instances]]\nip_family = \"ipv4\"\n", "fixed")})
	readers, _ = ma.InputReaders.GetInput(name)
	if _, ok := readers["fixed"]; !ok || len(readers) != 2 {
		t.Fatalf("readers = %v, want valid and fixed", keys(readers))
	}
}

func keys(m map[string]*InputReader) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
