//go:build !no_logs

package processor

import (
	"encoding/json"
	"testing"
	"time"

	"flashcat.cloud/categraf/config"
	logsconfig "flashcat.cloud/categraf/config/logs"
	"flashcat.cloud/categraf/logs/message"
)

func TestJSONEncoderPipelineDefaults(t *testing.T) {
	prev, host := config.Config.Load(), config.HostInfo
	t.Cleanup(func() { config.Config.Store(prev); config.HostInfo = host })
	config.HostInfo = &config.HostInfoCache{}
	config.HostInfo.SetHostname("agent")
	logs := config.Logs{SendType: "kafka", Accuracy: "s"}
	logs.Topic = "X"
	kafka := NewJSONEncoder(logs)
	logs.Topic, logs.Accuracy, logs.SendType = "Y", "ms", "http"
	logs.APIKey = "test-only"
	config.Config.Store(&config.ConfigType{Logs: logs})
	http := NewJSONEncoder(logs)

	for _, tt := range []struct {
		name      string
		encoder   Encoder
		item      logsconfig.LogsConfig
		topic     string
		timestamp int64
		key       string
	}{
		{"old pipeline", kafka, logsconfig.LogsConfig{}, "X", 123, "agent/app.log"},
		{"item overrides", kafka, logsconfig.LogsConfig{Topic: "item", Accuracy: "m"}, "item", 2, "agent/app.log"},
		{"new pipeline", http, logsconfig.LogsConfig{}, "Y", 123000, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tt.item.Path = "app.log"
			source := logsconfig.NewLogSource("test", &tt.item)
			source.SetSourceType(logsconfig.FileType)
			msg := message.NewMessageWithSource([]byte("line"), "", source, 0)
			msg.Timestamp = time.Unix(123, 0)
			payload, err := tt.encoder.Encode(msg, msg.Content)
			if err != nil {
				t.Fatal(err)
			}
			var got jsonPayload
			if err := json.Unmarshal(payload, &got); err != nil {
				t.Fatal(err)
			}
			if got.Topic != tt.topic || got.Timestamp != tt.timestamp || got.MsgKey != tt.key {
				t.Fatalf("unexpected pipeline defaults: topic=%q timestamp=%d", got.Topic, got.Timestamp)
			}
		})
	}
}
