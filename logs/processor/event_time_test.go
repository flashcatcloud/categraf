//go:build !no_logs

package processor

import (
	"strings"
	"testing"
	"time"

	logsconfig "flashcat.cloud/categraf/config/logs"
	"flashcat.cloud/categraf/logs/message"
	"flashcat.cloud/categraf/logs/pb"
)

func TestRawEncoderUsesEventTime(t *testing.T) {
	setupLogHostname(t)
	source := logsconfig.NewLogSource("app", &logsconfig.LogsConfig{})
	msg := message.NewMessageWithSource([]byte("hello"), "", source, 0)
	msg.Timestamp = time.Date(2026, 1, 1, 8, 0, 0, 123456789, time.FixedZone("CST", 8*3600))
	got, err := RawEncoder.Encode(msg, msg.Content)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(got), " 2026-01-01T00:00:00.123456789Z ") {
		t.Fatalf("missing UTC event time in %s", got)
	}
}

func TestProtoEncoderUsesEventTime(t *testing.T) {
	setupLogHostname(t)
	source := logsconfig.NewLogSource("app", &logsconfig.LogsConfig{})
	msg := message.NewMessageWithSource([]byte("hello"), "", source, 0)
	msg.Timestamp = time.Date(2026, 1, 1, 0, 0, 0, 123456789, time.UTC)
	data, err := ProtoEncoder.Encode(msg, msg.Content)
	if err != nil {
		t.Fatal(err)
	}
	var got pb.Log
	if err := got.Unmarshal(data); err != nil {
		t.Fatal(err)
	}
	if got.Timestamp != 1767225600123456789 {
		t.Fatalf("unexpected event time in nanoseconds: %d", got.Timestamp)
	}
}
