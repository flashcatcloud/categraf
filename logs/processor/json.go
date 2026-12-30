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

// NewJSONEncoder keeps the pipeline's defaults while a replacement connects
// and while the old sender drains its queue.
func NewJSONEncoder(logs config.Logs) Encoder {
	return &jsonEncoder{topic: logs.Topic, accuracy: logs.Accuracy, kafka: logs.SendType == "kafka"}
}

type jsonEncoder struct {
	topic    string
	accuracy string
	kafka    bool
}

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
	accuracy := j.accuracy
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
	topic := j.topic
	if msg.Origin.LogSource.Config.Topic != "" {
		topic = msg.Origin.LogSource.Config.Topic
	}
	if msg.TargetTopic != "" {
		topic = msg.TargetTopic
	}
	hostname := msg.GetHostname()
	var msgKey string
	if j.kafka {
		msgKey = hostname + "/" + msg.Origin.GetIdentifier()
	}

	payload := jsonPayload{
		Status:    msg.GetStatus(),
		Timestamp: timestamp,
		Hostname:  hostname,
		Service:   msg.Origin.Service(),
		Source:    msg.Origin.Source(),
		Tags:      msg.Origin.TagsToJsonString(),
		Topic:     topic,
		MsgKey:    msgKey,
	}
	if msg.DLQ != nil {
		// Never merge user fields or the redacted body into a dead letter.
		return json.Marshal(struct {
			jsonPayload
			*message.DeadLetter
		}{payload, msg.DLQ})
	}
	payload.Message = toValidUtf8(redactedMsg)
	if len(msg.ExtraFields) == 0 && len(msg.Exported) == 0 {
		return json.Marshal(payload)
	}
	fields := payload.withExtraFields(msg.ExtraFields)
	for key, value := range msg.Exported {
		if _, reserved := fields[key]; !reserved && key != "msg_key" && key != "dlq_error_kind" && key != "dlq_step_path" {
			fields[key] = value
		}
	}
	return json.Marshal(fields)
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
		if _, reserved := fields[key]; !reserved && key != "msg_key" && key != "dlq_error_kind" && key != "dlq_step_path" {
			fields[key] = value
		}
	}
	return fields
}
