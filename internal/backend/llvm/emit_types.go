package llvm

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/target"
)

func (e *emitter) llvmType(id lir.TypeID) (string, error) {
	if int(id) < len(e.typeCache) && e.typeCache[id] != "" {
		return e.typeCache[id], nil
	}
	pt := e.cgu.Type(id)
	var s string
	switch pt.Kind() {
	case lir.PhysVoid:
		s = "void"
	case lir.PhysI1:
		s = "i1"
	case lir.PhysI8:
		s = "i8"
	case lir.PhysI16:
		s = "i16"
	case lir.PhysI32:
		s = "i32"
	case lir.PhysI64:
		s = "i64"
	case lir.PhysF32:
		s = "float"
	case lir.PhysF64:
		s = "double"
	case lir.PhysPtr:
		s = "ptr"
	case lir.PhysVec:
		if pt.ArrayLen() <= 0 {
			return "", fmt.Errorf("llvm: PhysVec type[%d] must have positive length, got %d", id, pt.ArrayLen())
		}
		elem := pt.Elem()
		if !elem.IsScalar() {
			return "", fmt.Errorf("llvm: PhysVec type[%d] element must be scalar, got %s", id, elem.Kind())
		}
		elemStr, err := e.llvmType(elem.ID())
		if err != nil {
			return "", err
		}
		s = fmt.Sprintf("<%d x %s>", pt.ArrayLen(), elemStr)
	case lir.PhysArray:
		elemStr, err := e.llvmType(pt.Elem().ID())
		if err != nil {
			return "", err
		}
		s = fmt.Sprintf("[%d x %s]", pt.ArrayLen(), elemStr)
	case lir.PhysStruct:
		n := pt.NumFields()
		if n == 0 {
			if pt.IsPacked() {
				s = "<{}>"
			} else {
				s = "{}"
			}
		} else {
			var sb strings.Builder
			if pt.IsPacked() {
				sb.WriteString("<{ ")
			} else {
				sb.WriteString("{ ")
			}
			for i := 0; i < n; i++ {
				if i > 0 {
					sb.WriteString(", ")
				}
				ft, err := e.llvmType(pt.FieldID(i))
				if err != nil {
					return "", err
				}
				sb.WriteString(ft)
			}
			if pt.IsPacked() {
				sb.WriteString(" }>")
			} else {
				sb.WriteString(" }")
			}
			s = sb.String()
		}
	default:
		return "", fmt.Errorf("llvm: unsupported PhysKind %v", pt.Kind())
	}
	e.typeCache[id] = s
	return s, nil
}

func (e *emitter) intrinsicTypeSuffix(id lir.TypeID) (string, error) {
	pt := e.cgu.Type(id)
	switch pt.Kind() {
	case lir.PhysI1:
		return "i1", nil
	case lir.PhysI8:
		return "i8", nil
	case lir.PhysI16:
		return "i16", nil
	case lir.PhysI32:
		return "i32", nil
	case lir.PhysI64:
		return "i64", nil
	case lir.PhysF32:
		return "f32", nil
	case lir.PhysF64:
		return "f64", nil
	case lir.PhysPtr:
		return "p0", nil
	case lir.PhysVec:
		elemSuf, err := e.intrinsicTypeSuffix(pt.Elem().ID())
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("v%d%s", pt.ArrayLen(), elemSuf), nil
	default:
		return "", fmt.Errorf("llvm: cannot derive intrinsic type suffix for %s", pt.Kind())
	}
}
func (e *emitter) funcReturnHeader(spec *lir.FuncSpec) (string, error) {
	retTy, err := e.funcReturnType(spec.Sig)
	if err != nil {
		return "", err
	}
	if spec.HasAttr(lir.AttrRetNonNull) && retTy == "ptr" {
		return "nonnull ptr", nil
	}
	return retTy, nil
}

func blockLabel(bi int) string {
	if bi == 0 {
		return "entry"
	}
	return "b" + strconv.Itoa(bi)
}

func (fs *funcState) nextTmp(prefix string) string {
	fs.tmpCounter++
	return fmt.Sprintf("%%%s.%d", prefix, fs.tmpCounter)
}

func (e *emitter) funcReturnType(sig lir.FuncSig) (string, error) {
	switch len(sig.Results) {
	case 0:
		return "void", nil
	case 1:
		return e.llvmType(sig.Results[0])
	default:
		plan := e.cgu.PlanGoResultTuple(sig.Results)
		var sb strings.Builder
		if plan.Packed {
			sb.WriteString("<{ ")
		} else {
			sb.WriteString("{ ")
		}
		for i, f := range plan.Fields {
			if i > 0 {
				sb.WriteString(", ")
			}
			if f.IsPadding {
				sb.WriteString(fmt.Sprintf("[%d x i8]", f.PadBytes))
			} else {
				ts, err := e.llvmType(f.TypeID)
				if err != nil {
					return "", err
				}
				sb.WriteString(ts)
			}
		}
		if plan.Packed {
			sb.WriteString(" }>")
		} else {
			sb.WriteString(" }")
		}
		return sb.String(), nil
	}
}

func paramsHaveSwiftSelf(params []lir.ParamSpec) bool {
	for _, p := range params {
		if p.IsSwiftSelf() {
			return true
		}
	}
	return false
}

// omitZeroSizedGoParam omits 0-byte aggregate parameters ({}, [0 x T]) from
// swiftself-bearing CCGo signatures. On AArch64 -O0 GlobalISel, LLVM 23
// misassigns trailing swiftself arguments following a 0-byte param to a GPR
// (x0..x7) instead of x20; omitting 0-byte params in LLVM IR is ABI-identical
// on the wire (0 regs, 0 stack slots) and prevents the GlobalISel mismatch.
func (e *emitter) omitZeroSizedGoParam(cc lir.CallConv, params []lir.ParamSpec, idx int, tyID lir.TypeID) bool {
	if cc != lir.CCGo || !paramsHaveSwiftSelf(params) {
		return false
	}
	if idx >= 0 && idx < len(params) && (params[idx].IsSwiftSelf() || params[idx].IsSRet()) {
		return false
	}
	return e.cgu.Type(tyID).Size() == 0
}

func (e *emitter) formatParamAttrs(p lir.ParamSpec) string {
	var parts []string
	if p.IsSRet() {
		if p.ByValSize > 0 {
			parts = append(parts, fmt.Sprintf("sret([%d x i8])", p.ByValSize))
		} else {
			parts = append(parts, "sret(i8)")
		}
		if p.LogicalType != 0 {
			if a := e.cgu.Type(p.LogicalType).Align(); a > 8 {
				parts = append(parts, fmt.Sprintf("align %d", a))
			}
		}
	}
	if p.IsByVal() {
		parts = append(parts, fmt.Sprintf("byval([%d x i8])", p.ByValSize))
		if p.LogicalType != 0 {
			if a := e.cgu.Type(p.LogicalType).Align(); a > 8 {
				parts = append(parts, fmt.Sprintf("align %d", a))
			}
		}
	}
	if p.IsNoCapture() {
		if e.compat.legacyNoCapture {
			parts = append(parts, "nocapture")
		} else {
			parts = append(parts, "captures(none)")
		}
	}
	if p.IsReadOnly() {
		parts = append(parts, "readonly")
	}
	if p.IsSwiftSelf() {
		parts = append(parts, "swiftself")
	}
	if p.IsNonNull() {
		parts = append(parts, "nonnull")
	}
	if p.DerefBytes > 0 {
		parts = append(parts, fmt.Sprintf("dereferenceable(%d)", p.DerefBytes))
	}
	return strings.Join(parts, " ")
}

func isDarwinArm64Target(spec *target.Spec, rt resolvedTarget) bool {
	if spec == nil || !spec.IsDarwin() {
		return false
	}
	return strings.EqualFold(spec.GOARCH, "arm64") ||
		spec.Caps().Has(target.CapAArch64) ||
		strings.HasPrefix(strings.ToLower(rt.triple), "arm64") ||
		strings.HasPrefix(strings.ToLower(rt.triple), "aarch64")
}

func supportsMachineOutlinerTarget(rt resolvedTarget) bool {
	if rt.isWasm || rt.isEmbedded || (!rt.isMachO && !rt.isELF) {
		return false
	}
	t := strings.ToLower(rt.triple)
	return strings.HasPrefix(t, "aarch64") || strings.HasPrefix(t, "arm64") ||
		strings.HasPrefix(t, "x86_64") || strings.HasPrefix(t, "amd64")
}

func isWrapperSkipSymForOutline(sym string) bool {
	return strings.HasSuffix(sym, "$sb$resume") ||
		strings.HasSuffix(sym, "$deferUnwind") ||
		strings.HasSuffix(sym, "$resumeUnwind") ||
		strings.HasSuffix(sym, "$deferUnwind$resume") ||
		strings.HasSuffix(sym, ".$deferChain") ||
		strings.HasSuffix(sym, ".$deferChain$resume")
}

// funcHasPotentiallyFaultingMemOp reports whether fn contains a memory,
// inline-asm, or integer division operation that can fault at an arbitrary PC
// under runtime/debug.SetPanicOnFault. Memory accesses proven to target only
// stack allocas, static globals, or the goroutine TLS swiftself pointer at
// constant offsets never fault on user pointers.
func funcHasPotentiallyFaultingMemOp(fn *lir.Func) bool {
	nVals := fn.NumValues()
	safePtr := make([]bool, nVals)
	for bi := range fn.NumBlocks() {
		bid := lir.BlockID(bi)
		for vi := range fn.BlockNumValues(bid) {
			vid := fn.BlockValueID(bid, vi)
			idx := int(vid)
			switch fn.ValOp(vid) {
			case lir.OpStackAlloc:
				safePtr[idx] = true
			case lir.OpSymAddr:
				if fn.ValAuxSym(vid) != "" {
					safePtr[idx] = true
				}
			case lir.OpParam:
				pIdx := int(fn.ValAuxInt(vid))
				if pIdx >= 0 && pIdx < len(fn.Spec.Sig.Params) && fn.Spec.Sig.Params[pIdx].IsSwiftSelf() {
					safePtr[idx] = true
				}
			case lir.OpBitCast:
				if fn.NumValueArgs(vid) == 1 && safePtr[int(fn.ValueArg(vid, 0))] {
					safePtr[idx] = true
				}
			case lir.OpFieldPtr:
				if fn.NumValueArgs(vid) == 1 && safePtr[int(fn.ValueArg(vid, 0))] && fn.ValAuxInt(vid) >= 0 {
					safePtr[idx] = true
				}
			case lir.OpGEP:
				nArgs := fn.NumValueArgs(vid)
				if nArgs >= 1 && safePtr[int(fn.ValueArg(vid, 0))] {
					allConst := true
					for ai := 1; ai < nArgs; ai++ {
						arg := fn.ValueArg(vid, ai)
						if fn.ValOp(arg) != lir.OpConstInt || fn.ValAuxInt(arg) < 0 {
							allConst = false
							break
						}
					}
					if allConst {
						safePtr[idx] = true
					}
				}
			}
		}
	}
	isSafeArg := func(vid lir.ValueID, argIdx int) bool {
		return argIdx < fn.NumValueArgs(vid) && safePtr[int(fn.ValueArg(vid, argIdx))]
	}
	for bi := range fn.NumBlocks() {
		bid := lir.BlockID(bi)
		for vi := range fn.BlockNumValues(bid) {
			vid := fn.BlockValueID(bid, vi)
			switch fn.ValOp(vid) {
			case lir.OpLoad, lir.OpAtomicLoad, lir.OpStore, lir.OpAtomicStore,
				lir.OpAtomicRMW, lir.OpAtomicCmpXchg, lir.OpMemset:
				if !isSafeArg(vid, 0) {
					return true
				}
			case lir.OpMemcpy, lir.OpMemmove:
				if !isSafeArg(vid, 0) || !isSafeArg(vid, 1) {
					return true
				}
			case lir.OpInlineAsm, lir.OpSDiv, lir.OpUDiv, lir.OpSRem, lir.OpURem:
				return true
			}
		}
	}
	return false
}

// funcNeedsHardNoOutline reports whether fn must retain function-level
// nooutline even when zero-byte .loc anchors are active under -Os/-Oz
// lineTableOnly mode (implicit-nil-check or SetPanicOnFault frames with
// potentially-faulting ops, explicit trap intrinsics, or inlined invokes).
func funcNeedsHardNoOutline(fn *lir.Func, asyncUnwind, disableShrinkWrap bool) bool {
	if fn == nil {
		return false
	}
	if fn.Spec.HasAttr(lir.AttrUWTableAsync) {
		return true
	}
	checkFaultMem := asyncUnwind || (disableShrinkWrap && fn.Spec.HasAttr(lir.AttrUWTableSync))
	if checkFaultMem && funcHasPotentiallyFaultingMemOp(fn) {
		return true
	}
	var valBuf lir.Value
	for bi := range fn.NumBlocks() {
		bid := lir.BlockID(bi)
		if fn.BlockKind(bid) == lir.BlockInvoke && fn.BlockNumControls(bid) > 0 {
			fn.FillValue(fn.BlockControl(bid, 0), &valBuf)
			if valBuf.InlSite > 0 {
				return true
			}
		}
		for vi := range fn.BlockNumValues(bid) {
			vid := fn.BlockValueID(bid, vi)
			if fn.ValOp(vid) == lir.OpLLVMIntrinsic {
				switch fn.ValAuxSym(vid) {
				case "llvm.trap", "llvm.ubsantrap", "llvm.debugtrap":
					return true
				}
			}
		}
	}
	return false
}

func (e *emitter) initFuncOutlinePolicy(fs *funcState) {
	if fs == nil || fs.dbg == nil || !e.lineTableOnly || fs.fn == nil {
		return
	}
	if e.opts.OptLevel != backend.OptOs && e.opts.OptLevel != backend.OptOz {
		return
	}
	if !supportsMachineOutlinerTarget(e.rt) || isWrapperSkipSymForOutline(fs.fn.Spec.Sym) {
		return
	}
	fs.hardNoOutline = funcNeedsHardNoOutline(fs.fn, e.opts.AsyncUnwind, e.opts.DisableShrinkWrap)
	fs.outlineLocAnchors = !fs.hardNoOutline
}

// funcNeedsLineTableNoOutline reports whether fn must carry LLVM's nooutline
// attribute under -Os/-Oz when zero-byte .loc anchors are inactive (e.g. full
// DWARF debug builds or targets outside supportsMachineOutlinerTarget). On
// outliner-capable targets (AArch64 and x86_64 Mach-O/ELF), LLVM's
// MachineOutliner outlines repeated call/trap sequences into synthetic
// _OUTLINED_FUNCTION_N stubs with an empty DebugLoc, causing .debug_line to
// inherit the preceding statement's source line (corrupting runtime.Caller,
// Callers, MemProfile, pprof, and panic tracebacks). Any function containing a
// stack-visible call or synchronously trapping op (matching
// valueNeedsLineTableDebugLoc), or lacking a normal return, requires
// nooutline; pure leaf functions remain eligible for outlining.
func funcNeedsLineTableNoOutline(fn *lir.Func, asyncUnwind, disableShrinkWrap bool) bool {
	if fn == nil {
		return false
	}
	if isWrapperSkipSymForOutline(fn.Spec.Sym) {
		return false
	}
	async := asyncUnwind || fn.Spec.HasAttr(lir.AttrUWTableAsync) || (disableShrinkWrap && fn.Spec.HasAttr(lir.AttrUWTableSync))
	hasRet := false
	var valBuf lir.Value
	for bi := range fn.NumBlocks() {
		bid := lir.BlockID(bi)
		if fn.BlockKind(bid) == lir.BlockRet {
			hasRet = true
		}
		for vi := range fn.BlockNumValues(bid) {
			fn.FillValue(fn.BlockValueID(bid, vi), &valBuf)
			if valueNeedsLineTableDebugLoc(&valBuf, async) {
				return true
			}
		}
	}
	return !hasRet
}

func (e *emitter) internFuncAttrGroup(spec *lir.FuncSpec, isDef bool, fs *funcState) (int, error) {
	var attrs []string
	optNone := spec.HasAttr(lir.AttrOptNone)
	if optNone || spec.HasAttr(lir.AttrNoInline) {
		attrs = append(attrs, "noinline")
	}
	if optNone {
		attrs = append(attrs, "optnone")
	} else {
		if spec.HasAttr(lir.AttrAlwaysInline) {
			attrs = append(attrs, "alwaysinline")
		}
		if spec.HasAttr(lir.AttrInlineHint) {
			attrs = append(attrs, "inlinehint")
		}
	}
	if spec.HasAttr(lir.AttrCold) {
		attrs = append(attrs, "cold")
	}
	if !optNone {
		if spec.HasAttr(lir.AttrOptSize) || (isDef && (e.opts.OptLevel == backend.OptOs || e.opts.OptLevel == backend.OptOz)) {
			attrs = append(attrs, "optsize")
		}
		if spec.HasAttr(lir.AttrMinSize) || (isDef && e.opts.OptLevel == backend.OptOz) {
			attrs = append(attrs, "minsize")
		}
	}
	if spec.HasAttr(lir.AttrNoUnwind) {
		attrs = append(attrs, "nounwind")
	}
	// Windows x64/ARM64 SEH ABI requires .pdata/.xdata unwind tables on every
	// defined non-leaf function (including nounwind functions) so RtlVirtualUnwind
	// can walk through runtime helpers during panic/recover and backtracing.
	// Functions carrying AttrUWTableAsync (SetPanicOnFault) emit uwtable(async)
	// so unwind tables remain accurate at arbitrary faulting instructions.
	// On Darwin ARM64 with shrink-wrapping disabled (or explicit AttrUWTableSync),
	// emit uwtable(sync) instead of uwtable(async) so Apple Mach-O compact unwind
	// does not fall back to DWARF __eh_frame on epilogue CFI.
	if isDef && e.opts.Target != nil && (e.opts.Target.UsesDwarfEH() || e.opts.Target.IsWindows()) {
		darwinArm64Sync := isDarwinArm64Target(e.opts.Target, e.rt) &&
			(spec.HasAttr(lir.AttrUWTableSync) || e.opts.DisableShrinkWrap)
		if !darwinArm64Sync && (spec.HasAttr(lir.AttrUWTableAsync) || e.opts.AsyncUnwind) {
			attrs = append(attrs, "uwtable(async)")
		} else if spec.HasAttr(lir.AttrUWTableSync) ||
			(darwinArm64Sync && (spec.HasAttr(lir.AttrUWTableAsync) || e.opts.AsyncUnwind)) ||
			e.opts.Target.IsWindows() || (!spec.HasAttr(lir.AttrNoUnwind) && e.opts.Target.UsesDwarfEH()) {
			attrs = append(attrs, "uwtable(sync)")
		}
	}
	if spec.HasAttr(lir.AttrNoReturn) {
		attrs = append(attrs, "noreturn")
	}
	if spec.HasAttr(lir.AttrReadOnly) {
		attrs = append(attrs, "memory(read)")
	}
	if isDef && e.opts.Race {
		if spec.HasAttr(lir.AttrNoRace) {
			attrs = append(attrs,
				"disable_sanitizer_instrumentation",
				`"no-builtin-memset"`,
				`"no-builtin-memcpy"`,
				`"no-builtin-memmove"`,
				`"no-builtin-bzero"`,
			)
		} else {
			attrs = append(attrs, "sanitize_thread")
		}
	}
	if isDef && e.opts.ASan {
		attrs = append(attrs, "sanitize_address")
	}
	if isDef && e.opts.MSan {
		attrs = append(attrs, "sanitize_memory")
	}
	if spec.HasAttr(lir.AttrPreserveFP) {
		attrs = append(attrs, `"frame-pointer"="all"`)
	} else if spec.HasAttr(lir.AttrPreserveFPNonLeaf) || (isDef && isDarwinArm64Target(e.opts.Target, e.rt)) {
		// Darwin ARM64 compact unwind requires x29 frame setup on every
		// non-leaf function that saves x29/x30; forcing non-leaf across all
		// Darwin ARM64 definitions (including helpers like rtti.eq.* or
		// cold-trap leaves whose lowering cleared AttrPreserveFPNonLeaf)
		// avoids 60-byte DWARF __eh_frame FDE fallbacks while keeping zero
		// frame-setup overhead on true leaves.
		attrs = append(attrs, `"frame-pointer"="non-leaf"`)
	}
	if spec.HasAttr(lir.AttrStackRealign) {
		attrs = append(attrs, `"stackrealign"`)
	}
	if spec.HasAttr(lir.AttrNoTailCalls) {
		attrs = append(attrs, `"disable-tail-calls"="true"`)
	}
	if isDef && fs != nil && fs.dbg != nil {
		// Prevent LLVM's MachineOutliner from breaking -O0/-O1/-O2/-O3 or full
		// debug frames; under -Os/-Oz lineTableOnly on outliner targets
		// (AArch64 and x86_64 Mach-O/ELF), zero-byte .loc anchors protect
		// stack-visible calls and inlined ranges so only AttrUWTableAsync
		// frames, SetPanicOnFault frames with potentially-faulting ops,
		// explicit trap intrinsics, and inlined invokes require nooutline.
		// Upstream LLVM 23 promoted nooutline to an unquoted enum attribute;
		// LLVM <= 22 and Apple Clang require the quoted string attribute.
		var needNoOutline bool
		if e.opts.OptLevel != backend.OptOs && e.opts.OptLevel != backend.OptOz {
			needNoOutline = true
		} else if e.lineTableOnly && supportsMachineOutlinerTarget(e.rt) {
			needNoOutline = fs.hardNoOutline
		} else {
			needNoOutline = funcNeedsLineTableNoOutline(fs.fn, e.opts.AsyncUnwind, e.opts.DisableShrinkWrap)
		}
		if needNoOutline {
			if e.compat.enumNoOutline {
				attrs = append(attrs, "nooutline")
			} else {
				attrs = append(attrs, `"nooutline"`)
			}
		}
	}
	if isDef && e.rt.cpu != "" && e.rt.cpu != "generic" {
		attrs = append(attrs, fmt.Sprintf(`"target-cpu"="%s"`, escapeLLVMString(e.rt.cpu)))
	}
	features := mergeTargetFeatures(e.rt.features, spec.Platform.TargetFeatures)
	if isDef && features != "" {
		attrs = append(attrs, fmt.Sprintf(`"target-features"="%s"`, escapeLLVMString(features)))
	}
	if spec.Platform.WasmImportMod != "" {
		attrs = append(attrs, fmt.Sprintf(`"wasm-import-module"="%s"`, escapeLLVMString(spec.Platform.WasmImportMod)))
	}
	if spec.Platform.WasmImportName != "" {
		attrs = append(attrs, fmt.Sprintf(`"wasm-import-name"="%s"`, escapeLLVMString(spec.Platform.WasmImportName)))
	}
	if spec.Platform.WasmExportName != "" {
		attrs = append(attrs, fmt.Sprintf(`"wasm-export-name"="%s"`, escapeLLVMString(spec.Platform.WasmExportName)))
	}
	if isDef && e.rt.isEmbedded && isEmbeddedNoBuiltinsSym(spec.Sym) {
		attrs = append(attrs, `"no-builtins"`)
	}

	if len(attrs) == 0 {
		return -1, nil
	}
	key := strings.Join(attrs, " ")
	return e.internRawAttrGroup(key), nil
}

func (e *emitter) internRawAttrGroup(key string) int {
	if id, ok := e.attrGroupID[key]; ok {
		return id
	}
	id := len(e.attrGroups)
	e.attrGroups = append(e.attrGroups, key)
	e.attrGroupID[key] = id
	return id
}

func isEmbeddedNoBuiltinsSym(sym string) bool {
	switch sym {
	case "memcpy", "memmove", "memset", "bcmp", "memcmp",
		"__aeabi_memcpy", "__aeabi_memcpy4", "__aeabi_memcpy8",
		"__aeabi_memmove", "__aeabi_memmove4", "__aeabi_memmove8",
		"__aeabi_memset", "__aeabi_memset4", "__aeabi_memset8",
		"__aeabi_memclr", "__aeabi_memclr4", "__aeabi_memclr8":
		return true
	}
	return false
}

func mergeTargetFeatures(base, extra string) string {
	var out []string
	seen := make(map[string]bool)
	add := func(s string) {
		for _, tok := range strings.Split(s, ",") {
			tok = strings.TrimSpace(tok)
			if tok == "" || seen[tok] {
				continue
			}
			seen[tok] = true
			out = append(out, tok)
		}
	}
	add(base)
	add(extra)
	return strings.Join(out, ",")
}
func llvmDefLinkage(l lir.Linkage) (string, error) {
	switch l {
	case lir.LinkExternal:
		return "", nil
	case lir.LinkInternal:
		return "internal", nil
	case lir.LinkPrivate:
		return "private", nil
	case lir.LinkOnceODR:
		return "linkonce_odr", nil
	case lir.LinkWeak:
		return "weak", nil
	case lir.LinkWeakODR:
		return "weak_odr", nil
	case lir.LinkAvailableExternally:
		return "available_externally", nil
	case lir.LinkExternWeak:
		return "", fmt.Errorf("extern_weak linkage is only valid on declarations")
	default:
		return "", fmt.Errorf("unknown lir.Linkage %d", l)
	}
}

func llvmVisibility(v lir.Visibility) (string, error) {
	switch v {
	case lir.VisDefault:
		return "", nil
	case lir.VisHidden:
		return "hidden", nil
	default:
		return "", fmt.Errorf("unknown lir.Visibility %d", v)
	}
}

func isLocalLinkage(l lir.Linkage) bool {
	return l == lir.LinkInternal || l == lir.LinkPrivate
}

func llvmTLSModel(m lir.TLSModel) string {
	switch m {
	case lir.TLSGeneralDynamic:
		return "thread_local"
	case lir.TLSLocalExec:
		return "thread_local(localexec)"
	case lir.TLSInitialExec:
		return "thread_local(initialexec)"
	default:
		return ""
	}
}

func (e *emitter) llvmCallConv(cc lir.CallConv) (string, error) {
	return e.cabiReg.LLVMCallConv(e.cabiTarget, cc)
}
