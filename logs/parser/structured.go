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
	// Fields holds extra fields for JSON output. By default, Logstash events
	// also include the line after masking under "content".
	Fields map[string]string
}

// ParseStructuredForSource parses the application line after filtering and masking.
// A nil result leaves the line unchanged.
func ParseStructuredForSource(source *logsconfig.LogSource, line []byte) *StructuredLog {
	format, ok := logsconfig.ParseLogFormat(source.Config.LogFormat)
	if !ok {
		return nil
	}
	parsed := parseLogstashLine(line, source)
	if parsed == nil && format == logsconfig.LogFormatSpringBoot {
		return parseSpringBootText(line)
	}
	return parsed
}

// logstashStandardFields lists keys excluded from generic MDC extraction.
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

func parseLogstashLine(line []byte, source *logsconfig.LogSource) *StructuredLog {
	trimmed := bytes.TrimSpace(line)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil
	}

	var raw map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &raw); err != nil {
		return nil
	}

	timestamp := rawString(raw, "@timestamp")
	if timestamp == "" || isECSEvent(raw) {
		return nil
	}
	// Keep incompatible bodies intact, even when keep_raw_content is off.
	// An explicit empty string is valid, as is a stack trace on its own.
	for _, key := range []string{"message", "stack_trace"} {
		if value := raw[key]; len(value) > 0 && value[0] != '"' {
			return nil
		}
	}
	stackTrace := rawString(raw, "stack_trace")
	if raw["message"] == nil && stackTrace == "" {
		return nil
	}
	messageBody := rawString(raw, "message")
	level := rawString(raw, "level")
	logger := rawString(raw, "logger_name")

	fields := make(map[string]string, len(raw))
	// Treat every other top-level scalar as an MDC field. Standard fields are
	// added afterwards so they take precedence over same-named MDC keys.
	for key, value := range raw {
		if _, standard := logstashStandardFields[key]; standard || !source.AllowsMDCKey(key) {
			continue
		}
		if scalar, ok := rawScalarString(value); ok {
			fields[key] = scalar
		}
	}
	addTrimmedField(fields, "level", level)
	addTrimmedField(fields, "logger", logger)
	addTrimmedField(fields, "thread", rawString(raw, "thread_name"))
	addTrimmedField(fields, "trace_id", firstNonEmpty(rawString(raw, "trace_id"), rawString(raw, "traceId")))
	addTrimmedField(fields, "span_id", firstNonEmpty(rawString(raw, "span_id"), rawString(raw, "spanId")))

	body := []byte(logstashBody(messageBody, stackTrace))
	if source.Config.KeepRawContentEnabled() {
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

// ECS also uses @timestamp and message, but has different field mappings.
func isECSEvent(raw map[string]json.RawMessage) bool {
	if raw["ecs.version"] != nil {
		return true
	}
	ecs := raw["ecs"]
	if len(ecs) == 0 || ecs[0] != '{' {
		return false
	}
	var fields map[string]json.RawMessage
	return json.Unmarshal(ecs, &fields) == nil && fields["version"] != nil
}

// springHeader accepts an optional application name and group before the thread:
// 2026-01-01T00:00:00.000Z  INFO 123 --- [demo] [group] [main] a.b.App : ready
// Try the thread alone first so a following correlation ID stays separate.
var springHeader = regexp.MustCompile(`^\d{4}-\d\d-\d\d[T ]\d\d:\d\d:\d\d[.,]\d+(?:Z|[+-]\d\d:\d\d)? +(?P<level>[A-Z]+) +\d+ +--- +` +
	`(?:\[[^\]\n]*\] +){0,2}?\[(?P<thread>[^\]\n]+)\] +` +
	`(?:\[(?:(?P<trace_id>[a-fA-F0-9]{32})-(?P<span_id>[a-fA-F0-9]{16})| +)\] +|` +
	`(?:trace_id=(?P<trace_id>[a-fA-F0-9]{32}) +)?(?:span_id=(?P<span_id>[a-fA-F0-9]{16}) +)?)` +
	`(?P<logger>[^\s]+) +:`)

// clientHeader matches a bracketed PID, thread and logger followed by a dash:
// 2026-01-01 00:00:00.000 WARN  [123] [worker] [a.b.Client#?:?] - retry
var clientHeader = regexp.MustCompile(`^\d{4}-\d\d-\d\d \d\d:\d\d:\d\d[.,]\d+ +([A-Z]+) +\[\d+\] +\[([^\]\n]+)\] +\[([^#\]\n]+)(?:#[^\]\n]*)?\] +-`)

func parseSpringBootText(line []byte) *StructuredLog {
	if match := springHeader.FindSubmatch(line); match != nil {
		fields := make(map[string]string, 5)
		for i, key := range springHeader.SubexpNames() {
			if key != "" && len(match[i]) > 0 {
				addTrimmedField(fields, key, string(match[i]))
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
		addTrimmedField(fields, "level", string(match[1]))
		addTrimmedField(fields, "thread", string(match[2]))
		addTrimmedField(fields, "logger", string(match[3]))
		return &StructuredLog{
			Content: line,
			Status:  statusFromLevel(string(match[1])),
			Fields:  fields,
		}
	}

	return nil
}

func statusFromLevel(level string) string { return StatusFromLevel(level) }

// StatusFromLevel normalizes application levels for both parsing modes.
func StatusFromLevel(level string) string {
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

func addTrimmedField(fields map[string]string, key, value string) {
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
