//go:build !no_logs

package pipeline

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
)

// Field decoders stage a complete record before publishing it. A failed
// parse with on_error=keep must not expose an incomplete set of fields.
type fieldDecoder func(string) (map[string]any, string)

func (p *Pipeline) compileParser(c stepConfig, src, dst path) (func(*event) string, error) {
	if !slices.Contains([]string{"", "continue", "drop"}, c.OnUnmatched) {
		return nil, errors.New("invalid on_unmatched")
	}
	overwrite := c.Overwrite == nil || *c.Overwrite
	var decode fieldDecoder
	var err error
	switch c.Type {
	case "json":
		decode = p.jsonFields
	case "regex":
		decode, err = regexDecoder(c.Pattern)
	case "grok":
		decode, err = grokDecoder(c.Pattern, c.Patterns)
	case "preset":
		pattern, ok := presets[c.Name]
		if !ok {
			return nil, fmt.Errorf("unknown preset %q", c.Name)
		}
		decode, err = regexDecoder(pattern)
	case "csv":
		decode, err = csvDecoder(c, p.maxFields)
	case "logfmt", "kv":
		decode, err = pairDecoder(c, p.maxFields)
	case "dissect":
		return compileDissect(c, src, dst, overwrite)
	default:
		return nil, errors.New("unknown parser")
	}
	if err != nil {
		return nil, err
	}
	missing := "parse_error"
	if c.Type == "regex" || c.Type == "grok" || c.Type == "preset" || c.Type == "kv" {
		missing = "unmatched"
	}
	return func(e *event) string {
		v, _ := e.get(src)
		input, ok := v.(string)
		var fields map[string]any
		reason := missing
		if ok {
			fields, reason = decode(input)
		}
		if reason != "" {
			if reason == "unmatched" && c.OnUnmatched == "drop" {
				return "unmatched_drop"
			}
			return reason
		}
		if len(dst.keys) > 0 {
			if e.put(dst, fields, overwrite) == invalidParent {
				return "convert_error"
			}
		} else {
			for k, v := range fields {
				if _, exists := e.fields[k]; overwrite || !exists {
					e.fields[k] = v
				}
			}
		}
		return ""
	}, nil
}

func regexDecoder(pattern string) (fieldDecoder, error) {
	re, err := regexp.Compile(pattern)
	if err != nil || !slices.ContainsFunc(re.SubexpNames(), func(name string) bool { return name != "" }) {
		return nil, errors.New("invalid regex or missing named group")
	}
	return captureDecoder(re), nil
}

func captureDecoder(re *regexp.Regexp) fieldDecoder {
	return func(s string) (map[string]any, string) {
		match := re.FindStringSubmatchIndex(s)
		if match == nil {
			return nil, "unmatched"
		}
		fields := make(map[string]any)
		for i, name := range re.SubexpNames() {
			// Absent optional groups differ from matched empty strings.
			if start := match[2*i]; name != "" && start >= 0 {
				fields[name] = s[start:match[2*i+1]]
			}
		}
		return fields, ""
	}
}

// Presets extract fields only. Standardization, filtering, and export remain
// explicit steps, just like a user-supplied RE2 expression.
const (
	priority       = `<(?P<priority>[0-9]{1,3})>`
	structuredData = `(?P<structured_data>-|(?:\[(?:[^\]\\]|\\.)*\])+)`
)

var presets = map[string]string{
	"nginx_combined": `^(?P<client_ip>\S+) - (?P<user>\S+) \[(?P<ts>[^\]]+)\] "(?P<request>(?:[^"\\]|\\.)*)" (?P<status>[0-9]{3}) (?P<bytes>[0-9]+|-) "(?P<referer>(?:[^"\\]|\\.)*)" "(?P<user_agent>(?:[^"\\]|\\.)*)"$`,
	"nginx_error":    `^(?P<ts>\d{4}/\d\d/\d\d \d\d:\d\d:\d\d) \[(?P<level>[a-z]+)\] (?P<pid>\d+)(?:#(?P<tid>\d+))?: (?:\*(?P<connection>\d+) )?(?P<msg>.*)$`,
	"syslog_rfc3164": `^(?:` + priority + `)?(?P<ts>[A-Z][a-z]{2} +[0-9]{1,2} \d\d:\d\d:\d\d) (?P<hostname>\S+) (?P<app>[^\s:\[]+)(?:\[(?P<pid>\d+)\])?: *(?P<msg>.*)$`,
	"syslog_rfc5424": `^` + priority + `(?P<version>[1-9]\d{0,2}) (?P<ts>\S+) (?P<hostname>\S+) (?P<app>\S+) (?P<procid>\S+) (?P<msgid>\S+) ` + structuredData + `(?: (?P<msg>.*))?$`,
}
