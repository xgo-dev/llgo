package plan9asm

import "strings"

func parseLLVMFuncSymAfterAt(s string) (sym string, afterIdx int, ok bool) {
	at := strings.IndexByte(s, '@')
	if at < 0 || at+1 >= len(s) {
		return "", 0, false
	}
	rest := s[at+1:]
	if rest[0] == '"' {
		end := strings.IndexByte(rest[1:], '"')
		if end < 0 {
			return "", 0, false
		}
		sym = rest[1 : 1+end]
		return sym, at + 3 + end, true
	}
	end := 0
	for end < len(rest) {
		c := rest[end]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '.' || c == '-' || c == '$' {
			end++
			continue
		}
		break
	}
	if end == 0 {
		return "", 0, false
	}
	return rest[:end], at + 1 + end, true
}

func parseLLVMDirectCall(line string) (retTy, sym, rawArgs string, ok bool) {
	// Match `[%dst = ][tail |musttail |notail ]call [<cc> ]<retTy> @<sym>(<args>)`.
	if idx := strings.Index(line, " = "); idx >= 0 {
		line = strings.TrimSpace(line[idx+3:])
	}
	for _, pfx := range []string{"musttail ", "notail ", "tail "} {
		if strings.HasPrefix(line, pfx) {
			line = strings.TrimSpace(line[len(pfx):])
			break
		}
	}
	if !strings.HasPrefix(line, "call ") {
		return "", "", "", false
	}
	rest := strings.TrimSpace(line[len("call "):])
	// Ignore inline asm calls.
	if strings.Contains(rest, " asm ") {
		return "", "", "", false
	}
	at := strings.IndexByte(rest, '@')
	if at <= 0 {
		return "", "", "", false
	}
	retPart := strings.TrimSpace(rest[:at])
	// Strip optional fast-math / calling-convention prefixes before return type.
	for _, tok := range []string{"fastcc ", "ccc ", "coldcc ", "cc ", "swiftcc "} {
		if strings.HasPrefix(retPart, tok) {
			retPart = strings.TrimSpace(retPart[len(tok):])
		}
	}
	if retPart == "" {
		return "", "", "", false
	}
	parsedSym, afterAt, found := parseLLVMFuncSymAfterAt(rest[at:])
	if !found {
		return "", "", "", false
	}
	afterSym := rest[at+afterAt:]
	if len(afterSym) == 0 || afterSym[0] != '(' {
		return "", "", "", false
	}
	depth := 0
	closeIdx := -1
	for i := 0; i < len(afterSym); i++ {
		switch afterSym[i] {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				closeIdx = i
			}
		}
		if closeIdx >= 0 {
			break
		}
	}
	if closeIdx < 0 {
		return "", "", "", false
	}
	return retPart, parsedSym, strings.TrimSpace(afterSym[1:closeIdx]), true
}

func extractLLVMParamTypes(rawArgs string) string {
	if rawArgs == "" {
		return ""
	}
	var parts []string
	depth := 0
	start := 0
	for i := 0; i < len(rawArgs); i++ {
		switch rawArgs[i] {
		case '(', '[', '{', '<':
			depth++
		case ')', ']', '}', '>':
			depth--
		case ',':
			if depth == 0 {
				parts = append(parts, stripLLVMOperand(rawArgs[start:i]))
				start = i + 1
			}
		}
	}
	parts = append(parts, stripLLVMOperand(rawArgs[start:]))
	return strings.Join(parts, ", ")
}

func stripLLVMOperand(arg string) string {
	arg = strings.TrimSpace(arg)
	if arg == "" {
		return ""
	}
	// Strip the trailing operand token (after the last top-level space) so
	// e.g. `ptr %arg0` -> `ptr`, `{ ptr, i64 } %v1` -> `{ ptr, i64 }`,
	// `i32 0` -> `i32`, `ptr noundef %p` -> `ptr noundef`.
	depth := 0
	lastSpace := -1
	for i := 0; i < len(arg); i++ {
		switch arg[i] {
		case '(', '[', '{', '<':
			depth++
		case ')', ']', '}', '>':
			depth--
		case ' ', '\t':
			if depth == 0 {
				lastSpace = i
			}
		}
	}
	if lastSpace > 0 {
		return strings.TrimSpace(arg[:lastSpace])
	}
	return arg
}
