package llvm

import (
	"strconv"
	"strings"
)

type irTextEdit struct {
	start int
	end   int
	repl  string
}

// applyAsyncUnwindToIR upgrades every defined function in raw LLVM textual IR
// (such as plan9asm/p9ir stubs) to uwtable(async) when AsyncUnwind is enabled
// on native unwind-table targets (ELF, Mach-O, COFF).
//
// The scanner is token-, quote-, comment-, and newline-aware:
//   - Rewrites unquoted uwtable / uwtable(sync) tokens inside `attributes #N = { ... }`
//     and direct function headers while preserving quoted strings and spacing verbatim.
//   - Handles single-line definitions (`define i32 @f() { ret i32 1 }`), multi-line
//     parameter lists, struct return types, and `{ ; comment` headers.
//   - Inserts synthetic `#N` attribute groups in the legal LLVM LangRef slot
//     (after unnamed_addr/local_unnamed_addr/addrspace(N), before section/comdat/
//     align/gc/prefix/prologue/personality/!metadata/{).
func applyAsyncUnwindToIR(irText string, rt resolvedTarget) string {
	if !rt.isELF && !rt.isMachO && !rt.isCOFF {
		return irText
	}
	maxAttrID := scanMaxAttrGroupID(irText)
	synthID := maxAttrID + 1
	needSynth := false
	var edits []irTextEdit

	n := len(irText)
	braceDepth := 0
	for i := 0; i < n; {
		c := irText[i]
		if c == ';' {
			i = skipIRComment(irText, i)
			continue
		}
		if c == '"' {
			i = skipIRString(irText, i)
			continue
		}
		if c == '{' {
			braceDepth++
			i++
			continue
		}
		if c == '}' {
			if braceDepth > 0 {
				braceDepth--
			}
			i++
			continue
		}
		if braceDepth == 0 && isIRIdentStart(c) && (i == 0 || !isIRIdentChar(irText[i-1])) {
			tokEnd := scanIRIdentEnd(irText, i)
			tok := irText[i:tokEnd]
			switch tok {
			case "attributes":
				if ed, nextPos, ok := scanAndRewriteAttrGroup(irText, tokEnd); ok {
					if ed.repl != "" || ed.start != ed.end {
						edits = append(edits, ed)
					}
					i = nextPos
					continue
				}
			case "define":
				if ed, nextPos, usedSynth, ok := scanAndRewriteDefine(irText, tokEnd, synthID); ok {
					if ed.repl != "" || ed.start != ed.end {
						edits = append(edits, ed)
					}
					if usedSynth {
						needSynth = true
					}
					// nextPos points right at the body-opening '{' so the outer
					// loop increments braceDepth and skips the function body.
					i = nextPos
					continue
				}
			}
			i = tokEnd
			continue
		}
		i++
	}

	if len(edits) == 0 && !needSynth {
		return irText
	}
	var sb strings.Builder
	sb.Grow(len(irText) + len(edits)*20 + 48)
	cur := 0
	for _, ed := range edits {
		if ed.start < cur {
			continue
		}
		sb.WriteString(irText[cur:ed.start])
		sb.WriteString(ed.repl)
		cur = ed.end
	}
	sb.WriteString(irText[cur:])
	if needSynth {
		if s := sb.String(); len(s) > 0 && s[len(s)-1] != '\n' {
			sb.WriteByte('\n')
		}
		sb.WriteString("attributes #")
		sb.WriteString(strconv.Itoa(synthID))
		sb.WriteString(" = { uwtable(async) }\n")
	}
	return sb.String()
}

func scanMaxAttrGroupID(s string) int {
	maxID := -1
	n := len(s)
	braceDepth := 0
	for i := 0; i < n; {
		c := s[i]
		if c == ';' {
			i = skipIRComment(s, i)
			continue
		}
		if c == '"' {
			i = skipIRString(s, i)
			continue
		}
		if c == '{' {
			braceDepth++
			i++
			continue
		}
		if c == '}' {
			if braceDepth > 0 {
				braceDepth--
			}
			i++
			continue
		}
		if braceDepth == 0 && isIRIdentStart(c) && (i == 0 || !isIRIdentChar(s[i-1])) {
			end := scanIRIdentEnd(s, i)
			if s[i:end] == "attributes" {
				p := skipIRWSAndComments(s, end)
				if p < n && s[p] == '#' {
					dStart := p + 1
					dEnd := dStart
					for dEnd < n && s[dEnd] >= '0' && s[dEnd] <= '9' {
						dEnd++
					}
					if dEnd > dStart {
						if id, err := strconv.Atoi(s[dStart:dEnd]); err == nil && id > maxID {
							maxID = id
						}
					}
				}
			}
			i = end
			continue
		}
		i++
	}
	return maxID
}

// scanAndRewriteAttrGroup rewrites an `attributes #N = { ... }` group starting
// after the `attributes` keyword, leaving quoted strings and whitespace intact.
func scanAndRewriteAttrGroup(s string, pos int) (irTextEdit, int, bool) {
	n := len(s)
	p := skipIRWSAndComments(s, pos)
	if p >= n || s[p] != '#' {
		return irTextEdit{}, pos, false
	}
	p++
	dStart := p
	for p < n && s[p] >= '0' && s[p] <= '9' {
		p++
	}
	if p == dStart {
		return irTextEdit{}, pos, false
	}
	p = skipIRWSAndComments(s, p)
	if p >= n || s[p] != '=' {
		return irTextEdit{}, pos, false
	}
	p = skipIRWSAndComments(s, p+1)
	if p >= n || s[p] != '{' {
		return irTextEdit{}, pos, false
	}
	openBrace := p
	closeBrace := findMatchingBrace(s, openBrace)
	if closeBrace < 0 {
		return irTextEdit{}, pos, false
	}

	// Scan inside { ... } skipping quoted strings and comments.
	for i := openBrace + 1; i < closeBrace; {
		c := s[i]
		if c == ';' {
			i = skipIRComment(s, i)
			continue
		}
		if c == '"' {
			i = skipIRString(s, i)
			continue
		}
		if isIRIdentStart(c) && (i == openBrace+1 || !isIRIdentChar(s[i-1])) {
			end := scanIRIdentEnd(s, i)
			if s[i:end] == "uwtable" {
				// Check for optional `(sync)` / `(async)` argument.
				q := skipIRWSAndComments(s, end)
				if q < closeBrace && s[q] == '(' {
					rp := findMatchingParen(s, q)
					if rp > q && rp < closeBrace {
						arg := strings.TrimSpace(s[q+1 : rp])
						if arg == "async" {
							return irTextEdit{}, closeBrace + 1, true
						}
						return irTextEdit{start: i, end: rp + 1, repl: "uwtable(async)"}, closeBrace + 1, true
					}
				}
				return irTextEdit{start: i, end: end, repl: "uwtable(async)"}, closeBrace + 1, true
			}
			i = end
			continue
		}
		i++
	}
	// No unquoted uwtable attribute found: insert before '}' preserving existing bytes.
	ins := "uwtable(async) "
	if closeBrace > openBrace+1 {
		prev := s[closeBrace-1]
		if prev != ' ' && prev != '\t' && prev != '\n' && prev != '\r' {
			ins = " uwtable(async) "
		}
	} else {
		ins = " uwtable(async) "
	}
	return irTextEdit{start: closeBrace, end: closeBrace, repl: ins}, closeBrace + 1, true
}

// scanAndRewriteDefine scans a top-level `define ... @name(...) ... {` header
// across newlines/comments/single-line bodies and ensures the function carries
// uwtable(async) via an upgraded `#N` group, an upgraded direct `uwtable(...)`,
// or a synthetic `#synthID` inserted in the legal slot after addrspace(N).
func scanAndRewriteDefine(s string, pos, synthID int) (irTextEdit, int, bool, bool) {
	n := len(s)
	// 1. Find `@` introducing the function symbol, skipping return type (which
	//    may contain struct `{ ... }`, parens, strings, or comments).
	p := pos
	parenDepth := 0
	braceDepth := 0
	atPos := -1
	for p < n {
		c := s[p]
		if c == ';' {
			p = skipIRComment(s, p)
			continue
		}
		if c == '"' {
			p = skipIRString(s, p)
			continue
		}
		switch c {
		case '(':
			parenDepth++
		case ')':
			if parenDepth > 0 {
				parenDepth--
			}
		case '{':
			braceDepth++
		case '}':
			if braceDepth > 0 {
				braceDepth--
			}
		case '@':
			if parenDepth == 0 && braceDepth == 0 {
				atPos = p
			}
		}
		if atPos >= 0 {
			break
		}
		p++
	}
	if atPos < 0 {
		return irTextEdit{}, pos, false, false
	}
	// Skip symbol name after '@'.
	p = atPos + 1
	if p < n && s[p] == '"' {
		p = skipIRString(s, p)
	} else {
		for p < n && !isIRSpace(s[p]) && s[p] != '(' && s[p] != ';' {
			p++
		}
	}
	p = skipIRWSAndComments(s, p)
	if p >= n || s[p] != '(' {
		return irTextEdit{}, pos, false, false
	}
	paramClose := findMatchingParen(s, p)
	if paramClose < 0 {
		return irTextEdit{}, pos, false, false
	}

	// 2. Scan the header suffix from paramClose+1 up to the body-opening '{'.
	//    Track the legal insertion point right after unnamed_addr /
	//    local_unnamed_addr / addrspace(N).
	insertPos := paramClose + 1
	inPreAttrZone := true
	cur := paramClose + 1
	bodyBrace := -1
	hasAttrGroup := false
	hasUWAsync := false
	var uwEdit *irTextEdit

	for cur < n {
		cur = skipIRWSAndComments(s, cur)
		if cur >= n {
			break
		}
		c := s[cur]
		if c == '{' {
			bodyBrace = cur
			break
		}
		if c == '"' {
			inPreAttrZone = false
			cur = skipIRString(s, cur)
			continue
		}
		if c == '#' {
			inPreAttrZone = false
			dStart := cur + 1
			dEnd := dStart
			for dEnd < n && s[dEnd] >= '0' && s[dEnd] <= '9' {
				dEnd++
			}
			if dEnd > dStart {
				hasAttrGroup = true
				cur = dEnd
				continue
			}
			cur++
			continue
		}
		if c == '!' {
			inPreAttrZone = false
			cur++
			continue
		}
		if c == '(' {
			inPreAttrZone = false
			rp := findMatchingParen(s, cur)
			if rp < 0 {
				break
			}
			cur = rp + 1
			continue
		}
		if isIRIdentStart(c) {
			end := scanIRIdentEnd(s, cur)
			word := s[cur:end]
			switch word {
			case "unnamed_addr", "local_unnamed_addr":
				if inPreAttrZone {
					insertPos = end
				}
				cur = end
				continue
			case "addrspace":
				q := skipIRWSAndComments(s, end)
				if q < n && s[q] == '(' {
					if rp := findMatchingParen(s, q); rp > q {
						if inPreAttrZone {
							insertPos = rp + 1
						}
						cur = rp + 1
						continue
					}
				}
				inPreAttrZone = false
				cur = end
				continue
			case "uwtable":
				inPreAttrZone = false
				q := skipIRWSAndComments(s, end)
				if q < n && s[q] == '(' {
					if rp := findMatchingParen(s, q); rp > q {
						if strings.TrimSpace(s[q+1:rp]) == "async" {
							hasUWAsync = true
						} else if uwEdit == nil {
							uwEdit = &irTextEdit{start: cur, end: rp + 1, repl: "uwtable(async)"}
						}
						cur = rp + 1
						continue
					}
				}
				if uwEdit == nil {
					uwEdit = &irTextEdit{start: cur, end: end, repl: "uwtable(async)"}
				}
				cur = end
				continue
			default:
				inPreAttrZone = false
				cur = end
				continue
			}
		}
		inPreAttrZone = false
		cur++
	}
	if bodyBrace < 0 {
		return irTextEdit{}, pos, false, false
	}
	if hasAttrGroup || hasUWAsync {
		return irTextEdit{}, bodyBrace, false, true
	}
	if uwEdit != nil {
		return *uwEdit, bodyBrace, false, true
	}
	return irTextEdit{start: insertPos, end: insertPos, repl: " #" + strconv.Itoa(synthID)}, bodyBrace, true, true
}

func skipIRComment(s string, i int) int {
	for i < len(s) && s[i] != '\n' {
		i++
	}
	return i
}

func skipIRString(s string, i int) int {
	i++ // skip opening '"'
	for i < len(s) {
		if s[i] == '\\' && i+1 < len(s) {
			i += 2
			continue
		}
		if s[i] == '"' {
			return i + 1
		}
		i++
	}
	return i
}

func skipIRWSAndComments(s string, i int) int {
	for i < len(s) {
		if isIRSpace(s[i]) {
			i++
			continue
		}
		if s[i] == ';' {
			i = skipIRComment(s, i)
			continue
		}
		break
	}
	return i
}

func findMatchingBrace(s string, open int) int {
	depth := 0
	for i := open; i < len(s); {
		switch s[i] {
		case ';':
			i = skipIRComment(s, i)
		case '"':
			i = skipIRString(s, i)
		case '{':
			depth++
			i++
		case '}':
			depth--
			if depth == 0 {
				return i
			}
			i++
		default:
			i++
		}
	}
	return -1
}

func findMatchingParen(s string, open int) int {
	depth := 0
	for i := open; i < len(s); {
		switch s[i] {
		case ';':
			i = skipIRComment(s, i)
		case '"':
			i = skipIRString(s, i)
		case '(':
			depth++
			i++
		case ')':
			depth--
			if depth == 0 {
				return i
			}
			i++
		default:
			i++
		}
	}
	return -1
}

func isIRSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r'
}

func isIRIdentStart(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
}

func isIRIdentChar(c byte) bool {
	return isIRIdentStart(c) || (c >= '0' && c <= '9') || c == '.' || c == '-'
}

func scanIRIdentEnd(s string, i int) int {
	for i < len(s) && isIRIdentChar(s[i]) {
		i++
	}
	return i
}
