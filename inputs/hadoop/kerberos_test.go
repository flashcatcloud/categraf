package hadoop

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	kconfig "github.com/jcmturner/gokrb5/v8/config"
	"github.com/jcmturner/gokrb5/v8/iana/etypeID"
	"github.com/jcmturner/gokrb5/v8/keytab"

	"flashcat.cloud/categraf/pkg/netx"
)

func TestKerberosRealm(t *testing.T) {
	for _, tc := range []struct {
		name       string
		configured string
		krb5       string
		want       string
	}{
		{
			name:       "no [realms], configured realm",
			configured: "EXAMPLE.INVALID",
			krb5:       "[libdefaults]\n default_realm = EXAMPLE.INVALID\n dns_lookup_kdc = true\n",
			want:       "EXAMPLE.INVALID",
		},
		{
			name: "no [realms], default_realm",
			krb5: "[libdefaults]\n default_realm = DEFAULT.EXAMPLE\n dns_lookup_kdc = true\n",
			want: "DEFAULT.EXAMPLE",
		},
		{
			name:       "configured realm differs from krb5.conf",
			configured: "CONFIGURED.EXAMPLE",
			krb5:       "[libdefaults]\n default_realm = DEFAULT.EXAMPLE\n[realms]\n FIRST.EXAMPLE = {\n  kdc = kdc.example:88\n }\n",
			want:       "CONFIGURED.EXAMPLE",
		},
		{
			name: "first [realms] entry",
			krb5: "[realms]\n FIRST.EXAMPLE = {\n  kdc = kdc.example:88\n }\n",
			want: "FIRST.EXAMPLE",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conf, err := kconfig.NewFromString(tc.krb5)
			if err != nil {
				t.Fatal(err)
			}
			got, err := kerberosRealm(tc.configured, conf)
			if err != nil || got != tc.want {
				t.Fatalf("got %q, %v; want %q", got, err, tc.want)
			}
		})
	}

	conf, err := kconfig.NewFromString("[libdefaults]\n dns_lookup_kdc = true\n")
	if err != nil {
		t.Fatal(err)
	}
	if realm, err := kerberosRealm("", conf); err == nil {
		t.Fatalf("got realm %q without any realm configured", realm)
	}
}

// A krb5.conf without [realms] used to panic in GetData, outside the
// collector's recover. It must now fail with an error.
func TestSpnegoWithoutRealmsSectionReturnsError(t *testing.T) {
	dir := t.TempDir()
	kt := keytab.New()
	if err := kt.AddEntry("HTTP/collector.example", "EXAMPLE.INVALID", "secret", time.Now(), 1, etypeID.AES256_CTS_HMAC_SHA1_96); err != nil {
		t.Fatal(err)
	}
	b, err := kt.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	keytabPath := filepath.Join(dir, "test.keytab")
	krb5Path := filepath.Join(dir, "krb5.conf")
	if err := os.WriteFile(keytabPath, b, 0o600); err != nil {
		t.Fatal(err)
	}
	// dns_lookup_kdc = false keeps the test offline: Login fails on the
	// missing KDC instead of querying DNS.
	if err := os.WriteFile(krb5Path, []byte("[libdefaults]\n default_realm = EXAMPLE.INVALID\n dns_lookup_kdc = false\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	for _, realm := range []string{"EXAMPLE.INVALID", ""} {
		c := &Component{ComponentOption: ComponentOption{Name: "NameNode"}}
		if err := c.Initialize(CommonConfig{
			UseSASL:            true,
			SaslUsername:       "HTTP/collector.example",
			SaslMechanism:      "gssapi",
			KerberosAuthType:   "keytabAuth",
			KeyTabPath:         keytabPath,
			KerberosConfigPath: krb5Path,
			Realm:              realm,
		}, netx.FamilyPolicy{}); err != nil {
			t.Fatal(err)
		}
		if _, err := c.GetData("http://127.0.0.1:1/jmx"); err == nil {
			t.Fatalf("realm %q: GetData succeeded without a KDC", realm)
		}
	}
}
