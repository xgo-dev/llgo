package irgate_test

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

type asmFormat uint8

const (
	asmFormatELF asmFormat = iota
	asmFormatMachO
	asmFormatCOFF
)

type asmArch uint8

const (
	asmArchARM64 asmArch = iota
	asmArchAMD64
)

type asmTargetInfo struct {
	name     string
	goos     string
	goarch   string
	triple   string
	format   asmFormat
	arch     asmArch
	wordSize int64
	addrSize int64
}

type parsedAsmCall struct {
	canonical string
	raw       string
	inst      string
	instIdx   int
}

type parsedAsmFunc struct {
	sym      string
	rawSym   string
	rawLines []string
	insts    []string
	calls    []parsedAsmCall
}

func (f *parsedAsmFunc) uniqueCallSyms() []string {
	var out []string
	for _, c := range f.calls {
		if !slices.Contains(out, c.canonical) {
			out = append(out, c.canonical)
		}
	}
	slices.Sort(out)
	return out
}

type parsedAsmModule struct {
	target asmTargetInfo
	funcs  map[string]*parsedAsmFunc
	order  []string
}

type parsedIRGlobal struct {
	sym      string
	raw      string
	isExtern bool
	tlsModel string
	align    int
}

type parsedIRFull struct {
	globals   map[string]*parsedIRGlobal
	decls     map[string]string
	declAttrs map[string][]string
	defAttrs  map[string][]string
}

type asmFuncContract struct {
	Sym               string
	MustCall          []string
	MustNotCall       []string
	MustNotCallPrefix []string
	MustMatchInst     []*regexp.Regexp
	MustNotMatchInst  []*regexp.Regexp
	InstOrder         []*regexp.Regexp
	MaxInsts          int
	IRAttrs           []string
	IRNotAttrs        []string
}

type irGlobalContract struct {
	Sym            string
	MustContain    []string
	MustNotContain []string
	TLSModel       string
	MinAlign       int
}

type irDeclContract struct {
	Sym             string
	RequireDeclOnly bool
	IRAttrs         []string
	IRNotAttrs      []string
}

var (
	reCMGlobalLine = regexp.MustCompile(`^@(?:"([^"]+)"|([A-Za-z0-9_.$]+))\s*=\s*(.*)$`)
	reCMAlign      = regexp.MustCompile(`\balign\s+(\d+)\b`)
	reCMTLSModel   = regexp.MustCompile(`\bthread_local(?:\(([^)]+)\)|\b)`)
	reCMAttrRef    = regexp.MustCompile(`#(\d+)\b`)
	reCMDeclareSym = regexp.MustCompile(`^declare\b[^@\n]*@(?:"([^"]+)"|([A-Za-z0-9_.$]+))\(`)
	reCMDefineSym  = regexp.MustCompile(`^define\b[^@\n]*@(?:"([^"]+)"|([A-Za-z0-9_.$]+))\(`)
)

func normalizeNewlines(s string) string {
	return strings.ReplaceAll(s, "\r\n", "\n")
}

// stripAsmComment removes inline comments outside double-quoted symbol names.
// ARM64 uses '#' for immediates (e.g. [x20, #60]), so '#' only comments on AMD64.
func stripAsmComment(line string, info asmTargetInfo) string {
	inQuote := false
	for i := 0; i < len(line); i++ {
		c := line[i]
		if c == '\\' && inQuote && i+1 < len(line) {
			i++
			continue
		}
		if c == '"' {
			inQuote = !inQuote
			continue
		}
		if inQuote {
			continue
		}
		if (c == '/' && i+1 < len(line) && line[i+1] == '/') || c == ';' || (info.arch == asmArchAMD64 && c == '#') {
			return line[:i]
		}
	}
	return line
}

func unquoteAsmSym(raw string) string {
	s := strings.TrimSpace(raw)
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		s = strings.ReplaceAll(s[1:len(s)-1], `\"`, `"`)
		s = strings.ReplaceAll(s, `\\`, `\`)
	}
	return s
}

func stripAsmPLTSuffix(raw string) string {
	s := strings.TrimSpace(raw)
	if idx := strings.Index(s, "@PLT"); idx >= 0 {
		s = s[:idx]
	} else if idx := strings.Index(s, "@plt"); idx >= 0 {
		s = s[:idx]
	}
	return s
}

func canonicalizeAsmSym(raw string, format asmFormat) string {
	s := unquoteAsmSym(stripAsmPLTSuffix(raw))
	if format == asmFormatMachO {
		s = strings.TrimPrefix(s, "_")
	}
	return s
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

func isFuncEndLabel(raw string, format asmFormat) bool {
	s := strings.TrimSpace(raw)
	return strings.HasPrefix(s, ".Lfunc_end") ||
		((format == asmFormatMachO || format == asmFormatCOFF) && strings.HasPrefix(s, "Lfunc_end"))
}

func isCOFFPrivateLabel(s string) bool {
	for _, pref := range []string{
		"LBB", "Ltmp", "Lfunc_begin", "Lfunc_end",
		"LCPI", "LJTI", "Leh_", "L__", "$L",
	} {
		if strings.HasPrefix(s, pref) {
			return true
		}
	}
	return false
}

func isLocalAsmSym(raw string, format asmFormat, allowDirSuffix bool) bool {
	s := strings.TrimSpace(raw)
	if s == "" {
		return true
	}
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		return false
	}
	if strings.HasPrefix(s, ".L") || isAllDigits(s) {
		return true
	}
	if allowDirSuffix && len(s) >= 2 && (s[len(s)-1] == 'f' || s[len(s)-1] == 'b') && isAllDigits(s[:len(s)-1]) {
		return true
	}
	if format == asmFormatMachO && !strings.HasPrefix(s, "_") && (strings.HasPrefix(s, "L") || strings.HasPrefix(s, "l")) {
		return true
	}
	return format == asmFormatCOFF && isCOFFPrivateLabel(s)
}

func isARM64RegOperand(op string) bool {
	s := strings.ToLower(strings.TrimSpace(op))
	if s == "sp" || s == "lr" || s == "fp" || s == "xzr" || s == "wzr" {
		return true
	}
	return len(s) >= 2 && (s[0] == 'x' || s[0] == 'w') && isAllDigits(s[1:])
}

func extractAsmLabel(code string) (string, bool) {
	if !strings.HasSuffix(code, ":") {
		return "", false
	}
	body := strings.TrimSpace(code[:len(code)-1])
	if body == "" {
		return "", false
	}
	if len(body) >= 2 && body[0] == '"' && body[len(body)-1] == '"' {
		for i := 1; i < len(body)-1; i++ {
			if body[i] == '\\' && i+1 < len(body)-1 {
				i++
				continue
			}
			if body[i] == '"' {
				return "", false
			}
		}
		return body, true
	}
	if strings.ContainsAny(body, " \t,()") {
		return "", false
	}
	return body, true
}

func classifySectionDirective(code string) (switchesSection bool, isText bool) {
	fields := strings.Fields(code)
	if len(fields) == 0 {
		return false, false
	}
	switch fields[0] {
	case ".text":
		return true, true
	case ".data", ".bss", ".rodata", ".tdata", ".tbss", ".rdata", ".pdata", ".xdata",
		".const", ".const_data", ".literal4", ".literal8", ".literal16", ".cstring",
		".addrsig", ".subsections_via_symbols":
		return true, false
	case ".section":
		rest := strings.TrimSpace(strings.TrimPrefix(code, ".section"))
		if rest == "" {
			return true, false
		}
		if strings.HasPrefix(rest, "__TEXT,__text") {
			return true, true
		}
		if strings.HasPrefix(rest, "__") {
			return true, false
		}
		secName := rest
		if idx := strings.IndexByte(secName, ','); idx >= 0 {
			secName = strings.TrimSpace(secName[:idx])
		}
		secName = strings.Trim(secName, `"`)
		if secName == ".text" || strings.HasPrefix(secName, ".text.") || strings.HasPrefix(secName, ".text$") ||
			strings.Contains(rest, `,"ax"`) || strings.Contains(rest, `,"axG"`) || strings.Contains(rest, `,"xr"`) {
			return true, true
		}
		return true, false
	default:
		return false, false
	}
}

func extractAsmCallTarget(inst string, info asmTargetInfo) (canonical, raw string, ok bool) {
	ws := strings.IndexAny(inst, " \t")
	if ws < 0 {
		return "", "", false
	}
	op := strings.ToLower(strings.TrimSpace(inst[:ws]))
	arg := strings.TrimSpace(inst[ws+1:])
	if arg == "" {
		return "", "", false
	}
	switch info.arch {
	case asmArchARM64:
		if op != "bl" && op != "b" && !strings.HasPrefix(op, "b.") {
			return "", "", false
		}
		if isARM64RegOperand(arg) || isLocalAsmSym(arg, info.format, true) {
			return "", "", false
		}
		rawSym := unquoteAsmSym(stripAsmPLTSuffix(arg))
		return canonicalizeAsmSym(arg, info.format), rawSym, true
	case asmArchAMD64:
		if op != "call" && op != "callq" && op != "jmp" && op != "jmpq" {
			return "", "", false
		}
		if strings.HasPrefix(arg, "*") {
			inner := strings.TrimPrefix(arg, "*")
			if idx := strings.Index(inner, "@GOTPCREL(%rip)"); idx > 0 {
				symPart := inner[:idx]
				return canonicalizeAsmSym(symPart, info.format), unquoteAsmSym(symPart), true
			}
			if strings.HasPrefix(inner, "__imp_") && strings.HasSuffix(inner, "(%rip)") {
				symPart := strings.TrimSuffix(strings.TrimPrefix(inner, "__imp_"), "(%rip)")
				return canonicalizeAsmSym(symPart, info.format), unquoteAsmSym(symPart), true
			}
			return "", "", false
		}
		if isLocalAsmSym(arg, info.format, true) {
			return "", "", false
		}
		rawSym := unquoteAsmSym(stripAsmPLTSuffix(arg))
		return canonicalizeAsmSym(arg, info.format), rawSym, true
	}
	return "", "", false
}

// parseTargetAsm parses clang -S output for ELF, Mach-O, and COFF targets into
// per-function instruction bodies and resolved direct/tail-call targets.
func parseTargetAsm(asm string, info asmTargetInfo) *parsedAsmModule {
	mod := &parsedAsmModule{target: info, funcs: make(map[string]*parsedAsmFunc)}
	inText := true
	var cur *parsedAsmFunc
	for _, rawLine := range strings.Split(normalizeNewlines(asm), "\n") {
		code := strings.TrimSpace(stripAsmComment(rawLine, info))
		if code == "" {
			continue
		}
		if switches, textSec := classifySectionDirective(code); switches {
			cur = nil
			inText = textSec
			continue
		}
		if strings.HasPrefix(code, ".") {
			if cur != nil {
				if strings.HasPrefix(code, ".size ") || code == ".cfi_endproc" || code == ".seh_endproc" {
					cur = nil
				} else if lbl, ok := extractAsmLabel(code); ok && isFuncEndLabel(lbl, info.format) {
					cur = nil
				}
			}
			continue
		}
		if lbl, ok := extractAsmLabel(code); ok {
			if isFuncEndLabel(lbl, info.format) {
				cur = nil
				continue
			}
			if !inText {
				continue
			}
			if isLocalAsmSym(lbl, info.format, false) {
				if cur != nil {
					cur.rawLines = append(cur.rawLines, rawLine)
				}
				continue
			}
			sym := canonicalizeAsmSym(lbl, info.format)
			fn := &parsedAsmFunc{sym: sym, rawSym: unquoteAsmSym(lbl), rawLines: []string{rawLine}}
			if _, exists := mod.funcs[sym]; !exists {
				mod.order = append(mod.order, sym)
			}
			mod.funcs[sym] = fn
			cur = fn
			continue
		}
		if cur == nil || !inText {
			continue
		}
		cur.rawLines = append(cur.rawLines, rawLine)
		idx := len(cur.insts)
		cur.insts = append(cur.insts, code)
		if canon, rawCallee, ok := extractAsmCallTarget(code, info); ok {
			cur.calls = append(cur.calls, parsedAsmCall{canonical: canon, raw: rawCallee, inst: code, instIdx: idx})
		}
	}
	return mod
}

func splitLLVMAttrTokens(s string) []string {
	var out []string
	var cur strings.Builder
	depth, inQuote := 0, false
	flush := func() {
		if cur.Len() > 0 {
			out = append(out, cur.String())
			cur.Reset()
		}
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '"' {
			inQuote = !inQuote
		} else if !inQuote {
			if c == '(' {
				depth++
			} else if c == ')' && depth > 0 {
				depth--
			} else if (c == ' ' || c == '\t' || c == ',') && depth == 0 {
				flush()
				continue
			}
		}
		cur.WriteByte(c)
	}
	flush()
	return out
}

func collectHeaderAttrTokens(header string, groups map[string]string) []string {
	var toks []string
	pre, post := header, ""
	if at := strings.IndexByte(header, '@'); at >= 0 {
		pre = header[:at]
		rest := header[at:]
		if lp := strings.IndexByte(rest, '('); lp >= 0 {
			depth, inQuote := 0, false
			for i := lp; i < len(rest); i++ {
				if rest[i] == '"' {
					inQuote = !inQuote
				} else if !inQuote {
					if rest[i] == '(' {
						depth++
					} else if rest[i] == ')' {
						depth--
						if depth == 0 {
							if strings.Contains(rest[lp+1:i], "swiftself") {
								toks = append(toks, "swiftself")
							}
							post = rest[i+1:]
							break
						}
					}
				}
			}
		}
	}
	toks = append(toks, splitLLVMAttrTokens(pre)...)
	toks = append(toks, splitLLVMAttrTokens(strings.TrimSuffix(strings.TrimSpace(post), "{"))...)
	for _, m := range reCMAttrRef.FindAllStringSubmatch(post, -1) {
		if body := groups[m[1]]; body != "" {
			toks = append(toks, splitLLVMAttrTokens(body)...)
		}
	}
	slices.Sort(toks)
	return slices.Compact(toks)
}

func parseIRFull(ir string) *parsedIRFull {
	norm := normalizeNewlines(ir)
	groups := parseIRAttrGroups(norm)
	out := &parsedIRFull{
		globals:   make(map[string]*parsedIRGlobal),
		decls:     make(map[string]string),
		declAttrs: make(map[string][]string),
		defAttrs:  make(map[string][]string),
	}
	for _, rawLine := range strings.Split(norm, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, ";") {
			continue
		}
		if strings.HasPrefix(line, "declare ") {
			if m := reCMDeclareSym.FindStringSubmatch(line); m != nil {
				sym := m[1]
				if sym == "" {
					sym = m[2]
				}
				out.decls[sym] = line
				out.declAttrs[sym] = collectHeaderAttrTokens(line, groups)
			}
			continue
		}
		if strings.HasPrefix(line, "define ") {
			if m := reCMDefineSym.FindStringSubmatch(line); m != nil {
				sym := m[1]
				if sym == "" {
					sym = m[2]
				}
				out.defAttrs[sym] = collectHeaderAttrTokens(line, groups)
			}
			continue
		}
		if strings.HasPrefix(line, "@") {
			if m := reCMGlobalLine.FindStringSubmatch(line); m != nil {
				sym := m[1]
				if sym == "" {
					sym = m[2]
				}
				rhs := m[3]
				g := &parsedIRGlobal{sym: sym, raw: line, isExtern: strings.HasPrefix(rhs, "external ") || strings.HasPrefix(rhs, "extern_weak ")}
				if tm := reCMTLSModel.FindStringSubmatch(rhs); tm != nil {
					if tm[1] != "" {
						g.tlsModel = tm[1]
					} else {
						g.tlsModel = "general"
					}
				}
				if am := reCMAlign.FindStringSubmatch(rhs); am != nil {
					if n, err := strconv.Atoi(am[1]); err == nil {
						g.align = n
					}
				}
				out.globals[sym] = g
			}
		}
	}
	return out
}

// collectEffectiveAsmBody returns fn's direct/tail calls and instructions plus
// those inside compiler-synthesized local OUTLINED_FUNCTION_* helpers so LLVM
// MachineOutliner under -Os cannot conceal forbidden calls or instructions.
func collectEffectiveAsmBody(asmMod *parsedAsmModule, fn *parsedAsmFunc) ([]parsedAsmCall, []string) {
	calls := slices.Clone(fn.calls)
	insts := slices.Clone(fn.insts)
	visited := map[string]bool{fn.sym: true}
	var walk func(curCalls []parsedAsmCall, via string)
	walk = func(curCalls []parsedAsmCall, via string) {
		for _, call := range curCalls {
			if !strings.HasPrefix(call.canonical, "OUTLINED_FUNCTION_") || visited[call.canonical] {
				continue
			}
			visited[call.canonical] = true
			helper := asmMod.funcs[call.canonical]
			if helper == nil {
				continue
			}
			tag := call.canonical
			if via != "" {
				tag = via + "->" + tag
			}
			for _, hi := range helper.insts {
				insts = append(insts, fmt.Sprintf("%s (%s)", hi, tag))
			}
			for _, hc := range helper.calls {
				calls = append(calls, parsedAsmCall{
					canonical: hc.canonical,
					raw:       hc.raw,
					inst:      fmt.Sprintf("%s (%s)", hc.inst, tag),
					instIdx:   call.instIdx,
				})
			}
			walk(helper.calls, tag)
		}
	}
	walk(fn.calls, "")
	return calls, insts
}

func checkAsmFuncContract(asmMod *parsedAsmModule, irMod *parsedIRFull, c asmFuncContract) []string {
	fn, ok := asmMod.funcs[c.Sym]
	if !ok || fn == nil {
		return []string{fmt.Sprintf("%s: missing symbol %q in compiled assembly (fail-closed)", asmMod.target.name, c.Sym)}
	}
	var errs []string
	effCalls, effInsts := collectEffectiveAsmBody(asmMod, fn)
	for _, want := range c.MustCall {
		if !slices.ContainsFunc(effCalls, func(call parsedAsmCall) bool { return call.canonical == want || call.raw == want }) {
			errs = append(errs, fmt.Sprintf("%s:%s: missing required call %q (calls=%v)", asmMod.target.name, c.Sym, want, fn.uniqueCallSyms()))
		}
	}
	for _, forbid := range c.MustNotCall {
		for _, call := range effCalls {
			if call.canonical == forbid || call.raw == forbid {
				errs = append(errs, fmt.Sprintf("%s:%s: forbidden call %q via %q", asmMod.target.name, c.Sym, forbid, call.inst))
			}
		}
	}
	for _, pref := range c.MustNotCallPrefix {
		for _, call := range effCalls {
			if strings.HasPrefix(call.canonical, pref) || strings.HasPrefix(call.raw, pref) {
				errs = append(errs, fmt.Sprintf("%s:%s: forbidden call prefix %q matched %q via %q", asmMod.target.name, c.Sym, pref, call.canonical, call.inst))
			}
		}
	}
	for _, re := range c.MustMatchInst {
		if !slices.ContainsFunc(effInsts, re.MatchString) {
			errs = append(errs, fmt.Sprintf("%s:%s: missing required instruction pattern /%s/", asmMod.target.name, c.Sym, re.String()))
		}
	}
	for _, re := range c.MustNotMatchInst {
		for _, inst := range effInsts {
			if re.MatchString(inst) {
				errs = append(errs, fmt.Sprintf("%s:%s: forbidden instruction pattern /%s/ matched %q", asmMod.target.name, c.Sym, re.String(), inst))
			}
		}
	}
	if len(c.InstOrder) > 0 {
		searchFrom := 0
		for step, re := range c.InstOrder {
			foundIdx := -1
			for i := searchFrom; i < len(fn.insts); i++ {
				if re.MatchString(fn.insts[i]) {
					foundIdx = i
					break
				}
			}
			if foundIdx < 0 {
				errs = append(errs, fmt.Sprintf("%s:%s: InstOrder[%d] /%s/ not found after inst index %d", asmMod.target.name, c.Sym, step, re.String(), searchFrom))
				break
			}
			searchFrom = foundIdx + 1
		}
	}
	if c.MaxInsts > 0 && len(fn.insts) > c.MaxInsts {
		errs = append(errs, fmt.Sprintf("%s:%s: instruction count %d exceeds MaxInsts %d", asmMod.target.name, c.Sym, len(fn.insts), c.MaxInsts))
	}
	if len(c.IRAttrs) > 0 || len(c.IRNotAttrs) > 0 {
		if irMod == nil {
			errs = append(errs, fmt.Sprintf("%s:%s: IR attribute contract requested without IR module", asmMod.target.name, c.Sym))
		} else if attrs, exists := irMod.defAttrs[c.Sym]; !exists {
			errs = append(errs, fmt.Sprintf("%s:%s: missing symbol definition in LLVM IR (fail-closed)", asmMod.target.name, c.Sym))
		} else {
			for _, want := range c.IRAttrs {
				if !slices.Contains(attrs, want) {
					errs = append(errs, fmt.Sprintf("%s:%s: IR definition missing attribute %q (got=%v)", asmMod.target.name, c.Sym, want, attrs))
				}
			}
			for _, forbid := range c.IRNotAttrs {
				if slices.Contains(attrs, forbid) {
					errs = append(errs, fmt.Sprintf("%s:%s: IR definition carries forbidden attribute %q (got=%v)", asmMod.target.name, c.Sym, forbid, attrs))
				}
			}
		}
	}
	return errs
}

func checkIRGlobalContract(irMod *parsedIRFull, targetName string, c irGlobalContract) []string {
	g, ok := irMod.globals[c.Sym]
	if !ok || g == nil {
		return []string{fmt.Sprintf("%s: missing IR global %q (fail-closed)", targetName, c.Sym)}
	}
	var errs []string
	for _, want := range c.MustContain {
		if !strings.Contains(g.raw, want) {
			errs = append(errs, fmt.Sprintf("%s: global %s missing %q in %q", targetName, c.Sym, want, g.raw))
		}
	}
	for _, forbid := range c.MustNotContain {
		if strings.Contains(g.raw, forbid) {
			errs = append(errs, fmt.Sprintf("%s: global %s contains forbidden %q in %q", targetName, c.Sym, forbid, g.raw))
		}
	}
	if c.TLSModel != "" && g.tlsModel != c.TLSModel {
		errs = append(errs, fmt.Sprintf("%s: global %s TLS model = %q, want %q (%s)", targetName, c.Sym, g.tlsModel, c.TLSModel, g.raw))
	}
	if c.MinAlign > 0 && g.align < c.MinAlign {
		errs = append(errs, fmt.Sprintf("%s: global %s align = %d, want >= %d (%s)", targetName, c.Sym, g.align, c.MinAlign, g.raw))
	}
	return errs
}

func checkIRDeclContract(irMod *parsedIRFull, targetName string, c irDeclContract) []string {
	var attrs []string
	var ok bool
	if c.RequireDeclOnly {
		attrs, ok = irMod.declAttrs[c.Sym]
	} else {
		attrs, ok = irMod.defAttrs[c.Sym]
		if !ok {
			attrs, ok = irMod.declAttrs[c.Sym]
		}
	}
	if !ok {
		return []string{fmt.Sprintf("%s: missing IR decl/def %q (fail-closed)", targetName, c.Sym)}
	}
	var errs []string
	for _, want := range c.IRAttrs {
		if !slices.Contains(attrs, want) {
			errs = append(errs, fmt.Sprintf("%s: IR %s missing attribute %q (got=%v)", targetName, c.Sym, want, attrs))
		}
	}
	for _, forbid := range c.IRNotAttrs {
		if slices.Contains(attrs, forbid) {
			errs = append(errs, fmt.Sprintf("%s: IR %s carries forbidden attribute %q (got=%v)", targetName, c.Sym, forbid, attrs))
		}
	}
	return errs
}
