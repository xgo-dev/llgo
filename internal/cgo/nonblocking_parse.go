package cgo

import (
	"maps"
	"strings"
)

type cTokKind uint8

const (
	cTokIdent cTokKind = iota
	cTokNumber
	cTokString
	cTokChar
	cTokPunct
)

type cTok struct {
	kind cTokKind
	text string
}

func lexCInferTokens(src string) []cTok {
	var toks []cTok
	for i := 0; i < len(src); {
		ch := src[i]
		if ch == ' ' || ch == '\t' || ch == '\r' || ch == '\n' {
			i++
			continue
		}
		if ch == '"' || ch == '\'' {
			start := i
			for i++; i < len(src); i++ {
				if src[i] == '\\' && i+1 < len(src) {
					i++
					continue
				}
				if src[i] == ch {
					i++
					break
				}
			}
			k := cTokString
			if ch == '\'' {
				k = cTokChar
			}
			toks = append(toks, cTok{kind: k, text: src[start:i]})
			continue
		}
		if ch >= '0' && ch <= '9' {
			start := i
			for i++; i < len(src); i++ {
				c := src[i]
				if isCIdentPart(c) || c == '.' {
					if (c == 'e' || c == 'E' || c == 'p' || c == 'P') && i+1 < len(src) && (src[i+1] == '+' || src[i+1] == '-') {
						i++
					}
					continue
				}
				break
			}
			toks = append(toks, cTok{kind: cTokNumber, text: src[start:i]})
			continue
		}
		if isCIdentStart(ch) {
			start := i
			for i++; i < len(src) && isCIdentPart(src[i]); i++ {
			}
			toks = append(toks, cTok{kind: cTokIdent, text: src[start:i]})
			continue
		}
		if i+2 < len(src) {
			if tri := src[i : i+3]; tri == "..." || tri == "<<=" || tri == ">>=" {
				toks = append(toks, cTok{kind: cTokPunct, text: tri})
				i += 3
				continue
			}
		}
		if i+1 < len(src) {
			switch di := src[i : i+2]; di {
			case "->", "::", "&&", "||", "++", "--", "==", "!=", "<=", ">=",
				"<<", ">>", "+=", "-=", "*=", "/=", "%=", "&=", "|=", "^=", "##", "[[", "]]":
				toks = append(toks, cTok{kind: cTokPunct, text: di})
				i += 2
				continue
			}
		}
		toks = append(toks, cTok{kind: cTokPunct, text: src[i : i+1]})
		i++
	}
	return toks
}

type inferFunc struct {
	name         string
	paramNames   map[string]bool
	body         []cTok
	hasBody      bool
	disqualified bool
}

type inferUnit struct {
	funcs           map[string]*inferFunc
	knownTypedefs   map[string]bool
	funcPtrTypedefs map[string]bool
	globalVars      map[string]bool
}

func (u *inferUnit) hasDefinedFunc(name string) bool {
	fn := u.funcs[name]
	return fn != nil && fn.hasBody
}

func stripPreprocLines(src string) string {
	cleaned := stripCCommentsAndJoinLines(src)
	var lines []string
	for _, line := range strings.Split(cleaned, "\n") {
		if !strings.HasPrefix(strings.TrimSpace(line), "#") {
			lines = append(lines, line)
		}
	}
	return strings.Join(lines, "\n")
}

// scanFuncPtrTypedefsFromHeader extracts function-pointer typedef names from
// preprocessed header source without tokenizing function bodies.
func scanFuncPtrTypedefsFromHeader(src string, out map[string]bool) {
	toks := lexProbedTokens(stripPreprocLines(src))
	for i := 0; i < len(toks); i++ {
		if toks[i] != "typedef" {
			continue
		}
		start, end, dp, db := i+1, i+1, 0, 0
		for end < len(toks) {
			switch toks[end] {
			case "(":
				dp++
			case ")":
				dp = max(dp-1, 0)
			case "{":
				db++
			case "}":
				db = max(db-1, 0)
			case ";":
				if dp == 0 && db == 0 {
					goto doneStmt
				}
			}
			end++
		}
	doneStmt:
		if name, isFP := extractTypedefFuncPtrName(toks[start:end], out); isFP && name != "" {
			out[name] = true
		}
		i = end
	}
}

func extractTypedefFuncPtrName(stmt []string, knownFP map[string]bool) (string, bool) {
	lead := 0
	for lead < len(stmt) && (isCTypeQualifier(stmt[lead]) || stmt[lead] == "__extension__") {
		lead++
	}
	if lead+1 >= len(stmt) {
		return "", false
	}
	if knownFP[stmt[lead]] {
		if last := stmt[len(stmt)-1]; len(last) > 0 && isCIdentStart(last[0]) {
			return last, true
		}
	}
	for i, db := lead, 0; i < len(stmt); i++ {
		switch stmt[i] {
		case "{":
			db++
		case "}":
			db = max(db-1, 0)
		case "(":
			if db > 0 {
				continue
			}
			if i > 0 && isDeclAttrIntro(stmt[i-1]) {
				i = skipStrBalanced(stmt, i, "(", ")") - 1
				continue
			}
			closeIdx := skipStrBalanced(stmt, i, "(", ")") - 1
			if closeIdx > i && closeIdx+1 < len(stmt) && stmt[closeIdx+1] == "(" {
				if name := extractDeclaratorIdent(stmt[i+1 : closeIdx]); name != "" {
					return name, true
				}
			} else if i > 0 && len(stmt[i-1]) > 0 && isCIdentStart(stmt[i-1][0]) && !isCTypeKeywordOrQual(stmt[i-1]) {
				return stmt[i-1], true
			}
		}
	}
	return "", false
}

func skipStrBalanced(toks []string, idx int, open, close string) int {
	if idx >= len(toks) || toks[idx] != open {
		return idx
	}
	depth := 1
	for idx++; idx < len(toks) && depth > 0; idx++ {
		if toks[idx] == open {
			depth++
		} else if toks[idx] == close {
			depth--
		}
	}
	return idx
}

func extractDeclaratorIdent(toks []string) string {
	for i := 0; i < len(toks); i++ {
		t := toks[i]
		if isDeclAttrIntro(t) {
			i = skipStrBalanced(toks, i+1, "(", ")") - 1
			continue
		}
		if len(t) > 0 && isCIdentStart(t[0]) && !isCTypeKeywordOrQual(t) {
			return t
		}
	}
	return ""
}

type inferParser struct {
	toks  []cTok
	pos   int
	unit  *inferUnit
	isCxx bool
}

func parseInferUnit(src string, knownTypedefs, funcPtrTypedefs map[string]bool) (*inferUnit, bool) {
	u := &inferUnit{
		funcs:           make(map[string]*inferFunc),
		knownTypedefs:   maps.Clone(knownTypedefs),
		funcPtrTypedefs: maps.Clone(funcPtrTypedefs),
		globalVars:      make(map[string]bool),
	}
	if u.knownTypedefs == nil {
		u.knownTypedefs = make(map[string]bool)
	}
	if u.funcPtrTypedefs == nil {
		u.funcPtrTypedefs = make(map[string]bool)
	}
	p := &inferParser{toks: lexCInferTokens(stripPreprocLines(src)), unit: u}
	for !p.eof() {
		if p.peek().text == ";" {
			p.next()
			continue
		}
		before := p.pos
		p.parseTopDecl()
		if p.isCxx {
			return nil, false
		}
		if p.pos == before {
			p.next()
		}
	}
	return u, true
}

func (p *inferParser) eof() bool { return p.pos >= len(p.toks) }
func (p *inferParser) peek() cTok {
	if p.pos < len(p.toks) {
		return p.toks[p.pos]
	}
	return cTok{}
}
func (p *inferParser) next() cTok {
	if p.pos >= len(p.toks) {
		return cTok{}
	}
	t := p.toks[p.pos]
	p.pos++
	return t
}

func (p *inferParser) skipBalanced(open, close string) []cTok {
	if p.peek().text != open {
		return nil
	}
	start := p.pos + 1
	p.pos++
	for depth := 1; p.pos < len(p.toks) && depth > 0; p.pos++ {
		if t := p.toks[p.pos].text; t == open {
			depth++
		} else if t == close {
			depth--
		}
	}
	if p.pos <= start {
		return nil
	}
	return p.toks[start : p.pos-1]
}

func (p *inferParser) collectDeclAttrs() (disq bool) {
	for !p.eof() {
		switch p.peek().text {
		case "__attribute__", "__attribute", "__declspec":
			p.next()
			if attrsHaveDisqualifying(p.skipBalanced("(", ")")) {
				disq = true
			}
		case "[[":
			p.next()
			start := p.pos
			for !p.eof() && p.peek().text != "]]" {
				p.next()
			}
			if attrsHaveDisqualifying(p.toks[start:p.pos]) {
				disq = true
			}
			if p.peek().text == "]]" {
				p.next()
			}
		case "asm", "__asm", "__asm__":
			p.next()
			p.skipBalanced("(", ")")
			disq = true
		default:
			return disq
		}
	}
	return disq
}

func attrsHaveDisqualifying(toks []cTok) bool {
	for _, t := range toks {
		if t.kind != cTokIdent {
			continue
		}
		switch strings.Trim(t.text, "_") {
		case "weak", "weakref", "alias", "ifunc", "returns_twice", "naked",
			"interrupt", "signal", "constructor", "destructor", "selectany",
			"dllimport", "cleanup", "gnu_inline":
			return true
		}
	}
	return false
}

func (p *inferParser) parseTopDecl() {
	disq := p.collectDeclAttrs()
	if p.eof() {
		return
	}
	switch p.peek().text {
	case "class", "namespace", "template", "using", "try", "catch", "throw":
		p.isCxx = true
		return
	case "_Static_assert", "static_assert":
		p.next()
		p.skipBalanced("(", ")")
		if p.peek().text == ";" {
			p.next()
		}
		return
	}

	var isTypedef, isExtern, isStatic, isInline, hasAtomic bool
	for !p.eof() {
		switch p.peek().text {
		case "typedef":
			isTypedef = true
			p.next()
		case "extern":
			isExtern = true
			p.next()
			if p.peek().kind == cTokString {
				p.isCxx = true
				return
			}
		case "static":
			isStatic = true
			p.next()
		case "inline", "__inline", "__inline__", "__forceinline":
			isInline = true
			p.next()
		case "register", "auto", "__extension__", "_Noreturn", "noreturn",
			"__cdecl", "_cdecl", "__stdcall", "_stdcall", "__fastcall", "_fastcall", "__vectorcall", "__thiscall":
			p.next()
		case "_Atomic":
			hasAtomic = true
			p.next()
			p.skipBalanced("(", ")")
		case "__attribute__", "__attribute", "__declspec", "[[", "asm", "__asm", "__asm__":
			disq = p.collectDeclAttrs() || disq
		default:
			goto doneSpec
		}
	}
doneSpec:
	baseName, baseAtomic, baseOK := p.parseBaseTypeSpec()
	hasAtomic = hasAtomic || baseAtomic
	if !baseOK {
		p.skipToTopSync()
		return
	}
	if p.peek().text == ";" {
		p.next()
		return
	}
	baseIsFP := p.unit.funcPtrTypedefs[baseName]

	for !p.eof() {
		for p.peek().text == "*" || isCTypeQualifier(p.peek().text) || isMSCallConvOrPtrMod(p.peek().text) || p.peek().text == "_Atomic" {
			if p.next().text == "_Atomic" {
				hasAtomic = true
			}
		}
		disq = p.collectDeclAttrs() || disq
		if p.peek().text == "(" {
			inner := p.skipBalanced("(", ")")
			hasTrailing := p.peek().text == "("
			if hasTrailing {
				p.skipBalanced("(", ")")
			}
			dname := extractDeclaratorIdentToks(inner)
			if isTypedef && dname != "" {
				if hasTrailing || baseIsFP {
					p.unit.funcPtrTypedefs[dname] = true
				} else {
					p.unit.knownTypedefs[dname] = true
				}
				if p.peek().text == "," {
					p.next()
					continue
				}
			} else if !isTypedef && dname != "" {
				if p.peek().text == "{" {
					p.skipBalanced("{", "}")
					fn := p.getOrCreateFunc(dname)
					fn.hasBody, fn.disqualified = true, true
					return
				}
				p.unit.globalVars[dname] = true
			}
			p.skipToTopSync()
			return
		}
		if p.eof() || p.peek().kind != cTokIdent {
			p.skipToTopSync()
			return
		}
		name := p.next().text
		for p.peek().text == "[" {
			p.skipBalanced("[", "]")
		}
		if p.peek().text == "(" {
			paramNames, variadic, hasFPParam, paramAtomic := p.parseInferParamList()
			disq = p.collectDeclAttrs() || disq
			if isTypedef {
				p.unit.funcPtrTypedefs[name] = true
				if p.peek().text == ";" {
					p.next()
				}
				return
			}
			fn := p.getOrCreateFunc(name)
			if disq || variadic || hasFPParam || paramAtomic || hasAtomic {
				fn.disqualified = true
			}
			if p.peek().text == "{" {
				body := p.skipBalanced("{", "}")
				if fn.hasBody || isExtern || (isInline && !isStatic) {
					fn.disqualified = true
				}
				fn.hasBody, fn.paramNames, fn.body = true, paramNames, body
			} else if p.peek().text == ";" {
				p.next()
			} else {
				fn.disqualified = true
				p.skipToTopSync()
			}
			return
		}

		if isTypedef {
			if baseIsFP {
				p.unit.funcPtrTypedefs[name] = true
			} else {
				p.unit.knownTypedefs[name] = true
			}
		} else {
			p.unit.globalVars[name] = true
			if p.peek().text == "=" {
				for !p.eof() && p.peek().text != "," && p.peek().text != ";" {
					if p.peek().text == "{" {
						p.skipBalanced("{", "}")
					} else if p.peek().text == "(" {
						p.skipBalanced("(", ")")
					} else {
						p.next()
					}
				}
			}
		}
		if p.peek().text == "," {
			p.next()
			continue
		}
		if p.peek().text == ";" {
			p.next()
		}
		return
	}
}

func (p *inferParser) getOrCreateFunc(name string) *inferFunc {
	if fn, ok := p.unit.funcs[name]; ok {
		return fn
	}
	fn := &inferFunc{name: name}
	p.unit.funcs[name] = fn
	return fn
}

func (p *inferParser) parseBaseTypeSpec() (baseName string, hasAtomic, ok bool) {
	for !p.eof() {
		t := p.peek().text
		if isCTypeQualifier(t) || t == "inline" || t == "__inline" || t == "__inline__" {
			p.next()
		} else if t == "_Atomic" {
			hasAtomic = true
			p.next()
			if p.peek().text == "(" {
				p.skipBalanced("(", ")")
				return "", true, true
			}
		} else {
			break
		}
	}
	if p.eof() {
		return "", hasAtomic, false
	}
	if t := p.peek().text; t == "struct" || t == "union" || t == "enum" {
		p.next()
		if !p.eof() && p.peek().kind == cTokIdent {
			p.next()
		}
		p.skipBalanced("{", "}")
		return "", hasAtomic, true
	}
	sawWord := false
	for !p.eof() {
		t := p.peek().text
		if isCPrimTypeWord(t) {
			sawWord = true
			p.next()
		} else if isCTypeQualifier(t) {
			p.next()
		} else if t == "_Atomic" {
			hasAtomic = true
			p.next()
		} else {
			break
		}
	}
	if sawWord {
		return "", hasAtomic, true
	}
	if !p.eof() && p.peek().kind == cTokIdent && !isCStmtKeyword(p.peek().text) {
		name := p.next().text
		for isCTypeQualifier(p.peek().text) || p.peek().text == "_Atomic" {
			if p.next().text == "_Atomic" {
				hasAtomic = true
			}
		}
		return name, hasAtomic, true
	}
	return "", hasAtomic, false
}

func (p *inferParser) parseInferParamList() (paramNames map[string]bool, variadic, hasFPParam, hasAtomic bool) {
	paramNames = make(map[string]bool)
	inner := p.skipBalanced("(", ")")
	if len(inner) == 0 || (len(inner) == 1 && inner[0].text == "void") {
		return paramNames, false, false, false
	}
	start, dp, db := 0, 0, 0
	for i := 0; i <= len(inner); i++ {
		if i < len(inner) {
			switch inner[i].text {
			case "(":
				dp++
			case ")":
				dp = max(dp-1, 0)
			case "[":
				db++
			case "]":
				db = max(db-1, 0)
			case ",":
				if dp == 0 && db == 0 {
					goto emitSeg
				}
			}
			continue
		}
	emitSeg:
		seg := inner[start:i]
		start = i + 1
		if len(seg) == 0 {
			continue
		}
		if len(seg) == 1 && seg[0].text == "..." {
			variadic = true
			continue
		}
		pname, fp, atomic := inspectInferParam(seg, p.unit.funcPtrTypedefs)
		if pname != "" {
			paramNames[pname] = true
		}
		hasFPParam = hasFPParam || fp
		hasAtomic = hasAtomic || atomic
	}
	return paramNames, variadic, hasFPParam, hasAtomic
}

func inspectInferParam(seg []cTok, funcPtrTypedefs map[string]bool) (name string, isFP, hasAtomic bool) {
	firstParen := -1
	for idx, t := range seg {
		if t.text == "_Atomic" {
			hasAtomic = true
		} else if t.kind == cTokIdent && funcPtrTypedefs[t.text] {
			isFP = true
		} else if t.text == "(" && (idx == 0 || !isDeclAttrIntro(seg[idx-1].text)) {
			isFP = true
			if firstParen < 0 {
				firstParen = idx
			}
		}
	}
	if firstParen >= 0 {
		if closeIdx := findMatchingParen(seg, firstParen); closeIdx > firstParen {
			if id := extractDeclaratorIdentToks(seg[firstParen+1 : closeIdx]); id != "" {
				return id, true, hasAtomic
			}
		}
		if firstParen > 0 && seg[firstParen-1].kind == cTokIdent && !isCTypeKeywordOrQual(seg[firstParen-1].text) {
			return seg[firstParen-1].text, true, hasAtomic
		}
	}
	for idx := len(seg) - 1; idx >= 0; idx-- {
		if seg[idx].text == "]" {
			for depth := 1; idx > 0 && depth > 0; {
				if idx--; seg[idx].text == "]" {
					depth++
				} else if seg[idx].text == "[" {
					depth--
				}
			}
			continue
		}
		if seg[idx].kind == cTokIdent && !isCTypeKeywordOrQual(seg[idx].text) && !funcPtrTypedefs[seg[idx].text] {
			return seg[idx].text, isFP, hasAtomic
		}
		if seg[idx].text == "*" {
			break
		}
	}
	return "", isFP, hasAtomic
}

func findMatchingParen(toks []cTok, openIdx int) int {
	for i, depth := openIdx+1, 1; i < len(toks); i++ {
		if toks[i].text == "(" {
			depth++
		} else if toks[i].text == ")" {
			if depth--; depth == 0 {
				return i
			}
		}
	}
	return -1
}

func extractDeclaratorIdentToks(toks []cTok) string {
	for i := 0; i < len(toks); i++ {
		t := toks[i]
		if t.kind != cTokIdent {
			continue
		}
		if isDeclAttrIntro(t.text) && i+1 < len(toks) && toks[i+1].text == "(" {
			if end := findMatchingParen(toks, i+1); end > i {
				i = end
			}
			continue
		}
		if !isCTypeKeywordOrQual(t.text) {
			return t.text
		}
	}
	return ""
}

func (p *inferParser) skipToTopSync() {
	for !p.eof() {
		switch p.next().text {
		case ";":
			return
		case "{":
			p.pos--
			p.skipBalanced("{", "}")
			return
		}
	}
}

func isDeclAttrIntro(s string) bool {
	return s == "__attribute__" || s == "__attribute" || s == "__declspec"
}

func isCPrimTypeWord(s string) bool {
	switch s {
	case "void", "bool", "_Bool", "char", "short", "int", "long", "signed", "__signed", "__signed__",
		"unsigned", "__unsigned", "__unsigned__", "float", "double", "_Complex", "__complex", "__complex__":
		return true
	}
	return false
}

func isMSCallConvOrPtrMod(s string) bool {
	switch s {
	case "__cdecl", "_cdecl", "__stdcall", "_stdcall", "__fastcall", "_fastcall",
		"__vectorcall", "__thiscall", "__unaligned", "__ptr32", "__ptr64":
		return true
	}
	return false
}

func isCTypeKeywordOrQual(s string) bool {
	if isCPrimTypeWord(s) || isCTypeQualifier(s) || isMSCallConvOrPtrMod(s) {
		return true
	}
	switch s {
	case "struct", "union", "enum", "static", "extern", "typedef", "inline", "__inline", "__inline__", "__forceinline", "register", "auto", "_Atomic":
		return true
	}
	return false
}
