package llvm

import (
	"fmt"
	"strings"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/lir"
)

func (e *emitter) emitCall(fs *funcState, v *lir.Value, isInvoke bool, normBlk, unwBlk int) error {
	e.emitPanicTraceBeforeUnwindCall(fs, v)
	if e.tryFoldPCLNHookCall(fs, v, isInvoke) {
		return nil
	}
	if plan := fs.cabiCallPlans[int(v.ID)]; plan != nil {
		return e.emitCABICall(fs, fs.curBlockIdx, v, plan, false, isInvoke, normBlk, unwBlk)
	}
	if v.AuxSym == "" {
		return fmt.Errorf("llvm: %s %s OpCall requires non-empty AuxSym", fs.fn.Spec.Sym, v)
	}
	callee := e.definedFuncs[v.AuxSym]
	retTy, err := e.llvmType(v.TypeID)
	if err != nil {
		return err
	}

	var cc string
	var callConv lir.CallConv
	var explicitFnTy string
	var paramSpecs []lir.ParamSpec
	if callee != nil {
		calleeRetTy, err := e.funcReturnType(callee.Spec.Sig)
		if err != nil {
			return err
		}
		if v.Type().Kind() == lir.PhysVoid {
			retTy = calleeRetTy
		}
		callConv = callee.Spec.Sig.CallConv
		cc, err = e.llvmCallConv(callConv)
		if err != nil {
			return fmt.Errorf("llvm: %s %s: %w", fs.fn.Spec.Sym, v, err)
		}
		if callSig, hasCallSig := fs.fn.CallSig(v.ID); hasCallSig && len(callSig.Params) == v.NumArgs() {
			paramSpecs = callSig.Params
		} else if len(callee.Spec.Sig.Params) == v.NumArgs() || callee.Spec.Sig.Variadic {
			paramSpecs = callee.Spec.Sig.Params
		}
		if callee.Spec.Sig.Variadic {
			var sb strings.Builder
			sb.WriteByte('(')
			for i, p := range callee.Spec.Sig.Params {
				if i > 0 {
					sb.WriteString(", ")
				}
				pt, err := e.llvmType(p.TypeID)
				if err != nil {
					return err
				}
				sb.WriteString(pt)
			}
			if len(callee.Spec.Sig.Params) > 0 {
				sb.WriteString(", ")
			}
			sb.WriteString("...)")
			explicitFnTy = sb.String()
		}
	} else {
		callSig, hasCallSig := fs.fn.CallSig(v.ID)
		decl, hasDecl := e.autoFuncs[v.AuxSym]
		callConv = e.resolveCallConv(v, callSig, hasCallSig, hasDecl)
		cc, err = e.llvmCallConv(callConv)
		if err != nil {
			return fmt.Errorf("llvm: %s %s: %w", fs.fn.Spec.Sym, v, err)
		}
		if hasCallSig {
			paramSpecs = callSig.Params
		} else if hasDecl {
			paramSpecs = decl.paramSpecs
		}
		if hasDecl {
			if v.Type().Kind() == lir.PhysVoid && decl.retTy != "" {
				retTy = decl.retTy
			}
			if decl.variadic {
				if hasCallSig && callSig.Variadic {
					var sb strings.Builder
					sb.WriteByte('(')
					for i, p := range callSig.Params {
						if i > 0 {
							sb.WriteString(", ")
						}
						pt, err := e.llvmType(p.TypeID)
						if err != nil {
							return err
						}
						sb.WriteString(pt)
					}
					if len(callSig.Params) > 0 {
						sb.WriteString(", ")
					}
					sb.WriteString("...)")
					explicitFnTy = sb.String()
				} else if len(decl.paramTys) > 0 {
					explicitFnTy = "(" + strings.Join(decl.paramTys, ", ") + ", ...)"
				} else {
					// Never lower a non-variadic call site with `(...)`: on Darwin
					// arm64 variadic calls move arguments to the stack instead of
					// x0..x7, corrupting non-variadic callees when two sites in one
					// CGU caused auto-declare to widen the prototype to `(...)`.
					var sb strings.Builder
					sb.WriteByte('(')
					for ai := 0; ai < v.NumArgs(); ai++ {
						if ai > 0 {
							sb.WriteString(", ")
						}
						at, err := e.llvmType(v.Arg(ai).TypeID)
						if err != nil {
							return err
						}
						sb.WriteString(at)
					}
					sb.WriteByte(')')
					explicitFnTy = sb.String()
				}
			}
		}
	}

	e.out.WriteString("  ")
	if e.cgu.Type(v.TypeID).Kind() != lir.PhysVoid {
		e.writeValDef(fs, v.ID)
		e.out.WriteString(" = ")
	} else if fs.unnamed && retTy != "void" {
		// LLVM LLParser still consumes an unnamed slot when a non-void call
		// discards its result without an explicit `%N =` LHS.
		fs.emittedSlot++
	}
	if isInvoke {
		e.out.WriteString("invoke ")
	} else {
		switch {
		case v.Flags&FlagMustTail != 0:
			e.out.WriteString("musttail call ")
		case v.Flags&FlagTail != 0:
			e.out.WriteString("tail call ")
		case v.Flags&FlagNoUnwind == 0 || isNoMergeDebugRuntimeSym(v.AuxSym):
			e.out.WriteString("notail call ")
		default:
			e.out.WriteString("call ")
		}
	}
	if cc != "" {
		e.out.WriteString(cc)
		e.out.WriteByte(' ')
	}
	e.out.WriteString(retTy)
	e.out.WriteByte(' ')
	if explicitFnTy != "" {
		e.out.WriteString(explicitFnTy)
		e.out.WriteByte(' ')
	}
	e.writeQuoteSym(v.AuxSym)
	e.out.WriteByte('(')
	emitted := 0
	fn := fs.fn
	nArgs := fn.NumValueArgs(v.ID)
	for i := 0; i < nArgs; i++ {
		aID := fn.ValueArg(v.ID, i)
		aTyID := fn.ValTypeID(aID)
		if e.omitZeroSizedGoParam(callConv, paramSpecs, i, aTyID) {
			continue
		}
		if emitted > 0 {
			e.out.WriteString(", ")
		}
		at, err := e.llvmType(aTyID)
		if err != nil {
			return err
		}
		e.out.WriteString(at)
		if i < len(paramSpecs) {
			if pa := e.formatParamAttrs(paramSpecs[i]); pa != "" {
				e.out.WriteByte(' ')
				e.out.WriteString(pa)
			}
		}
		e.out.WriteByte(' ')
		e.writeVal(fs, aID)
		emitted++
	}
	e.out.WriteByte(')')
	if v.Flags&FlagCold != 0 {
		e.out.WriteString(" cold")
	}
	if v.Flags&FlagNoInline != 0 {
		e.out.WriteString(" noinline")
	}
	if v.Flags&FlagNoUnwind != 0 {
		e.out.WriteString(" nounwind")
	}
	if e.dbg != nil && isNoMergeDebugRuntimeSym(v.AuxSym) {
		e.out.WriteString(" nomerge")
	}
	if isInvoke {
		e.out.WriteString("\n          to label ")
		e.writeBlockRef(fs, normBlk)
		e.out.WriteString(" unwind label ")
		e.writeBlockRef(fs, unwBlk)
	}
	e.out.WriteByte('\n')
	return nil
}

// isNoMergeDebugRuntimeSym reports runtime panic, trap, and stack-introspection
// helpers whose call sites must retain distinct PCs and !dbg / inlinedAt
// metadata under -Os/-O2 (preventing LLVM SimplifyCFG/BranchFolding from
// sinking two call sites into one call with a merged line-0 location).
func isNoMergeDebugRuntimeSym(sym string) bool {
	if sym == "runtime.gopanic" || sym == "runtime.Caller" || sym == "runtime.Callers" || sym == "runtime.Stack" {
		return true
	}
	return strings.HasPrefix(sym, "runtime.panic") || strings.HasPrefix(sym, "runtime.check")
}

func (e *emitter) emitCallIndirect(fs *funcState, v *lir.Value, isInvoke bool, normBlk, unwBlk int) error {
	if plan := fs.cabiCallPlans[int(v.ID)]; plan != nil {
		return e.emitCABICall(fs, fs.curBlockIdx, v, plan, true, isInvoke, normBlk, unwBlk)
	}
	fn := fs.fn
	nArgs := fn.NumValueArgs(v.ID)
	if nArgs < 1 {
		return fmt.Errorf("llvm: %s %s OpCallIndirect requires callee pointer arg", fn.Spec.Sym, v)
	}
	fnPtrID := fn.ValueArg(v.ID, 0)
	retTy, err := e.llvmType(v.TypeID)
	if err != nil {
		return err
	}
	callSig, hasCallSig := fn.CallSig(v.ID)
	callConv := e.resolveCallConv(v, callSig, hasCallSig, false)
	cc, err := e.llvmCallConv(callConv)
	if err != nil {
		return fmt.Errorf("llvm: %s %s: %w", fn.Spec.Sym, v, err)
	}

	argTys := make([]string, 0, nArgs-1)
	argKeep := make([]int, 0, nArgs-1)
	for i := 1; i < nArgs; i++ {
		aTyID := fn.ValTypeID(fn.ValueArg(v.ID, i))
		if hasCallSig && e.omitZeroSizedGoParam(callConv, callSig.Params, i-1, aTyID) {
			continue
		}
		at, err := e.llvmType(aTyID)
		if err != nil {
			return err
		}
		argTys = append(argTys, at)
		argKeep = append(argKeep, i)
	}

	var castTmp string
	if e.rt.progAddrSpace != 0 {
		castTmp = fs.nextTmp("fnptr")
		e.out.WriteString("  ")
		e.out.WriteString(castTmp)
		e.out.WriteString(" = addrspacecast ptr ")
		e.writeVal(fs, fnPtrID)
		e.out.WriteString(" to ptr addrspace(")
		e.out.WriteInt(int64(e.rt.progAddrSpace))
		e.out.WriteString(")\n")
	}

	e.out.WriteString("  ")
	if e.cgu.Type(v.TypeID).Kind() != lir.PhysVoid {
		e.writeValDef(fs, v.ID)
		e.out.WriteString(" = ")
	} else if fs.unnamed && retTy != "void" {
		// LLVM LLParser still consumes an unnamed slot when a non-void call
		// discards its result without an explicit `%N =` LHS.
		fs.emittedSlot++
	}
	if isInvoke {
		e.out.WriteString("invoke ")
	} else {
		switch {
		case v.Flags&FlagMustTail != 0:
			e.out.WriteString("musttail call ")
		case v.Flags&FlagTail != 0:
			e.out.WriteString("tail call ")
		case v.Flags&FlagNoUnwind == 0 || isNoMergeDebugRuntimeSym(v.AuxSym):
			e.out.WriteString("notail call ")
		default:
			e.out.WriteString("call ")
		}
	}
	if cc != "" {
		e.out.WriteString(cc)
		e.out.WriteByte(' ')
	}
	if e.rt.progAddrSpace != 0 {
		e.out.WriteString("addrspace(")
		e.out.WriteInt(int64(e.rt.progAddrSpace))
		e.out.WriteString(") ")
	}
	e.out.WriteString(retTy)
	e.out.WriteString(" (")
	e.out.WriteString(strings.Join(argTys, ", "))
	e.out.WriteString(") ")
	if castTmp != "" {
		e.out.WriteString(castTmp)
	} else {
		e.writeVal(fs, fnPtrID)
	}
	e.out.WriteByte('(')
	for ki, i := range argKeep {
		if ki > 0 {
			e.out.WriteString(", ")
		}
		e.out.WriteString(argTys[ki])
		if hasCallSig && i-1 < len(callSig.Params) {
			if pa := e.formatParamAttrs(callSig.Params[i-1]); pa != "" {
				e.out.WriteByte(' ')
				e.out.WriteString(pa)
			}
		}
		e.out.WriteByte(' ')
		e.writeVal(fs, fn.ValueArg(v.ID, i))
	}
	e.out.WriteByte(')')
	if v.Flags&FlagCold != 0 {
		e.out.WriteString(" cold")
	}
	if v.Flags&FlagNoInline != 0 {
		e.out.WriteString(" noinline")
	}
	if v.Flags&FlagNoUnwind != 0 {
		e.out.WriteString(" nounwind")
	}
	if isInvoke {
		e.out.WriteString("\n          to label ")
		e.writeBlockRef(fs, normBlk)
		e.out.WriteString(" unwind label ")
		e.writeBlockRef(fs, unwBlk)
	}
	e.out.WriteByte('\n')
	return nil
}

func (e *emitter) emitInlineAsm(fs *funcState, v *lir.Value) error {
	retTy, err := e.llvmType(v.TypeID)
	if err != nil {
		return err
	}
	tmpl, constraints, hasConstraints := decodeInlineAsm(v.AuxSym)
	if !hasConstraints {
		var cs []string
		if v.Type().Kind() != lir.PhysVoid {
			cs = append(cs, "=r")
		}
		for i := 0; i < v.NumArgs(); i++ {
			cs = append(cs, "r")
		}
		constraints = strings.Join(cs, ",")
	}

	e.out.WriteString("  ")
	if e.cgu.Type(v.TypeID).Kind() != lir.PhysVoid {
		e.writeValDef(fs, v.ID)
		e.out.WriteString(" = ")
	} else if fs.unnamed && retTy != "void" {
		// LLVM LLParser still consumes an unnamed slot when a non-void call
		// discards its result without an explicit `%N =` LHS.
		fs.emittedSlot++
	}
	e.out.WriteString("call ")
	e.out.WriteString(retTy)
	e.out.WriteString(" asm ")
	if v.Flags&FlagSideEffect != 0 || v.AuxInt&(1<<0) != 0 || e.cgu.Type(v.TypeID).Kind() == lir.PhysVoid || fs.fn.NumValueArgs(v.ID) == 0 {
		e.out.WriteString("sideeffect ")
	}
	if v.Flags&FlagAlignStack != 0 || v.AuxInt&(1<<1) != 0 {
		e.out.WriteString("alignstack ")
	}
	if v.Flags&FlagIntelDialect != 0 || v.AuxInt&(1<<2) != 0 {
		e.out.WriteString("inteldialect ")
	}
	e.out.WriteByte('"')
	e.writeEscapedLLVMString(tmpl)
	e.out.WriteString("\", \"")
	e.writeEscapedLLVMString(constraints)
	e.out.WriteString("\"(")
	nArgs := fs.fn.NumValueArgs(v.ID)
	for i := 0; i < nArgs; i++ {
		if i > 0 {
			e.out.WriteString(", ")
		}
		aID := fs.fn.ValueArg(v.ID, i)
		at, err := e.llvmType(fs.fn.ValTypeID(aID))
		if err != nil {
			return err
		}
		e.out.WriteString(at)
		e.out.WriteByte(' ')
		e.writeVal(fs, aID)
	}
	e.out.WriteString(")\n")
	return nil
}

// needLandingPadSelectorSink reports whether emitLandingPad must anchor field 1
// (the i32 EH selector in $x1 on AArch64) with a non-removable sideeffect
// inline asm sink. At -O0 on AArch64, LLVM's RegAllocFast can leave live-in $x1
// dead and drop a PHI reload when many pointer PHIs enter a shared landingpad;
// Clang 18-20 strip pure (non-sideeffect) inline asm even at -O0. Optimized
// builds (-O1..-O3/-Os/-Oz) use the greedy allocator and omit the sink so empty
// cleanup pads fold away with zero overhead.
func (e *emitter) needLandingPadSelectorSink() bool {
	return e.opts.OptLevel == backend.OptO0 && e.rt.isAArch64 && !e.rt.isWasm && !e.rt.isEmbedded
}

func (e *emitter) emitLandingPadSelectorSink(fs *funcState, lpExpr string) {
	if !e.needLandingPadSelectorSink() {
		return
	}
	sel := fs.nextTmp("lpad.sel")
	e.out.WriteString("  ")
	e.out.WriteString(sel)
	e.out.WriteString(" = extractvalue { ptr, i32 } ")
	e.out.WriteString(lpExpr)
	e.out.WriteString(", 1\n")
	e.out.WriteString("  call void asm sideeffect \"\", \"r\"(i32 ")
	e.out.WriteString(sel)
	e.out.WriteString(") nounwind willreturn\n")
}

func (e *emitter) emitLandingPad(fs *funcState, v *lir.Value) error {
	// Include `cleanup` alongside `catch ptr null` so LLVM's DwarfEHPrepare
	// (pruneUnreachableResumes) never proves `resume` unreachable and replaces
	// _Unwind_Resume with a trap when an unrecovered panic or runtime.Goexit
	// propagates out of a defer-bearing function at -O2.
	clause := "cleanup\n          catch ptr null"
	if v.Flags&FlagCleanup != 0 {
		clause = "cleanup"
	}

	idx := int(v.ID)
	if raw := fs.lpadRawName[idx]; raw != "" {
		// LIR models OpLandingPad as returning the exception pointer (PhysPtr).
		// LLVM DWARF EH requires landingpad to return { ptr, i32 }, so we extract
		// field 0 for general uses while preserving raw { ptr, i32 } for OpResume.
		e.out.WriteString("  ")
		e.out.WriteString(raw)
		e.out.WriteString(" = landingpad { ptr, i32 }\n          ")
		e.out.WriteString(clause)
		e.out.WriteByte('\n')
		e.out.WriteString("  ")
		e.writeValDef(fs, v.ID)
		e.out.WriteString(" = extractvalue { ptr, i32 } ")
		e.out.WriteString(raw)
		e.out.WriteString(", 0\n")
		e.emitLandingPadSelectorSink(fs, raw)
		return nil
	}

	tyStr, err := e.llvmType(v.TypeID)
	if err != nil {
		return err
	}
	e.out.WriteString("  ")
	e.writeValDef(fs, v.ID)
	e.out.WriteString(" = landingpad ")
	e.out.WriteString(tyStr)
	e.out.WriteString("\n          ")
	e.out.WriteString(clause)
	e.out.WriteByte('\n')
	if tyStr == "{ ptr, i32 }" {
		e.emitLandingPadSelectorSink(fs, e.valExprString(fs, v.ID))
	}
	return nil
}

func (e *emitter) emitResume(fs *funcState, v *lir.Value) error {
	fn := fs.fn
	argID := fn.ValueArg(v.ID, 0)
	argIdx := int(argID)
	if raw := fs.lpadRawName[argIdx]; raw != "" {
		e.out.WriteString("  resume { ptr, i32 } ")
		e.out.WriteString(raw)
		e.out.WriteByte('\n')
		return nil
	}
	argTyID := fn.ValTypeID(argID)
	if e.cgu.Type(argTyID).Kind() == lir.PhysPtr {
		t0 := fs.nextTmp("res")
		t1 := fs.nextTmp("res")
		e.out.WriteString("  ")
		e.out.WriteString(t0)
		e.out.WriteString(" = insertvalue { ptr, i32 } poison, ptr ")
		e.writeVal(fs, argID)
		e.out.WriteString(", 0\n")
		e.out.WriteString("  ")
		e.out.WriteString(t1)
		e.out.WriteString(" = insertvalue { ptr, i32 } ")
		e.out.WriteString(t0)
		e.out.WriteString(", i32 0, 1\n")
		e.out.WriteString("  resume { ptr, i32 } ")
		e.out.WriteString(t1)
		e.out.WriteByte('\n')
		return nil
	}
	argTy, err := e.llvmType(argTyID)
	if err != nil {
		return err
	}
	e.out.WriteString("  resume ")
	e.out.WriteString(argTy)
	e.out.WriteByte(' ')
	e.writeVal(fs, argID)
	e.out.WriteByte('\n')
	return nil
}
