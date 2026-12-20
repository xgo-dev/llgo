// Copyright 2017 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style license.

// Package quoted implements the argument-list quoting rules used by the Go
// command for compiler environment variables and linker flag values.
package quoted

import (
	"fmt"
	"strings"
	"unicode"
)

func isSpaceByte(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r'
}

// Split splits s into fields, allowing single or double quotes around a
// complete field. As in cmd/internal/quoted.Split, quoted text is not
// unescaped and quotes appearing after the beginning of a field are literal.
func Split(s string) ([]string, error) {
	var fields []string
	err := scan(s, func(raw, field string) {
		fields = append(fields, field)
	})
	if err != nil {
		return nil, err
	}
	return fields, nil
}

// Filter removes fields rejected by keep, preserving the original quoting of
// each retained field. It returns s unchanged when every field is retained.
func Filter(s string, keep func(string) bool) (string, error) {
	var fields []string
	var removed bool
	err := scan(s, func(raw, field string) {
		if keep(field) {
			fields = append(fields, raw)
		} else {
			removed = true
		}
	})
	if err != nil || !removed {
		return s, err
	}
	return strings.Join(fields, " "), nil
}

func scan(s string, yield func(raw, field string)) error {
	for len(s) > 0 {
		for len(s) > 0 && isSpaceByte(s[0]) {
			s = s[1:]
		}
		if len(s) == 0 {
			break
		}
		if s[0] == '\'' || s[0] == '"' {
			quote := s[0]
			end := strings.IndexByte(s[1:], quote)
			if end < 0 {
				return fmt.Errorf("unterminated %c string", quote)
			}
			yield(s[:end+2], s[1:end+1])
			s = s[end+2:]
			continue
		}
		i := 0
		for i < len(s) && !isSpaceByte(s[i]) {
			i++
		}
		yield(s[:i], s[:i])
		s = s[i:]
	}
	return nil
}

// SplitShell splits an argument list with shell-style quoting and escaping.
// A # is an ordinary character, and expansions are never performed.
func SplitShell(line string) ([]string, error) {
	var fields []string
	var field strings.Builder
	var quote rune
	escaped := false
	inField := false
	flush := func() {
		if inField {
			fields = append(fields, field.String())
			field.Reset()
			inField = false
		}
	}
	for _, r := range line {
		if escaped {
			field.WriteRune(r)
			inField = true
			escaped = false
			continue
		}
		if quote != 0 {
			switch {
			case r == quote:
				quote = 0
			case r == '\\' && quote == '"':
				escaped = true
			default:
				field.WriteRune(r)
			}
			inField = true
			continue
		}
		switch {
		case r == '\\':
			escaped = true
			inField = true
		case r == '\'' || r == '"':
			quote = r
			inField = true
		case unicode.IsSpace(r):
			flush()
		default:
			field.WriteRune(r)
			inField = true
		}
	}
	if escaped {
		return nil, fmt.Errorf("unfinished escape")
	}
	if quote != 0 {
		return nil, fmt.Errorf("unterminated %c quote", quote)
	}
	flush()
	return fields, nil
}
