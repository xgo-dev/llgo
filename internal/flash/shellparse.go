package flash

import (
	"fmt"
	"slices"
	"strings"
	"unicode"
)

// ParseShellCommand splits a shell-style command line into argv tokens,
// honoring single and double quotes and backslash escapes inside double quotes.
func ParseShellCommand(cmd string) ([]string, error) {
	args := make([]string, 0)
	var current strings.Builder
	var inQuotes bool
	var quoteChar rune
	var hasContent bool

	runes := []rune(cmd)
	for i := 0; i < len(runes); i++ {
		r := runes[i]
		switch {
		case !inQuotes && (r == '"' || r == '\''):
			inQuotes = true
			quoteChar = r
			hasContent = true
		case inQuotes && r == quoteChar:
			inQuotes = false
			quoteChar = 0
		case !inQuotes && unicode.IsSpace(r):
			if hasContent {
				args = append(args, current.String())
				current.Reset()
				hasContent = false
			}
		case inQuotes && r == '\\' && i+1 < len(runes):
			if quoteChar == '"' {
				next := runes[i+1]
				if next == quoteChar || next == '\\' {
					current.WriteRune(next)
					i++
				} else {
					current.WriteRune(r)
				}
			} else {
				current.WriteRune(r)
			}
		default:
			current.WriteRune(r)
			hasContent = true
		}
	}

	if inQuotes {
		return nil, fmt.Errorf("flash: unterminated quote in command %q", cmd)
	}
	if hasContent {
		args = append(args, current.String())
	}
	return args, nil
}

// ExpandTemplate replaces `{}` with defaultVal and `{key}` placeholders with
// vars[key] in a single left-to-right pass so expanded values are never
// re-scanned for placeholders. Unknown `{...}` tokens are left untouched.
func ExpandTemplate(tmpl string, vars map[string]string, defaultVal string) string {
	if tmpl == "" || !strings.ContainsRune(tmpl, '{') {
		return tmpl
	}
	var out strings.Builder
	out.Grow(len(tmpl))
	for i := 0; i < len(tmpl); {
		if tmpl[i] != '{' {
			out.WriteByte(tmpl[i])
			i++
			continue
		}
		end := strings.IndexByte(tmpl[i+1:], '}')
		if end < 0 {
			out.WriteString(tmpl[i:])
			break
		}
		key := tmpl[i+1 : i+1+end]
		if key == "" {
			out.WriteString(defaultVal)
			i += 2
			continue
		}
		if val, ok := vars[key]; ok {
			out.WriteString(val)
			i += end + 2
			continue
		}
		out.WriteByte('{')
		i++
	}
	return out.String()
}

// TemplatePlaceholders returns the deduplicated list of placeholder keys
// referenced inside tmpl (including "" when `{}` is present).
func TemplatePlaceholders(tmpl string) []string {
	if !strings.ContainsRune(tmpl, '{') {
		return nil
	}
	var keys []string
	for i := 0; i < len(tmpl); {
		if tmpl[i] != '{' {
			i++
			continue
		}
		end := strings.IndexByte(tmpl[i+1:], '}')
		if end < 0 {
			break
		}
		key := tmpl[i+1 : i+1+end]
		if isPlaceholderKey(key) {
			if !slices.Contains(keys, key) {
				keys = append(keys, key)
			}
			i += end + 2
			continue
		}
		i++
	}
	return keys
}

func isPlaceholderKey(key string) bool {
	if key == "" {
		return true
	}
	for i := 0; i < len(key); i++ {
		c := key[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-' {
			continue
		}
		return false
	}
	return true
}
