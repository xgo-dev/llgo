package plan9asm

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/xgo-dev/llgo/diag"
)

const builtinTextflagH = `
#define NOPROF 1
#define DUPOK 2
#define NOSPLIT 4
#define RODATA 8
#define NOPTR 16
#define WRAPPER 32
#define NEEDCTXT 64
#define TLSBSS 256
#define NOFRAME 512
#define REFLECTMETHOD 1024
#define TOPFRAME 2048
#define ABIWRAPPER 4096
`

const builtinFuncdataH = `
#define PCDATA_UnsafePoint 0
#define PCDATA_StackMapIndex 1
#define PCDATA_InlTreeIndex 2
#define PCDATA_ArgLiveIndex 3
#define PCDATA_PanicBounds 4
#define FUNCDATA_ArgsPointerMaps 0
#define FUNCDATA_LocalsPointerMaps 1
#define FUNCDATA_StackObjects 2
#define FUNCDATA_InlTree 3
#define FUNCDATA_OpenCodedDeferInfo 4
#define FUNCDATA_ArgInfo 5
#define FUNCDATA_ArgLiveInfo 6
#define FUNCDATA_WrapInfo 7
#define GO_ARGS FUNCDATA $FUNCDATA_ArgsPointerMaps, go_args_stackmap(SB)
#define GO_RESULTS_INITIALIZED PCDATA $PCDATA_StackMapIndex, $1
#define NO_LOCAL_POINTERS FUNCDATA $FUNCDATA_LocalsPointerMaps, no_pointers_stackmap(SB)
#define ArgsSizeUnknown -0x80000000
`

const (
	maxMacroDepth        = 32
	maxMacroExpansions   = 10000
	maxExpandedBytes     = 1 << 20
	maxFileExpandedBytes = 8 << 20
)

type macroBudget struct {
	expansions int
	bytes      int
	exceeded   bool
	reason     string
}

func (b *macroBudget) fail(reason string) {
	if b != nil && !b.exceeded {
		b.exceeded = true
		b.reason = reason
	}
}

type macroDef struct {
	funcLike bool
	params   []string
	body     string
}

type ppLine struct {
	file string
	line int
	text string
}

type ifFrame struct {
	file         string
	line         int
	parentActive bool
	branchTaken  bool
	thisActive   bool
	seenElse     bool
}

// Parse preprocesses and parses one or more Plan 9 assembly source files.
func Parse(cfg Config, files []SourceFile) (*Unit, error) {
	var bag diag.Bag
	unit := &Unit{Files: make([]string, len(files))}
	baseMacros := initialMacros(cfg)
	headers := initialHeaders(cfg)

	for fi, sf := range files {
		name := sf.Name
		if name == "" {
			name = fmt.Sprintf("<asm-%d>.s", fi)
		}
		unit.Files[fi] = name

		macros := make(map[string]macroDef, len(baseMacros)+16)
		for k, v := range baseMacros {
			macros[k] = v
		}
		lines := preprocessFile(name, sf.Data, macros, headers, nil, &bag)
		parsePreprocessedFile(fi, cfg.PkgPath, lines, unit, &bag)
	}
	if bag.HasErrors() {
		return nil, newDiagError(&bag)
	}
	return unit, nil
}

func initialMacros(cfg Config) map[string]macroDef {
	m := make(map[string]macroDef, 8+len(cfg.Defines))
	if cfg.Target != nil {
		if cfg.Target.GOOS != "" {
			m["GOOS_"+cfg.Target.GOOS] = macroDef{body: "1"}
		}
		if cfg.Target.GOARCH != "" {
			m["GOARCH_"+cfg.Target.GOARCH] = macroDef{body: "1"}
			switch cfg.Target.GOARCH {
			case "amd64":
				m["GOAMD64_v1"] = macroDef{body: "1"}
			case "arm64":
				m["GOARM64_v80"] = macroDef{body: "1"}
			}
		}
	}
	for k, v := range cfg.Defines {
		m[k] = macroDef{body: v}
	}
	return m
}

func initialHeaders(cfg Config) map[string]string {
	h := map[string]string{
		"textflag.h": builtinTextflagH,
		"funcdata.h": builtinFuncdataH,
		"go_asm.h":   "",
	}
	for k, v := range cfg.Headers {
		h[k] = v
	}
	return h
}

func stripComments(filename string, src []byte, bag *diag.Bag) string {
	s := strings.ReplaceAll(string(src), "\r\n", "\n")
	var out strings.Builder
	out.Grow(len(s))

	line := 1
	inStr := byte(0)
	for i := 0; i < len(s); {
		ch := s[i]
		if inStr != 0 {
			out.WriteByte(ch)
			if ch == '\\' && i+1 < len(s) {
				i++
				if s[i] == '\n' {
					line++
				}
				out.WriteByte(s[i])
				i++
				continue
			}
			if ch == inStr || ch == '\n' {
				if ch == '\n' {
					line++
				}
				inStr = 0
			}
			i++
			continue
		}
		if ch == '"' || ch == '\'' {
			inStr = ch
			out.WriteByte(ch)
			i++
			continue
		}
		if ch == '/' && i+1 < len(s) {
			if s[i+1] == '/' {
				for i += 2; i < len(s) && s[i] != '\n'; i++ {
				}
				continue
			}
			if s[i+1] == '*' {
				startLine := line
				closed := false
				for i += 2; i < len(s); i++ {
					if s[i] == '*' && i+1 < len(s) && s[i+1] == '/' {
						i += 2
						closed = true
						break
					}
					if s[i] == '\n' {
						out.WriteByte('\n')
						line++
					}
				}
				if !closed {
					addErr(bag, "PLAN9010", diag.Span{File: filename, Line: startLine}, "unclosed block comment")
				} else {
					out.WriteByte(' ')
				}
				continue
			}
		}
		if ch == '\n' {
			line++
		}
		out.WriteByte(ch)
		i++
	}
	return out.String()
}

func preprocessFile(
	filename string,
	data []byte,
	macros map[string]macroDef,
	headers map[string]string,
	includeStack []string,
	bag *diag.Bag,
) []ppLine {
	rawLines := strings.Split(stripComments(filename, data, bag), "\n")
	var out []ppLine
	var stack []ifFrame
	fileBytes := 0
	isActive := func() bool { return len(stack) == 0 || stack[len(stack)-1].thisActive }

	for i := 0; i < len(rawLines); {
		startLine := i + 1
		line := rawLines[i]
		trimmed := strings.TrimSpace(line)

		if strings.HasPrefix(trimmed, "#") {
			isDef := isDefineDirective(trimmed)
			var buf strings.Builder
			first, cont := trimCont(trimmed)
			buf.WriteString(first)
			hasBody := isDef && defineHasBodyPrefix(first)
			for i++; cont && i < len(rawLines); i++ {
				next, nextCont := trimCont(rawLines[i])
				cont = nextCont
				nextTrim := strings.TrimSpace(next)
				if nextTrim == "" {
					continue
				}
				if isDef && hasBody && !endsWithExprCont(buf.String()) {
					buf.WriteByte('\n')
				} else {
					buf.WriteByte(' ')
				}
				buf.WriteString(nextTrim)
				hasBody = true
			}
			out = append(out, handleDirective(filename, startLine, buf.String(), macros, headers, includeStack, &stack, isActive(), bag)...)
			continue
		}

		var buf strings.Builder
		cur, cont := trimCont(line)
		buf.WriteString(cur)
		for i++; cont && i < len(rawLines); i++ {
			next, nextCont := trimCont(rawLines[i])
			cont = nextCont
			buf.WriteByte(' ')
			buf.WriteString(strings.TrimSpace(next))
		}
		if !isActive() {
			continue
		}
		joined := strings.TrimSpace(buf.String())
		if joined == "" {
			continue
		}
		budget := &macroBudget{}
		expanded := expandMacros(joined, macros, 0, nil, budget)
		if budget.exceeded {
			addErr(bag, "PLAN9019", diag.Span{File: filename, Line: startLine}, "%s", budget.reason)
			continue
		}
		fileBytes += len(expanded)
		if fileBytes > maxFileExpandedBytes {
			addErr(bag, "PLAN9019", diag.Span{File: filename, Line: startLine}, "file macro expansion size limit (%d bytes) exceeded", maxFileExpandedBytes)
			break
		}
		for _, sub := range strings.Split(expanded, "\n") {
			if sub = strings.TrimSpace(sub); sub != "" {
				out = append(out, ppLine{file: filename, line: startLine, text: sub})
			}
		}
	}

	for _, fr := range stack {
		addErr(bag, "PLAN9014", diag.Span{File: fr.file, Line: fr.line}, "unclosed conditional directive (#if/#ifdef/#ifndef)")
	}
	return out
}

func trimCont(s string) (string, bool) {
	t := strings.TrimRight(s, " \t")
	if strings.HasSuffix(t, "\\") {
		return strings.TrimRight(t[:len(t)-1], " \t"), true
	}
	return s, false
}

func isDefineDirective(trimmed string) bool {
	rest := strings.TrimSpace(strings.TrimPrefix(trimmed, "#"))
	return rest == "define" || strings.HasPrefix(rest, "define ") || strings.HasPrefix(rest, "define\t")
}

func defineHasBodyPrefix(first string) bool {
	rest := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(strings.TrimPrefix(first, "#")), "define"))
	idx := 0
	for idx < len(rest) && isMacroIdentByte(rest[idx]) {
		idx++
	}
	if idx < len(rest) && rest[idx] == '(' {
		if end := strings.IndexByte(rest[idx:], ')'); end >= 0 {
			idx += end + 1
		}
	}
	return strings.TrimSpace(rest[idx:]) != ""
}

func endsWithExprCont(s string) bool {
	s = strings.TrimRight(s, " \t")
	if s == "" {
		return true
	}
	return strings.ContainsRune(",(+-|&^*/;\n", rune(s[len(s)-1]))
}

func handleDirective(
	filename string,
	line int,
	text string,
	macros map[string]macroDef,
	headers map[string]string,
	includeStack []string,
	stack *[]ifFrame,
	active bool,
	bag *diag.Bag,
) []ppLine {
	span := diag.Span{File: filename, Line: line}
	dir, arg := splitWord(strings.TrimPrefix(text, "#"))
	if dir == "" {
		return nil
	}

	switch dir {
	case "ifdef", "ifndef":
		name, _ := splitWord(arg)
		if name == "" {
			addErr(bag, "PLAN9011", span, "#%s requires a macro identifier", dir)
			*stack = append(*stack, ifFrame{file: filename, line: line, parentActive: active})
			return nil
		}
		_, defined := macros[name]
		cond := defined
		if dir == "ifndef" {
			cond = !defined
		}
		take := active && cond
		*stack = append(*stack, ifFrame{file: filename, line: line, parentActive: active, branchTaken: take, thisActive: take})
		return nil
	case "if":
		cond := false
		if active {
			if v, err := evalPPExpr(arg, macros); err != nil {
				addErr(bag, "PLAN9011", span, "invalid #if expression %q: %v", arg, err)
			} else {
				cond = v != 0
			}
		}
		take := active && cond
		*stack = append(*stack, ifFrame{file: filename, line: line, parentActive: active, branchTaken: take, thisActive: take})
		return nil
	case "elif":
		if len(*stack) == 0 {
			addErr(bag, "PLAN9013", span, "unexpected #elif without matching #if")
			return nil
		}
		top := &(*stack)[len(*stack)-1]
		if top.seenElse {
			addErr(bag, "PLAN9012", span, "#elif after #else")
			return nil
		}
		if !top.parentActive || top.branchTaken {
			top.thisActive = false
			return nil
		}
		v, err := evalPPExpr(arg, macros)
		if err != nil {
			addErr(bag, "PLAN9011", span, "invalid #elif expression %q: %v", arg, err)
			top.thisActive = false
			return nil
		}
		top.thisActive = v != 0
		if top.thisActive {
			top.branchTaken = true
		}
		return nil
	case "else":
		if len(*stack) == 0 {
			addErr(bag, "PLAN9013", span, "unexpected #else without matching #if/#ifdef")
			return nil
		}
		top := &(*stack)[len(*stack)-1]
		if top.seenElse {
			addErr(bag, "PLAN9012", span, "duplicate #else in conditional")
			return nil
		}
		top.seenElse = true
		top.thisActive = top.parentActive && !top.branchTaken
		if top.thisActive {
			top.branchTaken = true
		}
		return nil
	case "endif":
		if len(*stack) == 0 {
			addErr(bag, "PLAN9013", span, "unexpected #endif without matching #if/#ifdef")
			return nil
		}
		*stack = (*stack)[:len(*stack)-1]
		return nil
	}

	if !active {
		return nil
	}
	switch dir {
	case "define":
		parseDefine(span, arg, macros, bag)
	case "undef":
		if name, _ := splitWord(arg); name == "" {
			addErr(bag, "PLAN9017", span, "#undef requires a macro identifier")
		} else {
			delete(macros, name)
		}
	case "include":
		incName, ok := parseIncludePath(arg)
		if !ok {
			addErr(bag, "PLAN9015", span, "malformed #include directive %q", arg)
			return nil
		}
		content, found := headers[incName]
		if !found {
			addErr(bag, "PLAN9015", span, "unknown #include header %q", incName)
			return nil
		}
		for _, prev := range includeStack {
			if prev == incName {
				addErr(bag, "PLAN9016", span, "cyclic #include of %q", incName)
				return nil
			}
		}
		return preprocessFile(incName, []byte(content), macros, headers, append(append([]string(nil), includeStack...), incName), bag)
	default:
		addErr(bag, "PLAN9018", span, "unknown preprocessor directive #%s", dir)
	}
	return nil
}

func parseIncludePath(arg string) (string, bool) {
	arg = strings.TrimSpace(arg)
	if len(arg) >= 3 && ((arg[0] == '"' && arg[len(arg)-1] == '"') || (arg[0] == '<' && arg[len(arg)-1] == '>')) {
		return arg[1 : len(arg)-1], true
	}
	return "", false
}

func parseDefine(span diag.Span, arg string, macros map[string]macroDef, bag *diag.Bag) {
	arg = strings.TrimLeft(arg, " \t")
	i := 0
	for i < len(arg) && isMacroIdentByte(arg[i]) {
		i++
	}
	if i == 0 {
		addErr(bag, "PLAN9017", span, "invalid #define macro name in %q", arg)
		return
	}
	name, rest := arg[:i], arg[i:]
	if strings.HasPrefix(rest, "(") {
		closeIdx := strings.IndexByte(rest, ')')
		if closeIdx < 0 {
			addErr(bag, "PLAN9017", span, "unclosed parameter list in #define %s", name)
			return
		}
		var params []string
		if pStr := strings.TrimSpace(rest[1:closeIdx]); pStr != "" {
			for _, p := range strings.Split(pStr, ",") {
				if p = strings.TrimSpace(p); p == "" {
					addErr(bag, "PLAN9017", span, "empty parameter in #define %s", name)
					return
				}
				params = append(params, p)
			}
		}
		macros[name] = macroDef{funcLike: true, params: params, body: strings.TrimSpace(rest[closeIdx+1:])}
		return
	}
	macros[name] = macroDef{body: strings.TrimSpace(rest)}
}

func expandMacros(s string, macros map[string]macroDef, depth int, active map[string]bool, budget *macroBudget) string {
	if len(macros) == 0 {
		return s
	}
	if budget != nil && budget.exceeded {
		return ""
	}
	if depth > maxMacroDepth {
		budget.fail(fmt.Sprintf("macro expansion depth limit (%d) exceeded", maxMacroDepth))
		return ""
	}
	var out strings.Builder
	out.Grow(len(s))
	for i := 0; i < len(s); {
		if budget != nil && budget.exceeded {
			return ""
		}
		if s[i] == '"' || s[i] == '\'' {
			end, _ := scanQuoted(s, i)
			out.WriteString(s[i:end])
			i = end
			continue
		}
		if isMacroIdentStart(s[i]) {
			start := i
			for i < len(s) && isMacroIdentByte(s[i]) {
				i++
			}
			ident := s[start:i]
			def, ok := macros[ident]
			if !ok || (active != nil && active[ident]) {
				out.WriteString(ident)
				continue
			}
			if def.funcLike {
				j := i
				for j < len(s) && (s[j] == ' ' || s[j] == '\t') {
					j++
				}
				if j >= len(s) || s[j] != '(' {
					out.WriteString(ident)
					continue
				}
				args, endIdx, parsed := scanMacroArgs(s, j)
				if !parsed || len(args) != len(def.params) {
					out.WriteString(ident)
					continue
				}
				if budget != nil {
					budget.expansions++
					if budget.expansions > maxMacroExpansions {
						budget.fail(fmt.Sprintf("macro expansion count limit (%d) exceeded", maxMacroExpansions))
						return ""
					}
				}
				i = endIdx
				expArgs := make([]string, len(args))
				for ai, a := range args {
					expArgs[ai] = expandMacros(strings.TrimSpace(a), macros, depth+1, active, budget)
					if budget != nil && budget.exceeded {
						return ""
					}
				}
				sub := substituteParams(def.body, def.params, expArgs, budget)
				if budget != nil && budget.exceeded {
					return ""
				}
				rep := expandMacros(sub, macros, depth+1, copyActive(active, ident), budget)
				if budget != nil && budget.exceeded {
					return ""
				}
				out.WriteString(rep)
				if budget != nil && (out.Len() > maxExpandedBytes || budget.bytes+out.Len() > maxExpandedBytes) {
					budget.fail(fmt.Sprintf("macro expansion size limit (%d bytes) exceeded", maxExpandedBytes))
					return ""
				}
				continue
			}
			if budget != nil {
				budget.expansions++
				if budget.expansions > maxMacroExpansions {
					budget.fail(fmt.Sprintf("macro expansion count limit (%d) exceeded", maxMacroExpansions))
					return ""
				}
			}
			rep := expandMacros(def.body, macros, depth+1, copyActive(active, ident), budget)
			if budget != nil && budget.exceeded {
				return ""
			}
			out.WriteString(rep)
			if budget != nil && (out.Len() > maxExpandedBytes || budget.bytes+out.Len() > maxExpandedBytes) {
				budget.fail(fmt.Sprintf("macro expansion size limit (%d bytes) exceeded", maxExpandedBytes))
				return ""
			}
			continue
		}
		out.WriteByte(s[i])
		i++
	}
	res := out.String()
	if budget != nil {
		budget.bytes += len(res)
		if budget.bytes > maxExpandedBytes {
			budget.fail(fmt.Sprintf("macro expansion size limit (%d bytes) exceeded", maxExpandedBytes))
			return ""
		}
	}
	return res
}

func copyActive(prev map[string]bool, add string) map[string]bool {
	next := make(map[string]bool, len(prev)+1)
	for k, v := range prev {
		next[k] = v
	}
	next[add] = true
	return next
}

func scanMacroArgs(s string, openParen int) ([]string, int, bool) {
	depth, curStart := 0, openParen+1
	var args []string
	for i := openParen; i < len(s); {
		if s[i] == '"' || s[i] == '\'' {
			i, _ = scanQuoted(s, i)
			continue
		}
		switch s[i] {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				seg := s[curStart:i]
				if len(args) > 0 || strings.TrimSpace(seg) != "" {
					args = append(args, seg)
				}
				return args, i + 1, true
			}
		case ',':
			if depth == 1 {
				args = append(args, s[curStart:i])
				curStart = i + 1
			}
		}
		i++
	}
	return nil, 0, false
}

func substituteParams(body string, params, args []string, budget *macroBudget) string {
	pmap := make(map[string]string, len(params))
	for i, p := range params {
		pmap[p] = args[i]
	}
	var out strings.Builder
	out.Grow(len(body))
	for i := 0; i < len(body); {
		if body[i] == '"' || body[i] == '\'' {
			end, _ := scanQuoted(body, i)
			out.WriteString(body[i:end])
			i = end
			continue
		}
		if isMacroIdentStart(body[i]) {
			start := i
			for i < len(body) && isMacroIdentByte(body[i]) {
				i++
			}
			if rep, ok := pmap[body[start:i]]; ok {
				out.WriteString(rep)
			} else {
				out.WriteString(body[start:i])
			}
			if budget != nil && out.Len() > maxExpandedBytes {
				budget.fail(fmt.Sprintf("macro expansion size limit (%d bytes) exceeded", maxExpandedBytes))
				return ""
			}
			continue
		}
		out.WriteByte(body[i])
		i++
	}
	return out.String()
}

func scanQuoted(s string, start int) (int, bool) {
	quote := s[start]
	for i := start + 1; i < len(s); {
		if s[i] == '\\' && i+1 < len(s) {
			i += 2
			continue
		}
		if s[i] == quote {
			return i + 1, true
		}
		i++
	}
	return len(s), false
}

func isMacroIdentStart(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || b == '_'
}

func isMacroIdentByte(b byte) bool {
	return isMacroIdentStart(b) || (b >= '0' && b <= '9')
}

func splitWord(s string) (word, rest string) {
	s = strings.TrimSpace(s)
	i := 0
	for i < len(s) && s[i] != ' ' && s[i] != '\t' {
		i++
	}
	return s[:i], strings.TrimSpace(s[i:])
}

// --- Constant & Preprocessor Integer Expression Evaluator (Precedence Climbing) ---

func evalPPExpr(expr string, macros map[string]macroDef) (int64, error) {
	budget := &macroBudget{}
	expanded := expandMacros(resolveDefined(expr, macros), macros, 0, nil, budget)
	if budget.exceeded {
		return 0, fmt.Errorf("%s", budget.reason)
	}
	p := exprParser{s: expanded, allowUnknownZero: true}
	v, err := p.parseBin(1)
	if err != nil {
		return 0, err
	}
	p.skipSpace()
	if p.pos < len(p.s) {
		return 0, fmt.Errorf("unexpected trailing token %q", p.s[p.pos:])
	}
	return v, nil
}

func resolveDefined(s string, macros map[string]macroDef) string {
	var out strings.Builder
	for i := 0; i < len(s); {
		if isMacroIdentStart(s[i]) {
			start := i
			for i < len(s) && isMacroIdentByte(s[i]) {
				i++
			}
			if tok := s[start:i]; tok == "defined" {
				j := i
				for j < len(s) && (s[j] == ' ' || s[j] == '\t') {
					j++
				}
				hasParen := j < len(s) && s[j] == '('
				if hasParen {
					for j++; j < len(s) && (s[j] == ' ' || s[j] == '\t'); j++ {
					}
				}
				nStart := j
				for j < len(s) && isMacroIdentByte(s[j]) {
					j++
				}
				name := s[nStart:j]
				if hasParen {
					for j < len(s) && (s[j] == ' ' || s[j] == '\t') {
						j++
					}
					if j < len(s) && s[j] == ')' {
						j++
					}
				}
				if _, ok := macros[name]; ok {
					out.WriteByte('1')
				} else {
					out.WriteByte('0')
				}
				i = j
				continue
			} else {
				out.WriteString(tok)
				continue
			}
		}
		out.WriteByte(s[i])
		i++
	}
	return out.String()
}

func evalConstInt(s string) (int64, error) {
	p := exprParser{s: strings.TrimSpace(s)}
	if p.s == "" {
		return 0, fmt.Errorf("empty integer expression")
	}
	v, err := p.parseBin(1)
	if err != nil {
		return 0, err
	}
	p.skipSpace()
	if p.pos < len(p.s) {
		return 0, fmt.Errorf("unexpected token %q in integer expression %q", p.s[p.pos:], s)
	}
	return v, nil
}

func evalConstUint64(s string) (uint64, error) {
	s = strings.TrimSpace(s)
	if len(s) > 0 && s[0] >= '0' && s[0] <= '9' {
		if u, err := strconv.ParseUint(s, 0, 64); err == nil {
			return u, nil
		}
	}
	v, err := evalConstInt(s)
	return uint64(v), err
}

type exprParser struct {
	s                string
	pos              int
	allowUnknownZero bool
}

func (p *exprParser) skipSpace() {
	for p.pos < len(p.s) && (p.s[p.pos] == ' ' || p.s[p.pos] == '\t') {
		p.pos++
	}
}

func (p *exprParser) peekBinOp() (op string, prec int) {
	p.skipSpace()
	rem := p.s[p.pos:]
	for _, entry := range []struct {
		tok  string
		prec int
	}{
		{"||", 1}, {"&&", 2}, {"==", 6}, {"!=", 6},
		{"<=", 7}, {">=", 7}, {"<<", 8}, {">>", 8},
		{"|", 3}, {"^", 4}, {"&", 5},
		{"<", 7}, {">", 7}, {"+", 9}, {"-", 9},
		{"*", 10}, {"/", 10}, {"%", 10},
	} {
		if strings.HasPrefix(rem, entry.tok) {
			return entry.tok, entry.prec
		}
	}
	return "", 0
}

func (p *exprParser) parseBin(minPrec int) (int64, error) {
	lhs, err := p.parseUnary()
	if err != nil {
		return 0, err
	}
	for {
		op, prec := p.peekBinOp()
		if prec < minPrec {
			return lhs, nil
		}
		p.pos += len(op)
		rhs, err := p.parseBin(prec + 1)
		if err != nil {
			return 0, err
		}
		switch op {
		case "||":
			lhs = boolInt(lhs != 0 || rhs != 0)
		case "&&":
			lhs = boolInt(lhs != 0 && rhs != 0)
		case "|":
			lhs |= rhs
		case "^":
			lhs ^= rhs
		case "&":
			lhs &= rhs
		case "==":
			lhs = boolInt(lhs == rhs)
		case "!=":
			lhs = boolInt(lhs != rhs)
		case "<":
			lhs = boolInt(lhs < rhs)
		case "<=":
			lhs = boolInt(lhs <= rhs)
		case ">":
			lhs = boolInt(lhs > rhs)
		case ">=":
			lhs = boolInt(lhs >= rhs)
		case "<<":
			lhs <<= uint(rhs)
		case ">>":
			lhs >>= uint(rhs)
		case "+":
			lhs += rhs
		case "-":
			lhs -= rhs
		case "*":
			lhs *= rhs
		case "/":
			if rhs == 0 {
				return 0, fmt.Errorf("division by zero")
			}
			lhs /= rhs
		case "%":
			if rhs == 0 {
				return 0, fmt.Errorf("modulo by zero")
			}
			lhs %= rhs
		}
	}
}

func (p *exprParser) parseUnary() (int64, error) {
	p.skipSpace()
	if p.pos >= len(p.s) {
		return 0, fmt.Errorf("unexpected end of expression")
	}
	switch p.s[p.pos] {
	case '+':
		p.pos++
		return p.parseUnary()
	case '-':
		p.pos++
		v, err := p.parseUnary()
		return -v, err
	case '~':
		p.pos++
		v, err := p.parseUnary()
		return ^v, err
	case '!':
		p.pos++
		v, err := p.parseUnary()
		return boolInt(v == 0), err
	case '(':
		p.pos++
		v, err := p.parseBin(1)
		if err != nil {
			return 0, err
		}
		p.skipSpace()
		if p.pos >= len(p.s) || p.s[p.pos] != ')' {
			return 0, fmt.Errorf("missing closing ')' in expression")
		}
		p.pos++
		return v, nil
	case '\'':
		end, closed := scanQuoted(p.s, p.pos)
		if !closed || end <= p.pos+2 {
			return 0, fmt.Errorf("unclosed character literal")
		}
		r, _, _, err := strconv.UnquoteChar(p.s[p.pos+1:end-1], '\'')
		if err != nil {
			return 0, err
		}
		p.pos = end
		return int64(r), nil
	}
	if p.s[p.pos] >= '0' && p.s[p.pos] <= '9' {
		start := p.pos
		for p.pos < len(p.s) && isMacroIdentByte(p.s[p.pos]) {
			p.pos++
		}
		u, err := strconv.ParseUint(strings.TrimRight(p.s[start:p.pos], "uUlL"), 0, 64)
		if err != nil {
			return 0, fmt.Errorf("invalid integer literal %q", p.s[start:p.pos])
		}
		return int64(u), nil
	}
	if isMacroIdentStart(p.s[p.pos]) {
		start := p.pos
		for p.pos < len(p.s) && isMacroIdentByte(p.s[p.pos]) {
			p.pos++
		}
		if p.allowUnknownZero {
			return 0, nil
		}
		return 0, fmt.Errorf("undefined identifier %q", p.s[start:p.pos])
	}
	return 0, fmt.Errorf("unexpected character %q", p.s[p.pos])
}

func boolInt(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

// --- Statement & Instruction Parser ---

func parsePreprocessedFile(fileIdx int, pkgPath string, lines []ppLine, unit *Unit, bag *diag.Bag) {
	var curFn *TextFunc
	for _, ln := range lines {
		span := diag.Span{File: ln.file, Line: ln.line}
		stmts, err := splitTopLevel(ln.text, ';')
		if err != nil {
			addErr(bag, "PLAN9022", span, "%v", err)
			continue
		}
		for _, rawStmt := range stmts {
			stmt := strings.TrimSpace(rawStmt)
			for stmt != "" {
				lbl, rest, ok := cutLabel(stmt)
				if !ok {
					break
				}
				if curFn == nil {
					addErr(bag, "PLAN9020", span, "label %q outside TEXT function", lbl)
				} else {
					curFn.Stmts = append(curFn.Stmts, Stmt{Kind: StmtLabel, Span: span, Label: lbl})
				}
				stmt = strings.TrimSpace(rest)
			}
			if stmt == "" {
				continue
			}

			op, argStr := splitWord(stmt)
			switch op {
			case "TEXT":
				if fn, ok := parseTextHeader(fileIdx, pkgPath, span, argStr, bag); ok {
					curFn = fn
					unit.Funcs = append(unit.Funcs, fn)
				} else {
					curFn = nil
				}
			case "DATA":
				curFn = nil
				if d, ok := parseDataStmt(fileIdx, pkgPath, span, argStr, bag); ok {
					unit.Data = append(unit.Data, d)
				}
			case "GLOBL":
				curFn = nil
				if g, ok := parseGloblStmt(fileIdx, pkgPath, span, argStr, bag); ok {
					unit.Globls = append(unit.Globls, g)
				}
			default:
				if curFn == nil {
					addErr(bag, "PLAN9021", span, "instruction %q outside TEXT function", op)
					continue
				}
				if ins, ok := parseInstr(span, op, argStr, bag); ok {
					curFn.Stmts = append(curFn.Stmts, Stmt{Kind: StmtInstr, Span: span, Instr: ins})
				}
			}
		}
	}
}

func cutLabel(stmt string) (label, rest string, ok bool) {
	if stmt == "" || stmt[0] == '"' || stmt[0] == '\'' {
		return "", stmt, false
	}
	for i := 0; i < len(stmt); {
		r, sz := utf8.DecodeRuneInString(stmt[i:])
		if r == ':' && i > 0 {
			return stmt[:i], stmt[i+1:], true
		}
		if !(r == '_' || r == '.' || r == '\u00b7' || unicode.IsLetter(r) || (i > 0 && unicode.IsDigit(r))) {
			return "", stmt, false
		}
		i += sz
	}
	return "", stmt, false
}

func splitTopLevel(s string, sep byte) ([]string, error) {
	var parts []string
	var stack []byte
	start := 0
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if ch == '"' || ch == '\'' {
			end, closed := scanQuoted(s, i)
			if !closed {
				return nil, fmt.Errorf("unclosed %c literal", ch)
			}
			i = end - 1
			continue
		}
		switch ch {
		case '(', '[', '{':
			stack = append(stack, ch)
		case ')', ']', '}':
			if len(stack) == 0 {
				return nil, fmt.Errorf("unexpected closing %q", ch)
			}
			open := stack[len(stack)-1]
			if !((open == '(' && ch == ')') || (open == '[' && ch == ']') || (open == '{' && ch == '}')) {
				return nil, fmt.Errorf("mismatched delimiter %q closed by %q", open, ch)
			}
			stack = stack[:len(stack)-1]
		default:
			if ch == sep && len(stack) == 0 {
				parts = append(parts, s[start:i])
				start = i + 1
			}
		}
	}
	if len(stack) > 0 {
		return nil, fmt.Errorf("missing closing delimiter for %q", stack[len(stack)-1])
	}
	return append(parts, s[start:]), nil
}

func parseTextHeader(fileIdx int, pkgPath string, span diag.Span, argStr string, bag *diag.Bag) (*TextFunc, bool) {
	parts, err := splitTopLevel(argStr, ',')
	if err != nil || len(parts) < 2 || len(parts) > 3 {
		addErr(bag, "PLAN9023", span, "malformed TEXT directive (expected sym(SB), [flags,] $frame[-args]): %q", argStr)
		return nil, false
	}
	rawSym, off, ok := parseSBSymRef(strings.TrimSpace(parts[0]))
	if !ok || off != 0 {
		addErr(bag, "PLAN9023", span, "TEXT symbol must have form sym(SB), got %q", strings.TrimSpace(parts[0]))
		return nil, false
	}
	var flags Flag
	framePart := strings.TrimSpace(parts[1])
	if len(parts) == 3 {
		fv, ferr := evalConstInt(strings.TrimSpace(parts[1]))
		if ferr != nil {
			addErr(bag, "PLAN9023", span, "invalid TEXT flags %q: %v", strings.TrimSpace(parts[1]), ferr)
			return nil, false
		}
		flags, framePart = Flag(fv), strings.TrimSpace(parts[2])
	}
	frameSize, argSize, err := parseFrameArgSize(framePart)
	if err != nil {
		addErr(bag, "PLAN9023", span, "invalid TEXT frame/arg size %q: %v", framePart, err)
		return nil, false
	}
	sym, abi, fileLocal := CanonicalSym(pkgPath, rawSym)
	return &TextFunc{
		FileIdx: fileIdx, Span: span, RawSym: rawSym, Sym: sym,
		ABI: abi, FileLocal: fileLocal, Flags: flags, FrameSize: frameSize, ArgSize: argSize,
	}, true
}

func parseFrameArgSize(s string) (frameSize, argSize int64, err error) {
	if !strings.HasPrefix(s, "$") {
		return 0, -1, fmt.Errorf("expected '$' prefix")
	}
	expr := strings.TrimSpace(s[1:])
	depth, splitAt := 0, -1
	for i := 0; i < len(expr); i++ {
		switch expr[i] {
		case '(':
			depth++
		case ')':
			depth--
		case '-':
			if depth == 0 && i > 0 {
				splitAt = i
			}
		}
		if splitAt >= 0 {
			break
		}
	}
	if splitAt < 0 {
		fs, ferr := evalConstInt(expr)
		return fs, -1, ferr
	}
	fs, ferr := evalConstInt(expr[:splitAt])
	if ferr != nil {
		return 0, -1, ferr
	}
	as, aerr := evalConstInt(expr[splitAt+1:])
	if aerr != nil || as < 0 {
		return 0, -1, fmt.Errorf("invalid arg size in %q", s)
	}
	return fs, as, nil
}

func parseGloblStmt(fileIdx int, pkgPath string, span diag.Span, argStr string, bag *diag.Bag) (GloblStmt, bool) {
	parts, err := splitTopLevel(argStr, ',')
	if err != nil || len(parts) < 2 || len(parts) > 3 {
		addErr(bag, "PLAN9024", span, "malformed GLOBL directive (expected sym(SB), [flags,] $size): %q", argStr)
		return GloblStmt{}, false
	}
	rawSym, off, ok := parseSBSymRef(strings.TrimSpace(parts[0]))
	if !ok || off != 0 {
		addErr(bag, "PLAN9024", span, "GLOBL symbol must have form sym(SB), got %q", strings.TrimSpace(parts[0]))
		return GloblStmt{}, false
	}
	var flags Flag
	sizePart := strings.TrimSpace(parts[1])
	if len(parts) == 3 {
		fv, ferr := evalConstInt(strings.TrimSpace(parts[1]))
		if ferr != nil {
			addErr(bag, "PLAN9024", span, "invalid GLOBL flags %q: %v", strings.TrimSpace(parts[1]), ferr)
			return GloblStmt{}, false
		}
		flags, sizePart = Flag(fv), strings.TrimSpace(parts[2])
	}
	if !strings.HasPrefix(sizePart, "$") {
		addErr(bag, "PLAN9024", span, "GLOBL size must start with '$', got %q", sizePart)
		return GloblStmt{}, false
	}
	sz, serr := evalConstInt(sizePart[1:])
	if serr != nil || sz < 0 {
		addErr(bag, "PLAN9024", span, "invalid GLOBL size %q", sizePart)
		return GloblStmt{}, false
	}
	sym, _, fileLocal := CanonicalSym(pkgPath, rawSym)
	return GloblStmt{FileIdx: fileIdx, Span: span, RawSym: rawSym, Sym: sym, FileLocal: fileLocal, Flags: flags, Size: sz}, true
}

func parseDataStmt(fileIdx int, pkgPath string, span diag.Span, argStr string, bag *diag.Bag) (DataStmt, bool) {
	parts, err := splitTopLevel(argStr, ',')
	if err != nil || len(parts) != 2 {
		addErr(bag, "PLAN9025", span, "malformed DATA directive (expected sym+off(SB)/width, $val): %q", argStr)
		return DataStmt{}, false
	}
	lhs := strings.TrimSpace(parts[0])
	slashIdx := strings.LastIndexByte(lhs, '/')
	if slashIdx < 0 {
		addErr(bag, "PLAN9025", span, "DATA target missing '/width': %q", lhs)
		return DataStmt{}, false
	}
	rawSym, off, ok := parseSBSymRef(strings.TrimSpace(lhs[:slashIdx]))
	if !ok {
		addErr(bag, "PLAN9025", span, "DATA target must have form sym[+off](SB)/width, got %q", lhs)
		return DataStmt{}, false
	}
	width, werr := evalConstInt(strings.TrimSpace(lhs[slashIdx+1:]))
	if werr != nil || width <= 0 {
		addErr(bag, "PLAN9025", span, "invalid DATA width in %q", lhs)
		return DataStmt{}, false
	}
	rhs := strings.TrimSpace(parts[1])
	if !strings.HasPrefix(rhs, "$") {
		addErr(bag, "PLAN9025", span, "DATA value must start with '$', got %q", rhs)
		return DataStmt{}, false
	}
	valExpr := strings.TrimSpace(rhs[1:])
	sym, _, fileLocal := CanonicalSym(pkgPath, rawSym)
	d := DataStmt{FileIdx: fileIdx, Span: span, RawSym: rawSym, Sym: sym, FileLocal: fileLocal, Offset: off, Width: width}

	if strings.HasPrefix(valExpr, `"`) {
		unq, uerr := strconv.Unquote(valExpr)
		if uerr != nil {
			addErr(bag, "PLAN9025", span, "invalid DATA string literal %s: %v", valExpr, uerr)
			return DataStmt{}, false
		}
		d.Kind, d.StrVal = DataString, unq
		return d, true
	}
	if tRaw, tOff, isSB := parseSBSymRef(valExpr); isSB {
		tSym, _, tLoc := CanonicalSym(pkgPath, tRaw)
		d.Kind, d.TargetRaw, d.TargetSym, d.TargetOff, d.TargetLoc = DataSymAddr, tRaw, tSym, tOff, tLoc
		return d, true
	}
	if u, uerr := evalConstUint64(valExpr); uerr == nil {
		d.Kind, d.IntVal = DataInt, u
		return d, true
	}
	if f, ferr := strconv.ParseFloat(valExpr, 64); ferr == nil && !math.IsNaN(f) {
		d.Kind, d.FloatVal = DataFloat, f
		return d, true
	}
	addErr(bag, "PLAN9025", span, "invalid DATA initializer value %q", rhs)
	return DataStmt{}, false
}

func parseSBSymRef(s string) (rawSym string, off int64, ok bool) {
	if !strings.HasSuffix(s, "(SB)") {
		return "", 0, false
	}
	inner := strings.TrimSpace(s[:len(s)-4])
	if inner == "" {
		return "", 0, false
	}
	return splitSymOffset(inner)
}

func splitSymOffset(s string) (sym string, off int64, ok bool) {
	angle, opIdx := 0, -1
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '<':
			angle++
		case '>':
			if angle > 0 {
				angle--
			}
		case '+', '-':
			if angle == 0 && i > 0 {
				opIdx = i
			}
		}
	}
	if opIdx < 0 {
		return s, 0, true
	}
	disp, err := evalConstInt(strings.TrimSpace(s[opIdx:]))
	if err != nil {
		if s[opIdx] == '-' {
			return s, 0, true
		}
		return "", 0, false
	}
	return strings.TrimSpace(s[:opIdx]), disp, true
}

func parseInstr(span diag.Span, op, argStr string, bag *diag.Bag) (Instr, bool) {
	ins := Instr{Op: op}
	if strings.TrimSpace(argStr) == "" {
		return ins, true
	}
	parts, err := splitTopLevel(argStr, ',')
	if err != nil {
		addErr(bag, "PLAN9022", span, "malformed operands for %s: %v", op, err)
		return Instr{}, false
	}
	ins.Operands = make([]Operand, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		operand, oerr := parseOperand(p)
		if oerr != nil {
			addErr(bag, "PLAN9022", span, "invalid operand %q in %s: %v", p, op, oerr)
			return Instr{}, false
		}
		ins.Operands = append(ins.Operands, operand)
	}
	return ins, true
}

func parseOperand(raw string) (Operand, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return Operand{}, fmt.Errorf("empty operand")
	}
	if strings.HasPrefix(s, "[") {
		if !strings.HasSuffix(s, "]") {
			return Operand{}, fmt.Errorf("missing closing ']' in register list")
		}
		var regs []string
		for _, it := range strings.Split(strings.TrimSpace(s[1:len(s)-1]), ",") {
			if it = strings.TrimSpace(it); it == "" {
				return Operand{}, fmt.Errorf("empty element in register list")
			}
			regs = append(regs, it)
		}
		return Operand{Kind: OpRegList, Raw: s, RegList: regs}, nil
	}
	if strings.HasPrefix(s, "$") {
		expr := strings.TrimSpace(s[1:])
		if sym, off, ok := parseSBSymRef(expr); ok {
			return Operand{Kind: OpSymAddr, Raw: s, MemBase: MemSB, Sym: sym, Offset: off}, nil
		}
		if sym, off, ok := parseFPSymRef(expr); ok {
			return Operand{Kind: OpSymAddr, Raw: s, MemBase: MemFP, Sym: sym, Offset: off}, nil
		}
		if u, err := evalConstUint64(expr); err == nil {
			return Operand{Kind: OpImm, Raw: s, Imm: int64(u), UImm: u}, nil
		}
		if f, err := strconv.ParseFloat(expr, 64); err == nil {
			return Operand{Kind: OpFloatImm, Raw: s, FloatImm: f}, nil
		}
		return Operand{}, fmt.Errorf("invalid immediate %q", s)
	}
	if strings.HasPrefix(s, "(") && strings.HasSuffix(s, ")") && strings.Contains(s, ",") {
		parts := strings.Split(strings.TrimSpace(s[1:len(s)-1]), ",")
		if len(parts) == 2 && strings.TrimSpace(parts[0]) != "" && strings.TrimSpace(parts[1]) != "" {
			return Operand{Kind: OpRegPair, Raw: s, RegList: []string{strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1])}}, nil
		}
	}
	if strings.Contains(s, "(") {
		return parseMemOperand(s)
	}
	if shiftOp, ok := parseShiftOperand(s); ok {
		return shiftOp, nil
	}
	if looksLikeReg(s) {
		return Operand{Kind: OpReg, Raw: s, Reg: s}, nil
	}
	return Operand{Kind: OpLabel, Raw: s, Sym: s}, nil
}

func parseMemOperand(s string) (Operand, error) {
	var groups []string
	cur := s
	for strings.HasSuffix(cur, ")") {
		depth, openIdx := 0, -1
		for i := len(cur) - 1; i >= 0; i-- {
			if cur[i] == ')' {
				depth++
			} else if cur[i] == '(' {
				depth--
				if depth == 0 {
					openIdx = i
					break
				}
			}
		}
		if openIdx < 0 {
			return Operand{}, fmt.Errorf("unbalanced parentheses in %q", s)
		}
		groups = append([]string{strings.TrimSpace(cur[openIdx+1 : len(cur)-1])}, groups...)
		cur = strings.TrimSpace(cur[:openIdx])
	}
	// Preserve parenthesized displacement prefix like `(16+8)(SP)`.
	if len(groups) == 2 && cur == "" && (groups[1] == "SB" || groups[1] == "FP" || groups[1] == "SP" || groups[1] == "PC") {
		cur = "(" + groups[0] + ")"
		groups = groups[1:]
	}
	if len(groups) == 0 || len(groups) > 2 {
		return Operand{}, fmt.Errorf("invalid memory operand %q", s)
	}

	op := Operand{Kind: OpMem, Raw: s}
	if idxReg, scale, isIdx := parseIndexScale(groups[0]); isIdx && len(groups) == 1 {
		op.IndexReg, op.Scale = idxReg, scale
	} else {
		switch groups[0] {
		case "SB":
			op.MemBase = MemSB
		case "FP":
			op.MemBase = MemFP
		case "SP":
			op.MemBase = MemSP
		case "PC":
			op.MemBase = MemPC
		default:
			op.MemBase, op.BaseReg = MemReg, groups[0]
		}
	}
	if len(groups) == 2 {
		if idxReg, scale, ok := parseIndexScale(groups[1]); ok {
			op.IndexReg, op.Scale = idxReg, scale
		} else {
			op.IndexReg, op.Scale = groups[1], 1
		}
	}
	if cur != "" {
		switch op.MemBase {
		case MemSB, MemFP, MemSP:
			if disp, err := evalConstInt(cur); err == nil {
				op.Offset = disp
			} else if sym, off, ok := splitSymOffset(cur); ok {
				op.Sym, op.Offset = sym, off
			} else {
				return Operand{}, fmt.Errorf("invalid symbol/offset prefix %q", cur)
			}
		default:
			disp, err := evalConstInt(cur)
			if err != nil {
				return Operand{}, fmt.Errorf("invalid memory displacement %q: %v", cur, err)
			}
			op.Offset = disp
		}
	}
	return op, nil
}

func parseFPSymRef(s string) (sym string, off int64, ok bool) {
	if !strings.HasSuffix(s, "(FP)") {
		return "", 0, false
	}
	inner := strings.TrimSpace(s[:len(s)-4])
	if inner == "" {
		return "", 0, true
	}
	if disp, err := evalConstInt(inner); err == nil {
		return "", disp, true
	}
	return splitSymOffset(inner)
}

func parseIndexScale(g string) (reg string, scale int64, ok bool) {
	if regPart, scalePart, found := strings.Cut(g, "*"); found {
		sc, err := evalConstInt(scalePart)
		if err != nil || (sc != 1 && sc != 2 && sc != 4 && sc != 8) {
			return "", 0, false
		}
		return strings.TrimSpace(regPart), sc, true
	}
	if regPart, shiftPart, found := strings.Cut(g, "<<"); found {
		sh, err := evalConstInt(shiftPart)
		if err != nil || sh < 0 || sh > 3 {
			return "", 0, false
		}
		return strings.TrimSpace(regPart), 1 << uint(sh), true
	}
	return "", 0, false
}

func parseShiftOperand(s string) (Operand, bool) {
	for _, pair := range []struct{ tok, op string }{{"<<", "LSL"}, {">>", "LSR"}, {"->", "ASR"}, {"@>", "ROR"}} {
		if lhs, rhs, ok := strings.Cut(s, pair.tok); ok && lhs != "" && rhs != "" {
			res := Operand{Kind: OpShift, Raw: s, Reg: strings.TrimSpace(lhs), ShiftOp: pair.op}
			if amt, err := evalConstInt(rhs); err == nil {
				res.ShiftAmt = amt
			} else {
				res.ShiftReg = strings.TrimSpace(rhs)
			}
			return res, true
		}
	}
	if base, ext, ok := strings.Cut(s, "."); ok {
		switch ext {
		case "UXTB", "UXTH", "UXTW", "UXTX", "SXTB", "SXTH", "SXTW", "SXTX":
			return Operand{Kind: OpShift, Raw: s, Reg: base, ShiftOp: ext}, true
		}
	}
	return Operand{}, false
}

func looksLikeReg(s string) bool {
	if s == "" {
		return false
	}
	if base, _, ok := strings.Cut(s, "."); ok {
		return len(base) >= 2 && (base[0] == 'V' || base[0] == 'Q') && isAllDigits(base[1:])
	}
	switch s {
	case "AX", "BX", "CX", "DX", "SI", "DI", "BP", "SP",
		"AL", "BL", "CL", "DL", "AH", "BH", "CH", "DH", "SIL", "DIL", "BPL", "SPL",
		"EAX", "EBX", "ECX", "EDX", "ESI", "EDI", "EBP", "ESP",
		"RAX", "RBX", "RCX", "RDX", "RSI", "RDI", "RBP", "RSP",
		"CS", "DS", "ES", "FS", "GS", "SS", "ZR", "LR", "g", "NZCV", "FPSR", "FPCR":
		return true
	}
	if len(s) >= 2 {
		switch s[0] {
		case 'R':
			body := s[1:]
			if isAllDigits(body) {
				return true
			}
			if len(body) >= 2 && isAllDigits(body[:len(body)-1]) {
				return strings.ContainsRune("BWDL", rune(body[len(body)-1]))
			}
		case 'X', 'Y', 'Z', 'V', 'F', 'K', 'M':
			return isAllDigits(s[1:])
		}
	}
	return false
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}
