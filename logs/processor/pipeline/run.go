//go:build !no_logs

package pipeline

import (
	"encoding/json"
	"io"
	"regexp"
	"strings"
	"time"
)

type Result struct {
	Body        []byte
	Status      string
	Timestamp   time.Time
	Fields      map[string]any
	Drop, Error string
	Unmatched   bool
}
type Trace func(index int, id, kind, result string, fields int)

func reserved(k string) bool {
	switch k {
	case "message", "status", "timestamp", "agent_hostname", "fcservice", "fcsource", "fctags", "topic", "msg_key":
		return true
	}
	return false
}

// Read recursively with a budget. Arrays are not expanded into events but
// their elements count against the same budget as object members.
func readValue(d *json.Decoder, depth int, left *int) (any, string) {
	tok, err := d.Token()
	if err != nil {
		return nil, "parse_error"
	}
	delim, compound := tok.(json.Delim)
	if !compound {
		return tok, ""
	}
	if depth <= 0 {
		return nil, "limit_exceeded"
	}
	var m map[string]any
	var a []any
	switch delim {
	case '{':
		m = make(map[string]any)
	case '[':
		a = []any{}
	default:
		return nil, "parse_error"
	}
	for d.More() {
		if *left <= 0 {
			return nil, "limit_exceeded"
		}
		*left--
		var key string
		if m != nil {
			token, err := d.Token()
			k, ok := token.(string)
			if err != nil || !ok {
				return nil, "parse_error"
			}
			key = k
			if _, dup := m[k]; dup {
				return nil, "parse_error"
			}
		}
		v, reason := readValue(d, depth-1, left)
		if reason != "" {
			return nil, reason
		}
		if m != nil {
			m[key] = v
		} else {
			a = append(a, v)
		}
	}
	if _, err := d.Token(); err != nil {
		return nil, "parse_error"
	}
	if m != nil {
		return m, ""
	}
	return a, ""
}

func (p *Pipeline) parser(src, dst path, re *regexp.Regexp, overwrite, dropUnmatched bool) func(*event) string {
	return func(e *event) string {
		v, _ := e.get(src)
		s, ok := v.(string)
		var fields map[string]any
		if re == nil {
			if !ok {
				return "parse_error"
			}
			dec := json.NewDecoder(strings.NewReader(s))
			dec.UseNumber()
			left := p.maxFields
			x, reason := readValue(dec, p.maxDepth, &left)
			if reason != "" {
				return reason
			}
			fields, ok = x.(map[string]any)
			if !ok {
				return "parse_error"
			}
			if _, err := dec.Token(); err != io.EOF {
				return "parse_error"
			}
		} else {
			match := re.FindStringSubmatchIndex(s)
			if !ok || match == nil {
				if dropUnmatched {
					return "unmatched_drop"
				}
				return "unmatched"
			}
			fields = make(map[string]any)
			for i, name := range re.SubexpNames() {
				// Only participating groups define fields. A matched empty
				// string is distinct from an absent optional group.
				if start := match[2*i]; name != "" && start >= 0 {
					fields[name] = s[start:match[2*i+1]]
				}
			}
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
	}
}

func fits(v any, depth int, left *int) bool {
	switch val := v.(type) {
	case map[string]any:
		*left -= len(val)
		if depth <= 0 || *left < 0 {
			return false
		}
		for _, child := range val {
			if !fits(child, depth-1, left) {
				return false
			}
		}
	case []any:
		*left -= len(val)
		if depth <= 0 || *left < 0 {
			return false
		}
		for _, child := range val {
			if !fits(child, depth-1, left) {
				return false
			}
		}
	}
	return true
}

func (p *Pipeline) withinLimits(e *event) bool {
	left := p.maxFields
	return fits(e.fields, p.maxDepth, &left) && fits(e.tmp, p.maxDepth, &left)
}

func (p *Pipeline) failure(kind string) Result {
	if p.Sensitive {
		return Result{Drop: "sensitive_guard", Error: kind}
	}
	return Result{Drop: kind, Error: kind}
}

// Run owns all mutable data for one event. Trace never receives log values.
func (p *Pipeline) Run(raw []byte, status string, ts time.Time, trace Trace) Result {
	e := &event{fields: map[string]any{}, tmp: map[string]any{}, slots: map[string]any{"@raw": string(raw), "@status": status, "@timestamp": ts}}
	var r Result
	for i, s := range p.steps {
		outcome := "unmatched"
		if s.match == nil || s.match(e) {
			outcome = s.apply(e)
			if !p.withinLimits(e) {
				outcome = "limit_exceeded"
			}
		}
		if trace != nil {
			label := outcome
			if label == "" {
				label = "ok"
			}
			trace(i, s.id, s.kind, label, len(e.fields))
		}
		switch outcome {
		case "":
			continue
		case "unmatched":
			r.Unmatched = true
			continue
		case "filtered", "unmatched_drop":
			return Result{Drop: "filtered"}
		case "timestamp_drop":
			return p.failure("convert_error")
		default:
			if p.Sensitive || s.dropError || outcome == "limit_exceeded" {
				return p.failure(outcome)
			}
			r.Error = outcome
		}
	}
	if body, ok := scalar(e.slots["@body"]); ok {
		r.Body = []byte(body)
	} else if !p.Sensitive {
		r.Body = raw
	} else if !e.emptyOK {
		return p.failure("sensitive_guard")
	}
	r.Timestamp, _ = e.slots["@timestamp"].(time.Time)
	r.Status, _ = e.slots["@status"].(string)
	r.Fields = make(map[string]any)
	add := func(k string, v any, explicit bool) {
		if reserved(k) || v == nil || strings.HasPrefix(k, "@") {
			return
		}
		if str, ok := scalar(v); ok {
			if p.structured {
				r.Fields[k] = v
			} else {
				r.Fields[k] = str
			}
		} else if explicit && p.structured {
			r.Fields[k] = v
		}
	}
	if p.top {
		for k, v := range e.fields {
			if !p.exclude[k] {
				add(k, v, false)
			}
		}
	}
	for k, src := range p.export {
		if v, ok := e.get(src); ok {
			add(k, v, true)
		}
	}
	for _, k := range []string{"trace_id", "span_id"} {
		if s, ok := scalar(e.slots["@"+k]); ok && s != "" {
			r.Fields[k] = s
		}
	}
	if p.keepRaw {
		r.Fields["content"] = string(raw)
	}
	return r
}
