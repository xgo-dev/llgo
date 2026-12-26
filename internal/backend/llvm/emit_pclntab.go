package llvm

import (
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
	asmSym         string
	origSym        string
	goName         string
	addr           uint64
	fnSize         uint32
	flags          uint32
	symIdx         uint32
	funcSecIdx     int
	elfGroupSecIdx int
	isCOMDAT       bool
	elfGroup       string
	files          []string
	fileIndex      map[string]uint32
	lines          []pclnLineEntry
	inlNames       []string
	inlIndex       map[string]uint32
	inlRanges      []pclnInlRange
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
	if v.AuxSym != "_Unwind_ForcedUnwind" ||
		fs.fn.Spec.Sym == "runtime.ehRaiseGoexit" ||
		fs.fn.Spec.Sym == "runtime.ehRethrow" {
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
		"runtime.ehRaisePanicVal",
		"__llgo_rt_capture_panic_stack",
		"runtime.rtCapturePanicStack":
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
// self-contained read-only byte blob decoded without heap allocation (O(1) for
// the leading function name via rtPCLNEntryName; linear scan over the function's
// sorted line and inline-range entries for PC lookup and inline expansion).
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
