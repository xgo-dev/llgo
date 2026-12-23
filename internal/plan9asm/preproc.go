package plan9asm

import (
	"fmt"
	"strings"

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
