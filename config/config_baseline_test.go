//go:build !no_logs

package config

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"
)

// conf.sha256 was exported with InitConfig("../conf", 0, false, false, 0, "")
// on 8d295579. Hash each section separately to avoid copying sample credentials.
// The Logs row was refreshed after merging #1544, which only added empty fields.
// The Log row was refreshed when log.level was added to conf/config.toml.
// The Logs row was refreshed when kubernetes_pod_expiration_duration was added.
func TestStartupBaseline(t *testing.T) {
	c, err := (options{dir: "../conf"}).read()
	if err != nil {
		t.Fatal(err)
	}
	if err = c.validate(); err != nil {
		t.Fatal(err)
	}
	baseline, err := os.ReadFile("testdata/baseline/conf.sha256")
	if err != nil {
		t.Fatal(err)
	}
	want := strings.Split(strings.TrimSpace(string(baseline)), "\n")
	v := reflect.ValueOf(*c)
	if len(want) != v.NumField() {
		t.Fatalf("field count changed: %d vs %d", len(want), v.NumField())
	}
	for i, row := range want {
		data, err := json.Marshal(v.Field(i).Interface())
		if err != nil {
			t.Fatal(err)
		}
		name := v.Type().Field(i).Name
		if fmt.Sprintf("%s %x", name, sha256.Sum256(data)) != row {
			t.Errorf("startup changed %s", name)
		}
	}
}
