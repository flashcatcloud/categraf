//go:build !no_prometheus

package prometheus

import (
	"net"
	"net/http"
	"sync"
	"time"

	internalaws "flashcat.cloud/categraf/pkg/aws"
	"flashcat.cloud/categraf/pkg/googlex"
	"flashcat.cloud/categraf/pkg/netx"
	"flashcat.cloud/categraf/pkg/zkx"
	"github.com/go-zookeeper/zk"
	commonconfig "github.com/prometheus/common/config"
	"github.com/prometheus/prometheus/util/httppolicy"
)

// newNetworkPolicy captures PREFER_IPV4_STACK; see newNetworkPolicyFor.
func newNetworkPolicy() (*httppolicy.Policy, func()) {
	return newNetworkPolicyFor(netx.EnvPolicy())
}

// newNetworkPolicyFor captures the agent.prometheus policy before any
// subsystem creates clients: scraping, service discovery, notifier, remote
// read/write and credential refresh. HTTP options also apply to
// common/config's independent OAuth token transport. A policy which does not
// fix a family keeps every SDK default, which also shields PREFER_IPV4_STACK
// for an explicit auto.
func newNetworkPolicyFor(family netx.FamilyPolicy) (*httppolicy.Policy, func()) {
	if !family.Fixed() {
		return nil, func() {}
	}
	credentials := googlex.FromPolicy(family)
	var ownedMu sync.Mutex
	var owned []*http.Client
	dial := family.WrapDial((&net.Dialer{}).DialContext)
	network := family.Network
	lookup := family.LookupHost(net.DefaultResolver)
	return &httppolicy.Policy{
			HTTPClientOptions:   []commonconfig.HTTPClientOption{commonconfig.WithDialContextFunc(dial), commonconfig.WithOAuth2DialContextFunc(dial)},
			ConfigureHTTPClient: credentials.Client,
			OwnHTTPClient:       func(client *http.Client) { ownedMu.Lock(); defer ownedMu.Unlock(); owned = append(owned, client) },
			LookupHost:          lookup,
			Network:             network,
			AWSOptions:          internalaws.HTTPClientOptions(family),
			GoogleOptions:       credentials.Options(),
			ZKHostProvider:      func(timeout time.Duration) zk.HostProvider { return zkx.NewHostProviderWithLookup(timeout, lookup) },
			ZKDialer: func(networkName, address string, timeout time.Duration) (net.Conn, error) {
				return family.Dialer(&net.Dialer{Timeout: timeout}).Dial(networkName, address)
			},
		}, func() {
			credentials.Close()
			ownedMu.Lock()
			defer ownedMu.Unlock()
			for _, client := range owned {
				client.CloseIdleConnections()
			}
		}
}
