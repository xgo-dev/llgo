package lower

import (
	"strings"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// applyResumeFuncAttrs configures linkage, visibility, and cold/size
// optimization attributes on synthesized coroutine helpers
// ($resume, $deferUnwind, $resumeUnwind).
func applyResumeFuncAttrs(pkg *goir.Package, fn goir.Func, spec *lir.FuncSpec) {
	applyRecoverDeferFuncAttrs(fn, spec)
	sym := fn.Sym()
	if isLowerInitSym(pkg.PkgPath(), sym) {
		if pkg.PkgPath() != "runtime" && !pkg.Policy().SuppressLoopPreempt() {
			spec.Attr |= lir.AttrCold | lir.AttrOptSize | lir.AttrMinSize | lir.AttrNoInline
		}
		return
	}
	if strings.HasSuffix(sym, "$deferUnwind") || strings.HasSuffix(sym, "$resumeUnwind") {
		spec.Linkage = lir.LinkInternal
		spec.Vis = lir.VisHidden
		spec.Attr |= lir.AttrCold | lir.AttrOptSize | lir.AttrMinSize | lir.AttrNoInline
		return
	}
	if !strings.HasSuffix(sym, "$resume") {
		spec.Attr |= classifyNormalFuncSizeAttr(pkg, fn)
		return
	}
	baseSym := strings.TrimSuffix(sym, "$resume")
	parentFn := pkg.Func(baseSym)
	parentLinkOnce := fn.IsLinkOnce() || isGenericInstSym(baseSym) ||
		(parentFn.Valid() && parentFn.IsDefined() && !parentFn.IsExported() && parentFn.IsLinkOnce())
	if parentLinkOnce {
		spec.Linkage = lir.LinkWeakODR
	} else {
		spec.Linkage = lir.LinkInternal
	}
	spec.Vis = lir.VisHidden
	if meta, ok := pkg.CoroFrameMeta(baseSym); ok {
		if !meta.HasLoopSuspend || meta.NumSites >= 3 ||
			(pkg.PkgPath() != "main" && !pkg.Policy().SuppressLoopPreempt() && fn.NumBlocks() >= 10) {
			spec.Attr |= lir.AttrCold | lir.AttrOptSize | lir.AttrNoInline
		}
	} else if fn.IsNoInline() {
		spec.Attr |= lir.AttrCold | lir.AttrOptSize | lir.AttrNoInline
	}
}

// classifyNormalFuncSizeAttr marks only genuinely cold functions (such as
// Error() formatters) with AttrCold | AttrOptSize | AttrMinSize, keeping normal
// runtime and stdlib functions at full -O2 speed (avoiding AttrMinSize's
// MachineOutliner and AttrOptSize's reduced inline threshold). Whole-program
// -Os/-Oz builds apply optsize/minsize uniformly in the LLVM backend.
func classifyNormalFuncSizeAttr(pkg *goir.Package, fn goir.Func) lir.FuncAttr {
	if !fn.IsDefined() || fn.NumBlocks() == 0 {
		return 0
	}
	pkgPath := pkg.PkgPath()
	if pkgPath == "main" || pkg.Policy().SuppressLoopPreempt() ||
		pkgPath == "internal/bytealg" || pkgPath == "internal/stringslite" {
		return 0
	}
	sym := fn.Sym()
	if strings.HasSuffix(sym, ").Error") {
		return lir.AttrCold | lir.AttrOptSize | lir.AttrMinSize
	}
	return 0
}

// goFuncHasLoop reports whether fn contains a CFG back-edge (natural loop).
func goFuncHasLoop(fn goir.Func) bool {
	if !fn.IsDefined() || fn.NumBlocks() <= 1 {
		return false
	}
	dt := fn.DomTree()
	for _, b := range dt.RPO() {
		gb := fn.Block(b)
		for si := range gb.NumSuccs() {
			if dt.Dominates(gb.Succ(si), b) {
				return true
			}
		}
	}
	return false
}

// markNoUnwindCalls tags non-invoke calls to verified non-panicking runtime
// helpers and proven !MayPanic Go functions with lir.FlagNoUnwind before
// shadow-stack lowering so gc_shadow.go avoids emitting spurious
// cleanup landingpads and LSDAs around non-unwinding calls.
func markNoUnwindCalls(fn *lir.Func, facts *ipa.ProgramFacts) {
	if fn == nil || fn.NumBlocks() == 0 {
		return
	}
	for bi := range fn.NumBlocks() {
		b := fn.Block(ssa.BlockID(bi))
		invokeCtrl := ssa.NoValue
		if b.Kind() == lir.BlockInvoke && b.NumControls() > 0 {
			invokeCtrl = b.Control(0)
		}
		for vi := range b.NumValues() {
			v := fn.Value(b.ValueID(vi))
			if v.Op != lir.OpCall || v.ID == invokeCtrl || v.HasFlag(lir.FlagNoUnwind) {
				continue
			}
			if isNoUnwindRuntimeCall(v.AuxSym) ||
				(facts != nil && facts.Func(v.AuxSym).Reachable() && !facts.Func(v.AuxSym).MayPanic()) {
				v.AddFlags(lir.FlagNoUnwind)
			}
		}
	}
}

// applyRecoverDeferFuncAttrs prevents LLVM from inlining functions that execute
// recover() or own defer frames (mirroring GoIR disallowInline) so
// direct-defer recover() observes exact Go frame boundaries at -O2.
func applyRecoverDeferFuncAttrs(fn goir.Func, spec *lir.FuncSpec) {
	if !fn.IsDefined() {
		return
	}
	for bi := range fn.NumBlocks() {
		gb := fn.Block(ssa.BlockID(bi))
		for vi := range gb.NumValues() {
			switch gb.Value(vi).Op() {
			case goir.OpRecover, goir.OpDeferPush, goir.OpDeferRun:
				spec.Attr |= lir.AttrNoInline | lir.AttrNoTailCalls
				return
			}
		}
	}
}

func isInternalDeferRuntimeHelper(sym string) bool {
	if strings.HasPrefix(sym, "__llgo_") {
		return true
	}
	switch sym {
	case "runtime.setClosureCtx", "runtime.getClosureCtx", "runtime.checkNil":
		return true
	}
	return strings.HasPrefix(sym, "runtime.gc") ||
		strings.HasPrefix(sym, "runtime.coro") ||
		strings.HasPrefix(sym, "runtime.tls") ||
		strings.HasPrefix(sym, "runtime.eh")
}

func isDerivedFromSlot(fn *lir.Func, id ssa.ValueID, slots map[ssa.ValueID]bool) bool {
	for depth := 0; depth < 8 && id != ssa.NoValue; depth++ {
		if slots[id] {
			return true
		}
		v := fn.Value(id)
		switch v.Op {
		case lir.OpFieldPtr, lir.OpGEP, lir.OpBitCast:
			if v.NumArgs() == 0 {
				return false
			}
			id = v.Arg(0).ID
		default:
			return false
		}
	}
	return false
}

// applyDeferRecoverCallAttrs enforces call-frame and fault-recovery preservation at -O2:
//   - Any defined function preserving frame pointers gets AttrNoTailCalls
//     ("disable-tail-calls"="true") so LLVM cannot drop frames via sibling
//     tail calls or tail-recursion elimination.
//   - Deferred calls inside defer-bearing functions, $deferUnwind/$resumeUnwind
//     helpers, and $expr method-expression wrappers receive lir.FlagNoInline so
//     LLVM cannot collapse a deferred callee into its panicking caller or
//     inline a target method into a transparent wrapper.
//   - Loads and stores touching defer control/argument/named-return stack slots
//     in defer-bearing functions receive lir.FlagVolatile so LLVM cannot
//     constant-fold defer_mask across unwind edges or delay named-return
//     updates across a faulting memory access under SetPanicOnFault.
func applyDeferRecoverCallAttrs(fn *lir.Func, goFn goir.Func, meta *funcLowerMeta) {
	if fn == nil || fn.NumBlocks() == 0 {
		return
	}
	if fn.Spec.HasAttr(lir.AttrPreserveFP) {
		fn.Spec.Attr |= lir.AttrNoTailCalls
	}
	if meta != nil && meta.hasDefer {
		var deferSyms map[string]bool
		for bi := range goFn.NumBlocks() {
			gb := goFn.Block(ssa.BlockID(bi))
			for vi := range gb.NumValues() {
				v := gb.Value(vi)
				if v.Op() == goir.OpDeferPush {
					if sym := v.SymName(); sym != "" {
						if deferSyms == nil {
							deferSyms = make(map[string]bool)
						}
						deferSyms[sym] = true
					}
				}
			}
		}
		var liveSlots map[ssa.ValueID]bool
		if len(meta.deferLiveSlots) > 0 {
			liveSlots = make(map[ssa.ValueID]bool, len(meta.deferLiveSlots))
			for _, slot := range meta.deferLiveSlots {
				liveSlots[slot] = true
			}
		}
		for bi := range fn.NumBlocks() {
			b := fn.Block(ssa.BlockID(bi))
			if b.Kind() == lir.BlockInvoke && b.NumControls() > 0 {
				cv := fn.Value(b.Control(0))
				if cv.Op == lir.OpCallIndirect || (cv.Op == lir.OpCall && deferSyms[cv.AuxSym]) {
					cv.AddFlags(lir.FlagNoInline)
				}
			}
			if len(liveSlots) == 0 {
				continue
			}
			for vi := range b.NumValues() {
				v := fn.Value(b.ValueID(vi))
				switch v.Op {
				case lir.OpLoad, lir.OpStore:
					if v.NumArgs() > 0 && isDerivedFromSlot(fn, v.Arg(0).ID, liveSlots) {
						v.AddFlags(lir.FlagVolatile)
					}
				case lir.OpMemmove, lir.OpMemcpy:
					if v.NumArgs() == 3 && (isDerivedFromSlot(fn, v.Arg(0).ID, liveSlots) || isDerivedFromSlot(fn, v.Arg(1).ID, liveSlots)) {
						v.AddFlags(lir.FlagVolatile)
					}
				case lir.OpMemset:
					if v.NumArgs() == 3 && isDerivedFromSlot(fn, v.Arg(0).ID, liveSlots) {
						v.AddFlags(lir.FlagVolatile)
					}
				}
			}
		}
	}
	sym := goFn.Sym()
	if strings.HasSuffix(sym, "$deferUnwind") || strings.HasSuffix(sym, "$resumeUnwind") || strings.HasSuffix(sym, "$expr") {
		for bi := range fn.NumBlocks() {
			b := fn.Block(ssa.BlockID(bi))
			for vi := range b.NumValues() {
				v := fn.Value(b.ValueID(vi))
				if v.Op == lir.OpCallIndirect || (v.Op == lir.OpCall && !isInternalDeferRuntimeHelper(v.AuxSym)) {
					v.AddFlags(lir.FlagNoInline)
				}
			}
		}
	}
}

// applyFuncNoUnwindAttr marks fn with lir.AttrNoUnwind when it has no defers
// and every call in its finalized LIR is proven non-unwinding (zero
// BlockInvoke, zero OpLandingPad/OpResume, zero non-FlagNoUnwind calls),
// letting LLVM omit uwtable(sync) and .eh_frame unwind metadata soundly.
func applyFuncNoUnwindAttr(fn *lir.Func, goFn goir.Func, meta *funcLowerMeta) {
	applyDeferRecoverCallAttrs(fn, goFn, meta)
	if fn == nil || fn.NumBlocks() == 0 || meta == nil || meta.hasDefer {
		return
	}
	switch goFn.Sym() {
	case "runtime.gopanic", "runtime.Goexit", "runtime.ehRaiseGoexit", "runtime.ehRaisePanicVal",
		"runtime.ehBacktrace", "runtime.Callers", "runtime.Caller", "runtime.Stack":
		return
	}
	for bi := range fn.NumBlocks() {
		b := fn.Block(ssa.BlockID(bi))
		if b.Kind() == lir.BlockInvoke {
			return
		}
		for vi := range b.NumValues() {
			v := fn.Value(b.ValueID(vi))
			switch v.Op {
			case lir.OpLandingPad, lir.OpResume, lir.OpInlineAsm:
				return
			case lir.OpCall, lir.OpCallIndirect:
				if !v.HasFlag(lir.FlagNoUnwind) {
					return
				}
				switch v.AuxSym {
				case "_Unwind_ForcedUnwind", "_Unwind_Backtrace", "_Unwind_RaiseException", "_Unwind_Resume":
					return
				}
			}
		}
	}
	fn.Spec.Attr |= lir.AttrNoUnwind
}
