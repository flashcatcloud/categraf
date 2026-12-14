package hadoop

import (
	"testing"

	"flashcat.cloud/categraf/pkg/cfg"
)

func loadHadoop(t *testing.T, content string) *Hadoop {
	t.Helper()
	ins := &Hadoop{}
	if err := cfg.LoadConfigs([]cfg.ConfigWithFormat{{Config: content, Format: cfg.TomlFormat}}, ins); err != nil {
		t.Fatal(err)
	}
	if err := ins.Init(); err != nil {
		t.Fatal(err)
	}
	return ins
}

func TestCommonSectionAndRootKeys(t *testing.T) {
	const components = `
[[components]]
name = "NameNode"
port = 9870
`
	for _, tc := range []struct {
		name    string
		content string
		want    CommonConfig
	}{
		{
			name: "common section",
			content: `
[common]
useSASL = true
saslUsername = "HTTP/_HOST"
saslMechanism = "gssapi"
kerberosAuthType = "keytabAuth"
keyTabPath = "/etc/hadoop.keytab"
kerberosConfigPath = "/etc/krb5.conf"
realm = "EXAMPLE.COM"
` + components,
			want: CommonConfig{UseSASL: true, SaslUsername: "HTTP/_HOST", SaslDisablePAFXFast: true, SaslMechanism: "gssapi",
				KerberosAuthType: "keytabAuth", KeyTabPath: "/etc/hadoop.keytab", KerberosConfigPath: "/etc/krb5.conf", Realm: "EXAMPLE.COM"},
		},
		{
			name: "root keys",
			content: `
useSASL = true
saslMechanism = "plain"
saslDisablePAFXFast = false
` + components,
			want: CommonConfig{UseSASL: true, SaslMechanism: "plain"},
		},
		{
			name: "common overrides root, omitted keys keep root values",
			content: `
saslMechanism = "plain"
realm = "ROOT.EXAMPLE"

[common]
useSASL = true
saslDisablePAFXFast = false
saslMechanism = "gssapi"
` + components,
			want: CommonConfig{UseSASL: true, SaslMechanism: "gssapi", Realm: "ROOT.EXAMPLE"},
		},
		{
			name:    "defaults",
			content: components,
			want:    CommonConfig{SaslDisablePAFXFast: true},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := loadHadoop(t, tc.content).CommonConfig; got != tc.want {
				t.Fatalf("got %+v, want %+v", got, tc.want)
			}
		})
	}
}
