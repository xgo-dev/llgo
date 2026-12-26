package directive

import (
	"fmt"
	"strings"
)

type cgoToken struct {
	text        string
	isExpansion bool // true for standalone `${...}` command/var expansion
}

// tokenizeCgoArgs splits a #cgo argument list into quoted/unquoted tokens while
// preserving balanced `${...}` expressions intact.
func tokenizeCgoArgs(s string) ([]cgoToken, error) {
	var out []cgoToken
	i := 0
	for i < len(s) {
		for i < len(s) && (s[i] == ' ' || s[i] == '\t' || s[i] == '\r') {
			i++
		}
		if i >= len(s) {
			break
		}
		if s[i] == '$' && i+1 < len(s) && s[i+1] == '{' {
			expr, next, err := scanBraceExpansion(s, i)
			if err != nil {
				return nil, err
			}
			// If immediately followed by non-whitespace (e.g. ${SRCDIR}/include),
			// scan the rest as a single literal token containing the embedded ${...}.
			if next < len(s) && s[next] != ' ' && s[next] != '\t' && s[next] != '\r' {
				lit, end, err := scanLiteralToken(s, i)
				if err != nil {
					return nil, err
				}
				out = append(out, cgoToken{text: lit})
				i = end
				continue
			}
			out = append(out, cgoToken{text: expr, isExpansion: true})
			i = next
			continue
		}
		lit, next, err := scanLiteralToken(s, i)
		if err != nil {
			return nil, err
		}
		out = append(out, cgoToken{text: lit})
		i = next
	}
	return out, nil
}

func scanBraceExpansion(s string, start int) (expr string, next int, err error) {
	// s[start:start+2] == "${"
	i := start + 2
	depth := 1
	var quote byte
	for i < len(s) {
		ch := s[i]
		if quote != 0 {
			if ch == '\\' && quote == '"' && i+1 < len(s) {
				i += 2
				continue
			}
			if ch == quote {
				quote = 0
			}
			i++
			continue
		}
		switch ch {
		case '"', '\'':
			quote = ch
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return s[start+2 : i], i + 1, nil
			}
		}
		i++
	}
	return "", i, fmt.Errorf("unclosed ${...} expansion")
}

func scanLiteralToken(s string, start int) (string, int, error) {
	var b strings.Builder
	i := start
	var quote byte
	for i < len(s) {
		ch := s[i]
		if quote != 0 {
			if ch == '\\' && quote == '"' {
				i++
				if i >= len(s) {
					return "", i, fmt.Errorf("unfinished escape in quoted argument")
				}
				b.WriteByte(s[i])
				i++
				continue
			}
			if ch == quote {
				quote = 0
				i++
				continue
			}
			b.WriteByte(ch)
			i++
			continue
		}
		if ch == ' ' || ch == '\t' || ch == '\r' {
			break
		}
		if ch == '"' || ch == '\'' {
			quote = ch
			i++
			continue
		}
		if ch == '\\' {
			i++
			if i >= len(s) {
				return "", i, fmt.Errorf("unfinished escape")
			}
			b.WriteByte(s[i])
			i++
			continue
		}
		if ch == '$' && i+1 < len(s) && s[i+1] == '{' {
			expr, next, err := scanBraceExpansion(s, i)
			if err != nil {
				return "", next, err
			}
			b.WriteString("${")
			b.WriteString(expr)
			b.WriteByte('}')
			i = next
			continue
		}
		b.WriteByte(ch)
		i++
	}
	if quote != 0 {
		return "", i, fmt.Errorf("unclosed quote %c", quote)
	}
	return b.String(), i, nil
}

func validateEmbeddedExpansions(lit string) error {
	for i := 0; i < len(lit); i++ {
		if lit[i] == '$' && i+1 < len(lit) && lit[i+1] == '{' {
			expr, next, err := scanBraceExpansion(lit, i)
			if err != nil {
				return err
			}
			if expr != "SRCDIR" {
				return fmt.Errorf("disallowed embedded #cgo expansion %q: only ${SRCDIR} may be embedded in a flag token", "${"+expr+"}")
			}
			i = next - 1
		}
	}
	return nil
}

func splitCgoQuoted(s string) ([]string, error) {
	var args []string
	i := 0
	for i < len(s) {
		for i < len(s) && (s[i] == ' ' || s[i] == '\t' || s[i] == '\r') {
			i++
		}
		if i >= len(s) {
			break
		}
		var b strings.Builder
		var quote byte
		for i < len(s) {
			ch := s[i]
			if quote != 0 {
				if ch == '\\' && quote == '"' {
					i++
					if i >= len(s) {
						return nil, fmt.Errorf("unfinished escape")
					}
					b.WriteByte(s[i])
					i++
					continue
				}
				if ch == quote {
					quote = 0
					i++
					continue
				}
				b.WriteByte(ch)
				i++
				continue
			}
			if ch == ' ' || ch == '\t' || ch == '\r' {
				break
			}
			if ch == '"' || ch == '\'' {
				quote = ch
				i++
				continue
			}
			if ch == '\\' {
				i++
				if i >= len(s) {
					return nil, fmt.Errorf("unfinished escape")
				}
				b.WriteByte(s[i])
				i++
				continue
			}
			b.WriteByte(ch)
			i++
		}
		if quote != 0 {
			return nil, fmt.Errorf("unclosed quote %c", quote)
		}
		args = append(args, b.String())
	}
	return args, nil
}
