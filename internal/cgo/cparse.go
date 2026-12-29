package cgo

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// ParseCPreamble parses simple C declarations (#include, #define constants,
// typedef, struct, union, enum, extern variables, function prototypes, and
// function definitions) from a C preamble or preprocessed header snippet.
func ParseCPreamble(src string) *PreambleDecls {
	out := newPreambleDecls()
	out.RawPreamble = strings.TrimSpace(src)
	if out.RawPreamble == "" {
		return out
	}

	cleaned := stripCCommentsAndJoinLines(src)
	var declLines []string
	condDepth := 0
	for _, line := range strings.Split(cleaned, "\n") {
		if trimmed := strings.TrimSpace(line); strings.HasPrefix(trimmed, "#") {
			dir, _ := splitDirectiveHead(strings.TrimSpace(trimmed[1:]))
			switch dir {
			case "if", "ifdef", "ifndef":
				condDepth++
			case "endif":
				if condDepth > 0 {
					condDepth--
				}
			}
			parsePreprocessorLine(trimmed, condDepth, out)
		} else {
			declLines = append(declLines, line)
		}
	}
	p := &cDeclParser{toks: lexCTokens(strings.Join(declLines, "\n")), out: out}
	p.parseAll()
	return out
}

func stripCCommentsAndJoinLines(src string) string {
	src = strings.ReplaceAll(strings.ReplaceAll(src, "\\\r\n", ""), "\\\n", "")
	var b strings.Builder
	b.Grow(len(src))
	var quote byte
	for i := 0; i < len(src); {
		ch := src[i]
		if quote != 0 {
			b.WriteByte(ch)
			if ch == '\\' && i+1 < len(src) {
				i++
				b.WriteByte(src[i])
			} else if ch == quote {
				quote = 0
			}
			i++
			continue
		}
		if ch == '"' || ch == '\'' {
			quote = ch
			b.WriteByte(ch)
			i++
			continue
		}
		if ch == '/' && i+1 < len(src) && src[i+1] == '/' {
			for i < len(src) && src[i] != '\n' {
				i++
			}
			continue
		}
		if ch == '/' && i+1 < len(src) && src[i+1] == '*' {
			for i += 2; i+1 < len(src) && !(src[i] == '*' && src[i+1] == '/'); i++ {
				if src[i] == '\n' {
					b.WriteByte('\n')
				}
			}
			if i+1 < len(src) {
				i += 2
			}
			b.WriteByte(' ')
			continue
		}
		b.WriteByte(ch)
		i++
	}
	return b.String()
}

func parsePreprocessorLine(line string, condDepth int, out *PreambleDecls) {
	dir, tail := splitDirectiveHead(strings.TrimSpace(line[1:]))
	if dir == "include" {
		if condDepth == 0 && tail != "" && !slices.Contains(out.Includes, tail) {
			out.Includes = append(out.Includes, tail)
		}
		return
	}
	if dir == "define" {
		body := tail
		i := 0
		for i < len(body) && isCIdentPart(body[i]) {
			i++
		}
		if i == 0 || (i < len(body) && body[i] == '(') {
			return
		}
		name := body[:i]
		val := strings.TrimSpace(body[i:])
		if val == "" {
			return
		}
		if goExpr, ok := parseSimpleCConstExpr(val); ok {
			out.Consts[name] = &CConstDecl{Name: name, GoExpr: goExpr}
			return
		}
		if n, ok := evalCConstInt(lexCTokens(val), out.Consts); ok {
			out.Consts[name] = &CConstDecl{Name: name, GoExpr: strconv.FormatInt(n, 10)}
			return
		}
		out.ObjectMacros[name] = val
	}
}

func parseSimpleCConstExpr(val string) (string, bool) {
	s := strings.TrimSpace(val)
	for strings.HasPrefix(s, "(") && strings.HasSuffix(s, ")") && balancedParens(s[1:len(s)-1]) {
		s = strings.TrimSpace(s[1 : len(s)-1])
	}
	if s == "" {
		return "", false
	}
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		_, err := strconv.Unquote(s)
		return s, err == nil
	}
	if len(s) >= 3 && s[0] == '\'' && s[len(s)-1] == '\'' {
		return s, true
	}
	sign, num := "", s
	if num[0] == '+' || num[0] == '-' {
		sign, num = num[:1], strings.TrimSpace(num[1:])
	}
	if trimmed := strings.TrimRight(num, "uUlL"); trimmed != "" {
		if _, err := strconv.ParseUint(trimmed, 0, 64); err == nil {
			return sign + trimmed, true
		}
	}
	if trimmed := strings.TrimRight(num, "fFlL"); trimmed != "" && strings.ContainsAny(trimmed, ".eE") {
		if _, err := strconv.ParseFloat(trimmed, 64); err == nil {
			return sign + trimmed, true
		}
	}
	if left, right, ok := strings.Cut(s, "<<"); ok {
		if l, lok := parseSimpleCConstExpr(left); lok {
			if r, rok := parseSimpleCConstExpr(right); rok {
				return fmt.Sprintf("(%s << %s)", l, r), true
			}
		}
	}
	return "", false
}

func balancedParens(s string) bool {
	depth := 0
	for i := range len(s) {
		if s[i] == '(' {
			depth++
		} else if s[i] == ')' {
			if depth--; depth < 0 {
				return false
			}
		}
	}
	return depth == 0
}

func lexCTokens(src string) []string {
	var toks []string
	for i := 0; i < len(src); {
		ch := src[i]
		if strings.IndexByte(" \t\r\n", ch) >= 0 {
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
			toks = append(toks, src[start:i])
			continue
		}
		if ch == '.' && i+2 < len(src) && src[i+1] == '.' && src[i+2] == '.' {
			toks = append(toks, "...")
			i += 3
			continue
		}
		if isCIdentStart(ch) || (ch >= '0' && ch <= '9') {
			start := i
			for i++; i < len(src) && (isCIdentPart(src[i]) || (ch >= '0' && ch <= '9' && src[i] == '.')); i++ {
			}
			toks = append(toks, src[start:i])
			continue
		}
		toks = append(toks, string(ch))
		i++
	}
	return toks
}

func isCIdentStart(c byte) bool { return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_' }
func isCIdentPart(c byte) bool  { return isCIdentStart(c) || (c >= '0' && c <= '9') }

type cDeclParser struct {
	toks []string
	pos  int
	out  *PreambleDecls
}

func (p *cDeclParser) eof() bool { return p.pos >= len(p.toks) }
func (p *cDeclParser) peek() string {
	if p.eof() {
		return ""
	}
	return p.toks[p.pos]
}
func (p *cDeclParser) next() string {
	if p.eof() {
		return ""
	}
	t := p.toks[p.pos]
	p.pos++
	return t
}

func (p *cDeclParser) skipBalanced(open, close string) {
	if p.peek() != open {
		return
	}
	p.next()
	for depth := 1; !p.eof() && depth > 0; {
		switch p.next() {
		case open:
			depth++
		case close:
			depth--
		}
	}
}

func (p *cDeclParser) skipAttributes() {
	for !p.eof() {
		switch p.peek() {
		case "__attribute__", "__attribute", "__declspec", "__asm__", "__asm", "asm":
			p.next()
			p.skipBalanced("(", ")")
		default:
			return
		}
	}
}

func (p *cDeclParser) parseAll() {
	for !p.eof() {
		if p.peek() == ";" {
			p.next()
			continue
		}
		start := p.pos
		p.parseTopDecl()
		if p.pos == start {
			p.next()
		}
	}
}

func (p *cDeclParser) parseTopDecl() {
	p.skipAttributes()
	var isTypedef, isExtern, isStatic bool
	for !p.eof() {
		switch p.peek() {
		case "typedef":
			isTypedef = true
			p.next()
		case "extern":
			isExtern = true
			p.next()
			if strings.HasPrefix(p.peek(), "\"") {
				p.next()
				if p.peek() == "{" {
					p.next()
					for !p.eof() && p.peek() != "}" {
						before := p.pos
						p.parseTopDecl()
						if p.pos == before {
							p.next()
						}
					}
					if p.peek() == "}" {
						p.next()
					}
					return
				}
			}
		case "static":
			isStatic = true
			p.next()
		case "inline", "__inline", "__inline__", "register", "auto", "__extension__":
			p.next()
		case "__attribute__", "__attribute", "__declspec":
			p.skipAttributes()
		default:
			goto doneSpec
		}
	}
doneSpec:
	base, ok := p.parseBaseType()
	if !ok {
		p.skipToSync()
		return
	}
	if p.peek() == ";" {
		p.next()
		return
	}

	for !p.eof() {
		ct := base
		for p.peek() == "*" || isCTypeQualifier(p.peek()) {
			if p.next() == "*" {
				ct.Pointer++
			}
		}
		p.skipAttributes()
		if p.peek() == "(" {
			if matched, cont := p.handleTopFuncPtrDecl(isTypedef, isExtern); matched {
				if cont {
					continue
				}
				return
			}
			p.skipBalanced("(", ")")
			p.skipBalanced("(", ")")
			p.skipToSync()
			return
		}
		if p.eof() || !isCIdentStart(p.peek()[0]) {
			p.skipToSync()
			return
		}
		name := p.next()
		if p.peek() == "[" {
			ct.ArrayDims, ct.UnresolvedArrayExpr = p.parseArrayDims(name, false)
		}
		if p.peek() == "(" {
			params, variadic := p.parseParamList()
			p.skipAttributes()
			hasBody := false
			if p.peek() == "{" {
				hasBody = true
				p.skipBalanced("{", "}")
				p.out.HasNonTrivialCode = true
			} else if p.peek() == ";" {
				p.next()
			}
			if !isTypedef {
				if prev, ok := p.out.Funcs[name]; !ok || !prev.HasBody || hasBody {
					p.out.Funcs[name] = &CFuncDecl{
						Name: name, Return: ct, Params: params, Variadic: variadic,
						IsStatic: isStatic, HasBody: hasBody, IsVoid: ct.Base == "void" && ct.Pointer == 0,
					}
				}
			} else if !hasBody {
				p.out.Typedefs[name] = CType{IsFuncPtr: true}
			}
			return
		}

		if isTypedef {
			p.out.Typedefs[name] = ct
		} else {
			if p.peek() == "=" {
				p.out.HasNonTrivialCode = true
				for !p.eof() && p.peek() != "," && p.peek() != ";" {
					if p.peek() == "{" {
						p.skipBalanced("{", "}")
					} else {
						p.next()
					}
				}
			}
			if !isExtern {
				p.out.HasNonTrivialCode = true
			}
			p.out.Vars[name] = &CVarDecl{Name: name, Type: ct, IsExtern: isExtern}
		}
		if p.peek() == "," {
			p.next()
			continue
		}
		if p.peek() == ";" {
			p.next()
		}
		return
	}
}

func isCConstQualifier(tok string) bool {
	return tok == "const" || tok == "__const" || tok == "__const__"
}

func isCTypeQualifier(tok string) bool {
	switch tok {
	case "const", "__const", "__const__",
		"volatile", "__volatile", "__volatile__",
		"restrict", "__restrict", "__restrict__":
		return true
	}
	return false
}

func (p *cDeclParser) parseBaseType() (CType, bool) {
	var ct CType
	for !p.eof() {
		tok := p.peek()
		if isCConstQualifier(tok) {
			ct.IsConst = true
			p.next()
		} else if isCTypeQualifier(tok) || tok == "inline" || tok == "__inline" || tok == "__inline__" {
			p.next()
		} else {
			break
		}
	}
	if p.eof() {
		return ct, false
	}
	switch p.peek() {
	case "struct", "union":
		isUnion := p.next() == "union"
		tag := ""
		if !p.eof() && isCIdentStart(p.peek()[0]) {
			tag = p.next()
		}
		if p.peek() == "{" {
			fields := p.parseStructFields()
			if tag == "" {
				tag = fmt.Sprintf("anon_%d", p.pos)
			}
			decl := &CStructDecl{Name: tag, IsUnion: isUnion, Fields: fields}
			if isUnion {
				p.out.Unions[tag] = decl
			} else {
				p.out.Structs[tag] = decl
			}
		}
		ct.IsStruct, ct.IsUnion, ct.Tag, ct.Base = !isUnion, isUnion, tag, tag
		return ct, true
	case "enum":
		p.next()
		tag := ""
		if !p.eof() && isCIdentStart(p.peek()[0]) {
			tag = p.next()
		}
		if p.peek() == "{" {
			ed := p.parseEnumBody(tag)
			if tag != "" {
				p.out.Enums[tag] = ed
			}
		}
		ct.IsEnum, ct.Tag, ct.Base = true, tag, tag
		return ct, true
	}

	var words []string
	for !p.eof() {
		tok := p.peek()
		switch tok {
		case "void", "bool", "_Bool", "char", "short", "int", "long", "signed", "unsigned", "float", "double", "_Complex",
			"__int8", "__int16", "__int32", "__int64":
			if tok == "unsigned" {
				ct.IsUnsigned = true
			}
			words = append(words, p.next())
		case "__signed", "__signed__":
			p.next()
			words = append(words, "signed")
		case "__unsigned", "__unsigned__":
			ct.IsUnsigned = true
			p.next()
			words = append(words, "unsigned")
		case "__complex", "__complex__":
			p.next()
			words = append(words, "_Complex")
		default:
			if isCConstQualifier(tok) {
				ct.IsConst = true
				p.next()
			} else if isCTypeQualifier(tok) {
				p.next()
			} else {
				goto doneWords
			}
		}
	}
doneWords:
	if len(words) > 0 {
		ct.Base = strings.Join(words, " ")
		return ct, true
	}
	tok := p.peek()
	if !p.eof() && isCIdentStart(tok[0]) && !isCStmtKeyword(tok) {
		ct.Base = p.next()
		for isCTypeQualifier(p.peek()) {
			if isCConstQualifier(p.next()) {
				ct.IsConst = true
			}
		}
		return ct, true
	}
	return ct, false
}

func isCStmtKeyword(tok string) bool {
	switch tok {
	case "return", "if", "else", "for", "while", "do", "switch", "case", "default", "break", "continue", "goto":
		return true
	}
	return false
}

func (p *cDeclParser) parseStructFields() []CField {
	p.next() // '{'
	var fields []CField
	for !p.eof() && p.peek() != "}" {
		if p.peek() == ";" {
			p.next()
			continue
		}
		before := p.pos
		base, ok := p.parseBaseType()
		if !ok {
			for !p.eof() && p.peek() != ";" && p.peek() != "}" {
				p.next()
			}
			if p.peek() == ";" {
				p.next()
			}
			continue
		}
		for !p.eof() && p.peek() != ";" && p.peek() != "}" {
			ft := base
			for p.peek() == "*" || isCTypeQualifier(p.peek()) {
				if p.next() == "*" {
					ft.Pointer++
				}
			}
			if p.peek() == "(" {
				if fname, fp, ok := p.parseFuncPtrDeclarator(false, false); ok {
					fields = append(fields, CField{Name: fname, Type: fp})
				} else {
					p.skipBalanced("(", ")")
					p.skipBalanced("(", ")")
				}
			} else if !p.eof() && isCIdentStart(p.peek()[0]) {
				fname := p.next()
				if p.peek() == "[" {
					ft.ArrayDims, ft.UnresolvedArrayExpr = p.parseArrayDims(fname, false)
				}
				if p.peek() == ":" {
					p.next()
					p.next()
				}
				fields = append(fields, CField{Name: fname, Type: ft})
			}
			if p.peek() != "," {
				break
			}
			p.next()
		}
		if p.peek() == ";" {
			p.next()
		}
		if p.pos == before {
			p.next()
		}
	}
	if p.peek() == "}" {
		p.next()
	}
	return fields
}

func (p *cDeclParser) parseEnumBody(tag string) *CEnumDecl {
	ed := &CEnumDecl{Name: tag, Values: make(map[string]int64)}
	p.next() // '{'
	var nextVal int64
	for !p.eof() && p.peek() != "}" {
		if p.peek() == "," || !isCIdentStart(p.peek()[0]) {
			p.next()
			continue
		}
		name := p.next()
		val := nextVal
		if p.peek() == "=" {
			p.next()
			var parts []string
			for !p.eof() && p.peek() != "," && p.peek() != "}" {
				parts = append(parts, p.next())
			}
			if n, ok := evalCConstInt(parts, p.out.Consts); ok {
				val = n
			}
		}
		ed.Values[name] = val
		ed.Order = append(ed.Order, name)
		p.out.Consts[name] = &CConstDecl{Name: name, GoExpr: strconv.FormatInt(val, 10), IsEnum: true}
		nextVal = val + 1
	}
	if p.peek() == "}" {
		p.next()
	}
	return ed
}

func (p *cDeclParser) parseArrayDims(declName string, isParam bool) ([]int64, string) {
	var dims []int64
	var unresolved string
	for p.peek() == "[" {
		p.next() // '['
		var exprToks []string
		depth := 1
		for !p.eof() && depth > 0 {
			tok := p.next()
			if tok == "[" {
				depth++
				exprToks = append(exprToks, tok)
			} else if tok == "]" {
				depth--
				if depth > 0 {
					exprToks = append(exprToks, tok)
				}
			} else {
				exprToks = append(exprToks, tok)
			}
		}
		if isParam {
			dims = append(dims, 0)
			continue
		}
		if len(exprToks) == 0 {
			// C99 flexible array member `T data[]`.
			dims = append(dims, 0)
			continue
		}
		if v, ok := evalCConstInt(exprToks, p.out.Consts); ok && v > 0 {
			dims = append(dims, v)
		} else {
			exprStr := strings.Join(exprToks, " ")
			if unresolved == "" {
				unresolved = exprStr
			}
			p.out.Errors = append(p.out.Errors, fmt.Sprintf("unresolved or non-positive C array length [%s] on %s", exprStr, declName))
		}
	}
	return dims, unresolved
}

func (p *cDeclParser) parseParamList() ([]CParam, bool) {
	p.next() // '('
	var params []CParam
	variadic := false
	for !p.eof() && p.peek() != ")" {
		if p.peek() == "..." {
			variadic = true
			p.next()
			if p.peek() == "," {
				p.next()
			}
			continue
		}
		before := p.pos
		pt, ok := p.parseBaseType()
		if !ok {
			for !p.eof() && p.peek() != "," && p.peek() != ")" {
				p.next()
			}
			if p.peek() == "," {
				p.next()
			}
			continue
		}
		for p.peek() == "*" || isCTypeQualifier(p.peek()) {
			if p.next() == "*" {
				pt.Pointer++
			}
		}
		pname := ""
		if p.peek() == "(" {
			pname, pt = p.parseParamFuncPtr()
		} else if !p.eof() && p.peek() != "," && p.peek() != ")" && isCIdentStart(p.peek()[0]) {
			pname = p.next()
		}
		if p.peek() == "[" {
			p.parseArrayDims(pname, true)
			pt.Pointer++
		}
		if len(params) == 0 && pt.Base == "void" && pt.Pointer == 0 && pname == "" && p.peek() == ")" {
			break
		}
		params = append(params, CParam{Name: pname, Type: pt})
		if p.peek() == "," {
			p.next()
		}
		if p.pos == before {
			p.next()
		}
	}
	if p.peek() == ")" {
		p.next()
	}
	return params, variadic
}

func (p *cDeclParser) skipToSync() {
	for !p.eof() {
		switch p.next() {
		case ";":
			return
		case "{":
			p.pos--
			p.skipBalanced("{", "}")
			return
		}
	}
}
