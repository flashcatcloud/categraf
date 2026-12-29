//go:build !no_logs

package pipeline

import (
	"errors"
	"slices"
	"strings"
)

type delimiter struct {
	text   string
	repeat bool
}

type capture struct {
	index int
	join  string
}

type dissectField struct {
	dst   path
	parts []capture
}

func (f dissectField) value(values []string) string {
	if len(f.parts) == 1 {
		return values[f.parts[0].index]
	}
	var b strings.Builder
	for i, part := range f.parts {
		if i > 0 {
			b.WriteString(part.join)
		}
		b.WriteString(values[part.index])
	}
	return b.String()
}

// Resolve field paths and append groups once. The temporary tree detects
// conflicting paths (e.g. a and a.b), including aliases of a quoted key.
func compileDissect(c stepConfig, src, dst path, overwrite bool) (func(*event) string, error) {
	prefix, rest, ok := strings.Cut(c.Pattern, "%{")
	if !ok {
		return nil, errors.New("dissect requires a placeholder")
	}
	var delims []delimiter
	var fields []dissectField
	seen := event{fields: make(map[string]any), tmp: make(map[string]any)}
	for {
		token, literal, closed := strings.Cut(rest, "}")
		if !closed {
			return nil, errors.New("unterminated dissect placeholder")
		}
		sep, next, more := strings.Cut(literal, "%{")
		if sep == "" && more {
			return nil, errors.New("adjacent dissect placeholders")
		}
		name, repeat := strings.CutSuffix(token, "->")
		if repeat && (name == "" || sep == "") {
			return nil, errors.New("invalid dissect padding")
		}
		if name != "" {
			var err error
			fields, err = addCapture(fields, &seen, name, len(delims), dst)
			if err != nil {
				return nil, err
			}
		}
		delims = append(delims, delimiter{sep, repeat})
		if !more {
			break
		}
		rest = next
	}
	if len(fields) == 0 {
		return nil, errors.New("dissect has no named fields")
	}
	miss := "unmatched"
	if c.OnUnmatched == "drop" {
		miss = "unmatched_drop"
	}
	return func(e *event) string {
		v, _ := e.get(src)
		input, ok := v.(string)
		if !ok || !strings.HasPrefix(input, prefix) {
			return miss
		}
		input = input[len(prefix):]
		values := make([]string, len(delims))
		for i, d := range delims {
			if d.text == "" {
				values[i] = input
				break
			}
			values[i], input, ok = strings.Cut(input, d.text)
			if !ok {
				return miss
			}
			if d.repeat {
				for strings.HasPrefix(input, d.text) {
					input = input[len(d.text):]
				}
			}
			if i == len(delims)-1 && input != "" {
				return miss
			}
		}
		return writeCaptures(e, dst, fields, values, overwrite)
	}, nil
}

func addCapture(fields []dissectField, seen *event, name string, i int, target path) ([]dissectField, error) {
	name, appendValue := strings.CutPrefix(name, "+")
	join := " "
	if appendValue {
		if field, sep, ok := strings.Cut(name, "/"); ok {
			name, join = field, sep
		}
	}
	k, err := parsePath(name)
	if err != nil || k.root != "" && k.root != "@tmp" {
		return nil, errPath
	}
	// A target groups relative captures. Explicit @tmp paths are absolute.
	if k.root == "@tmp" && target.root == "@tmp" {
		n := min(len(k.keys), len(target.keys))
		if slices.Equal(k.keys[:n], target.keys[:n]) {
			return nil, errors.New("dissect capture overlaps target")
		}
	}
	part := capture{i, join}
	if old, ok := seen.get(k); ok {
		index, leaf := old.(int)
		if !appendValue || !leaf {
			return nil, errors.New("duplicate or conflicting dissect capture")
		}
		fields[index].parts = append(fields[index].parts, part)
		return fields, nil
	}
	if seen.put(k, len(fields), false) != written {
		return nil, errPath
	}
	return append(fields, dissectField{k, []capture{part}}), nil
}

// Validate all parents before writing anything, even when on_error=keep.
func writeCaptures(e *event, dst path, fields []dissectField, values []string, overwrite bool) string {
	var group event
	if len(dst.keys) > 0 {
		if !validParent(e, dst) {
			return "convert_error"
		}
		group.fields = make(map[string]any)
	}
	for _, f := range fields {
		if (group.fields == nil || f.dst.root == "@tmp") && !validParent(e, f.dst) {
			return "convert_error"
		}
	}
	for _, f := range fields {
		out := e
		if group.fields != nil && f.dst.root == "" {
			out = &group
		}
		out.put(f.dst, f.value(values), overwrite)
	}
	if len(group.fields) > 0 {
		e.put(dst, group.fields, overwrite)
	}
	return ""
}

func validParent(e *event, k path) bool {
	m := e.fields
	if k.root == "@tmp" {
		m = e.tmp
	}
	for _, key := range k.keys[:len(k.keys)-1] {
		value, ok := m[key]
		if !ok {
			return true
		}
		m, ok = value.(map[string]any)
		if !ok {
			return false
		}
	}
	return true
}
