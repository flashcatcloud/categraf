package stringx

import (
	"unicode"
)

func SnakeCase(in string) string {
	runes := []rune(in)
	length := len(runes)

	var out []rune
	for i := range length {
		if runes[i] == '.' {
			continue
		}
		if i > 0 {
			if (runes[i] == '_' && runes[i-1] == '_') ||
				(i == length-1 && runes[i] == '_') {
				continue
			}
			if unicode.IsUpper(runes[i]) && ((i+1 < length && unicode.IsLower(runes[i+1])) || unicode.IsLower(runes[i-1])) {
				if runes[i-1] != '_' {
					out = append(out, '_')
				}
			}
		}
		out = append(out, unicode.ToLower(runes[i]))
	}

	return string(out)
}
