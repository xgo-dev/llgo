package llvm

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/xgo-dev/llgo/internal/lir"
)

const (
	pclnFlagSkip      uint32 = 1 << 0
	pclnFlagMainEntry uint32 = 1 << 1
)

type pclnLineEntry struct {
	pcOff   uint32
	fileIdx uint32
	line    uint32
}

type pclnInlRange struct {
	startOff    uint32
	endOff      uint32
	nameIdx     uint32
	callFileIdx uint32
	callLine    uint32
	parentIdx   int32 // -1 = direct child of enclosing func
}

type pclnFuncRecord struct {
	asmSym    string
	origSym   string
	goName    string
	addr      uint64
	fnSize    uint32
	flags     uint32
	isCOMDAT  bool
	elfGroup  string
	files     []string
	fileIndex map[string]uint32
	lines     []pclnLineEntry
	inlNames  []string
	inlIndex  map[string]uint32
	inlRanges []pclnInlRange
}

func (f *pclnFuncRecord) internFile(path string) uint32 {
	path = cleanPCLNFile(path)
	if f.fileIndex == nil {
		f.fileIndex = make(map[string]uint32, 4)
	}
	if idx, ok := f.fileIndex[path]; ok {
		return idx
	}
	idx := uint32(len(f.files))
	f.files = append(f.files, path)
	f.fileIndex[path] = idx
	return idx
}

func (f *pclnFuncRecord) internInlName(name string) uint32 {
	if f.inlIndex == nil {
		f.inlIndex = make(map[string]uint32, 4)
	}
	if idx, ok := f.inlIndex[name]; ok {
		return idx
	}
	idx := uint32(len(f.inlNames))
	f.inlNames = append(f.inlNames, name)
	f.inlIndex[name] = idx
	return idx
}

func shouldEmitPCLN(rt resolvedTarget, cgu *lir.CGU) bool {
	if cgu == nil || rt.isEmbedded || rt.isWasm {
		return false
	}
	if !rt.isMachO && !rt.isELF && !rt.isCOFF {
		return false
	}
	// LLVM's RISC-V textual assembler rejects quoted Go symbol operands on
	// call/tail instructions emitted by clang -S; skip .s round-tripping there.
	if strings.HasPrefix(rt.triple, "riscv") {
		return false
	}
	// Only emit PCLN when CGU carries debug metadata (all real native Go
	// packages and the runtime unit enable DebugInfo on native OS) or is the
	// synthetic entry CGU ("llgo.entry.main") requiring pclnFlagMainEntry.
	if cgu.Debug == nil && cgu.ID != "llgo.entry.main" {
		return false
	}
	for _, fn := range cgu.Funcs {
		if fn != nil && fn.NumBlocks() > 0 {
			return true
		}
	}
	return false
}

func supportsPCLNRuntimeHooks(rt resolvedTarget) bool {
	return !rt.isEmbedded && !rt.isWasm && (rt.isMachO || rt.isELF || rt.isCOFF)
}

func (e *emitter) emitPCLNBoundsOverrideBody(fs *funcState) bool {
	if !supportsPCLNRuntimeHooks(e.rt) {
		return false
	}
	sym := fs.fn.Spec.Sym
	if sym != "runtime.rtPCLNStart" && sym != "runtime.rtPCLNEnd" {
		return false
	}
	isStart := sym == "runtime.rtPCLNStart"
	intTy := e.rt.addrIntType
	var targetSym string
	switch {
	case e.rt.isMachO:
		if isStart {
			targetSym = "\x01section$start$__DATA$__llgo_pcln"
		} else {
			targetSym = "\x01section$end$__DATA$__llgo_pcln"
		}
		e.refExtGlobals[targetSym] = true
	case e.rt.isELF:
		if isStart {
			targetSym = "__start_llgo_pcln"
			e.pclnNeedELFStart = true
		} else {
			targetSym = "__stop_llgo_pcln"
			e.pclnNeedELFEnd = true
		}
	case e.rt.isCOFF:
		if isStart {
			targetSym = "__llgo_pcln_a"
			e.pclnNeedCOFFA = true
		} else {
			targetSym = "__llgo_pcln_z"
			e.pclnNeedCOFFZ = true
		}
	default:
		return false
	}
	e.out.WriteString("entry:\n  ret ")
	e.out.WriteString(intTy)
	e.out.WriteString(" ptrtoint (ptr ")
	e.out.WriteString(quoteSym(targetSym))
	e.out.WriteString(" to ")
	e.out.WriteString(intTy)
	e.out.WriteString(")\n")
	return true
}

func (e *emitter) emitPCLNSectionDecls() {
	if e.pclnNeedELFStart {
		e.out.WriteString("@__start_llgo_pcln = extern_weak global [0 x i8]\n")
	}
	if e.pclnNeedELFEnd {
		e.out.WriteString("@__stop_llgo_pcln = extern_weak global [0 x i8]\n")
	}
	if e.pclnNeedCOFFA {
		e.out.WriteString("@__llgo_pcln_a = internal constant [0 x i8] zeroinitializer, section \".llgo_pcln$a\", align ")
		e.out.WriteString(strconv.FormatInt(e.rt.addrSize, 10))
		e.out.WriteByte('\n')
	}
	if e.pclnNeedCOFFZ {
		e.out.WriteString("@__llgo_pcln_z = internal constant [0 x i8] zeroinitializer, section \".llgo_pcln$z\", align ")
		e.out.WriteString(strconv.FormatInt(e.rt.addrSize, 10))
		e.out.WriteByte('\n')
	}
}

func (e *emitter) emitPanicTraceBeforeUnwindCall(fs *funcState, v *lir.Value) {
	if !supportsPCLNRuntimeHooks(e.rt) || v == nil || v.NumArgs() < 1 {
		return
	}
	if v.AuxSym != "_Unwind_ForcedUnwind" || fs.fn.Spec.Sym == "runtime.ehRaiseGoexit" {
		return
	}
	const hook = "__llgo_rt_capture_panic_stack"
	e.registerIntrinsic(hook, "void", []string{"ptr"}, nil)
	e.out.WriteString("  call void ")
	e.out.WriteString(quoteSym(hook))
	e.out.WriteString("(ptr ")
	e.out.WriteString(fs.valExpr[int(v.ArgID(0))])
	e.out.WriteString(") nounwind\n")
}

// formatGoFuncName converts an internal LLGo linker symbol into standard Go
// runtime symbol syntax:
//   - "(*pkg/path.Type).Method" -> "pkg/path.(*Type).Method"
//   - "(pkg/path.Type).Method"  -> "pkg/path.Type.Method"
//   - "main.main$func1"         -> "main.main.func1"
//   - "main.main$func1$func2"   -> "main.main.func1.2"
//   - "pkg.F$resume" / "$coro"  -> "pkg.F"
//   - C entry "main" in llgo.entry.main -> "runtime.main"
func formatGoFuncName(cguID, sym string) string {
	if sym == "main" && cguID == "llgo.entry.main" {
		return "runtime.main"
	}
	s := sym
	for {
		switch {
		case strings.HasSuffix(s, "$rescoro"):
			s = strings.TrimSuffix(s, "$rescoro")
		case strings.HasSuffix(s, "$resume"):
			s = strings.TrimSuffix(s, "$resume")
		case strings.HasSuffix(s, "$coro"):
			s = strings.TrimSuffix(s, "$coro")
		default:
			goto doneCoro
		}
	}
doneCoro:
	if strings.HasPrefix(s, "(") {
		if closeIdx := findMatchingParen(s); closeIdx > 1 && closeIdx+1 < len(s) && s[closeIdx+1] == '.' {
			recv := s[1:closeIdx]
			rest := s[closeIdx+2:]
			isPtr := false
			if strings.HasPrefix(recv, "*") {
				isPtr = true
				recv = recv[1:]
			}
			if pkg, typ, ok := splitPkgAndType(recv); ok {
				if isPtr {
					s = pkg + ".(*" + typ + ")." + rest
				} else {
					s = pkg + "." + typ + "." + rest
				}
			}
		}
	}
	if strings.Contains(s, "$func") {
		var sb strings.Builder
		sb.Grow(len(s))
		first := true
		for {
			idx := strings.Index(s, "$func")
			if idx < 0 {
				sb.WriteString(s)
				break
			}
			sb.WriteString(s[:idx])
			if first {
				sb.WriteString(".func")
				first = false
			} else {
				sb.WriteByte('.')
			}
			s = s[idx+len("$func"):]
		}
		s = sb.String()
	}
	return s
}

func findMatchingParen(s string) int {
	depth := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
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

// splitPkgAndType splits "pkg/path.Type[args]" into ("pkg/path", "Type[args]").
func splitPkgAndType(recv string) (pkg, typ string, ok bool) {
	head := recv
	if br := strings.IndexByte(recv, '['); br >= 0 {
		head = recv[:br]
	}
	slash := strings.LastIndexByte(head, '/')
	searchFrom := 0
	if slash >= 0 {
		searchFrom = slash + 1
	}
	dot := strings.IndexByte(head[searchFrom:], '.')
	if dot <= 0 {
		return "", "", false
	}
	splitPos := searchFrom + dot
	return recv[:splitPos], recv[splitPos+1:], true
}

func classifyPCLNFlags(cguID, sym string) uint32 {
	if sym == "main" && cguID == "llgo.entry.main" {
		return pclnFlagMainEntry
	}
	if strings.HasSuffix(sym, "$deferUnwind") || strings.HasSuffix(sym, "$resumeUnwind") {
		return pclnFlagSkip
	}
	switch sym {
	case "runtime.rtRuntimeErrorPanic",
		"runtime.checkNil",
		"runtime.checkBounds",
		"runtime.checkSliceBounds",
		"runtime.panicdivide",
		"runtime.panicshift",
		"runtime.panicSliceConvert",
		"runtime.panicunsafeslicelen",
		"runtime.panicunsafeslicenilptr",
		"runtime.panicunsafestringlen",
		"runtime.panicunsafestringnilptr",
		"runtime.ehBacktrace",
		"runtime.ehBacktraceCallback",
		"__llgo_rt_capture_panic_stack",
		"__llgo_rt_bind_panic_stack",
		"runtime.rtCapturePanicStack",
		"runtime.rtBindPanicStack":
		return pclnFlagSkip
	}
	return 0
}

func cleanPCLNFile(path string) string {
	path = strings.ReplaceAll(path, "\\", "/")
	for strings.HasPrefix(path, "./") {
		path = path[2:]
	}
	if path == "" || path == "." {
		return ""
	}
	return path
}

func appendULEB128(dst []byte, v uint64) []byte {
	for {
		b := byte(v & 0x7f)
		v >>= 7
		if v != 0 {
			b |= 0x80
		}
		dst = append(dst, b)
		if v == 0 {
			return dst
		}
	}
}

func appendPCLNString(dst []byte, s string) []byte {
	dst = appendULEB128(dst, uint64(len(s)))
	return append(dst, s...)
}

// encodePCLNPayload encodes one function's metadata into a compact, pointer-free,
// self-contained read-only byte blob decoded in O(1) without heap allocation.
func encodePCLNPayload(f *pclnFuncRecord) []byte {
	var buf []byte
	buf = appendPCLNString(buf, f.goName)

	buf = appendULEB128(buf, uint64(len(f.files)))
	for _, fp := range f.files {
		buf = appendPCLNString(buf, fp)
	}

	// Sort and collapse consecutive identical (fileIdx, line) entries.
	lines := slices.Clone(f.lines)
	slices.SortFunc(lines, func(a, b pclnLineEntry) int {
		if a.pcOff != b.pcOff {
			if a.pcOff < b.pcOff {
				return -1
			}
			return 1
		}
		return 0
	})
	compact := lines[:0]
	for _, le := range lines {
		if len(compact) > 0 {
			last := &compact[len(compact)-1]
			if last.pcOff == le.pcOff {
				*last = le
				continue
			}
			if last.fileIdx == le.fileIdx && last.line == le.line {
				continue
			}
		}
		compact = append(compact, le)
	}
	buf = appendULEB128(buf, uint64(len(compact)))
	var prevPC uint32
	for i, le := range compact {
		delta := le.pcOff
		if i > 0 {
			delta = le.pcOff - prevPC
		}
		prevPC = le.pcOff
		buf = appendULEB128(buf, uint64(delta))
		buf = appendULEB128(buf, uint64(le.fileIdx))
		buf = appendULEB128(buf, uint64(le.line))
	}

	buf = appendULEB128(buf, uint64(len(f.inlNames)))
	for _, name := range f.inlNames {
		buf = appendPCLNString(buf, name)
	}

	buf = appendULEB128(buf, uint64(len(f.inlRanges)))
	for _, r := range f.inlRanges {
		buf = appendULEB128(buf, uint64(r.startOff))
		buf = appendULEB128(buf, uint64(r.endOff))
		buf = appendULEB128(buf, uint64(r.nameIdx))
		buf = appendULEB128(buf, uint64(r.callFileIdx))
		buf = appendULEB128(buf, uint64(r.callLine))
		parentPlus1 := uint64(0)
		if r.parentIdx >= 0 {
			parentPlus1 = uint64(r.parentIdx) + 1
		}
		buf = appendULEB128(buf, parentPlus1)
	}
	return buf
}

func quoteAsmSym(sym string) string {
	simple := len(sym) > 0
	for i := 0; i < len(sym); i++ {
		c := sym[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') ||
			(c >= '0' && c <= '9') || c == '_' || c == '.' || c == '$'
		if !ok || (i == 0 && c >= '0' && c <= '9') {
			simple = false
			break
		}
	}
	if simple {
		return sym
	}
	var sb strings.Builder
	sb.Grow(len(sym) + 2)
	sb.WriteByte('"')
	for i := 0; i < len(sym); i++ {
		if sym[i] == '"' || sym[i] == '\\' {
			sb.WriteByte('\\')
		}
		sb.WriteByte(sym[i])
	}
	sb.WriteByte('"')
	return sb.String()
}

func emitAsmBytes(sb *strings.Builder, data []byte) {
	for i := 0; i < len(data); i += 16 {
		end := min(i+16, len(data))
		sb.WriteString("\t.byte\t")
		for j := i; j < end; j++ {
			if j > i {
				sb.WriteByte(',')
			}
			sb.WriteString(strconv.Itoa(int(data[j])))
		}
		sb.WriteByte('\n')
	}
}

// formatPCLNAsm emits dead-strippable per-function .llgo_pcln index entries and
// compact read-only payloads matching the target object format (Mach-O
// live_support, ELF SHF_LINK_ORDER, COFF associative).
func formatPCLNAsm(rt resolvedTarget, funcs []*pclnFuncRecord) string {
	if len(funcs) == 0 {
		return ""
	}
	sorted := slices.Clone(funcs)
	slices.SortFunc(sorted, func(a, b *pclnFuncRecord) int {
		return strings.Compare(a.asmSym, b.asmSym)
	})

	ptrDir := "\t.quad\t"
	ptrAlign := "3"
	if rt.addrSize == 4 {
		ptrDir = "\t.long\t"
		ptrAlign = "2"
	}

	var sb strings.Builder
	sb.WriteByte('\n')
	for i, f := range sorted {
		payload := encodePCLNPayload(f)
		qSym := quoteAsmSym(f.asmSym)
		switch {
		case rt.isMachO:
			payLbl := fmt.Sprintf("l_llgo_pclnp_%d", i)
			entLbl := fmt.Sprintf("l_llgo_pclne_%d", i)
			sb.WriteString("\t.section\t__TEXT,__const\n")
			sb.WriteString("\t.p2align\t0\n")
			sb.WriteString(payLbl)
			sb.WriteString(":\n")
			emitAsmBytes(&sb, payload)

			sb.WriteString("\t.section\t__DATA,__llgo_pcln,regular,live_support\n")
			sb.WriteString("\t.p2align\t")
			sb.WriteString(ptrAlign)
			sb.WriteByte('\n')
			sb.WriteString(entLbl)
			sb.WriteString(":\n")
			sb.WriteString(ptrDir)
			sb.WriteString(qSym)
			sb.WriteByte('\n')
			sb.WriteString(ptrDir)
			sb.WriteString(payLbl)
			sb.WriteByte('\n')
			sb.WriteString("\t.long\t")
			sb.WriteString(strconv.FormatUint(uint64(f.fnSize), 10))
			sb.WriteByte('\n')
			sb.WriteString("\t.long\t")
			sb.WriteString(strconv.FormatUint(uint64(f.flags), 10))
			sb.WriteByte('\n')

		case rt.isELF:
			payLbl := fmt.Sprintf(".Lllgo_pclnp_%d", i)
			if f.elfGroup != "" {
				qGrp := quoteAsmSym(f.elfGroup)
				fmt.Fprintf(&sb, "\t.section\t.rodata.llgo_pcln.%d,\"aG\",%%progbits,%s,comdat\n", i, qGrp)
			} else {
				fmt.Fprintf(&sb, "\t.section\t.rodata.llgo_pcln.%d,\"a\",%%progbits\n", i)
			}
			sb.WriteString("\t.p2align\t0\n")
			sb.WriteString(payLbl)
			sb.WriteString(":\n")
			emitAsmBytes(&sb, payload)

			if f.elfGroup != "" {
				qGrp := quoteAsmSym(f.elfGroup)
				fmt.Fprintf(&sb, "\t.section\tllgo_pcln,\"aoG\",%%progbits,%s,%s,comdat\n", qSym, qGrp)
			} else {
				fmt.Fprintf(&sb, "\t.section\tllgo_pcln,\"ao\",%%progbits,%s\n", qSym)
			}
			sb.WriteString("\t.p2align\t")
			sb.WriteString(ptrAlign)
			sb.WriteByte('\n')
			sb.WriteString(ptrDir)
			sb.WriteString(qSym)
			sb.WriteByte('\n')
			sb.WriteString(ptrDir)
			sb.WriteString(payLbl)
			sb.WriteByte('\n')
			sb.WriteString("\t.long\t")
			sb.WriteString(strconv.FormatUint(uint64(f.fnSize), 10))
			sb.WriteByte('\n')
			sb.WriteString("\t.long\t")
			sb.WriteString(strconv.FormatUint(uint64(f.flags), 10))
			sb.WriteByte('\n')

		case rt.isCOFF:
			payLbl := fmt.Sprintf(".Lllgo_pclnp_%d", i)
			if f.isCOMDAT {
				fmt.Fprintf(&sb, "\t.section\t.rdata,\"dr\",associative,%s\n", qSym)
			} else {
				sb.WriteString("\t.section\t.rdata,\"dr\"\n")
			}
			sb.WriteString("\t.p2align\t0\n")
			sb.WriteString(payLbl)
			sb.WriteString(":\n")
			emitAsmBytes(&sb, payload)

			if f.isCOMDAT {
				fmt.Fprintf(&sb, "\t.section\t.llgo_pcln$m,\"dr\",associative,%s\n", qSym)
			} else {
				sb.WriteString("\t.section\t.llgo_pcln$m,\"dr\"\n")
			}
			sb.WriteString("\t.p2align\t")
			sb.WriteString(ptrAlign)
			sb.WriteByte('\n')
			sb.WriteString(ptrDir)
			sb.WriteString(qSym)
			sb.WriteByte('\n')
			sb.WriteString(ptrDir)
			sb.WriteString(payLbl)
			sb.WriteByte('\n')
			sb.WriteString("\t.long\t")
			sb.WriteString(strconv.FormatUint(uint64(f.fnSize), 10))
			sb.WriteByte('\n')
			sb.WriteString("\t.long\t")
			sb.WriteString(strconv.FormatUint(uint64(f.flags), 10))
			sb.WriteByte('\n')
		}
	}
	if rt.isMachO {
		sb.WriteString("\n.subsections_via_symbols\n")
	}
	return sb.String()
}

// stripDebugSectionsFromAsm removes DWARF/CodeView debug sections and .loc/.file
// directives from assembly emitted under internal LineTablesOnly mode when the
// caller did not request -g DebugInfo, leaving all executable code, EH CFI/SEH,
// and data sections completely intact.
func stripDebugSectionsFromAsm(asmText string) string {
	var sb strings.Builder
	sb.Grow(len(asmText))
	inDebugSec := false

	start := 0
	for start < len(asmText) {
		nl := strings.IndexByte(asmText[start:], '\n')
		var line string
		if nl < 0 {
			line = asmText[start:]
			start = len(asmText)
		} else {
			line = asmText[start : start+nl+1]
			start += nl + 1
		}
		trimmed := strings.TrimSpace(line)
		if isSectionDirective(trimmed) {
			inDebugSec = isDebugSectionDirective(trimmed)
			if inDebugSec {
				continue
			}
			sb.WriteString(line)
			continue
		}
		if strings.HasPrefix(trimmed, ".subsections_via_symbols") {
			inDebugSec = false
			sb.WriteString(line)
			continue
		}
		if inDebugSec {
			continue
		}
		if isInlineDebugDirective(trimmed) {
			continue
		}
		sb.WriteString(line)
	}
	return sb.String()
}

func isSectionDirective(trimmed string) bool {
	switch {
	case strings.HasPrefix(trimmed, ".section"),
		trimmed == ".text" || strings.HasPrefix(trimmed, ".text ") || strings.HasPrefix(trimmed, ".text\t"),
		trimmed == ".data" || strings.HasPrefix(trimmed, ".data ") || strings.HasPrefix(trimmed, ".data\t"),
		trimmed == ".bss" || strings.HasPrefix(trimmed, ".bss ") || strings.HasPrefix(trimmed, ".bss\t"),
		trimmed == ".rodata" || strings.HasPrefix(trimmed, ".rodata ") || strings.HasPrefix(trimmed, ".rodata\t"),
		trimmed == ".const" || strings.HasPrefix(trimmed, ".const ") || strings.HasPrefix(trimmed, ".const\t"),
		trimmed == ".const_data" || strings.HasPrefix(trimmed, ".const_data ") || strings.HasPrefix(trimmed, ".const_data\t"),
		trimmed == ".cstring" || strings.HasPrefix(trimmed, ".cstring ") || strings.HasPrefix(trimmed, ".cstring\t"),
		strings.HasPrefix(trimmed, ".literal4"),
		strings.HasPrefix(trimmed, ".literal8"),
		strings.HasPrefix(trimmed, ".literal16"),
		strings.HasPrefix(trimmed, ".mod_init_func"),
		strings.HasPrefix(trimmed, ".init_array"),
		strings.HasPrefix(trimmed, ".fini_array"),
		strings.HasPrefix(trimmed, ".zerofill"):
		return true
	}
	return false
}

func isDebugSectionDirective(trimmed string) bool {
	if !strings.HasPrefix(trimmed, ".section") {
		return false
	}
	rest := strings.TrimSpace(trimmed[len(".section"):])
	rest = strings.TrimPrefix(rest, `"`)
	return strings.HasPrefix(rest, "__DWARF,") ||
		strings.HasPrefix(rest, ".debug_") ||
		strings.HasPrefix(rest, ".debug$")
}

func isInlineDebugDirective(trimmed string) bool {
	if strings.HasPrefix(trimmed, ".loc ") || strings.HasPrefix(trimmed, ".loc\t") ||
		strings.HasPrefix(trimmed, ".cv_loc") || strings.HasPrefix(trimmed, ".cv_file") ||
		strings.HasPrefix(trimmed, ".cv_inline") || strings.HasPrefix(trimmed, ".cv_fpo") ||
		strings.HasPrefix(trimmed, ".cv_linetable") || strings.HasPrefix(trimmed, ".cv_stringtable") ||
		strings.HasPrefix(trimmed, ".cv_def_range") {
		return true
	}
	if strings.HasPrefix(trimmed, ".file ") || strings.HasPrefix(trimmed, ".file\t") {
		rest := strings.TrimSpace(trimmed[len(".file"):])
		if len(rest) > 0 && rest[0] >= '0' && rest[0] <= '9' {
			return true
		}
	}
	return false
}
