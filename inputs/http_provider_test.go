package inputs

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"flashcat.cloud/categraf/config"
	"flashcat.cloud/categraf/pkg/cfg"
)

func TestHTTPProviderRejectsErrorStatusBeforeDecode(t *testing.T) {
	host := config.HostInfo
	config.HostInfo = &config.HostInfoCache{}
	t.Cleanup(func() { config.HostInfo = host })
	for _, status := range []int{300, 401, 503} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(status)
				_, _ = io.WriteString(w, `{"version":"untrusted","configs":{"mem":{"v2":{"config":"private"}}}}`)
			}))
			defer remote.Close()
			p := &HTTPProvider{
				RemoteUrl: remote.URL + "?token=private", client: remote.Client(),
				version: "v1", cache: newInnerCache(),
			}
			changed, err := p.LoadConfig(&config.ConfigType{})
			if err == nil || err.Error() != fmt.Sprintf("http provider: unexpected HTTP status %d", status) {
				t.Fatalf("expected status-only error, got %v", err)
			}
			if changed || p.version != "v1" || p.cache.len() != 0 {
				t.Fatal("error response changed provider cache")
			}
		})
	}
}

func testConfigWithSum(sum string) cfg.ConfigWithFormat {
	c := cfg.ConfigWithFormat{
		Config: "test",
		Format: cfg.TomlFormat,
	}
	c.SetCheckSum(sum)
	return c
}

func TestInnerCacheGetReturnsCopy(t *testing.T) {
	cache := newInnerCache()
	cache.put("cpu", testConfigWithSum("sum-a"))

	got, ok := cache.get("cpu")
	if !ok {
		t.Fatal("expected cache entry")
	}

	got["sum-b"] = testConfigWithSum("sum-b")
	delete(got, "sum-a")

	again, ok := cache.get("cpu")
	if !ok {
		t.Fatal("expected cache entry after mutating returned map")
	}
	if _, ok := again["sum-a"]; !ok {
		t.Fatal("mutating get result removed original cache entry")
	}
	if _, ok := again["sum-b"]; ok {
		t.Fatal("mutating get result added entry to cache")
	}
}

func TestInnerCacheSnapshotReturnsCopy(t *testing.T) {
	cache := newInnerCache()
	cache.put("cpu", testConfigWithSum("sum-a"))

	snapshot := cache.snapshot()
	snapshot["mem"] = map[string]cfg.ConfigWithFormat{
		"sum-b": testConfigWithSum("sum-b"),
	}
	delete(snapshot["cpu"], "sum-a")

	again := cache.snapshot()
	if _, ok := again["cpu"]["sum-a"]; !ok {
		t.Fatal("mutating snapshot removed original cache entry")
	}
	if _, ok := again["mem"]; ok {
		t.Fatal("mutating snapshot added input to cache")
	}
}
