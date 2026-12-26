package llvm

import (
	"fmt"
	"strings"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/lir"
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
func (e *emitter) funcReturnType(sig lir.FuncSig) (string, error) {
	switch len(sig.Results) {
	case 0:
		return "void", nil
	case 1:
		return e.llvmType(sig.Results[0])
	default:
		var sb strings.Builder
		sb.WriteString("{ ")
		for i, rt := range sig.Results {
			if i > 0 {
				sb.WriteString(", ")
			}
			ts, err := e.llvmType(rt)
			if err != nil {
				return "", err
			}
			sb.WriteString(ts)
		}
		sb.WriteString(" }")
		return sb.String(), nil
	}
}

func (e *emitter) formatParamAttrs(p lir.ParamSpec) string {
	var parts []string
	if p.IsSRet() {
		if p.ByValSize > 0 {
			parts = append(parts, fmt.Sprintf("sret([%d x i8])", p.ByValSize))
		} else {
			parts = append(parts, "sret(i8)")
		}
	}
	if p.IsByVal() {
		parts = append(parts, fmt.Sprintf("byval([%d x i8])", p.ByValSize))
	}
	if p.IsNoCapture() {
		if e.legacyNoCapture {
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
	return strings.Join(parts, " ")
}

func (e *emitter) internFuncAttrGroup(spec *lir.FuncSpec, isDef bool) (int, error) {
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
	} else if isDef && e.opts.Target != nil && e.opts.Target.UsesDwarfEH() {
		attrs = append(attrs, "uwtable(sync)")
	}
	if spec.HasAttr(lir.AttrNoReturn) {
		attrs = append(attrs, "noreturn")
	}
	if spec.HasAttr(lir.AttrReadOnly) {
		attrs = append(attrs, "memory(read)")
	}
	if isDef && e.opts.Race {
		attrs = append(attrs, "sanitize_thread")
	}
	if isDef && e.opts.ASan {
		attrs = append(attrs, "sanitize_address")
	}
	if spec.HasAttr(lir.AttrPreserveFP) {
		attrs = append(attrs, `"frame-pointer"="all"`)
	}
	if spec.HasAttr(lir.AttrNoTailCalls) {
		attrs = append(attrs, `"disable-tail-calls"="true"`)
	}
	if isDef && e.dbg != nil {
		// Prevent LLVM's MachineOutliner (enabled by default at -O2 on Apple
		// Clang AArch64 and at -Os/-Oz on upstream LLVM) from outlining call
		// sequences into frame-pointerless OUTLINED_FUNCTION_* stubs whose
		// call sites drop !dbg line numbers and DW_TAG_inlined_subroutine ranges.
		attrs = append(attrs, `"nooutline"`)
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
	if isDef && spec.Platform.Interrupt != "" {
		ia, err := llvmInterruptAttr(e.rt.triple, spec.Platform.Interrupt)
		if err != nil {
			return -1, err
		}
		if ia != "" {
			attrs = append(attrs, ia)
		}
	}

	if len(attrs) == 0 {
		return -1, nil
	}
	key := strings.Join(attrs, " ")
	if id, ok := e.attrGroupID[key]; ok {
		return id, nil
	}
	id := len(e.attrGroups)
	e.attrGroups = append(e.attrGroups, key)
	e.attrGroupID[key] = id
	return id, nil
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

func llvmInterruptAttr(triple, mode string) (string, error) {
	lt := strings.ToLower(triple)
	arch, _, _ := strings.Cut(lt, "-")
	m := strings.TrimSpace(mode)
	lm := strings.ToLower(m)
	switch {
	case strings.HasPrefix(arch, "riscv"):
		switch lm {
		case "", "default", "irq", "machine":
			return `"interrupt"="machine"`, nil
		case "supervisor", "user":
			return fmt.Sprintf(`"interrupt"="%s"`, lm), nil
		default:
			return "", fmt.Errorf("unsupported RISC-V interrupt mode %q for target %q", m, triple)
		}
	case arch == "aarch64" || arch == "arm64":
		switch lm {
		case "", "default", "irq":
			return `"interrupt"="IRQ"`, nil
		case "fiq":
			return `"interrupt"="FIQ"`, nil
		case "serror":
			return `"interrupt"="SError"`, nil
		case "debug":
			return `"interrupt"="Debug"`, nil
		default:
			return "", fmt.Errorf("unsupported AArch64 interrupt mode %q for target %q", m, triple)
		}
	case strings.HasPrefix(arch, "thumb"), strings.HasPrefix(arch, "arm"):
		switch lm {
		case "", "default", "irq":
			return `"interrupt"="IRQ"`, nil
		case "fiq", "swi", "abort", "undef":
			return fmt.Sprintf(`"interrupt"="%s"`, strings.ToUpper(lm)), nil
		default:
			return "", fmt.Errorf("unsupported ARM/Thumb interrupt mode %q for target %q", m, triple)
		}
	case arch == "avr":
		switch lm {
		case "", "default", "irq":
			return `"interrupt"`, nil
		case "signal":
			return `"signal"`, nil
		default:
			return "", fmt.Errorf("unsupported AVR interrupt mode %q for target %q", m, triple)
		}
	case arch == "msp430":
		switch lm {
		case "", "default", "irq":
			return `"interrupt"`, nil
		default:
			return "", fmt.Errorf("unsupported MSP430 interrupt mode %q for target %q", m, triple)
		}
	default:
		return "", fmt.Errorf("unsupported interrupt attribute (mode %q) for target %q", m, triple)
	}
}

// isTSanRelaxedSyncReadSym reports Go stdlib internal/sync.Mutex methods that
// perform benign non-atomic spin-reads of m.state while coordinating all
// acquire/release edges through atomic CAS/Add and runtime semaphores.
// Keeping sanitize_thread on these functions preserves TSan happens-before
// edges on their atomic operations while emitting 32-bit loads as monotonic
// atomic loads avoids false-positive races on spin-reads of m.state.
func isTSanRelaxedSyncReadSym(sym string) bool {
	base := strings.TrimSuffix(sym, "$resume")
	switch base {
	case "(*internal/sync.Mutex).TryLock",
		"(*internal/sync.Mutex).lockSlow",
		"(*internal/sync.Mutex).unlockSlow":
		return true
	default:
		return false
	}
}

func mergeTargetFeatures(base, extra string) string {
	base = strings.TrimSpace(base)
	extra = strings.TrimSpace(extra)
	switch {
	case base == "":
		return extra
	case extra == "":
		return base
	default:
		return base + "," + extra
	}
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
