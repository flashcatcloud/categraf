package kafkax

import (
	"testing"

	"flashcat.cloud/categraf/pkg/netx"
	"github.com/IBM/sarama"
)

func TestPrepareConfigPolicy(t *testing.T) {
	cfg := sarama.NewConfig()
	brokers := []string{"broker.invalid:9092"}
	got, gotBrokers, err := PrepareConfig(cfg, brokers, netx.NewFamilyPolicy(netx.FamilyAuto, netx.SourceModule))
	if err != nil || got != cfg || len(gotBrokers) != 1 {
		t.Fatalf("auto policy must keep the config: %v %v", got == cfg, err)
	}
	got, _, err = PrepareConfig(cfg, brokers, netx.NewFamilyPolicy(netx.FamilyIPv6, netx.SourceModule))
	if err != nil {
		t.Fatal(err)
	}
	if got == cfg || cfg.Net.Proxy.Enable {
		t.Fatal("shared config modified")
	}
	if !got.Net.Proxy.Enable || got.Net.Proxy.Dialer == nil {
		t.Fatal("policy dialer not installed")
	}
	if n := got.Net.SASL.GSSAPI.NetworkPolicy("udp"); n != "udp6" {
		t.Fatalf("GSSAPI network = %s", n)
	}
}
