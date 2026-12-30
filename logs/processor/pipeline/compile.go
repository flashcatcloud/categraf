//go:build !no_logs

package pipeline

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"flashcat.cloud/categraf/logs/level"
)

// Spec keeps the original keys until validation, including misspelled options.
// A bad step must not prevent independent chains from compiling.
type Spec map[string]any

func (s *Spec) UnmarshalJSON(b []byte) error {
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	return d.Decode((*map[string]any)(s))
}

func (s *Spec) UnmarshalYAML(unmarshal func(any) error) error {
	var x map[string]any
	if err := unmarshal(&x); err != nil {
		return err
	}
	v, err := stringKeys(x)
	if err != nil {
		return err
	}
	*s = v.(map[string]any)
	return nil
}

func stringKeys(v any) (any, error) {
	switch x := v.(type) {
	case map[any]any:
		m := map[string]any{}
		for k, v := range x {
			key, ok := k.(string)
			if !ok {
				return nil, errors.New("expected string key")
			}
			m[key] = v
		}
		return stringKeys(m)
	case map[string]any:
		for k, v := range x {
			y, err := stringKeys(v)
			if err != nil {
				return nil, err
			}
			x[k] = y
		}
	case []any:
		for i, v := range x {
			y, err := stringKeys(v)
			if err != nil {
				return nil, err
			}
			x[i] = y
		}
	}
	return v, nil
}

type definition struct {
	AllowedTopics json.RawMessage `json:"allowed_topics"`
	DeadLetter    json.RawMessage `json:"dead_letter"`
	Sensitive     bool
	KeepRaw       bool `json:"keep_raw_content"`
	MaxDepth      int  `json:"max_depth"`
	MaxFields     int  `json:"max_fields"`
	MaxBytes      int  `json:"max_output_bytes"`
	Processors    []json.RawMessage
	Export        struct {
		Strategy, Mode string
		Fields         map[string]string
		Exclude        []string
	}
}
type stepConfig struct {
	Rules                               []routeRule
	Fragment                            string
	Dictionary                          map[string]*string
	Fallback                            *string
	Rate                                float64
	Mode                                string
	KeyField                            string `json:"key_field"`
	OnMissingKey                        string `json:"on_missing_key"`
	Name                                string
	Patterns                            map[string]string
	FieldSplit                          *string `json:"field_split"`
	ValueSplit                          *string `json:"value_split"`
	Quote                               *string
	TrimKey                             string `json:"trim_key"`
	TrimValue                           string `json:"trim_value"`
	Columns                             []string
	Separator                           *string
	TrimSpace                           bool   `json:"trim_space"`
	ColumnMismatch                      string `json:"on_column_mismatch"`
	Type, ID, Source, Target, Pattern   string
	When                                json.RawMessage
	OnError                             string `json:"on_error"`
	OnUnmatched                         string `json:"on_unmatched"`
	Overwrite                           *bool
	IgnoreMissing                       *bool `json:"ignore_missing"`
	Set                                 map[string]any
	Copy, Rename, Convert, Mask         map[string]string
	Remove, Keep                        []string
	Message, Level, Timestamp, Timezone string
	TraceID                             string          `json:"trace_id"`
	SpanID                              string          `json:"span_id"`
	Formats                             json.RawMessage `json:"timestamp_format"`
	TimestampError                      string          `json:"on_timestamp_error"`
	Consume                             bool
	Empty                               *bool `json:"allow_empty_message"`
}
type step struct {
	id, kind, path        string
	match                 predicate
	apply                 func(*event) string
	dropError, bodyPolicy bool
}
type Pipeline struct {
	delivery                 map[string]uint8
	defaultTopic             string
	allowed                  TopicSet
	routeTopics              []string
	dlqTopic                 string
	dlqErrors                []string
	Sensitive                bool
	MaxBytes                 int
	maxDepth, maxFields      int
	steps                    []step
	export                   map[string]path
	exclude                  map[string]bool
	top, structured, keepRaw bool
}

func strict(b []byte, dst any) error {
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	d.DisallowUnknownFields()
	if err := d.Decode(dst); err != nil {
		return err
	}
	return nil
}

func Compile(spec Spec, batchLimit int) (*Pipeline, error) {
	return CompileWithFragments(spec, nil, batchLimit)
}

// CompileWithFragments applies the entry's policy to every expanded step.
func CompileWithFragments(spec Spec, fragments map[string]Spec, batchLimit int) (*Pipeline, error) {
	b, err := json.Marshal(spec)
	if err != nil {
		return nil, err
	}
	var c definition
	if err := strict(b, &c); err != nil {
		return nil, err
	}
	if len(c.Processors) == 0 {
		return nil, errors.New("processors must not be empty")
	}
	if c.MaxDepth < 0 || c.MaxFields < 0 || c.MaxBytes < 0 || c.MaxDepth > 128 {
		return nil, errors.New("invalid limits (max_depth <= 128)")
	}
	if c.MaxDepth == 0 {
		c.MaxDepth = 16
	}
	if c.MaxFields == 0 {
		c.MaxFields = 256
	}
	if batchLimit <= 0 {
		batchLimit = 1000000
	}
	if c.MaxBytes == 0 {
		c.MaxBytes = min(262144, batchLimit)
	}
	if c.MaxBytes > batchLimit {
		return nil, errors.New("max_output_bytes exceeds batch limit")
	}
	if !slices.Contains([]string{"", "explicit", "top_level"}, c.Export.Strategy) || !slices.Contains([]string{"", "flat_string", "structured"}, c.Export.Mode) {
		return nil, errors.New("invalid export strategy or mode")
	}
	p := &Pipeline{Sensitive: c.Sensitive, MaxBytes: c.MaxBytes, maxDepth: c.MaxDepth, maxFields: c.MaxFields, top: c.Export.Strategy == "top_level", structured: c.Export.Mode == "structured", keepRaw: c.KeepRaw, export: map[string]path{}, exclude: map[string]bool{}}
	p.allowed, err = ParseTopics(spec)
	if err != nil {
		return nil, err
	}
	if err := p.configureDLQ(c.DeadLetter); err != nil {
		return nil, err
	}
	if p.Sensitive && (p.top || p.keepRaw) {
		return nil, errors.New("sensitive requires explicit export without raw content")
	}
	for _, k := range c.Export.Exclude {
		p.exclude[k] = true
	}
	for key, src := range c.Export.Fields {
		field, err := parsePath(src)
		if key == "" || reserved(key) || strings.HasPrefix(key, "@") || err != nil || field.root == "@raw" || field.root == "@tmp" {
			return nil, fmt.Errorf("invalid export field %q", key)
		}
		p.export[key] = field
	}
	builder := chainBuilder{pipeline: p, fragments: fragments}
	if err := builder.add(c.Processors, nil, ""); err != nil {
		return nil, err
	}
	if p.Sensitive && !builder.body {
		return nil, errors.New("sensitive requires standard.message or allow_empty_message")
	}
	return p, nil
}

const parserOptions = "source target overwrite"
const matchOptions = parserOptions + " on_unmatched"

var options = map[string]string{
	"route":     "rules",
	"translate": "source target dictionary fallback ignore_missing overwrite",
	"sample":    "mode rate key_field on_missing_key",
	"logfmt":    parserOptions,
	"kv":        matchOptions + " field_split value_split quote trim_key trim_value",
	"csv":       parserOptions + " columns separator trim_space on_column_mismatch",
	"dissect":   matchOptions + " pattern",
	"preset":    matchOptions + " name",
	"json":      parserOptions,
	"regex":     matchOptions + " pattern",
	"grok":      matchOptions + " pattern patterns",
	"mutate":    "set copy rename convert mask remove keep ignore_missing overwrite",
	"standard":  "message allow_empty_message level timestamp timestamp_format timezone on_timestamp_error trace_id span_id consume",
	"drop":      "",
}

func (p *Pipeline) compileStep(b []byte, c stepConfig) (step, error) {
	s := step{id: c.ID, kind: c.Type, dropError: c.OnError == "drop"}
	keys, ok := options[c.Type]
	if !ok {
		return s, errors.New("unknown processor type")
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		return s, err
	}
	allowed := strings.Fields("type id when " + keys)
	if c.Type != "sample" && c.Type != "route" {
		allowed = append(allowed, "on_error")
	}
	for k, v := range raw {
		if !slices.Contains(allowed, k) || string(v) == "null" {
			return s, fmt.Errorf("invalid option %q for %s", k, c.Type)
		}
	}
	if c.OnError != "" && c.OnError != "keep" && c.OnError != "drop" {
		return s, errors.New("invalid on_error")
	}
	var err error
	if c.When != nil {
		s.match, err = condition(c.When, p.Sensitive, 0)
		if err != nil {
			return s, err
		}
	}
	switch c.Type {
	case "route":
		s.apply, err = p.route(c.Rules)
	case "translate":
		s.apply, err = p.translate(c)
	case "sample":
		_, hasKey := raw["key_field"]
		_, hasPolicy := raw["on_missing_key"]
		if c.Mode != "hash" && (hasKey || hasPolicy) {
			return s, errors.New("key_field and on_missing_key require hash sampling")
		}
		s.apply, err = p.sample(c)
	case "drop":
		if s.match == nil {
			return s, errors.New("drop requires when")
		}
		s.apply = func(*event) string { return "filtered" }
	case "standard":
		s.apply, err = standard(c, p.Sensitive)
	case "mutate":
		if p.Sensitive && s.match != nil && len(c.Mask)+len(c.Remove) > 0 {
			return s, errors.New("sensitive mask/remove cannot be conditional")
		}
		s.apply, err = p.mutation(c)
	default:
		if c.Source == "" {
			c.Source = "@raw"
		}
		from, e := parsePath(c.Source)
		if e != nil {
			return s, e
		}
		var to path
		if c.Target != "" {
			to, e = parsePath(c.Target)
			if e != nil || to.root != "" && to.root != "@tmp" {
				return s, errPath
			}
		}
		s.apply, err = p.compileParser(c, from, to)
	}
	return s, err
}

func standard(c stepConfig, sensitive bool) (func(*event) string, error) {
	if !slices.Contains([]string{"", "keep_existing", "use_now", "drop"}, c.TimestampError) {
		return nil, errors.New("invalid on_timestamp_error")
	}
	zone := time.UTC
	var err error
	if c.Timezone != "" {
		zone, err = time.LoadLocation(c.Timezone)
		if err != nil {
			return nil, errors.New("unknown timezone")
		}
	}
	formats := []string{"rfc3339"}
	if c.Formats != nil {
		var one string
		if json.Unmarshal(c.Formats, &one) == nil {
			formats = []string{one}
		} else if json.Unmarshal(c.Formats, &formats) != nil {
			return nil, errors.New("invalid timestamp_format")
		}
		if len(formats) == 0 || slices.Contains(formats, "") {
			return nil, errors.New("empty timestamp_format")
		}
	}
	type mapping struct {
		src  path
		dest string
	}
	var fields []mapping
	for _, pair := range [][2]string{{c.Message, "@body"}, {c.Level, "@status"}, {c.TraceID, "@trace_id"}, {c.SpanID, "@span_id"}, {c.Timestamp, "@timestamp"}} {
		if pair[0] == "" {
			continue
		}
		k, e := parsePath(pair[0])
		if e != nil || sensitive && k.root == "@raw" {
			return nil, errPath
		}
		fields = append(fields, mapping{k, pair[1]})
	}
	allowEmpty := c.Empty != nil && *c.Empty
	if len(fields) == 0 && !allowEmpty {
		return nil, errors.New("empty standard")
	}
	return func(e *event) string {
		// Only an executed body policy may change permission for this event.
		if c.Message != "" || c.Empty != nil {
			e.emptyOK = allowEmpty
		}
		result := ""
		for _, f := range fields {
			v, ok := e.get(f.src)
			if !ok || v == nil {
				continue
			}
			str, ok := scalar(v)
			if !ok {
				return "convert_error"
			}
			switch f.dest {
			case "@timestamp":
				ts, ok := parseTime(str, formats, zone)
				if !ok {
					result = "convert_error"
					switch c.TimestampError {
					case "drop":
						return "timestamp_drop"
					case "use_now":
						ts = time.Now().UTC()
					default:
						continue
					}
				}
				e.slots[f.dest] = ts
			case "@status":
				if normalized := level.Normalize(str); normalized != "" {
					e.slots[f.dest] = normalized
				}
			default:
				e.slots[f.dest] = str
			}
		}
		if c.Consume {
			for _, f := range fields {
				if f.src.root == "" || f.src.root == "@tmp" {
					e.del(f.src)
				}
			}
		}
		return result
	}, nil
}

// WithRaw applies a per-source override without mutating a shared chain.
func (p *Pipeline) WithRaw(enabled *bool) (*Pipeline, error) {
	if enabled == nil {
		return p, nil
	}
	if p.Sensitive && *enabled {
		return nil, errors.New("sensitive pipeline forbids keep_raw_content")
	}
	copy := *p
	copy.keepRaw = *enabled
	return &copy, nil
}
