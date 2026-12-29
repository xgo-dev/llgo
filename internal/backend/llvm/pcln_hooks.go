package llvm

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/objpcln"
)

func shouldProcessPCLN(rt resolvedTarget, cgu *lir.CGU, mode backend.PCLNMode) bool {
	if mode == backend.PCLNNone || cgu == nil || rt.isEmbedded || rt.isWasm {
		return false
	}
	if !rt.isMachO && !rt.isELF && !rt.isCOFF {
		return false
	}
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

func objectFormatForTarget(rt resolvedTarget) objpcln.ObjectFormat {
	switch {
	case rt.isMachO:
		return objpcln.FormatMachO
	case rt.isELF:
		return objpcln.FormatELF
	case rt.isCOFF:
		return objpcln.FormatCOFF
	default:
		return objpcln.FormatUnknown
	}
}

// compileObjectWithPCLN compiles irText to a native object in a single direct
// clang/-cc1 invocation, extracts post-optimization PC-to-line and inline-frame
// metadata via internal/objpcln, and either patches dead-strippable .llgo_pcln
// sections (PCLNEmbedded) or returns a cached per-CGU PCLN unit blob while
// keeping the object clean (PCLNExternal), stripping DWARF when !opts.DebugInfo.
func (b *Backend) compileObjectWithPCLN(irText string, cgu *lir.CGU, rt resolvedTarget, opts backend.Options) ([]byte, []byte, error) {
	objOpts := opts
	objOpts.EmitObject = true
	objOpts.EmitBitcode = false
	objOpts.EmitIR = false
	obj, _, err := b.compileWithClang(irText, rt, objOpts)
	if err != nil {
		return nil, nil, err
	}
	format := objectFormatForTarget(rt)
	if format == objpcln.FormatUnknown {
		return obj, nil, fmt.Errorf("llvm: unsupported pclntab object format %q", rt.triple)
	}
	stripDWARF := !opts.DebugInfo
	switch opts.PCLNMode {
	case backend.PCLNEmbedded:
		writablePCLN := !strings.EqualFold(strings.TrimSpace(rt.relocModel), "static")
		patched, err := objpcln.PatchObject(obj, format, rt.addrSize, cgu, stripDWARF, writablePCLN)
		return patched, nil, err
	case backend.PCLNExternal:
		funcs, err := objpcln.ExtractFromBytes(obj, format, rt.addrSize, cgu)
		if err != nil {
			return nil, nil, err
		}
		unit := objpcln.EncodeUnit(funcs)
		if stripDWARF {
			obj, err = objpcln.StripObjectDWARF(obj, format)
			if err != nil {
				return nil, nil, err
			}
		}
		return obj, unit, nil
	default:
		return obj, nil, nil
	}
}

func (e *emitter) emitPCLNBoundsOverrideBody(fs *funcState) bool {
	if !supportsPCLNRuntimeHooks(e.rt) {
		return false
	}
	sym := fs.fn.Spec.Sym
	intTy := e.rt.addrIntType
	switch sym {
	case "runtime.rtPCLNStart", "runtime.rtPCLNEnd":
		if e.opts.PCLNMode != backend.PCLNEmbedded {
			e.out.WriteString("entry:\n  ret ")
			e.out.WriteString(intTy)
			e.out.WriteString(" 0\n")
			return true
		}
		isStart := sym == "runtime.rtPCLNStart"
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
		// Hide the zero-sized section-boundary symbol behind a zero-cost
		// inline-asm optimization barrier so IPSCCP/GlobalOpt/ObjectSize/LTO
		// cannot propagate a 0-byte [0 x i8] constant object bound into
		// same-module callers (e.g. ehPCLNFindEntryNoAlloc on Win64 COFF) and
		// treat the [rtPCLNStart(), rtPCLNEnd()) scan loop as UB.
		e.out.WriteString("entry:\n  %0 = call ")
		e.out.WriteString(intTy)
		e.out.WriteString(" asm sideeffect \"\", \"=r,0\"(")
		e.out.WriteString(intTy)
		e.out.WriteString(" ptrtoint (ptr ")
		e.out.WriteString(quoteSym(targetSym))
		e.out.WriteString(" to ")
		e.out.WriteString(intTy)
		e.out.WriteString(")) nounwind\n  ret ")
		e.out.WriteString(intTy)
		e.out.WriteString(" %0\n")
		return true

	case "runtime.rtPCLNExternalEnabled":
		val := "false"
		if e.opts.PCLNMode == backend.PCLNExternal {
			val = "true"
		}
		e.out.WriteString("entry:\n  ret i1 ")
		e.out.WriteString(val)
		e.out.WriteByte('\n')
		return true

	case "runtime.rtPCLNAnchorPC":
		if e.opts.PCLNMode != backend.PCLNExternal {
			e.out.WriteString("entry:\n  ret ")
			e.out.WriteString(intTy)
			e.out.WriteString(" 0\n")
			return true
		}
		e.pclnNeedAnchorDecl = true
		e.out.WriteString("entry:\n  ret ")
		e.out.WriteString(intTy)
		e.out.WriteString(" ptrtoint (ptr ")
		e.out.WriteString(quoteSym(objpcln.AnchorSymbol))
		e.out.WriteString(" to ")
		e.out.WriteString(intTy)
		e.out.WriteString(")\n")
		return true

	case "runtime.rtLoadExternalPCLN":
		if e.opts.PCLNMode == backend.PCLNExternal {
			return false
		}
		// Override body to null so embedded and none binaries dead-strip the
		// entire external .pclntab loader, SHA-256, and file I/O syscalls.
		e.out.WriteString("entry:\n  ret ptr null\n")
		return true
	}
	return false
}

func (e *emitter) tryFoldPCLNHookCall(fs *funcState, v *lir.Value, isInvoke bool) bool {
	if isInvoke || !supportsPCLNRuntimeHooks(e.rt) {
		return false
	}
	switch v.AuxSym {
	case "runtime.rtPCLNExternalEnabled":
		if v.Type().Kind() != lir.PhysI1 {
			return false
		}
		val := "false"
		if e.opts.PCLNMode == backend.PCLNExternal {
			val = "true"
		}
		e.out.WriteString("  ")
		e.out.WriteString(fs.valExpr[int(v.ID)])
		e.out.WriteString(" = or i1 false, ")
		e.out.WriteString(val)
		e.out.WriteByte('\n')
		return true
	case "runtime.rtLoadExternalPCLN":
		if e.opts.PCLNMode == backend.PCLNExternal || v.Type().Kind() != lir.PhysPtr {
			return false
		}
		e.out.WriteString("  ")
		e.out.WriteString(fs.valExpr[int(v.ID)])
		e.out.WriteString(" = getelementptr i8, ptr null, i64 0\n")
		return true
	}
	return false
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
	if e.pclnNeedAnchorDecl && e.definedFuncs[objpcln.AnchorSymbol] == nil && e.cgu.Func(objpcln.AnchorSymbol) == nil && e.autoFuncs[objpcln.AnchorSymbol] == nil {
		e.out.WriteString("declare void ")
		e.out.WriteString(quoteSym(objpcln.AnchorSymbol))
		e.out.WriteString("()\n")
	}
}

func (e *emitter) emitPanicTraceBeforeUnwindCall(fs *funcState, v *lir.Value) {
	if !supportsPCLNRuntimeHooks(e.rt) || v == nil || v.NumArgs() < 1 {
		return
	}
	if (v.AuxSym != "_Unwind_ForcedUnwind" && v.AuxSym != "runtime.ehWinUnwind") ||
		fs.fn.Spec.Sym == "runtime.ehRaiseGoexit" ||
		fs.fn.Spec.Sym == "runtime.goexitDeferResume" ||
		fs.fn.Spec.Sym == "runtime.ehRethrow" ||
		fs.fn.Spec.Sym == "runtime.ehUnwindResume" {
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
