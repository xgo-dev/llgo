package cgo

import (
	"maps"
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/directive"
)

// inferInlineNonBlocking performs sound, fail-closed static leaf/nonblocking
// inference over C functions defined with visible bodies in an import "C"
// preamble. Proven functions are marked InferredNonBlocking so codegen_go.go
// emits //llgo:nonblocking on their generated C bindings.
func inferInlineNonBlocking(pa *PackageAnalysis, flags *ResolvedFlags, preambleDefined map[string]bool, probedPreprocessed string) {
	if pa == nil || pa.Preamble == nil || len(preambleDefined) == 0 {
		return
	}
	if hasCxxCompileFlags(flags) {
		return
	}

	exportedSyms := make(map[string]bool, len(pa.Exports))
	for _, ef := range pa.Exports {
		if ef.ExportName != "" {
			exportedSyms[ef.ExportName] = true
		}
	}
	proven := inferInlineNonBlockingUnit(pa.Preamble.RawPreamble, pa.Preamble, exportedSyms, preambleDefined, probedPreprocessed)
	for name := range proven {
		if fn := pa.Preamble.Funcs[name]; fn != nil && fn.HasBody {
			fn.InferredNonBlocking = true
		}
		if fn := pa.Funcs[name]; fn != nil && fn.HasBody {
			fn.InferredNonBlocking = true
		}
	}
}

func inferInlineNonBlockingUnit(rawPreamble string, decls *PreambleDecls, exportedSyms, preambleDefined map[string]bool, probedPreprocessed string) map[string]bool {
	if decls == nil || len(preambleDefined) == 0 {
		return nil
	}

	var headerSrc, analysisSrc string
	var isPreprocessed bool
	if probedPreprocessed != "" {
		if hdr, pre, ok := splitPreprocessedPreamble(probedPreprocessed); ok {
			headerSrc = hdr
			analysisSrc = pre
			isPreprocessed = true
		}
	}

	weakSyms := make(map[string]bool)
	nonConstMacros := make(map[string]bool)
	if isPreprocessed {
		if scanWeakPragmas(probedPreprocessed, weakSyms) || scanWeakPragmas(rawPreamble, weakSyms) {
			return nil
		}
	} else {
		analysisSrc = rawPreamble
		rawPP := scanRawPreproc(analysisSrc, decls.Consts, weakSyms, nonConstMacros)
		if rawPP.hasConditional || rawPP.hasUnsafeInclude || rawPP.hasGlobalWeakPragma {
			return nil
		}
		for macro := range nonConstMacros {
			if isCTypeKeywordOrQual(macro) || isCStmtKeyword(macro) {
				return nil
			}
		}
	}

	knownTypedefs := make(map[string]bool, len(decls.Typedefs))
	for name := range decls.Typedefs {
		knownTypedefs[name] = true
	}
	funcPtrTypedefs := make(map[string]bool)
	if headerSrc != "" {
		scanFuncPtrTypedefsFromHeader(headerSrc, funcPtrTypedefs)
	}

	unit, ok := parseInferUnit(analysisSrc, knownTypedefs, funcPtrTypedefs)
	if !ok {
		return nil
	}

	candidates := make(map[string][]string)
	for _, name := range slices.Sorted(maps.Keys(unit.funcs)) {
		fn := unit.funcs[name]
		if !preambleDefined[name] || !fn.hasBody || fn.disqualified {
			continue
		}
		if exportedSyms[name] || weakSyms[name] || directive.IsNoCFenceC(name) {
			continue
		}
		callees, safe := analyzeInferFuncBody(fn, unit, nonConstMacros, exportedSyms, isPreprocessed)
		if safe {
			candidates[name] = callees
		}
	}
	if len(candidates) == 0 {
		return nil
	}

	// Monotone least fixed point over the preamble call graph. Any direct or
	// mutual recursion forms a cycle that can never enter proven.
	candNames := slices.Sorted(maps.Keys(candidates))
	proven := make(map[string]bool, len(candidates))
	for {
		changed := false
		for _, name := range candNames {
			if proven[name] {
				continue
			}
			allSafe := true
			for _, callee := range candidates[name] {
				if preambleDefined[callee] || unit.hasDefinedFunc(callee) {
					if !proven[callee] {
						allSafe = false
						break
					}
				} else if !isAllowedExternalLeafCallee(callee) {
					allSafe = false
					break
				}
			}
			if allSafe {
				proven[name] = true
				changed = true
			}
		}
		if !changed {
			break
		}
	}
	return proven
}

func hasCxxCompileFlags(flags *ResolvedFlags) bool {
	if flags == nil {
		return false
	}
	for _, list := range [][]string{flags.CFLAGS, flags.CPPFLAGS} {
		for i := 0; i < len(list); i++ {
			f := list[i]
			if f == "-x" && i+1 < len(list) {
				if strings.Contains(list[i+1], "c++") {
					return true
				}
				i++
				continue
			}
			if strings.HasPrefix(f, "-x") && strings.Contains(f[2:], "c++") {
				return true
			}
			if strings.HasPrefix(f, "-std=c++") || strings.HasPrefix(f, "-std=gnu++") {
				return true
			}
		}
	}
	return false
}

// preambleNeedsPreprocessing reports whether raw preamble source contains
// preprocessor conditionals or non-constant macros that require Clang
// preprocessing before static body analysis.
func preambleNeedsPreprocessing(raw string, consts map[string]*CConstDecl) bool {
	if strings.TrimSpace(raw) == "" {
		return false
	}
	weak := make(map[string]bool)
	nonConst := make(map[string]bool)
	info := scanRawPreproc(raw, consts, weak, nonConst)
	return info.hasConditional || len(nonConst) > 0
}

type rawPreprocInfo struct {
	hasConditional      bool
	hasUnsafeInclude    bool
	hasGlobalWeakPragma bool
}

var safeRawSystemIncludes = map[string]bool{
	"<ctype.h>": true, "<errno.h>": true, "<float.h>": true, "<inttypes.h>": true,
	"<limits.h>": true, "<math.h>": true, "<pthread.h>": true, "<setjmp.h>": true,
	"<signal.h>": true, "<stdarg.h>": true, "<stdbool.h>": true, "<stddef.h>": true,
	"<stdint.h>": true, "<stdio.h>": true, "<stdlib.h>": true, "<string.h>": true,
	"<strings.h>": true, "<sys/types.h>": true, "<time.h>": true, "<unistd.h>": true,
}

func scanRawPreproc(src string, consts map[string]*CConstDecl, weakSyms, nonConstMacros map[string]bool) rawPreprocInfo {
	var info rawPreprocInfo
	cleaned := stripCCommentsAndJoinLines(src)
	for _, line := range strings.Split(cleaned, "\n") {
		trimmed := strings.TrimSpace(line)
		if !strings.HasPrefix(trimmed, "#") {
			continue
		}
		dir, tail := splitDirectiveHead(strings.TrimSpace(trimmed[1:]))
		switch dir {
		case "if", "ifdef", "ifndef", "elif", "else", "endif", "undef":
			info.hasConditional = true
		case "include", "include_next":
			if !safeRawSystemIncludes[strings.TrimSpace(tail)] {
				info.hasUnsafeInclude = true
			}
		case "define":
			name, isFuncLike, val := parseDefineHead(tail)
			if name == "" {
				continue
			}
			if isFuncLike || strings.TrimSpace(val) == "" || consts == nil || consts[name] == nil {
				nonConstMacros[name] = true
			}
		case "pragma":
			if parsePragmaLine(tail, weakSyms) {
				info.hasGlobalWeakPragma = true
			}
		}
	}
	return info
}

func scanWeakPragmas(src string, weakSyms map[string]bool) bool {
	if !strings.Contains(src, "pragma") {
		return false
	}
	cleaned := stripCCommentsAndJoinLines(src)
	for _, line := range strings.Split(cleaned, "\n") {
		trimmed := strings.TrimSpace(line)
		if !strings.HasPrefix(trimmed, "#") {
			continue
		}
		dir, tail := splitDirectiveHead(strings.TrimSpace(trimmed[1:]))
		if dir == "pragma" && parsePragmaLine(tail, weakSyms) {
			return true
		}
	}
	return false
}

func parsePragmaLine(tail string, weakSyms map[string]bool) (globalWeak bool) {
	fields := strings.Fields(tail)
	if len(fields) == 0 {
		return false
	}
	switch fields[0] {
	case "weak":
		if len(fields) < 2 {
			return true
		}
		for _, f := range fields[1:] {
			for _, part := range strings.Split(f, "=") {
				part = strings.TrimSpace(part)
				if part != "" && isCIdentStart(part[0]) {
					weakSyms[part] = true
				}
			}
		}
	case "redefine_extname":
		if len(fields) < 2 {
			return true
		}
		weakSyms[fields[1]] = true
	}
	return false
}

func splitDirectiveHead(rest string) (dir, tail string) {
	i := 0
	for i < len(rest) && isCIdentPart(rest[i]) {
		i++
	}
	return rest[:i], strings.TrimSpace(rest[i:])
}

func parseDefineHead(tail string) (name string, isFuncLike bool, val string) {
	i := 0
	for i < len(tail) && isCIdentPart(tail[i]) {
		i++
	}
	if i == 0 {
		return "", false, ""
	}
	name = tail[:i]
	if i < len(tail) && tail[i] == '(' {
		return name, true, tail[i:]
	}
	return name, false, strings.TrimSpace(tail[i:])
}

type parenFrame struct {
	openIdx      int
	isIfOrSwitch bool
}

type gotoSite struct {
	label string
	pos   int
}

// analyzeInferFuncBody inspects a single C function body and returns its direct
// callees if the body is proven loop-free, asm-free, exception-free, and free
// of indirect calls or shadowed call targets.
func analyzeInferFuncBody(fn *inferFunc, unit *inferUnit, nonConstMacros, exportedSyms map[string]bool, isPreprocessed bool) ([]string, bool) {
	body := fn.body
	localVars := collectBodyLocalVars(body)
	var callees []string
	seenCallee := make(map[string]bool)
	var parenStack []parenFrame
	labels := make(map[string]int)
	var gotos []gotoSite
	bracketDepth := 0
	ternaryDepth := 0
	prevWasIfOrSwitchClose := false

	for i := 0; i < len(body); i++ {
		tok := body[i]
		var prev, next cTok
		if i > 0 {
			prev = body[i-1]
		}
		if i+1 < len(body) {
			next = body[i+1]
		}

		// 1. Reject forbidden keywords and constructs unconditionally.
		if isForbiddenBodyToken(tok.text) {
			return nil, false
		}
		if !isPreprocessed && tok.kind == cTokIdent && nonConstMacros[tok.text] {
			return nil, false
		}
		if tok.kind == cTokIdent && unit.funcPtrTypedefs[tok.text] {
			return nil, false
		}
		if tok.text == "__attribute__" || tok.text == "__attribute" {
			if next.text != "(" {
				return nil, false
			}
			end := findMatchingParen(body, i+1)
			if end < 0 || !bodyAttrsAreHarmless(body[i+2:end]) {
				return nil, false
			}
			i = end
			prevWasIfOrSwitchClose = false
			continue
		}

		// 2. Reject unary address-of-label `&&label` (computed goto extension).
		if tok.text == "&&" && !isExprEndingToken(prev) {
			return nil, false
		}

		// 3. Handle goto statements (strictly forward `goto ident;` only).
		if tok.text == "goto" {
			if i+2 >= len(body) || body[i+1].kind != cTokIdent || body[i+2].text != ";" {
				return nil, false
			}
			gotos = append(gotos, gotoSite{label: body[i+1].text, pos: i})
			prevWasIfOrSwitchClose = false
			continue
		}

		// 4. Track statement labels (for strictly-forward goto verification).
		if len(parenStack) == 0 && bracketDepth == 0 && ternaryDepth == 0 &&
			tok.kind == cTokIdent && next.text == ":" &&
			tok.text != "default" && tok.text != "case" && prev.text != "case" {
			if i == 0 || prev.text == "{" || prev.text == "}" || prev.text == ";" || prev.text == ":" || prev.text == "else" || prevWasIfOrSwitchClose {
				if _, dup := labels[tok.text]; dup {
					return nil, false
				}
				labels[tok.text] = i
			}
		}

		// 5. Track ternary, brackets, and parens; reject indirect calls and nested funcs.
		switch tok.text {
		case "?":
			ternaryDepth++
		case ":":
			if ternaryDepth > 0 {
				ternaryDepth--
			}
		case ";", "{", "}":
			ternaryDepth = 0
		case "[":
			bracketDepth++
		case "]":
			if bracketDepth > 0 {
				bracketDepth--
			}
			if next.text == "(" {
				return nil, false // Indirect call through array element `arr[i](...)`.
			}
		case "(":
			parenStack = append(parenStack, parenFrame{
				openIdx:      i,
				isIfOrSwitch: prev.text == "if" || prev.text == "switch",
			})
		case ")":
			if len(parenStack) == 0 {
				return nil, false
			}
			frame := parenStack[len(parenStack)-1]
			parenStack = parenStack[:len(parenStack)-1]
			var beforeOpen cTok
			if frame.openIdx > 0 {
				beforeOpen = body[frame.openIdx-1]
			}
			if next.text == "(" {
				if !frame.isIfOrSwitch {
					if isNonKeywordCallIdent(beforeOpen) {
						return nil, false // Indirect call on returned funcptr `f(a)(b)`.
					}
					inner := body[frame.openIdx+1 : i]
					if !isCastTypeTokens(inner, fn.paramNames, localVars, unit) {
						return nil, false // Indirect call `(*fn)(x)`, `(fn)(x)`, `(a?f:g)(x)`.
					}
				}
			} else if next.text == "{" {
				if !frame.isIfOrSwitch {
					if isNonKeywordCallIdent(beforeOpen) {
						return nil, false // GNU nested function `void inner(void) { ... }`.
					}
					inner := body[frame.openIdx+1 : i]
					if !isCastTypeTokens(inner, fn.paramNames, localVars, unit) {
						return nil, false
					}
				}
			}
			prevWasIfOrSwitchClose = frame.isIfOrSwitch
			continue
		}

		// 6. Direct call extraction and member-call / shadowing rejection.
		if tok.kind == cTokIdent && next.text == "(" {
			if prev.text == "." || prev.text == "->" {
				return nil, false // Indirect call through struct/union field `p->cb(...)`.
			}
			if !isNonCallCKeyword(tok.text) && tok.text != "offsetof" && tok.text != "__builtin_offsetof" {
				if fn.paramNames[tok.text] || localVars[tok.text] || unit.globalVars[tok.text] {
					return nil, false
				}
				if exportedSyms[tok.text] || directive.IsNoCFenceC(tok.text) {
					return nil, false
				}
				if !seenCallee[tok.text] {
					seenCallee[tok.text] = true
					callees = append(callees, tok.text)
				}
			}
		}
		prevWasIfOrSwitchClose = false
	}

	if len(parenStack) != 0 || bracketDepth != 0 {
		return nil, false
	}
	for _, g := range gotos {
		lPos, ok := labels[g.label]
		if !ok || lPos <= g.pos {
			return nil, false
		}
	}
	return callees, true
}

func collectBodyLocalVars(body []cTok) map[string]bool {
	vars := make(map[string]bool)
	for i, tok := range body {
		if tok.kind != cTokIdent || isCTypeKeywordOrQual(tok.text) || isCStmtKeyword(tok.text) {
			continue
		}
		var prev, next cTok
		if i > 0 {
			prev = body[i-1]
		}
		if i+1 < len(body) {
			next = body[i+1]
		}
		if prev.text == "." || prev.text == "->" {
			continue
		}
		if next.text == "=" {
			vars[tok.text] = true
			continue
		}
		if (next.text == ";" || next.text == "," || next.text == "[") &&
			(prev.text == "*" || (prev.kind == cTokIdent && !isNonDeclLeadingKeyword(prev.text))) {
			vars[tok.text] = true
		}
	}
	return vars
}

func isNonDeclLeadingKeyword(s string) bool {
	switch s {
	case "return", "case", "goto", "else", "sizeof", "_Alignof", "alignof",
		"__alignof", "__alignof__", "typeof", "__typeof", "__typeof__", "typeof_unqual":
		return true
	}
	return false
}

func isForbiddenBodyToken(s string) bool {
	switch s {
	case "for", "while", "do", "continue",
		"asm", "__asm", "__asm__",
		"try", "catch", "throw", "noexcept", "class", "namespace", "template",
		"operator", "new", "delete", "dynamic_cast", "reinterpret_cast",
		"static_cast", "const_cast", "::", "co_await", "co_yield", "co_return",
		"_Atomic", "extern", "typedef", "[[", "]]", "__declspec":
		return true
	}
	return false
}

func bodyAttrsAreHarmless(toks []cTok) bool {
	for _, t := range toks {
		if t.kind != cTokIdent {
			continue
		}
		switch strings.Trim(t.text, "_") {
		case "unused", "maybe_unused", "fallthrough", "likely", "unlikely", "aligned":
		default:
			return false
		}
	}
	return true
}

func isExprEndingToken(tok cTok) bool {
	switch tok.kind {
	case cTokIdent:
		return !isCStmtKeyword(tok.text)
	case cTokNumber, cTokString, cTokChar:
		return true
	case cTokPunct:
		return tok.text == ")" || tok.text == "]" || tok.text == "++" || tok.text == "--"
	}
	return false
}

func isNonKeywordCallIdent(tok cTok) bool {
	return tok.kind == cTokIdent && !isNonCallCKeyword(tok.text) && !isCStmtKeyword(tok.text)
}

func isNonCallCKeyword(s string) bool {
	switch s {
	case "if", "switch", "return", "sizeof", "_Alignof", "alignof", "__alignof", "__alignof__",
		"typeof", "__typeof", "__typeof__", "typeof_unqual", "_Generic", "_Static_assert", "static_assert",
		"__attribute__", "__attribute":
		return true
	}
	return false
}

// isCastTypeTokens reports whether toks strictly represents a non-function-pointer
// C type-name suitable for a cast `(type)(expr)` or compound literal `(type){...}`.
func isCastTypeTokens(toks []cTok, paramNames, localVars map[string]bool, unit *inferUnit) bool {
	if len(toks) == 0 {
		return false
	}
	i := 0
	for i < len(toks) && isCTypeQualifier(toks[i].text) {
		i++
	}
	if i >= len(toks) {
		return false
	}
	switch toks[i].text {
	case "struct", "union", "enum":
		i++
		if i >= len(toks) || toks[i].kind != cTokIdent {
			return false
		}
		i++
	default:
		sawPrim := false
		for i < len(toks) && (isCPrimTypeWord(toks[i].text) || isCTypeQualifier(toks[i].text)) {
			if isCPrimTypeWord(toks[i].text) {
				sawPrim = true
			}
			i++
		}
		if !sawPrim {
			if toks[i].kind != cTokIdent {
				return false
			}
			name := toks[i].text
			if paramNames[name] || localVars[name] || unit.globalVars[name] || unit.funcPtrTypedefs[name] {
				return false
			}
			if !unit.knownTypedefs[name] && !isKnownStdCTypedef(name) {
				return false
			}
			i++
		}
	}
	for i < len(toks) {
		if toks[i].text == "*" || isCTypeQualifier(toks[i].text) {
			i++
			continue
		}
		return false
	}
	return true
}

func isKnownStdCTypedef(name string) bool {
	switch name {
	case "size_t", "ssize_t", "ptrdiff_t", "intptr_t", "uintptr_t",
		"int8_t", "uint8_t", "int16_t", "uint16_t", "int32_t", "uint32_t",
		"int64_t", "uint64_t", "intmax_t", "uintmax_t",
		"wchar_t", "char16_t", "char32_t", "off_t", "time_t",
		"pid_t", "uid_t", "gid_t", "mode_t", "max_align_t",
		"u_char", "u_short", "u_int", "u_long", "uint", "ulong", "ushort", "unchar",
		"int_least8_t", "uint_least8_t", "int_least16_t", "uint_least16_t",
		"int_least32_t", "uint_least32_t", "int_least64_t", "uint_least64_t",
		"int_fast8_t", "uint_fast8_t", "int_fast16_t", "uint_fast16_t",
		"int_fast32_t", "uint_fast32_t", "int_fast64_t", "uint_fast64_t":
		return true
	}
	return false
}

func isAllowedExternalLeafCallee(sym string) bool {
	if sym == "" || directive.IsNoCFenceC(sym) {
		return false
	}
	if directive.IsAllowlistedNonBlockingC(sym) {
		return true
	}
	switch sym {
	case "__error", "__errno_location", "_errno", "__errno":
		return true
	}
	if allowedCompilerBuiltins[sym] {
		return true
	}
	return isAllowedLLVMMathBitMemIntrinsic(sym)
}

func isAllowedLLVMMathBitMemIntrinsic(sym string) bool {
	if !strings.HasPrefix(sym, "llvm.") {
		return false
	}
	for _, pfx := range []string{
		"llvm.memcpy.", "llvm.memmove.", "llvm.memset.",
		"llvm.fabs.", "llvm.sqrt.", "llvm.sin.", "llvm.cos.",
		"llvm.floor.", "llvm.ceil.", "llvm.round.", "llvm.trunc.",
		"llvm.fma.", "llvm.fmuladd.", "llvm.minnum.", "llvm.maxnum.",
		"llvm.copysign.", "llvm.abs.", "llvm.smax.", "llvm.smin.",
		"llvm.umax.", "llvm.umin.", "llvm.ctlz.", "llvm.cttz.",
		"llvm.ctpop.", "llvm.bswap.", "llvm.bitreverse.",
		"llvm.fshl.", "llvm.fshr.",
	} {
		if strings.HasPrefix(sym, pfx) {
			return true
		}
	}
	return false
}

// allowedCompilerBuiltins lists explicitly audited GCC/Clang builtins (pure
// math, bit ops, branch hints, and fortified string/memory expansions from
// standard headers) that never block, spin, invoke callbacks, or non-locally jump.
var allowedCompilerBuiltins = map[string]bool{
	"__builtin_object_size": true, "__builtin_dynamic_object_size": true,
	"__builtin_expect": true, "__builtin_unpredictable": true,
	"__builtin_constant_p": true, "__builtin_choose_expr": true,
	"__builtin_types_compatible_p": true, "__builtin_assume": true, "__builtin_unreachable": true,
	"__builtin_memcpy": true, "__builtin___memcpy_chk": true,
	"__builtin_memmove": true, "__builtin___memmove_chk": true,
	"__builtin_memset": true, "__builtin___memset_chk": true,
	"__builtin_memcmp": true, "__builtin_strlen": true,
	"__builtin_strcmp": true, "__builtin_strncmp": true,
	"__builtin_strcpy": true, "__builtin___strcpy_chk": true,
	"__builtin_strncpy": true, "__builtin___strncpy_chk": true,
	"__builtin_strcat": true, "__builtin___strcat_chk": true,
	"__builtin_strncat": true, "__builtin___strncat_chk": true,
	"__builtin_stpcpy": true, "__builtin___stpcpy_chk": true,
	"__builtin_stpncpy": true, "__builtin___stpncpy_chk": true,
	"__builtin_strlcpy": true, "__builtin___strlcpy_chk": true,
	"__builtin_strlcat": true, "__builtin___strlcat_chk": true,
	"__builtin_strchr": true, "__builtin_strrchr": true, "__builtin_strstr": true,
	"__builtin_bzero": true, "__builtin_bcmp": true,
	"__builtin_clz": true, "__builtin_clzl": true, "__builtin_clzll": true, "__builtin_clzs": true,
	"__builtin_ctz": true, "__builtin_ctzl": true, "__builtin_ctzll": true, "__builtin_ctzs": true,
	"__builtin_ffs": true, "__builtin_ffsl": true, "__builtin_ffsll": true,
	"__builtin_popcount": true, "__builtin_popcountl": true, "__builtin_popcountll": true,
	"__builtin_parity": true, "__builtin_parityl": true, "__builtin_parityll": true,
	"__builtin_bswap16": true, "__builtin_bswap32": true, "__builtin_bswap64": true,
	"__builtin_bitreverse8": true, "__builtin_bitreverse16": true,
	"__builtin_bitreverse32": true, "__builtin_bitreverse64": true,
	"__builtin_rotateleft8": true, "__builtin_rotateleft16": true,
	"__builtin_rotateleft32": true, "__builtin_rotateleft64": true,
	"__builtin_rotateright8": true, "__builtin_rotateright16": true,
	"__builtin_rotateright32": true, "__builtin_rotateright64": true,
	"__builtin_abs": true, "__builtin_labs": true, "__builtin_llabs": true,
	"__builtin_fabs": true, "__builtin_fabsf": true, "__builtin_fabsl": true,
	"__builtin_sqrt": true, "__builtin_sqrtf": true, "__builtin_sqrtl": true,
	"__builtin_sin": true, "__builtin_sinf": true, "__builtin_sinl": true,
	"__builtin_cos": true, "__builtin_cosf": true, "__builtin_cosl": true,
	"__builtin_floor": true, "__builtin_floorf": true, "__builtin_floorl": true,
	"__builtin_ceil": true, "__builtin_ceilf": true, "__builtin_ceill": true,
	"__builtin_round": true, "__builtin_roundf": true, "__builtin_roundl": true,
	"__builtin_trunc": true, "__builtin_truncf": true, "__builtin_truncl": true,
	"__builtin_fma": true, "__builtin_fmaf": true, "__builtin_fmal": true,
	"__builtin_fmax": true, "__builtin_fmaxf": true, "__builtin_fmaxl": true,
	"__builtin_fmin": true, "__builtin_fminf": true, "__builtin_fminl": true,
	"__builtin_copysign": true, "__builtin_copysignf": true, "__builtin_copysignl": true,
	"__builtin_isnan": true, "__builtin_isinf": true, "__builtin_isfinite": true,
	"__builtin_isnormal": true, "__builtin_signbit": true, "__builtin_fpclassify": true,
	"__builtin_inf": true, "__builtin_inff": true, "__builtin_nan": true, "__builtin_nanf": true,
	"__builtin_add_overflow": true, "__builtin_sub_overflow": true, "__builtin_mul_overflow": true,
	"__builtin_sadd_overflow": true, "__builtin_saddl_overflow": true, "__builtin_saddll_overflow": true,
	"__builtin_uadd_overflow": true, "__builtin_uaddl_overflow": true, "__builtin_uaddll_overflow": true,
	"__builtin_ssub_overflow": true, "__builtin_ssubl_overflow": true, "__builtin_ssubll_overflow": true,
	"__builtin_usub_overflow": true, "__builtin_usubl_overflow": true, "__builtin_usubll_overflow": true,
	"__builtin_smul_overflow": true, "__builtin_smull_overflow": true, "__builtin_smulll_overflow": true,
	"__builtin_umul_overflow": true, "__builtin_umull_overflow": true, "__builtin_umulll_overflow": true,
}
