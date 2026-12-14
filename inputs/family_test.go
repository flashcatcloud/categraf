package inputs

import (
	"strings"
	"testing"

	"flashcat.cloud/categraf/config"
	"flashcat.cloud/categraf/pkg/cfg"
	"flashcat.cloud/categraf/pkg/netx"
)

type familyTestInstance struct {
	config.InstanceConfig
}

type familyTestInput struct {
	config.PluginConfig
	Instances []*familyTestInstance `toml:"instances"`
}

func (f *familyTestInput) Clone() Input { return &familyTestInput{} }
func (f *familyTestInput) Name() string { return "family_test" }
func (f *familyTestInput) GetInstances() []Instance {
	out := make([]Instance, len(f.Instances))
	for i := range f.Instances {
		out[i] = f.Instances[i]
	}
	return out
}

func strp(s string) *string { return &s }

func newFamilyTestInput(plugin *string, instances ...*string) *familyTestInput {
	in := &familyTestInput{}
	in.IPFamily = plugin
	for _, v := range instances {
		ins := &familyTestInstance{}
		ins.IPFamily = v
		in.Instances = append(in.Instances, ins)
	}
	return in
}

func withCapability(t *testing.T, key string, c FamilyCapability) {
	t.Helper()
	old, had := FamilyCapabilities[key]
	FamilyCapabilities[key] = c
	t.Cleanup(func() {
		if had {
			FamilyCapabilities[key] = old
		} else {
			delete(FamilyCapabilities, key)
		}
	})
}

func freeze(t *testing.T, env string, g config.Global) {
	t.Helper()
	t.Setenv("PREFER_IPV4_STACK", env)
	if err := config.FreezeNetworkFamily(g); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(config.ResetNetworkFamily)
}

func TestPrepareInputFamilyInheritance(t *testing.T) {
	withCapability(t, "family_test", FamilyCapability{Mode: FamilySupported})
	freeze(t, "", config.Global{IPFamily: strp("ipv4")})
	in := newFamilyTestInput(strp("ipv6"), nil, strp("auto"), strp("ipv4"))
	if err := PrepareInputFamily("local.family_test", in); err != nil {
		t.Fatal(err)
	}
	if p := in.FamilyPolicy(); p.Family() != netx.FamilyIPv6 || p.Source() != netx.SourcePlugin {
		t.Fatalf("plugin: %v", p)
	}
	want := []struct {
		f netx.Family
		s netx.Source
	}{{netx.FamilyIPv6, netx.SourcePlugin}, {netx.FamilyAuto, netx.SourceInstance}, {netx.FamilyIPv4, netx.SourceInstance}}
	for i, w := range want {
		if p := in.Instances[i].FamilyPolicy(); p.Family() != w.f || p.Source() != w.s {
			t.Fatalf("instance %d: %v", i, p)
		}
	}
	// Without plugin or instance settings the global value applies.
	in = newFamilyTestInput(nil, nil)
	if err := PrepareInputFamily("http.family_test", in); err != nil {
		t.Fatal(err)
	}
	if p := in.Instances[0].FamilyPolicy(); p.Family() != netx.FamilyIPv4 || p.Source() != netx.SourceGlobal {
		t.Fatalf("global inheritance: %v", p)
	}
}

func TestPrepareInputFamilyInvalidValue(t *testing.T) {
	withCapability(t, "family_test", FamilyCapability{Mode: FamilySupported})
	freeze(t, "", config.Global{})
	if err := PrepareInputFamily("local.family_test", newFamilyTestInput(strp(""))); err == nil {
		t.Fatal("empty plugin ip_family accepted")
	}
	err := PrepareInputFamily("local.family_test", newFamilyTestInput(nil, nil, strp("IPv6")))
	if err == nil || !strings.Contains(err.Error(), "instances[1]") {
		t.Fatalf("err = %v", err)
	}
}

func TestPrepareInputFamilyStrict(t *testing.T) {
	relaxed := false
	for _, tc := range []struct {
		name   string
		mode   FamilyMode
		env    string
		global config.Global
		plugin *string
		ins    *string
		reject bool
	}{
		{"local ignores global", FamilyLocal, "", config.Global{IPFamily: strp("ipv6")}, nil, nil, false},
		{"supported", FamilySupported, "", config.Global{IPFamily: strp("ipv6")}, strp("ipv4"), strp("ipv6"), false},
		{"env-only with env", FamilyEnvOnly, "true", config.Global{}, nil, nil, false},
		{"env-only ipv4 with env", FamilyEnvOnly, "true", config.Global{IPFamily: strp("ipv4")}, nil, nil, false},
		{"env-only global ipv6 strict", FamilyEnvOnly, "", config.Global{IPFamily: strp("ipv6")}, nil, nil, true},
		{"env-only global ipv6 relaxed", FamilyEnvOnly, "", config.Global{IPFamily: strp("ipv6"), IPFamilyStrict: &relaxed}, nil, nil, false},
		{"env-only plugin ignores relaxed", FamilyEnvOnly, "", config.Global{IPFamilyStrict: &relaxed}, strp("ipv6"), nil, true},
		{"env-only instance ignores relaxed", FamilyEnvOnly, "", config.Global{IPFamilyStrict: &relaxed}, nil, strp("ipv4"), true},
		{"external env warns", FamilyExternal, "true", config.Global{}, nil, nil, false},
		{"external global strict", FamilyExternal, "", config.Global{IPFamily: strp("ipv4")}, nil, nil, true},
		{"external auto without env", FamilyExternal, "", config.Global{IPFamily: strp("auto")}, nil, nil, false},
		{"unregistered global strict", FamilyUnregistered, "", config.Global{IPFamily: strp("ipv4")}, nil, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.mode == FamilyUnregistered {
				withCapability(t, "family_test", FamilyCapability{})
				delete(FamilyCapabilities, "family_test")
			} else {
				withCapability(t, "family_test", FamilyCapability{Mode: tc.mode, Missing: "test"})
			}
			freeze(t, tc.env, tc.global)
			err := PrepareInputFamily("local.family_test", newFamilyTestInput(tc.plugin, tc.ins))
			if (err != nil) != tc.reject {
				t.Fatalf("err = %v, reject = %t", err, tc.reject)
			}
		})
	}
}

func TestCheckRootFamily(t *testing.T) {
	toml := func(s string) cfg.ConfigWithFormat { return cfg.ConfigWithFormat{Config: s, Format: cfg.TomlFormat} }
	instanceLevel := toml("[[instances]]\nip_family = \"ipv6\"\ntargets = [\"a\"]\n")
	root := toml("ip_family = \"ipv4\"\n[[instances]]\ntargets = [\"b\"]\n")
	if err := checkRootFamily([]cfg.ConfigWithFormat{root}); err != nil {
		t.Fatalf("single file: %v", err)
	}
	if err := checkRootFamily([]cfg.ConfigWithFormat{instanceLevel, instanceLevel}); err != nil {
		t.Fatalf("instance level: %v", err)
	}
	for _, other := range []cfg.ConfigWithFormat{
		root,
		{Config: "ip_family: ipv6\ninstances: []\n", Format: cfg.YamlFormat},
		{Config: `{"ip_family": "auto"}`, Format: cfg.JsonFormat},
	} {
		if err := checkRootFamily([]cfg.ConfigWithFormat{instanceLevel, other}); err == nil || !strings.Contains(err.Error(), "[[instances]]") {
			t.Fatalf("%s root accepted: %v", other.Format, err)
		}
	}
}

func TestLocalProviderRejectsRootFamilyInMultipleFiles(t *testing.T) {
	lp := &LocalProvider{}
	configs := []cfg.ConfigWithFormat{
		{Config: "ip_family = \"ipv4\"\n", Format: cfg.TomlFormat},
		{Config: "[[instances]]\n", Format: cfg.TomlFormat},
	}
	if _, err := lp.LoadInputConfig(configs, newFamilyTestInput(nil)); err == nil {
		t.Fatal("multi-file root ip_family accepted")
	}
	in := newFamilyTestInput(nil)
	if _, err := lp.LoadInputConfig(configs[:1], in); err != nil || in.IPFamily == nil || *in.IPFamily != "ipv4" {
		t.Fatalf("single file root ip_family: %v %v", err, in.IPFamily)
	}
}
