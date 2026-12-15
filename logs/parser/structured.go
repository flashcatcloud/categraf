//go:build !no_logs

// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package parser

import (
	"bytes"
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
	"time"

	logsconfig "flashcat.cloud/categraf/config/logs"
	"flashcat.cloud/categraf/logs/message"
)

// StructuredLog is the result of parsing one structured log line.
type StructuredLog struct {
	// Content is the log body sent downstream. For Logstash events it is the
	// message field, with stack_trace appended when present. Unmatched lines
	// keep their original content.
	Content []byte
	// Status is the categraf log status derived from the event level.
	Status string
	// Timestamp is the event time from @timestamp. It is zero when the event
	// has no parseable timestamp.
	Timestamp time.Time
	// Fields contains extracted fields that are added to the encoded payload
	// as top-level fields. For Logstash events this includes the original raw
	// JSON line under "content" and MDC key/value pairs.
	Fields map[string]string
}

// ParseStructured retains the standalone parser's strict Spring Boot checks
// and raw fallback for empty events. File collection uses ParseStructuredForSource.
// It returns nil when the line does not match the requested format; callers
// should then keep the original line unchanged.
func ParseStructured(format string, line []byte) *StructuredLog {
	return parseStructured(format, line, nil)
}

// ParseStructuredForSource filters MDC keys before mapping standard fields.
func ParseStructuredForSource(source *logsconfig.LogSource, line []byte) *StructuredLog {
	return parseStructured(source.Config.LogFormat, line, source)
}

func parseStructured(format string, line []byte, source *logsconfig.LogSource) *StructuredLog {
	switch strings.ToLower(strings.TrimSpace(format)) {
	case logsconfig.LogFormatLogstash:
		return parseLogstashLine(line, source, false)
	case logsconfig.LogFormatSpringBoot:
		if parsed := parseLogstashLine(line, source, source == nil); parsed != nil {
			return parsed
		}
		return parseSpringBootText(line)
	default:
		return nil
	}
}

// logstashStandardFields are handled explicitly and must not be copied into
// the generic MDC field set.
var logstashStandardFields = map[string]struct{}{
	"@timestamp":  {},
	"@version":    {},
	"message":     {},
	"logger_name": {},
	"thread_name": {},
	"level":       {},
	"level_value": {},
	"stack_trace": {},
	"tags":        {},
	"content":     {},
	"trace_id":    {},
	"span_id":     {},
	"traceId":     {},
	"spanId":      {},
}

func parseLogstashLine(line []byte, source *logsconfig.LogSource, strictSpringBoot bool) *StructuredLog {
	trimmed := bytes.TrimSpace(line)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil
	}

	var raw map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &raw); err != nil {
		return nil
	}

	timestamp := rawString(raw, "@timestamp")
	if timestamp == "" {
		return nil
	}
	level := rawString(raw, "level")
	logger := rawString(raw, "logger_name")
	messageBody := rawString(raw, "message")
	stackTrace := rawString(raw, "stack_trace")

	if strictSpringBoot && (rawString(raw, "@version") != "1" || logger == "") {
		return nil
	}
	// An explicitly empty string is still a valid Logstash message.
	rawMessage := raw["message"]
	hasMessage := len(rawMessage) > 0 && rawMessage[0] == '"'
	if !hasMessage && stackTrace == "" && logger == "" && level == "" {
		return nil
	}

	fields := make(map[string]string, len(raw))
	// Treat every other top-level scalar as an MDC field. Standard fields are
	// added afterwards so they take precedence over same-named MDC keys.
	for key, value := range raw {
		if _, standard := logstashStandardFields[key]; standard || (source != nil && !source.AllowsMDCKey(key)) {
			continue
		}
		if scalar, ok := rawScalarString(value); ok {
			addField(fields, key, scalar)
		}
	}
	addField(fields, "level", level)
	addField(fields, "logger", logger)
	addField(fields, "thread", rawString(raw, "thread_name"))
	addField(fields, "trace_id", firstNonEmpty(rawString(raw, "trace_id"), rawString(raw, "traceId")))
	addField(fields, "span_id", firstNonEmpty(rawString(raw, "span_id"), rawString(raw, "spanId")))

	body := []byte(logstashBody(messageBody, stackTrace))
	if source == nil && len(body) == 0 {
		body = line
	} else if source == nil || source.Config.KeepRawContentEnabled() {
		fields["content"] = string(line)
	}

	var eventTime time.Time
	if parsed, err := time.Parse(time.RFC3339Nano, timestamp); err == nil {
		eventTime = parsed.UTC()
	}

	return &StructuredLog{
		Content:   body,
		Status:    statusFromLevel(level),
		Timestamp: eventTime,
		Fields:    fields,
	}
}

// springHeader matches Spring Boot's default plain-text file pattern:
// 2026-12-12T10:00:00.001+08:00  INFO 123 --- [demo] [pool-1] trace_id=... span_id=... a.b.Test    : hello
// Try a thread without an application name first, so a Micrometer
// correlation ID following the thread is not mistaken for the thread.
var springHeader = regexp.MustCompile(`^\d{4}-\d\d-\d\d[T ]\d\d:\d\d:\d\d[.,]\d+(?:Z|[+-]\d\d:\d\d)? +(?P<level>[A-Z]+) +\d+ +--- +` +
	`(?:\[[^\]\n]*\] +)??\[(?P<thread>[^\]\n]+)\] +` +
	`(?:\[(?:(?P<trace_id>[a-fA-F0-9]{32})-(?P<span_id>[a-fA-F0-9]{16})| +)\] +|` +
	`(?:trace_id=(?P<trace_id>[a-fA-F0-9]{32}) +)?(?:span_id=(?P<span_id>[a-fA-F0-9]{16}) +)?)` +
	`(?P<logger>[^\s]+) +:`)

// clientHeader matches the Spring Boot client style header used by some
// internal libraries:
// 2026-12-12 10:00:00.001 WARN  [123] [worker] [a.b.Client#?:?] - retry
var clientHeader = regexp.MustCompile(`^\d{4}-\d\d-\d\d \d\d:\d\d:\d\d[.,]\d+ +([A-Z]+) +\[\d+\] +\[([^\]\n]+)\] +\[([^#\]\n]+)(?:#[^\]\n]*)?\] +-`)

func parseSpringBootText(line []byte) *StructuredLog {
	if match := springHeader.FindSubmatch(line); match != nil {
		fields := make(map[string]string, 5)
		for i, key := range springHeader.SubexpNames() {
			if key != "" && len(match[i]) > 0 {
				addField(fields, key, string(match[i]))
			}
		}
		return &StructuredLog{
			Content: line,
			Status:  statusFromLevel(fields["level"]),
			Fields:  fields,
		}
	}

	if match := clientHeader.FindSubmatch(line); match != nil {
		fields := make(map[string]string, 3)
		addField(fields, "level", string(match[1]))
		addField(fields, "thread", string(match[2]))
		addField(fields, "logger", string(match[3]))
		return &StructuredLog{
			Content: line,
			Status:  statusFromLevel(string(match[1])),
			Fields:  fields,
		}
	}

	return nil
}

func statusFromLevel(level string) string {
	switch strings.ToUpper(strings.TrimSpace(level)) {
	case "TRACE", "DEBUG":
		return message.StatusDebug
	case "INFO":
		return message.StatusInfo
	case "WARN", "WARNING":
		return message.StatusWarning
	case "ERROR":
		return message.StatusError
	case "FATAL", "CRITICAL":
		return message.StatusCritical
	default:
		return ""
	}
}

func rawString(raw map[string]json.RawMessage, key string) string {
	value, ok := raw[key]
	if !ok {
		return ""
	}
	var result string
	if err := json.Unmarshal(value, &result); err != nil {
		return ""
	}
	return result
}

func rawScalarString(value json.RawMessage) (string, bool) {
	if len(value) == 0 || value[0] == '{' || value[0] == '[' || string(value) == "null" {
		return "", false
	}
	var str string
	if err := json.Unmarshal(value, &str); err == nil {
		return str, true
	}
	var number json.Number
	if err := json.Unmarshal(value, &number); err == nil {
		return number.String(), true
	}
	var boolean bool
	if err := json.Unmarshal(value, &boolean); err == nil {
		return strconv.FormatBool(boolean), true
	}
	return "", false
}

func logstashBody(messageBody, stackTrace string) string {
	switch {
	case messageBody == "":
		return stackTrace
	case stackTrace == "":
		return messageBody
	default:
		return messageBody + "\n" + stackTrace
	}
}

func addField(fields map[string]string, key, value string) {
	if value = strings.TrimSpace(value); value != "" {
		fields[key] = value
	}
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}
