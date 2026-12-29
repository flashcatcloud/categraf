//go:build !no_logs

// Package level shares severity names between parsers, processors and messages.
package level

import "strings"

const (
	Debug    = "debug"
	Info     = "info"
	Warning  = "warn"
	Error    = "error"
	Critical = "critical"
)

// Normalize returns an empty string for an unrecognized application level.
func Normalize(level string) string {
	switch strings.ToUpper(strings.TrimSpace(level)) {
	case "TRACE", "DEBUG":
		return Debug
	case "INFO":
		return Info
	case "WARN", "WARNING":
		return Warning
	case "ERROR":
		return Error
	case "FATAL", "CRITICAL":
		return Critical
	default:
		return ""
	}
}
