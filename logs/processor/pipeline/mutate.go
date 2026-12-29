//go:build !no_logs

package pipeline

import (
	"errors"
	"maps"
	"math"
	"slices"
	"strconv"
)

type action struct {
	kind     string
	src, dst path
	value    any
}

func (p *Pipeline) mutation(c stepConfig) (func(*event) string, error) {
	var ops []action
	for _, key := range slices.Sorted(maps.Keys(c.Set)) {
		k, err := parsePath(key)
		_, scalarOK := scalar(c.Set[key])
		if err != nil || k.root == "@raw" || !scalarOK && c.Set[key] != nil {
			return nil, errPath
		}
		ops = append(ops, action{kind: "set", dst: k, value: c.Set[key]})
	}
	for _, group := range []struct {
		kind string
		args map[string]string
	}{{"copy", c.Copy}, {"rename", c.Rename}, {"convert", c.Convert}, {"mask", c.Mask}} {
		for _, key := range slices.Sorted(maps.Keys(group.args)) {
			src, dst := key, group.args[key]
			if group.kind == "copy" {
				src, dst = dst, src
			}
			k, err := parsePath(src)
			if err != nil || k.root == "@raw" && (p.Sensitive || group.kind != "copy") {
				return nil, errPath
			}
			op := action{kind: group.kind, src: k, value: dst}
			switch group.kind {
			case "copy", "rename":
				op.dst, err = parsePath(dst)
				if err != nil || op.dst.root == "@raw" {
					return nil, errPath
				}
			case "convert":
				if !slices.Contains([]string{"int", "float", "bool", "string"}, dst) {
					return nil, errors.New("invalid conversion")
				}
			}
			ops = append(ops, op)
		}
	}
	for _, s := range c.Remove {
		k, err := parsePath(s)
		if err != nil || k.root == "@raw" {
			return nil, errPath
		}
		ops = append(ops, action{kind: "remove", src: k})
	}
	var keep []path
	for _, s := range c.Keep {
		k, err := parsePath(s)
		if err != nil || k.root != "" {
			return nil, errPath
		}
		keep = append(keep, k)
	}
	if len(ops) == 0 && c.Keep == nil {
		return nil, errors.New("empty mutate")
	}
	overwrite := c.Overwrite != nil && *c.Overwrite
	ignore := c.IgnoreMissing == nil || *c.IgnoreMissing
	return func(e *event) string {
		result := ""
		for _, op := range ops {
			if op.kind == "set" {
				if e.put(op.dst, op.value, true) == invalidParent {
					result = "convert_error"
				}
				continue
			}
			v, ok := e.get(op.src)
			if !ok {
				if !ignore {
					result = "convert_error"
				}
				continue
			}
			switch op.kind {
			case "copy", "rename":
				switch e.put(op.dst, clone(v), overwrite) {
				case skipped:
					// A protected destination also leaves the source of a rename intact.
					continue
				case invalidParent:
					result = "convert_error"
					continue
				}
				if op.kind == "rename" {
					e.del(op.src)
				}
				// Bound expansion within a single mutate step as well as between steps.
				switch v.(type) {
				case map[string]any, []any:
					if !p.withinLimits(e) {
						return "limit_exceeded"
					}
				}
			case "convert":
				x, ok := convert(v, op.value.(string))
				if !ok {
					result = "convert_error"
					continue
				}
				e.put(op.src, x, true)
			case "mask":
				e.put(op.src, op.value, true)
			case "remove":
				e.del(op.src)
			}
		}
		if c.Keep != nil {
			out := event{fields: make(map[string]any)}
			for _, k := range keep {
				if v, ok := e.get(k); ok {
					out.put(k, v, true)
				}
			}
			e.fields = out.fields
		}
		return result
	}, nil
}

func convert(v any, typ string) (any, bool) {
	s, ok := scalar(v)
	if !ok {
		return nil, false
	}
	switch typ {
	case "int":
		i, err := strconv.ParseInt(s, 10, 64)
		return i, err == nil
	case "float":
		f, err := strconv.ParseFloat(s, 64)
		return f, err == nil && !math.IsNaN(f) && !math.IsInf(f, 0)
	case "bool":
		b, err := strconv.ParseBool(s)
		return b, err == nil
	}
	return s, true
}
