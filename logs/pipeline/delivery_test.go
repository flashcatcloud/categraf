//go:build !no_logs

package pipeline

import (
	"testing"

	"github.com/IBM/sarama"

	"flashcat.cloud/categraf/config"
	logsconfig "flashcat.cloud/categraf/config/logs"
)

func TestOutputCredentialsAreIndependent(t *testing.T) {
	l := config.Logs{APIKey: "MAIN", SendWithTLS: true, BatchConcurrence: 3}
	l.Config = sarama.NewConfig()
	l.Net.SASL.User = "MAIN"
	l.SaslEnable, l.SaslUser, l.SaslPassword = true, "MAIN", "MAIN"
	l.TLSCA, l.TLSKey, l.TLSCert, l.TLSKeyPwd = "MAIN", "MAIN", "MAIN", "MAIN"
	plain := outputConfig(l, logsconfig.KafkaOutput{SendTo: "plain:9092"})
	if plain.Config != nil || plain.APIKey != "" || plain.SaslEnable || plain.SaslUser != "" || plain.SaslPassword != "" || plain.SendWithTLS || plain.TLSCA != "" || plain.TLSKey != "" || plain.TLSKeyPwd != "" || plain.TLSCert != "" {
		t.Fatal("named producer inherited main credentials")
	}
	secure := outputConfig(l, logsconfig.KafkaOutput{SendTo: "secure:9092", SendWithTLS: true, TLSCA: "other", SaslEnable: true, SaslPassword: "other"})
	if secure.SendTo != "secure:9092" || !secure.UseTLS || secure.TLSCA != "other" || !secure.SaslEnable || secure.SaslPassword != "other" || secure.BatchConcurrence != 3 || l.Config == nil || l.Net.SASL.User != "MAIN" {
		t.Fatal("output snapshot not isolated")
	}
}
