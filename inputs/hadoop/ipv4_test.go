package hadoop

import (
	"net/http"
	"testing"

	"flashcat.cloud/categraf/internal/nettest"
	"flashcat.cloud/categraf/pkg/netx"
)

func TestInputHTTPIPv4Policy(t *testing.T) {
	nettest.CheckInputHTTPClient(t, func(t *testing.T, endpoint string) *http.Client {
		component := new(Component)
		if err := component.Initialize(CommonConfig{}, netx.EnvPolicy()); err != nil {
			t.Fatal(err)
		}
		return component.httpClient
	})
}
