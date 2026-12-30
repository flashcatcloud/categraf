//go:build !no_logs

// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package logs

import (
	"fmt"
	"strings"

	"flashcat.cloud/categraf/logs/processor/pipeline"
)

// Logs source types
const (
	TCPType           = "tcp"
	UDPType           = "udp"
	FileType          = "file"
	DockerType        = "docker"
	JournaldType      = "journald"
	WindowsEventType  = "windows_event"
	SnmpTrapsType     = "snmp_traps"
	StringChannelType = "string_channel"

	// UTF16BE for UTF-16 Big endian encoding
	UTF16BE string = "utf-16-be"
	// UTF16LE for UTF-16 Little Endian encoding
	UTF16LE string = "utf-16-le"

	// https://en.wikipedia.org/wiki/GB_2312
	// https://en.wikipedia.org/wiki/GBK_(character_encoding)
	// https://en.wikipedia.org/wiki/GB_18030
	// https://en.wikipedia.org/wiki/Big5
	GB18030  string = "gb18030"
	GB2312   string = "gb2312"
	HZGB2312 string = "hz-gb2312"
	GBK      string = "gbk"
	BIG5     string = "big5"

	// LogFormatLogstash parses Logstash JSON events, as produced by Spring Boot
	// with logging.structured.format.file=logstash.
	LogFormatLogstash string = "logstash"
	// LogFormatSpringBoot parses Logstash JSON events and falls back to Spring
	// Boot's plain-text log headers.
	LogFormatSpringBoot string = "spring-boot"
)

// LogsConfig represents a log source config, which can be for instance
// a file to tail or a port to listen to.
type (
	LogsConfig struct {
		// Preserve malformed policies for source-local validation on reload.
		AllowedTopics       any             `json:"allowed_topics,omitempty" toml:"allowed_topics" yaml:"allowed_topics"`
		DeadLetter          pipeline.Spec   `json:"dead_letter,omitempty" toml:"dead_letter" yaml:"dead_letter"`
		InvalidProcessorKey string          `toml:"-" yaml:"-" json:"-"`
		Pipelines           []string        `json:"pipelines,omitempty" toml:"pipelines" yaml:"pipelines"`
		Pipeline            string          `json:"pipeline,omitempty" toml:"pipeline" yaml:"pipeline"`
		Processors          []pipeline.Spec `json:"processors,omitempty" toml:"processors" yaml:"processors"`
		Sensitive           *bool           `json:"sensitive,omitempty" toml:"sensitive" yaml:"sensitive"`
		MaxDepth            int             `json:"max_depth,omitempty" toml:"max_depth" yaml:"max_depth"`
		MaxFields           int             `json:"max_fields,omitempty" toml:"max_fields" yaml:"max_fields"`
		MaxOutputBytes      int             `json:"max_output_bytes,omitempty" toml:"max_output_bytes" yaml:"max_output_bytes"`
		Export              pipeline.Spec   `json:"export,omitempty" toml:"export" yaml:"export"`

		Type string

		Port        int    // Network
		IdleTimeout string `mapstructure:"idle_timeout" json:"idle_timeout" toml:"idle_timeout" yaml:"idle_timeout"` // Network
		Path        string // File, Journald
		Topic       string `mapstructure:"topic" json:"topic" toml:"topic" yaml:"topic"`
		Accuracy    string `mapstructure:"accuracy" json:"accuracy" toml:"accuracy" yaml:"accuracy"`

		Encoding       string   `mapstructure:"encoding" json:"encoding" toml:"encoding" yaml:"encoding"`                                 // File
		ExcludePaths   []string `mapstructure:"exclude_paths" json:"exclude_paths" toml:"exclude_paths" yaml:"exclude_paths"`             // File
		TailingMode    string   `mapstructure:"start_position" json:"start_position" toml:"start_position" yaml:"start_position"`         // File
		LogFormat      string   `mapstructure:"log_format" json:"log_format" toml:"log_format" yaml:"log_format"`                         // File
		KeepRawContent *bool    `mapstructure:"keep_raw_content" json:"keep_raw_content" toml:"keep_raw_content" yaml:"keep_raw_content"` // File, structured parsing only
		MDCAllowKeys   []string `mapstructure:"mdc_allow_keys" json:"mdc_allow_keys" toml:"mdc_allow_keys" yaml:"mdc_allow_keys"`         // File, structured parsing only
		MDCDenyKeys    []string `mapstructure:"mdc_deny_keys" json:"mdc_deny_keys" toml:"mdc_deny_keys" yaml:"mdc_deny_keys"`             // File, structured parsing only

		IncludeUnits  []string `mapstructure:"include_units" json:"include_units" toml:"include_units" yaml:"include_units"`     // Journald
		ExcludeUnits  []string `mapstructure:"exclude_units" json:"exclude_units" toml:"exclude_units" yaml:"exclude_units"`     // Journald
		ContainerMode bool     `mapstructure:"container_mode" json:"container_mode" toml:"container_mode" yaml:"container_mode"` // Journald

		Image string // Docker
		Label string // Docker
		// Name contains the container name
		Name string // Docker
		// Identifier contains the container ID
		Identifier string // Docker

		ChannelPath string `mapstructure:"channel_path" json:"channel_path" toml:"channel_path" yaml:"channel_path"` // Windows Event
		Query       string // Windows Event

		// used as input only by the Channel tailer.
		// could have been unidirectional but the tailer could not close it in this case.
		Channel chan *ChannelMessage `json:"-"`

		Service         string
		Source          string
		SourceCategory  string
		Tags            []string
		ProcessingRules []*ProcessingRule `mapstructure:"log_processing_rules" json:"log_processing_rules" toml:"log_processing_rules" yaml:"log_processing_rules"`

		AutoMultiLine               bool    `mapstructure:"auto_multi_line_detection" json:"auto_multi_line_detection" toml:"auto_multi_line_detectio" yaml:"auto_multi_line_detectio"`
		AutoMultiLineSampleSize     int     `mapstructure:"auto_multi_line_sample_size" json:"auto_multi_line_sample_size" toml:"auto_multi_line_sample_size" yaml:"auto_multi_line_sample_size"`
		AutoMultiLineMatchThreshold float64 `mapstructure:"auto_multi_line_match_threshold" json:"auto_multi_line_match_threshold" toml:"auto_multi_line_match_threshold" yaml:"auto_multi_line_match_threshold"`
	}
)

// TailingMode type
type TailingMode uint8

// Tailing Modes
const (
	ForceBeginning = iota
	ForceEnd
	Beginning
	End
)

var tailingModeTuples = []struct {
	s string
	m TailingMode
}{
	{"forceBeginning", ForceBeginning},
	{"forceEnd", ForceEnd},
	{"beginning", Beginning},
	{"end", End},
}

// TailingModeFromString parses a string and returns a corresponding tailing mode, default to End if not found
func TailingModeFromString(mode string) (TailingMode, bool) {
	for _, t := range tailingModeTuples {
		if t.s == mode {
			return t.m, true
		}
	}
	return End, false
}

// TailingModeToString returns seelog string representation for a specified tailing mode. Returns "" for invalid tailing mode.
func (mode TailingMode) String() string {
	for _, t := range tailingModeTuples {
		if t.m == mode {
			return t.s
		}
	}
	return ""
}

// KeepRawContentEnabled reports whether to include the line after masking in JSON output.
// It defaults to true.
func (c *LogsConfig) KeepRawContentEnabled() bool {
	if c.KeepRawContent == nil {
		return true
	}
	return *c.KeepRawContent
}

// ParseLogFormat normalizes a supported application log format.
func ParseLogFormat(value string) (string, bool) {
	format := strings.ToLower(strings.TrimSpace(value))
	switch format {
	case LogFormatLogstash, LogFormatSpringBoot:
		return format, true
	default:
		return "", false
	}
}

// Validate returns an error if the config is misconfigured.
func (c *LogsConfig) Validate() error {
	switch {
	case c.Type == "":
		// user don't have to specify a logs-config type when defining
		// an autodiscovery label because so we must override it at some point,
		// this check is mostly used for sanity purposed to detect an override miss.
		return fmt.Errorf("a config must have a type")
	case c.Type == FileType:
		if c.Path == "" {
			return fmt.Errorf("file source must have a path")
		}
		err := c.validateTailingMode()
		if err != nil {
			return err
		}
	case c.Type == TCPType && c.Port == 0:
		return fmt.Errorf("tcp source must have a port")
	case c.Type == UDPType && c.Port == 0:
		return fmt.Errorf("udp source must have a port")
	}
	if c.LogFormat != "" {
		if c.Type != FileType {
			return fmt.Errorf("log_format is only supported for file sources")
		}
		if _, ok := ParseLogFormat(c.LogFormat); !ok {
			return fmt.Errorf("unsupported log_format '%v' for %v", c.LogFormat, c.Path)
		}
	}
	err := ValidateProcessingRules(c.ProcessingRules)
	if err != nil {
		return err
	}
	return CompileProcessingRules(c.ProcessingRules)
}

func (c *LogsConfig) validateTailingMode() error {
	mode, found := TailingModeFromString(c.TailingMode)
	if !found && c.TailingMode != "" {
		return fmt.Errorf("invalid tailing mode '%v' for %v", c.TailingMode, c.Path)
	}
	if ContainsWildcard(c.Path) && (mode == Beginning || mode == ForceBeginning) {
		return fmt.Errorf("tailing from the beginning is not supported for wildcard path %v", c.Path)
	}
	return nil
}

// ContainsWildcard returns true if the path contains any wildcard character
func ContainsWildcard(path string) bool {
	return strings.ContainsAny(path, "*?[")
}
