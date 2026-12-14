package kafkax

import (
	"flashcat.cloud/categraf/pkg/netx"
	"flashcat.cloud/categraf/pkg/zkx"
	"fmt"
	"github.com/krallistic/kazoo-go"
)

// NewKazooFromEnv covers both eager bootstrap resolution and future dials.
func NewKazooFromEnv(servers []string, config *kazoo.Config) (*kazoo.Kazoo, error) {
	return NewKazoo(servers, config, netx.EnvPolicy())
}

// NewKazoo applies a resolved policy to bootstrap resolution and dials.
func NewKazoo(servers []string, config *kazoo.Config, policy netx.FamilyPolicy) (*kazoo.Kazoo, error) {
	if !policy.Fixed() {
		return kazoo.NewKazoo(servers, config)
	}
	if config == nil {
		config = kazoo.NewConfig()
	}
	if config.HostProvider != nil || config.Dialer != nil {
		return nil, fmt.Errorf("ip_family %s ZooKeeper policy requires an adapted custom host provider and dialer", policy)
	}
	copy := *config
	copy.HostProvider = zkx.NewHostProviderWithPolicy(copy.Timeout, policy)
	copy.Dialer = zkx.Dialer(policy)
	return kazoo.NewKazoo(servers, &copy)
}
