//go:build !no_logs

package pipeline

import (
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
)

const (
	maxGrokPatterns = 64
	maxGrokDepth    = 4
	maxGrokBytes    = 8192

	octet = `(?:25[0-5]|2[0-4][0-9]|1[0-9]{2}|[1-9]?[0-9])`
	ipv4  = `(?:` + octet + `\.){3}` + octet
)

var (
	grokName     = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	ipv6         = ipv6Pattern()
	grokPatterns = map[string]string{
		"IPV4":              ipv4,
		"IPV6":              ipv6,
		"IP":                ipv4 + "|" + ipv6,
		"PORT":              `(?:6553[0-5]|655[0-2][0-9]|65[0-4][0-9]{2}|6[0-4][0-9]{3}|[1-5]?[0-9]{1,4})`,
		"WORD":              `\b\w+\b`,
		"DATA":              `.*?`,
		"GREEDYDATA":        `.*`,
		"URI":               `[A-Za-z][A-Za-z0-9+.-]*://[^\s"<>]+`,
		"URIPATH":           `/[^\s"<>?#]*`,
		"HTTPDATE":          `[0-9]{2}/[A-Za-z]{3}/[0-9]{4}:[0-9]{2}:[0-9]{2}:[0-9]{2} [+-][0-9]{4}`,
		"TIMESTAMP_ISO8601": `[0-9]{4}-[0-9]{2}-[0-9]{2}[T ][0-9]{2}:[0-9]{2}:[0-9]{2}(?:[.,][0-9]+)?(?:Z|[+-][0-9]{2}:?[0-9]{2})?`,
		"NUMBER":            `[+-]?(?:[0-9]+(?:\.[0-9]+)?|\.[0-9]+)`,
		"INT":               `[+-]?[0-9]+`,
		"LOGLEVEL":          `(?i:emerg(?:ency)?|alert|crit(?:ical)?|fatal|err(?:or)?|warn(?:ing)?|notice|info(?:rmational)?|debug|trace)`,
	}
)

// An embedded IPv4 suffix occupies two hextets. Enumerate the number of
// hextets preceding :: so that compression always replaces at least one.
func ipv6Pattern() string {
	const hex = `[[:xdigit:]]{1,4}`
	var variants []string
	for _, count := range []int{6, 8} {
		last, suffix := hex, ""
		if count == 6 {
			last, suffix = hex+":"+ipv4, ipv4
		}
		variants = append(variants, fmt.Sprintf(`(?:%s:){%d}%s`, hex, count-1, last))
		for left := count - 1; left >= 0; left-- {
			prefix := ":"
			if left > 0 {
				prefix = fmt.Sprintf(`(?:%s:){%d}`, hex, left)
			}
			right := ""
			if suffix != "" {
				right = fmt.Sprintf(`(?:%s:){0,%d}%s`, hex, count-left-1, suffix)
			} else if left < count-1 {
				right = fmt.Sprintf(`(?:%s(?::%s){0,%d})?`, hex, hex, count-left-2)
			}
			variants = append(variants, prefix+":"+right)
		}
	}
	return strings.Join(variants, "|")
}

// Grok is a compile-time shorthand. No pattern map or expansion work is
// retained in the event path.
func grokDecoder(pattern string, custom map[string]string) (fieldDecoder, error) {
	if len(custom) > maxGrokPatterns {
		return nil, errors.New("grok allows at most 64 custom patterns")
	}
	for _, name := range slices.Sorted(maps.Keys(custom)) {
		if !grokName.MatchString(name) || grokPatterns[name] != "" || custom[name] == "" {
			return nil, fmt.Errorf("invalid or reserved grok pattern %q", name)
		}
		// Validate each definition standalone so a stray ")" cannot close
		// the surrounding capture and change the meaning of its alternatives.
		if _, err := compileGrok(custom[name], custom, []string{name}); err != nil {
			return nil, fmt.Errorf("grok pattern %q: %w", name, err)
		}
	}
	re, err := compileGrok(pattern, custom, nil)
	if err != nil {
		return nil, err
	}
	if !slices.ContainsFunc(re.SubexpNames(), func(s string) bool { return s != "" }) {
		return nil, errors.New("grok requires a named field")
	}
	return captureDecoder(re), nil
}

type grokExpansion struct {
	custom map[string]string
	fields map[string]bool
	out    strings.Builder
}

func compileGrok(pattern string, custom map[string]string, stack []string) (*regexp.Regexp, error) {
	g := grokExpansion{custom: custom, fields: make(map[string]bool)}
	if err := g.expand(pattern, stack); err != nil {
		return nil, err
	}
	if len(stack) > 0 && g.out.Len()+len("(?:)") > maxGrokBytes {
		return nil, errors.New("expanded grok definition exceeds 8192 bytes with grouping")
	}
	re, err := regexp.Compile(g.out.String())
	if err != nil {
		return nil, errors.New("invalid grok regular expression")
	}
	// Only %{NAME:field} can introduce named captures. Also catch tokens
	// swallowed by a character class or a quoted RE2 literal.
	for _, name := range re.SubexpNames() {
		if name == "" {
			continue
		}
		if !g.fields[name] {
			return nil, errors.New("unexpected named capture in grok expression")
		}
		delete(g.fields, name)
	}
	if len(g.fields) != 0 {
		return nil, errors.New("missing grok capture")
	}
	return re, nil
}

func (g *grokExpansion) write(s string) error {
	if len(s) > maxGrokBytes-g.out.Len() {
		return errors.New("expanded grok expression exceeds 8192 bytes")
	}
	g.out.WriteString(s)
	return nil
}

func (g *grokExpansion) expand(pattern string, stack []string) error {
	for {
		literal, rest, ok := strings.Cut(pattern, "%{")
		if err := g.write(literal); err != nil || !ok {
			return err
		}
		token, tail, closed := strings.Cut(rest, "}")
		name, field, capture := strings.Cut(token, ":")
		if !closed || !grokName.MatchString(name) || capture && !grokName.MatchString(field) {
			return errors.New("invalid grok placeholder")
		}
		if len(stack) >= maxGrokDepth || slices.Contains(stack, name) {
			return fmt.Errorf("cyclic grok reference or depth exceeds 4 at %q", name)
		}
		open := "(?:"
		if capture {
			if g.fields[field] {
				return fmt.Errorf("duplicate grok field %q", field)
			}
			g.fields[field] = true
			open = "(?P<" + field + ">"
		}
		if err := g.write(open); err != nil {
			return err
		}
		if builtin, ok := grokPatterns[name]; ok {
			if err := g.write(builtin); err != nil {
				return err
			}
		} else if sub, ok := g.custom[name]; ok {
			if err := g.expand(sub, append(stack, name)); err != nil {
				return err
			}
		} else {
			return fmt.Errorf("unknown grok pattern %q", name)
		}
		if err := g.write(")"); err != nil {
			return err
		}
		pattern = tail
	}
}
