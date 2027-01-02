package lower

import (
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

const (
	ehWrapKindDeferUnwind = 1
	ehWrapKindSingleBody  = 3
)

func isReflectTransparentBridgeSym(pkgPath, sym string) bool {
	switch pkgPath {
	case "reflect":
		return sym == "reflect.callReflect" || sym == "reflect.callMethod" ||
			sym == "reflect.Value.call" || sym == "(reflect.Value).call"
	case "runtime":
		return sym == "runtime.reflectcall" || sym == "runtime.rtReflectCallDispatch"
	}
	return false
}

func (fl *funcLowerer) isSingleBodyResume() bool {
	if !fl.isResumeFn || fl.pl.pkg.PkgPath() == "runtime" {
		return false
	}
	_, meta, hasMeta := resolveCoroOwnerMeta(fl.pl.pkg, fl.goFn.Sym())
	return hasMeta && meta.IsSingleBody
}

func (fl *funcLowerer) isTransparentRecoverWrap() bool {
	pkgPath := fl.pl.pkg.PkgPath()
	sym := fl.goFn.Sym()
	ownerSym := sym
	if fl.isResumeFn {
		if origSym, _, hasMeta := resolveCoroOwnerMeta(fl.pl.pkg, sym); hasMeta {
			ownerSym = origSym
		}
	}
	if isReflectTransparentBridgeSym(pkgPath, ownerSym) {
		return true
	}
	if pkgPath == "runtime" || isCoroDeferUnwindFunc(fl.pl.pkg, fl.goFn) {
		return false
	}
	if !fl.goFn.IsWrapper() && !fl.lirFn.Spec.HasAttr(lir.AttrWrapper) {
		return false
	}
	if isRecoverOnlyDeferThunk(fl.goFn) {
		return false
	}
	return symMayRecoverForPkg(fl.pl.pkg, fl.pl.facts, fl.pl.mayRecover, sym) &&
		wrapperMayDirectRecover(fl.pl.pkg, fl.pl.facts, fl.pl.mayRecover, fl.goFn)
}

// ehWrapKind returns the runtime.ehEnterWrap kind for single-body $sb$resume
// trampolines and $deferUnwind/$deferChain helpers when PCLN is disabled
// (!EmitPCLN). When PCLN is enabled, __llgo_pcln FlagSkip hides those frames
// with zero runtime overhead; direct-defer recover() uses O(1) m.ehCallDepth
// on all targets and never reads transparent ehWrap entries.
func (fl *funcLowerer) ehWrapKind() int64 {
	if fl.pl.opts.Target != nil && (fl.pl.opts.Target.IsWasm() || fl.pl.opts.Target.IsBareMetal()) {
		return 0
	}
	if fl.isSingleBodyResume() {
		if fl.pl.opts.EmitPCLN {
			return 0
		}
		return ehWrapKindSingleBody
	}
	if fl.pl.pkg.PkgPath() != "runtime" && isCoroDeferUnwindFunc(fl.pl.pkg, fl.goFn) {
		if !fl.pl.opts.EmitPCLN || wrapperMayDirectRecover(fl.pl.pkg, fl.pl.facts, fl.pl.mayRecover, fl.goFn) {
			return ehWrapKindDeferUnwind
		}
	}
	return 0
}

func (fl *funcLowerer) emitEHWrapEnter(b0 ssa.BlockID) {
	kind := fl.ehWrapKind()
	if kind == 0 {
		// Preserve lir.AttrWrapper (and noinline call boundaries) on transparent
		// recover wrappers so shouldTrackReturnFlagDepth skips m.ehCallDepth,
		// and preserve noinline calls inside single-body $sb$resume so LLVM
		// cannot inline user callees into a PCLN FlagSkip trampoline.
		if fl.isSingleBodyResume() && fl.meta != nil {
			fl.meta.noInlineCalls = true
		}
		if fl.isTransparentRecoverWrap() {
			fl.lirFn.Spec.Attr |= lir.AttrNoInline
			if fl.meta != nil {
				fl.meta.noInlineCalls = true
			}
			return
		}
		// Clear lir.AttrWrapper when a forwarding wrapper cannot reach depth-1
		// recover() so shouldTrackReturnFlagDepth and PCLN FlagWrapper agree.
		if fl.lirFn.Spec.HasAttr(lir.AttrWrapper) &&
			!fl.goFn.IsCoroResume() && !fl.goFn.IsCoroResumeUnwind() &&
			!isRecoverOnlyDeferThunk(fl.goFn) &&
			!isCoroOrDeferSkipWrapperSym(fl.goFn.Sym()) {
			fl.lirFn.Spec.Attr &^= lir.AttrWrapper
		}
		return
	}
	// Prevent LLVM from inlining an ehEnterWrap-instrumented wrapper into a
	// user caller (which would mark the caller's FP transparent) or tail-calling
	// past ehLeaveWrap.
	fl.lirFn.Spec.Attr |= lir.AttrNoInline | lir.AttrNoTailCalls
	if fl.meta != nil {
		fl.meta.hasEHWrap = true
	}
	kVal := fl.lirFn.AddValue(b0, lir.OpConstInt, fl.tl.i32T, kind, "")
	tok := fl.lirFn.AddValue(b0, lir.OpCall, fl.tl.i32T, 0, "runtime.ehEnterWrap", kVal)
	fl.lirFn.Value(tok).AddFlags(lir.FlagNoUnwind)
	fl.ehWrapTok = tok
}

func (fl *funcLowerer) emitEHWrapLeaves() {
	if fl.ehWrapTok == ssa.NoValue {
		return
	}
	for bi := range fl.lirFn.NumBlocks() {
		bid := ssa.BlockID(bi)
		if fl.lirFn.Block(bid).Kind() == lir.BlockRet {
			leave := fl.lirFn.AddValue(bid, lir.OpCall, fl.tl.voidT, 0, "runtime.ehLeaveWrap", fl.ehWrapTok)
			fl.lirFn.Value(leave).AddFlags(lir.FlagNoUnwind)
		}
	}
}

func isPassThroughPureOp(op lir.Op) bool {
	switch op {
	case lir.OpSelectN, lir.OpPhi,
		lir.OpConstInt, lir.OpConstFloat, lir.OpConstNull, lir.OpConstZero, lir.OpSymAddr,
		lir.OpBitCast, lir.OpPtrToInt, lir.OpIntToPtr,
		lir.OpZExt, lir.OpSExt, lir.OpTrunc, lir.OpInsertValue,
		lir.OpIAdd, lir.OpISub, lir.OpIMul, lir.OpAnd, lir.OpOr, lir.OpXor,
		lir.OpICmp, lir.OpSelect:
		return true
	}
	return false
}

func isDirectCallRetControls(preFn *lir.Func, ob *lir.Block, callID ssa.ValueID) bool {
	n := ob.NumControls()
	if n == 0 {
		return true
	}
	if n == 1 && ob.Control(0) == callID {
		return true
	}
	for ci := range n {
		cv := preFn.Value(ob.Control(ci))
		if cv.Op != lir.OpSelectN || cv.NumArgs() != 1 || cv.ArgID(0) != callID || cv.AuxInt != int64(ci) {
			return false
		}
	}
	return true
}

// isPassThroughUnwindCall reports whether an unwinding plain call at callPos in
// origBID can elide its trailing ehPending check because every path from after
// the call to BlockRet executes only pure non-memory/non-trapping value ops and
// the exact matching gcPop cleanup before returning (leaving gTLS.ehPending set
// for the caller). canTail is true when zero cleanup follows and controls return
// the call's direct result(s), allowing LLVM tail-call optimization.
func isPassThroughUnwindCall(preFn *lir.Func, origBID ssa.BlockID, callPos, shadowDepth int, trackDepth bool) (passThrough, canTail bool) {
	ob := preFn.Block(origBID)
	callID := ob.ValueID(callPos)
	remShadow := shadowDepth
	directSelectsOnly := true
	for k := callPos + 1; k < ob.NumValues(); k++ {
		w := preFn.Value(ob.ValueID(k))
		if isRetFlagGCPop(w) {
			if remShadow <= 0 {
				return false, false
			}
			remShadow--
			directSelectsOnly = false
			continue
		}
		if !isPassThroughPureOp(w.Op) {
			return false, false
		}
		if w.Op != lir.OpSelectN || w.NumArgs() != 1 || w.ArgID(0) != callID {
			directSelectsOnly = false
		}
	}
	if ob.Kind() == lir.BlockRet {
		if remShadow != 0 {
			return false, false
		}
		if !trackDepth && shadowDepth == 0 && directSelectsOnly {
			canTail = isDirectCallRetControls(preFn, ob, callID)
		}
		return true, canTail
	}
	if ob.Kind() != lir.BlockPlain || ob.NumSuccs() != 1 {
		return false, false
	}
	sb := preFn.Block(ob.Succ(0))
	if sb.Kind() != lir.BlockRet {
		return false, false
	}
	for k := range sb.NumValues() {
		w := preFn.Value(sb.ValueID(k))
		if isRetFlagGCPop(w) {
			if remShadow <= 0 {
				return false, false
			}
			remShadow--
			continue
		}
		if !isPassThroughPureOp(w.Op) {
			return false, false
		}
	}
	return remShadow == 0, false
}

// isCallSiteSafeNoPanicMapOp reports whether a non-invoke LIR call to
// runtime.makemap or runtime.mapassign_fast{str,64,32} is provably non-panicking
// at this call site without stamping LLVM FlagNoUnwind (preserving formal
// unconditional-nounwind audits on the runtime callees):
//   - runtime.makemap with constant hint in [0, 8] (at most 1 bucket, Go's
//     bucketCnt) cannot overflow maxMapAlloc regardless of map element size.
//   - runtime.mapassign_fast{str,64,32} only panics on a nil map; when the map
//     operand comes directly from runtime.makemap / OpStackAlloc or an earlier
//     assignment in the same block, it cannot panic.
func isCallSiteSafeNoPanicMapOp(preFn *lir.Func, v *lir.Value, _ int64, blkNonNilMaps map[ssa.ValueID]bool) bool {
	if v == nil || v.Op != lir.OpCall {
		return false
	}
	switch v.AuxSym {
	case "runtime.makemap":
		if v.NumArgs() < 2 {
			return false
		}
		hv := preFn.Value(v.ArgID(1))
		return hv.Op == lir.OpConstInt && hv.AuxInt >= 0 && hv.AuxInt <= 8
	case "runtime.mapassign_faststr", "runtime.mapassign_fast64", "runtime.mapassign_fast32":
		if v.NumArgs() < 2 {
			return false
		}
		mid := v.ArgID(1)
		if blkNonNilMaps[mid] {
			return true
		}
		mv := preFn.Value(mid)
		if mv.Op == lir.OpStackAlloc {
			return true
		}
		return mv.Op == lir.OpCall && (mv.AuxSym == "runtime.makemap" || mv.AuxSym == "runtime.makemap_small")
	}
	return false
}

// computeCGUMayNilFault computes the transitive set of CGU-defined functions
// that may trigger a hardware nil-pointer fault (either directly via an elided
// implicit nil check, via IPA facts, or transitively through same-CGU,
// indirect, or external calls).
func computeCGUMayNilFault(
	cgu *lir.CGU,
	pkg *goir.Package,
	facts *ipa.ProgramFacts,
	implicitNilFuncs map[string]bool,
) (map[string]bool, map[string]bool) {
	cguDef := make(map[string]bool, len(cgu.Funcs))
	mayNil := make(map[string]bool, len(cgu.Funcs))
	factsProvenNoNil := make(map[string]bool, len(cgu.Funcs))
	for _, fn := range cgu.Funcs {
		if fn == nil || fn.NumBlocks() == 0 {
			continue
		}
		sym := fn.Spec.Sym
		cguDef[sym] = true
		if implicitNilFuncs[sym] {
			mayNil[sym] = true
		} else if mn, known := factsMayNilFaultForSym(pkg, facts, sym); known {
			if mn {
				mayNil[sym] = true
			} else {
				factsProvenNoNil[sym] = true
			}
		}
	}
	for _, fn := range cgu.Funcs {
		if fn == nil || fn.NumBlocks() == 0 || mayNil[fn.Spec.Sym] || factsProvenNoNil[fn.Spec.Sym] {
			continue
		}
		for bi := range fn.NumBlocks() {
			b := fn.BlockAt(bi)
			for vi := range b.NumValues() {
				v := b.Value(vi)
				if v.Op == lir.OpCall && cguDef[v.AuxSym] {
					continue
				}
				if externalCallMayNilFault(v, facts, implicitNilFuncs) {
					mayNil[fn.Spec.Sym] = true
					break
				}
			}
			if mayNil[fn.Spec.Sym] {
				break
			}
		}
	}
	for changed := true; changed; {
		changed = false
		for _, fn := range cgu.Funcs {
			if fn == nil || fn.NumBlocks() == 0 || mayNil[fn.Spec.Sym] || factsProvenNoNil[fn.Spec.Sym] {
				continue
			}
			for bi := range fn.NumBlocks() {
				b := fn.BlockAt(bi)
				for vi := range b.NumValues() {
					v := b.Value(vi)
					if v.Op == lir.OpCall && cguDef[v.AuxSym] && mayNil[v.AuxSym] {
						mayNil[fn.Spec.Sym] = true
						changed = true
						break
					}
				}
				if mayNil[fn.Spec.Sym] {
					break
				}
			}
		}
	}
	return cguDef, mayNil
}
