//go:build !no_logs

package pipeline

import "errors"

func (p *Pipeline) translate(c stepConfig) (func(*event) string, error) {
	src, err := parsePath(c.Source)
	if err != nil || p.Sensitive && src.root == "@raw" {
		return nil, errPath
	}
	dst := src
	if c.Target != "" {
		dst, err = parsePath(c.Target)
	}
	if err != nil || dst.root == "@raw" {
		return nil, errPath
	}
	if len(c.Dictionary) == 0 || len(c.Dictionary) > 1024 {
		return nil, errors.New("translate requires 1 to 1024 dictionary entries")
	}
	// Box strings at compile time so a lookup can be written directly to the event.
	dict := make(map[string]any, len(c.Dictionary))
	for key, value := range c.Dictionary {
		if value == nil {
			return nil, errors.New("dictionary values must be strings")
		}
		dict[key] = *value
	}
	ignore := c.IgnoreMissing == nil || *c.IgnoreMissing
	overwrite := c.Overwrite == nil || *c.Overwrite
	var fallback any
	if c.Fallback != nil {
		fallback = *c.Fallback
	}
	return func(e *event) string {
		v, exists := e.get(src)
		if !exists && ignore {
			return ""
		}
		key, ok := scalar(v)
		if !ok {
			return "convert_error"
		}
		value, found := dict[key]
		if !found {
			if fallback == nil {
				return ""
			}
			value = fallback
		}
		if e.put(dst, value, overwrite) == invalidParent {
			return "convert_error"
		}
		return ""
	}, nil
}
