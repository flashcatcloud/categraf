//go:build !no_logs

package processor_test

import (
	"bytes"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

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

	msg.Timestamp = time.Unix(1704067200, 0)
	for _, mode := range []string{"http", "kafka", ""} {
		t.Run("send_type="+mode, func(t *testing.T) {
			logs := config.Logs{APIKey: apiKey, SendType: mode}
			config.Config.Store(&config.ConfigType{Logs: logs})
			msg.ExtraFields = nil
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

			// Additional fields must never overwrite transport metadata or
			// introduce a Kafka key on other transports.
			msg.ExtraFields = map[string]string{"msg_key": "override", "custom": "value"}
			for key := range record {
				msg.ExtraFields[key] = "override"
			}
			withExtras, err := processor.NewJSONEncoder(config.Config.Load().Logs).Encode(msg, msg.Content)
			if err != nil {
				t.Fatal(err)
			}
			var got map[string]any
			if err := json.Unmarshal(withExtras, &got); err != nil {
				t.Fatal(err)
			}
			record["custom"] = "value"
			if !maps.Equal(got, record) {
				t.Fatalf("fields with extras = %v, want %v", got, record)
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

func TestJSONEncoderExtraFields(t *testing.T) {
	oldConfig, oldHost := config.Config.Load(), config.HostInfo
	t.Cleanup(func() {
		config.Config.Store(oldConfig)
		config.HostInfo = oldHost
	})
	config.Config.Store(&config.ConfigType{})
	config.HostInfo = &config.HostInfoCache{}
	config.HostInfo.SetHostname("test-agent")

	source := logsconfig.NewLogSource("test", &logsconfig.LogsConfig{Path: "app.log", Source: "spring-boot", Service: "demo"})
	source.SetSourceType(logsconfig.FileType)
	msg := message.NewMessageWithSource([]byte("failed\nboom"), message.StatusError, source, 0)
	msg.Timestamp = time.Date(2024, 1, 1, 8, 15, 0, 111037681, time.UTC)
	msg.ExtraFields = map[string]string{
		"level":    "ERROR",
		"logger":   "a.b.Json",
		"thread":   "worker-2",
		"trace_id": "0123456789abcdef0123456789abcdef",
		"content":  `{"raw":true}`,
		"fcsource": "must-not-override",
		"empty":    "",
	}

	payload, err := processor.NewJSONEncoder(config.Config.Load().Logs).Encode(msg, msg.Content)
	if err != nil {
		t.Fatal(err)
	}
	var record map[string]any
	if err := json.Unmarshal(payload, &record); err != nil {
		t.Fatal(err)
	}
	if record["message"] != "failed\nboom" || record["status"] != message.StatusError {
		t.Fatalf("unexpected record: %v", record)
	}
	if record["timestamp"] != float64(msg.Timestamp.UnixMilli()) {
		t.Fatalf("timestamp = %v, want event time", record["timestamp"])
	}
	for key, want := range map[string]string{
		"level":    "ERROR",
		"logger":   "a.b.Json",
		"thread":   "worker-2",
		"trace_id": "0123456789abcdef0123456789abcdef",
		"content":  `{"raw":true}`,
		"fcsource": "spring-boot",
	} {
		if got := record[key]; got != want {
			t.Errorf("%s = %v, want %q", key, got, want)
		}
	}
	if record["empty"] != "" {
		t.Error("empty extra field was not preserved")
	}
}

func TestJSONEncoderReservedMsgKeyAndAccuracy(t *testing.T) {
	oldConfig, oldHost := config.Config.Load(), config.HostInfo
	t.Cleanup(func() {
		config.Config.Store(oldConfig)
		config.HostInfo = oldHost
	})
	config.Config.Store(&config.ConfigType{})
	config.HostInfo = &config.HostInfoCache{}
	config.HostInfo.SetHostname("test-agent")
	config.Config.Load().Logs.SendType = "kafka"
	config.Config.Load().Logs.Topic = "global-topic"
	config.Config.Load().Logs.Accuracy = "s"

	source := logsconfig.NewLogSource("test", &logsconfig.LogsConfig{Path: "app.log", Source: "spring-boot", Service: "demo", Topic: "item-topic"})
	source.SetSourceType(logsconfig.FileType)
	msg := message.NewMessageWithSource([]byte("hello"), message.StatusInfo, source, 0)
	msg.Timestamp = time.Date(2024, 1, 1, 0, 0, 1, 500000000, time.UTC)
	msg.ExtraFields = map[string]string{
		"msg_key": "should-not-override",
		"empty":   "",
		"tenant":  "t1",
	}

	payload, err := processor.NewJSONEncoder(config.Config.Load().Logs).Encode(msg, msg.Content)
	if err != nil {
		t.Fatal(err)
	}
	var record map[string]any
	if err := json.Unmarshal(payload, &record); err != nil {
		t.Fatal(err)
	}
	if record["topic"] != "item-topic" {
		t.Fatalf("topic = %v, want item-topic", record["topic"])
	}
	if record["msg_key"] != "test-agent/app.log" {
		t.Fatalf("msg_key = %v, want generated key", record["msg_key"])
	}
	if record["timestamp"] != float64(1704067201) {
		t.Fatalf("timestamp = %v, want seconds", record["timestamp"])
	}
	if record["tenant"] != "t1" {
		t.Fatalf("tenant = %v, want t1", record["tenant"])
	}
	if record["empty"] != "" {
		t.Fatal("empty field should be preserved")
	}
}

func TestJSONEncoderAccuracyMinute(t *testing.T) {
	oldConfig, oldHost := config.Config.Load(), config.HostInfo
	t.Cleanup(func() {
		config.Config.Store(oldConfig)
		config.HostInfo = oldHost
	})
	config.Config.Store(&config.ConfigType{})
	config.HostInfo = &config.HostInfoCache{}
	config.HostInfo.SetHostname("test-agent")
	config.Config.Load().Logs.Accuracy = "m"

	source := logsconfig.NewLogSource("test", &logsconfig.LogsConfig{Path: "app.log", Source: "s", Service: "svc"})
	msg := message.NewMessageWithSource([]byte("hello"), message.StatusInfo, source, 0)
	msg.Timestamp = time.Date(2024, 1, 1, 0, 1, 30, 0, time.UTC)
	msg.ExtraFields = map[string]string{"k": "v"}

	payload, err := processor.NewJSONEncoder(config.Config.Load().Logs).Encode(msg, msg.Content)
	if err != nil {
		t.Fatal(err)
	}
	var record map[string]any
	if err := json.Unmarshal(payload, &record); err != nil {
		t.Fatal(err)
	}
	if record["timestamp"] != float64(1704067260000/60000) {
		t.Fatalf("timestamp = %v", record["timestamp"])
	}
}
