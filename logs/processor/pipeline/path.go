//go:build !no_logs

package pipeline

import (
	"errors"
	"strconv"
	"strings"
)

// A path is parsed once. Bracket-quoted keys never select a special slot.
type path struct {
	root string
	keys []string
}

var errPath = errors.New("invalid field path")

func parsePath(s string) (path, error) {
	var p path
	if s == "" {
		return p, errPath
	}
	if s[0] == '@' {
		i := strings.IndexAny(s, ".[")
		if i < 0 {
			i = len(s)
		}
		p.root, s = s[:i], s[i:]
		switch p.root {
		case "@tmp":
			if s == "" {
				return p, errPath
			}
		case "@raw", "@body", "@timestamp", "@status", "@trace_id", "@span_id":
			if s != "" {
				return p, errPath
			}
			return p, nil
		default:
			return p, errPath
		}
		if s[0] == '.' {
			s = s[1:]
			if s == "" || s[0] == '[' {
				return p, errPath
			}
		}
	}
	for len(s) > 0 {
		var k string
		if s[0] == '[' {
			if len(s) < 4 || s[1] != '"' {
				return p, errPath
			}
			q, err := strconv.QuotedPrefix(s[1:])
			if err != nil || len(s) < len(q)+2 || s[len(q)+1] != ']' {
				return p, errPath
			}
			k, err = strconv.Unquote(q)
			if err != nil {
				return p, errPath
			}
			s = s[len(q)+2:]
		} else {
			var b strings.Builder
			for len(s) > 0 && s[0] != '.' && s[0] != '[' {
				if s[0] == ']' {
					return p, errPath
				}
				if s[0] == '\\' {
					s = s[1:]
					if len(s) == 0 || !strings.ContainsRune(".[]\\", rune(s[0])) {
						return p, errPath
					}
				}
				b.WriteByte(s[0])
				s = s[1:]
			}
			k = b.String()
		}
		if k == "" || len(p.keys) >= 64 {
			return p, errPath
		}
		p.keys = append(p.keys, k)
		if s != "" && s[0] != '[' {
			if s[0] != '.' || len(s) == 1 || s[1] == '[' {
				return p, errPath
			}
			s = s[1:]
		}
	}
	return p, nil
}

type event struct {
	targetTopic        string
	samples            *SampleState
	fields, tmp, slots map[string]any
	emptyOK            bool
}

func (e *event) parent(p path, create bool) (map[string]any, string) {
	m := e.fields
	switch p.root {
	case "":
	case "@tmp":
		m = e.tmp
	default:
		return e.slots, p.root
	}
	for _, k := range p.keys[:len(p.keys)-1] {
		v, ok := m[k]
		if !ok && create {
			v = make(map[string]any)
			m[k] = v
		}
		m, _ = v.(map[string]any)
		if m == nil {
			return nil, ""
		}
	}
	return m, p.keys[len(p.keys)-1]
}

func (e *event) get(p path) (any, bool) { m, k := e.parent(p, false); v, ok := m[k]; return v, ok }

type putResult uint8

const (
	written putResult = iota
	skipped
	invalidParent
)

func (e *event) put(p path, v any, overwrite bool) putResult {
	m, k := e.parent(p, true)
	if m == nil {
		return invalidParent
	}
	if _, exists := m[k]; exists && !overwrite {
		return skipped
	}
	m[k] = v
	return written
}

func (e *event) del(p path) { m, k := e.parent(p, false); delete(m, k) }

func clone(v any) any {
	switch x := v.(type) {
	case map[string]any:
		m := make(map[string]any, len(x))
		for k, v := range x {
			m[k] = clone(v)
		}
		return m
	case []any:
		a := make([]any, len(x))
		for i, v := range x {
			a[i] = clone(v)
		}
		return a
	}
	return v
}
