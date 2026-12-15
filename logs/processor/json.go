//go:build !no_logs

// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package processor

import (
	"encoding/json"
	"time"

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
	ts := time.Now().UTC()
	if !msg.Timestamp.IsZero() {
		ts = msg.Timestamp
	}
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
	hostname := msg.GetHostname()
	var msgKey string
	if j.kafka {
		msgKey = hostname + "/" + msg.Origin.GetIdentifier()
	}

	return json.Marshal(jsonPayload{
		Message:   toValidUtf8(redactedMsg),
		Status:    msg.GetStatus(),
		Timestamp: timestamp,
		Hostname:  hostname,
		Service:   msg.Origin.Service(),
		Source:    msg.Origin.Source(),
		Tags:      msg.Origin.TagsToJsonString(),
		Topic:     topic,
		MsgKey:    msgKey,
	})
}
