package llvm

import (
	"strconv"
	"strings"
)

// applyAsyncUnwindToIR upgrades defined functions in raw LLVM textual IR
// (such as plan9asm/p9ir stubs like reflect.makeFuncStub and
// reflect.methodValueCall) to uwtable(async) when AsyncUnwind is enabled on
// native unwind-table targets (ELF, Mach-O, COFF).
func applyAsyncUnwindToIR(irText string, rt resolvedTarget) string {
	if !rt.isELF && !rt.isMachO && !rt.isCOFF {
		return irText
	}
	lines := strings.Split(irText, "\n")
	maxAttrID := -1
	for _, line := range lines {
		if id, ok := parseAttrGroupDefID(line); ok && id > maxAttrID {
			maxAttrID = id
		}
	}
	synthID := maxAttrID + 1
	needSynth := false

	for i, line := range lines {
		if _, ok := parseAttrGroupDefID(line); ok {
			lines[i] = upgradeAttrGroupAsyncUnwind(line)
			continue
		}
		trim := strings.TrimSpace(line)
		if !strings.HasPrefix(trim, "define ") || !strings.HasSuffix(trim, "{") {
			continue
		}
		if hasAttrGroupRef(trim) {
			continue
		}
		if updated, ok := attachAttrGroupToDefine(line, synthID); ok {
			lines[i] = updated
			needSynth = true
		}
	}
	out := strings.Join(lines, "\n")
	if needSynth {
		if len(out) > 0 && out[len(out)-1] != '\n' {
			out += "\n"
		}
		out += "attributes #" + strconv.Itoa(synthID) + " = { uwtable(async) }\n"
	}
	return out
}

func parseAttrGroupDefID(line string) (int, bool) {
	trim := strings.TrimSpace(line)
	rest, ok := strings.CutPrefix(trim, "attributes #")
	if !ok {
		return 0, false
	}
	end := 0
	for end < len(rest) && rest[end] >= '0' && rest[end] <= '9' {
		end++
	}
	if end == 0 {
		return 0, false
	}
	id, err := strconv.Atoi(rest[:end])
	if err != nil {
		return 0, false
	}
	return id, strings.Contains(rest[end:], "{")
}

func upgradeAttrGroupAsyncUnwind(line string) string {
	open := strings.IndexByte(line, '{')
	closeIdx := strings.LastIndexByte(line, '}')
	if open < 0 || closeIdx <= open {
		return line
	}
	body := line[open+1 : closeIdx]
	if strings.Contains(body, "uwtable(async)") {
		return line
	}
	if strings.Contains(body, "uwtable(sync)") {
		return line[:open+1] + strings.ReplaceAll(body, "uwtable(sync)", "uwtable(async)") + line[closeIdx:]
	}
	tokens := strings.Fields(body)
	replaced := false
	for idx, tok := range tokens {
		if tok == "uwtable" {
			tokens[idx] = "uwtable(async)"
			replaced = true
		}
	}
	if !replaced {
		tokens = append([]string{"uwtable(async)"}, tokens...)
	}
	return line[:open+1] + " " + strings.Join(tokens, " ") + " " + line[closeIdx:]
}

func hasAttrGroupRef(defineLine string) bool {
	endParam := findDefineParamClose(defineLine)
	if endParam < 0 {
		return false
	}
	tail := defineLine[endParam+1:]
	for _, tok := range strings.Fields(tail) {
		if len(tok) >= 2 && tok[0] == '#' && isASCIIUint(tok[1:]) {
			return true
		}
	}
	return false
}

func attachAttrGroupToDefine(line string, attrID int) (string, bool) {
	endParam := findDefineParamClose(line)
	if endParam < 0 {
		return line, false
	}
	pos := endParam + 1
	// Skip optional unnamed_addr / local_unnamed_addr immediately after ')'.
	for {
		rest := line[pos:]
		trimmed := strings.TrimLeft(rest, " \t")
		ws := len(rest) - len(trimmed)
		if strings.HasPrefix(trimmed, "unnamed_addr") && isDelimAfter(trimmed, len("unnamed_addr")) {
			pos += ws + len("unnamed_addr")
			continue
		}
		if strings.HasPrefix(trimmed, "local_unnamed_addr") && isDelimAfter(trimmed, len("local_unnamed_addr")) {
			pos += ws + len("local_unnamed_addr")
			continue
		}
		break
	}
	return line[:pos] + " #" + strconv.Itoa(attrID) + line[pos:], true
}

func findDefineParamClose(line string) int {
	// Locate the function symbol '@' outside quotes, then match its '(' ... ')'.
	at := strings.IndexByte(line, '@')
	if at < 0 {
		return -1
	}
	inQuote := false
	start := -1
	for i := at + 1; i < len(line); i++ {
		c := line[i]
		if c == '"' && (i == 0 || line[i-1] != '\\') {
			inQuote = !inQuote
			continue
		}
		if !inQuote && c == '(' {
			start = i
			break
		}
	}
	if start < 0 {
		return -1
	}
	depth := 0
	for i := start; i < len(line); i++ {
		switch line[i] {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

func isASCIIUint(s string) bool {
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return len(s) > 0
}

func isDelimAfter(s string, idx int) bool {
	if idx >= len(s) {
		return true
	}
	c := s[idx]
	return c == ' ' || c == '\t' || c == '{'
}
