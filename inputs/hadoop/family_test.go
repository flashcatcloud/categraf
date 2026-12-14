package hadoop

import (
	"strings"
	"testing"

	"flashcat.cloud/categraf/pkg/netx"
)

func TestSASLRequiresUsernameUnderConfiguredFamily(t *testing.T) {
	for _, tc := range []struct {
		name     string
		policy   netx.FamilyPolicy
		username string
		wantErr  bool
	}{
		{"ipv4 without username", netx.NewFamilyPolicy(netx.FamilyIPv4, netx.SourceInstance), "", true},
		{"ipv6 without username", netx.NewFamilyPolicy(netx.FamilyIPv6, netx.SourceGlobal), "", true},
		{"ipv4 with username", netx.NewFamilyPolicy(netx.FamilyIPv4, netx.SourceInstance), "HTTP/_HOST", false},
		{"PREFER_IPV4_STACK without username", netx.IPv4Policy(), "", false},
		{"default without username", netx.FamilyPolicy{}, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ins := &Hadoop{Components: []ComponentOption{{Name: "NameNode"}}}
			ins.UseSASL = true
			ins.SaslUsername = tc.username
			ins.SetFamilyPolicy(tc.policy)
			err := ins.Init()
			if tc.wantErr != (err != nil && strings.Contains(err.Error(), "saslUsername")) {
				t.Fatalf("err = %v, want error: %t", err, tc.wantErr)
			}
		})
	}
}
