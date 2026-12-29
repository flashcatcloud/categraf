//go:build !no_logs

package pipeline

import (
	"encoding/csv"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"unicode/utf8"
)

func csvDecoder(c stepConfig, limit int) (fieldDecoder, error) {
	sep := ","
	if c.Separator != nil {
		sep = *c.Separator
	}
	if len(sep) != 1 || sep[0] >= utf8.RuneSelf || strings.ContainsAny(sep, "\x00\"\r\n") {
		return nil, errors.New("invalid CSV separator")
	}
	if len(c.Columns) == 0 {
		return nil, errors.New("csv requires columns")
	}
	seen := make(map[string]bool, len(c.Columns))
	for _, name := range c.Columns {
		if strings.TrimSpace(name) == "" || strings.HasPrefix(name, "@") || seen[name] {
			return nil, errors.New("invalid or duplicate CSV column")
		}
		seen[name] = true
	}
	if !slices.Contains([]string{"", "error", "truncate", "pad_empty"}, c.ColumnMismatch) {
		return nil, errors.New("invalid on_column_mismatch")
	}
	return func(s string) (map[string]any, string) {
		if s == "" || strings.ContainsAny(s, "\r\n") {
			return nil, "parse_error"
		}
		// Bound the csv.Reader's per-column scratch space before it allocates
		// a whole record. A doubled quote toggles twice within a quoted field.
		if len(c.Columns) > limit {
			return nil, "limit_exceeded"
		}
		quoted := false
		count := 1
		for i := 0; i < len(s); i++ {
			switch s[i] {
			case '"':
				quoted = !quoted
			case sep[0]:
				if !quoted {
					count++
					if count > limit {
						return nil, "limit_exceeded"
					}
				}
			}
		}
		reader := csv.NewReader(strings.NewReader(s))
		reader.Comma = rune(sep[0])
		reader.TrimLeadingSpace = c.TrimSpace
		reader.FieldsPerRecord = -1
		row, err := reader.Read()
		if err != nil || len(row) < len(c.Columns) && c.ColumnMismatch != "pad_empty" || len(row) > len(c.Columns) && c.ColumnMismatch != "truncate" {
			return nil, "parse_error"
		}
		fields := make(map[string]any, len(c.Columns))
		for i, name := range c.Columns {
			var value string
			if i < len(row) {
				value = row[i]
			}
			if c.TrimSpace {
				value = strings.TrimSpace(value)
			}
			fields[name] = value
		}
		return fields, ""
	}, nil
}

// Scan the already framed string directly. In particular, logfmt records
// longer than bufio.Scanner's default 64 KiB must not be truncated or lost.
type pairs struct {
	field, value, quote string
	trimKey, trimValue  string
	logfmt              bool
	limit               int
}

func pairDecoder(c stepConfig, limit int) (fieldDecoder, error) {
	p := pairs{field: " ", value: "=", trimKey: c.TrimKey, trimValue: c.TrimValue, logfmt: c.Type == "logfmt", limit: limit}
	if p.logfmt {
		p.quote = `"`
	}
	if c.FieldSplit != nil {
		p.field = *c.FieldSplit
	}
	if c.ValueSplit != nil {
		p.value = *c.ValueSplit
	}
	if c.Quote != nil {
		p.quote = *c.Quote
		if p.quote != `"` && p.quote != "'" {
			return nil, errors.New("kv quote must be a single or double quote")
		}
	}
	if strings.Contains(p.field, p.value) || strings.Contains(p.value, p.field) ||
		p.field == " " && strings.ContainsAny(p.value, "\t\v\f") ||
		p.quote != "" && strings.Contains(p.field+p.value, p.quote) {
		return nil, errors.New("empty or conflicting kv delimiters")
	}
	return p.decode, nil
}

func (p pairs) split(s string) (string, string) {
	if p.field == " " {
		if i := strings.IndexAny(s, " \t\v\f"); i >= 0 {
			return s[:i], s[i+1:]
		}
		return s, ""
	}
	head, tail, _ := strings.Cut(s, p.field)
	return head, tail
}

func (p pairs) decode(s string) (map[string]any, string) {
	if strings.ContainsAny(s, "\r\n") {
		return nil, "parse_error"
	}
	fields := make(map[string]any)
	for len(s) > 0 {
		part, tail := p.split(s)
		key, value, found := strings.Cut(part, p.value)
		if part == "" || !found && !p.logfmt {
			s = tail
			continue
		}
		value = strings.TrimLeft(value, p.trimValue)
		if found && p.quote != "" && strings.HasPrefix(value, p.quote) {
			// The first delimiter may have been inside the quoted value.
			var ok bool
			value, tail, ok = p.quoted(s[len(part)-len(value):])
			if !ok {
				return nil, "parse_error"
			}
		} else if p.logfmt && strings.ContainsAny(value, "=\"") {
			return nil, "parse_error"
		}
		s = tail
		key = strings.Trim(key, p.trimKey)
		if key == "" || p.logfmt && (strings.Contains(key, `"`) || !utf8.ValidString(key)) {
			return nil, "parse_error"
		}
		if _, dup := fields[key]; dup {
			return nil, "parse_error"
		}
		if len(fields) >= p.limit {
			return nil, "limit_exceeded"
		}
		fields[key] = strings.Trim(value, p.trimValue)
	}
	if len(fields) == 0 {
		if p.logfmt {
			return nil, "parse_error"
		}
		return nil, "unmatched"
	}
	return fields, ""
}

// quoted consumes one value and its trailing delimiter. Logfmt uses JSON
// escapes. KV permits escaping the selected quote and the backslash.
func (p pairs) quoted(s string) (string, string, bool) {
	var b strings.Builder
	start := 1
	for i := 1; i < len(s); i++ {
		// Apply JSON's control-character rule even on the unescaped fast path.
		if p.logfmt && s[i] < 0x20 {
			return "", "", false
		}
		switch s[i] {
		case '\\':
			if i+1 == len(s) {
				return "", "", false
			}
			if !p.logfmt && (s[i+1] == p.quote[0] || s[i+1] == '\\') {
				b.WriteString(s[start:i])
				b.WriteByte(s[i+1])
				start = i + 2
			}
			i++
		case p.quote[0]:
			extra, tail := p.split(s[i+1:])
			if strings.Trim(extra, p.trimValue) != "" {
				return "", "", false
			}
			value := s[1:i]
			if p.logfmt && strings.Contains(value, `\`) {
				if json.Unmarshal([]byte(s[:i+1]), &value) != nil {
					return "", "", false
				}
			} else if start > 1 {
				b.WriteString(s[start:i])
				value = b.String()
			}
			return value, tail, true
		}
	}
	return "", "", false
}
