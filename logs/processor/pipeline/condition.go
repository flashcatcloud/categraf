//go:build !no_logs

package pipeline

import (
	"encoding/json"
	"errors"
	"math/big"
	"regexp"
	"strconv"
	"time"
)

type predicate func(*event) bool

var errCondition = errors.New("invalid when condition")

func condition(raw json.RawMessage, sensitive bool, depth int) (predicate, error) {
	var m map[string]json.RawMessage
	if depth >= 32 || json.Unmarshal(raw, &m) != nil || len(m) == 0 {
		return nil, errCondition
	}
	if len(m) == 1 {
		for op, b := range m {
			if op == "not" {
				f, err := condition(b, sensitive, depth+1)
				if err != nil {
					return nil, err
				}
				return func(e *event) bool { return !f(e) }, nil
			}
			var list []json.RawMessage
			if (op != "and" && op != "or") || json.Unmarshal(b, &list) != nil || len(list) == 0 {
				return nil, errCondition
			}
			var tests []predicate
			for _, v := range list {
				f, err := condition(v, sensitive, depth+1)
				if err != nil {
					return nil, err
				}
				tests = append(tests, f)
			}
			return func(e *event) bool {
				for _, test := range tests {
					if test(e) == (op == "or") {
						return op == "or"
					}
				}
				return op == "and"
			}, nil
		}
	}
	var name string
	if json.Unmarshal(m["field"], &name) != nil {
		return nil, errCondition
	}
	delete(m, "field")
	field, err := parsePath(name)
	if err != nil || sensitive && field.root == "@raw" {
		return nil, errCondition
	}
	if len(m) == 1 {
		for op, b := range m {
			switch op {
			case "exists":
				var want bool
				if string(b) == "null" || json.Unmarshal(b, &want) != nil {
					return nil, errCondition
				}
				return func(e *event) bool { _, ok := e.get(field); return ok == want }, nil
			case "regex":
				var pattern string
				if json.Unmarshal(b, &pattern) != nil || pattern == "" {
					return nil, errCondition
				}
				re, err := regexp.Compile(pattern)
				if err != nil {
					return nil, errCondition
				}
				return func(e *event) bool { v, _ := e.get(field); s, ok := scalar(v); return ok && re.MatchString(s) }, nil
			case "eq", "in":
				var vals []any
				if op == "eq" {
					var v any
					if strict(b, &v) != nil {
						return nil, errCondition
					}
					vals = []any{v}
				} else if strict(b, &vals) != nil || len(vals) == 0 {
					return nil, errCondition
				}
				for _, v := range vals {
					if _, ok := scalar(v); !ok && v != nil {
						return nil, errCondition
					}
				}
				return func(e *event) bool {
					value, ok := e.get(field)
					if !ok {
						return false
					}
					for _, v := range vals {
						if cmp, ok := compare(value, v); ok && cmp == 0 || value == v {
							return true
						}
					}
					return false
				}, nil
			}
		}
	}
	bounds := map[string]any{}
	for op, b := range m {
		if op != "gt" && op != "gte" && op != "lt" && op != "lte" {
			return nil, errCondition
		}
		var n any
		if strict(b, &n) != nil {
			return nil, errCondition
		}
		if _, ok := numeric(n); !ok {
			return nil, errCondition
		}
		bounds[op] = n
	}
	return func(e *event) bool {
		v, _ := e.get(field)
		for op, n := range bounds {
			c, ok := compare(v, n)
			if !ok {
				return false
			}
			if op == "gt" && c <= 0 || op == "gte" && c < 0 || op == "lt" && c >= 0 || op == "lte" && c > 0 {
				return false
			}
		}
		return true
	}, nil
}

func scalar(v any) (string, bool) {
	switch x := v.(type) {
	case string:
		return x, true
	case bool:
		return strconv.FormatBool(x), true
	case int64:
		return strconv.FormatInt(x, 10), true
	case float64:
		return strconv.FormatFloat(x, 'g', -1, 64), true
	case json.Number:
		return x.String(), true
	}
	return "", false
}

func numeric(v any) (string, bool) {
	switch v.(type) {
	case int64, float64, json.Number:
		return scalar(v)
	}
	return "", false
}

// Compare integers exactly, including values beyond the JSON float64 safe range.
func compare(x, y any) (int, bool) {
	a, ok := numeric(x)
	if !ok {
		return 0, false
	}
	b, ok := numeric(y)
	if !ok {
		return 0, false
	}
	i, ei := strconv.ParseInt(a, 10, 64)
	j, ej := strconv.ParseInt(b, 10, 64)
	if ei == nil && ej == nil {
		if i < j {
			return -1, true
		}
		if i > j {
			return 1, true
		}
		return 0, true
	}
	if _, err := strconv.ParseFloat(a, 64); err != nil {
		return 0, false
	}
	if _, err := strconv.ParseFloat(b, 64); err != nil {
		return 0, false
	}
	f, ok := new(big.Rat).SetString(a)
	if !ok {
		return 0, false
	}
	g, ok := new(big.Rat).SetString(b)
	if !ok {
		return 0, false
	}
	return f.Cmp(g), true
}

func parseTime(s string, formats []string, zone *time.Location) (time.Time, bool) {
	for _, layout := range formats {
		switch layout {
		case "unix_s", "unix_ms":
			n, err := strconv.ParseInt(s, 10, 64)
			if err != nil {
				continue
			}
			if layout == "unix_ms" {
				return time.UnixMilli(n).UTC(), true
			}
			return time.Unix(n, 0).UTC(), true
		case "rfc3339":
			layout = time.RFC3339Nano
		}
		if t, err := time.ParseInLocation(layout, s, zone); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}
