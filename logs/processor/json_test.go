//go:build !no_logs

package processor_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"flashcat.cloud/categraf/config"
	logsconfig "flashcat.cloud/categraf/config/logs"
	"flashcat.cloud/categraf/logs/client"
	logshttp "flashcat.cloud/categraf/logs/client/http"
	"flashcat.cloud/categraf/logs/message"
	"flashcat.cloud/categraf/logs/processor"
)

func TestJSONEncoderTransportMetadata(t *testing.T) {
	oldConfig, oldHost := config.Config.Load(), config.HostInfo
	t.Cleanup(func() {
		config.Config.Store(oldConfig)
		config.HostInfo = oldHost
	})
	config.HostInfo = &config.HostInfoCache{}
	config.HostInfo.SetHostname("test-agent")
	const apiKey = "test-only-http-credential"
	source := logsconfig.NewLogSource("test", &logsconfig.LogsConfig{Path: "app.log", Topic: "test-topic"})
	source.SetSourceType(logsconfig.FileType)
	msg := message.NewMessageWithSource([]byte("example"), "", source, 0)

	for _, mode := range []string{"http", "kafka", ""} {
		t.Run("send_type="+mode, func(t *testing.T) {
			logs := config.Logs{APIKey: apiKey, SendType: mode}
			config.Config.Store(&config.ConfigType{Logs: logs})
			payload, err := processor.NewJSONEncoder(logs).Encode(msg, msg.Content)
			if err != nil {
				t.Fatal(err)
			}
			if bytes.Contains(payload, []byte(apiKey)) {
				t.Fatal("log record contains the HTTP API key")
			}
			var record map[string]any
			if err := json.Unmarshal(payload, &record); err != nil {
				t.Fatal(err)
			}
			if record["message"] != "example" || record["topic"] != "test-topic" {
				t.Fatal("message or topic changed")
			}
			key, present := record["msg_key"]
			if mode == "kafka" {
				if key != "test-agent/app.log" {
					t.Errorf("unexpected Kafka message key %v", key)
				}
			} else if present {
				t.Error("non-Kafka record contains msg_key")
			}
			if mode == "http" {
				checkHTTPDelivery(t, payload, apiKey)
			}
		})
	}
}

func checkHTTPDelivery(t *testing.T, payload []byte, apiKey string) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("CATEGRAF-API-KEY") != apiKey {
			t.Error("missing or incorrect HTTP authentication header")
		}
		if body, err := io.ReadAll(r.Body); err != nil || !bytes.Equal(body, payload) {
			t.Error("HTTP body differs from encoded log record")
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	ctx := client.NewDestinationsContext()
	ctx.Start()
	defer ctx.Stop()
	endpoint := logsconfig.Endpoint{Host: strings.TrimPrefix(server.URL, "http://"), APIKey: apiKey}
	destination := logshttp.NewDestination(endpoint, logshttp.JSONContentType, ctx, 0)
	defer destination.Close()
	if err := destination.Send(payload); err != nil {
		t.Fatal(err)
	}
}
