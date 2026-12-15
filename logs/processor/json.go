//go:build !no_logs

// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package processor

import (
	"encoding/json"

	"flashcat.cloud/categraf/config"
	"flashcat.cloud/categraf/logs/message"
)

const nanoToMillis = 1000000

// JSONEncoder is a shared json encoder.
var JSONEncoder Encoder = &jsonEncoder{}

// jsonEncoder transforms a message into a JSON byte array.
type jsonEncoder struct{}

// JSON representation of a message.
type jsonPayload struct {
	Message   string `json:"message"`
	Status    string `json:"status"`
	Timestamp int64  `json:"timestamp"`
	Hostname  string `json:"agent_hostname"`
	Service   string `json:"fcservice"`
	Source    string `json:"fcsource"`
	Tags      string `json:"fctags"`
	Topic     string `json:"topic"`
	MsgKey    string `json:"msg_key,omitempty"`
}

// Encode encodes a message into a JSON byte array.
func (j *jsonEncoder) Encode(msg *message.Message, redactedMsg []byte) ([]byte, error) {
	ts := eventTime(msg)
	accuracy := config.Config.Logs.Accuracy
	if msg.Origin.LogSource.Config.Accuracy != "" {
		accuracy = msg.Origin.LogSource.Config.Accuracy
	}
	if accuracy == "" {
		accuracy = "ms"
	}
	timestamp := ts.UnixMilli()
	switch accuracy {
	case "s":
		timestamp = timestamp / 1000
	case "m":
		timestamp = timestamp / 60000
	}
	topic := config.Config.Logs.Topic
	if msg.Origin.LogSource.Config.Topic != "" {
		topic = msg.Origin.LogSource.Config.Topic
	}
	var msgKey string
	if config.Config.Logs.SendType == "kafka" {
		msgKey = msg.GetHostname() + "/" + msg.Origin.GetIdentifier()
	}

	payload := jsonPayload{
		Message:   toValidUtf8(redactedMsg),
		Status:    msg.GetStatus(),
		Timestamp: timestamp,
		Hostname:  msg.GetHostname(),
		Service:   msg.Origin.Service(),
		Source:    msg.Origin.Source(),
		Tags:      msg.Origin.TagsToJsonString(),
		Topic:     topic,
		MsgKey:    msgKey,
	}
	if len(msg.ExtraFields) == 0 {
		return json.Marshal(payload)
	}
	return json.Marshal(payload.withExtraFields(msg.ExtraFields))
}

func (p jsonPayload) withExtraFields(extra map[string]string) map[string]any {
	fields := make(map[string]any, 9+len(extra))
	fields["message"] = p.Message
	fields["status"] = p.Status
	fields["timestamp"] = p.Timestamp
	fields["agent_hostname"] = p.Hostname
	fields["fcservice"] = p.Service
	fields["fcsource"] = p.Source
	fields["fctags"] = p.Tags
	fields["topic"] = p.Topic
	if p.MsgKey != "" {
		fields["msg_key"] = p.MsgKey
	}
	for key, value := range extra {
		// msg_key stays reserved even when omitted on non-Kafka transports.
		if _, reserved := fields[key]; !reserved && key != "msg_key" {
			fields[key] = value
		}
	}
	return fields
}
