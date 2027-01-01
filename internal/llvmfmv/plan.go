package llvmfmv

import (
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

type dispatchChoice struct {
	querySyms []string
	targetSym string
}

func x86NeedsTransform(cgu *lir.CGU, spec *target.Spec) bool {
	baseline := x86BaselineFeatures(spec)
	for _, fn := range cgu.Funcs {
		if fn.NumBlocks() == 0 || isGeneratedFMVFunc(fn.Spec.Sym) {
			continue
		}
		if x86MidwayFloorFeatures(fn.Spec.Sym) != "" {
			return true
		}
		if x86SigWideBits(cgu, fn.Spec.Sig) > 0 {
			return true
		}
		fnFeats := x86FuncFeatures(fn, baseline)
		fnRegBits := x86TargetRegBits(spec, fn.Spec.Platform.TargetFeatures)
		var v lir.Value
		for bi := range fn.NumBlocks() {
			bid := ssa.BlockID(bi)
			for vi := range fn.BlockNumValues(bid) {
				vid := fn.BlockValueID(bid, vi)
				op := fn.ValOp(vid)
				if op != lir.OpCall && op != lir.OpCallIndirect && op != lir.OpLLVMIntrinsic {
					continue
				}
				fn.FillValue(vid, &v)
				if v.Op == lir.OpCall && x86QuerySymToBit[v.AuxSym] != 0 {
					return true
				}
				if v.Op == lir.OpLLVMIntrinsic {
					if req := x86IntrinsicSymRequirement(v.AuxSym); req&^fnFeats != 0 {
						return true
					}
				}
				if x86CallWideBits(cgu, fn, &v) > fnRegBits {
					return true
				}
			}
		}
	}
	return false
}

const x86VecGuardFeatures = featAVX | featAVX2 | featAVX512 | featFMA |
	featAVXAES | featVAES | featAVXVNNI | featAVX512VAES | featAVX512GFNI |
	featAVX512VPCLMULQDQ | featAVX512VBMI | featAVX512VBMI2 |
	featAVX512BITALG | featAVX512VPOPCNTDQ | featAVX512VNNI

func planX86(cgu *lir.CGU, spec *target.Spec) (bool, error) {
	baseline := x86BaselineFeatures(spec)
	nOrig := len(cgu.Funcs)
	leaves := newOutlineCache(cgu)
	adapters := newWideAdapterCache(cgu)
	changed := false

	for idx := range nOrig {
		fn := cgu.Funcs[idx]
		if fn.NumBlocks() == 0 || isGeneratedFMVFunc(fn.Spec.Sym) {
			continue
		}
		queryBaseline := x86FuncFeatures(fn, baseline)
		if floor := x86MidwayFloorFeatures(fn.Spec.Sym); floor != "" {
			merged := mergeFeatureStrings(fn.Spec.Platform.TargetFeatures, floor)
			if merged != fn.Spec.Platform.TargetFeatures {
				fn.Spec.Platform.TargetFeatures = merged
				changed = true
			}
		}
		// Functions whose own Go signature carries 256-bit or 512-bit vectors
		// must compile with at least +avx / +avx,+avx512f so their fixed YMM/ZMM
		// calling convention matches callers across packages without folding
		// independent Go CPU feature queries.
		if sigFloor := x86WidthFeatureString(x86SigWideBits(cgu, fn.Spec.Sig)); sigFloor != "" {
			merged := mergeFeatureStrings(fn.Spec.Platform.TargetFeatures, sigFloor)
			if merged != fn.Spec.Platform.TargetFeatures {
				fn.Spec.Platform.TargetFeatures = merged
				changed = true
			}
		}
		fnFeats := x86FuncFeatures(fn, baseline)
		fnRegBits := x86TargetRegBits(spec, fn.Spec.Platform.TargetFeatures)
		usedQueries := funcUsesQueries(fn, x86QuerySymToBit)

		// Collect baseline-guaranteed queries that can fold to true immediately.
		// Midway and wide-signature floors grant machine ISA capabilities without
		// folding independent source-level CPU queries (e.g. GODEBUG=cpu.*=off).
		guaranteedFold := make(map[string]bool)
		dynamicQueries := make(map[string]uint64)
		for sym, bit := range x86QuerySymToBit {
			if queryBaseline&bit != 0 {
				guaranteedFold[sym] = true
			} else {
				dynamicQueries[sym] = bit
			}
		}

		var guards []uint64
		var guardedISA uint64
		var unguardedIntrReq uint64
		var unguardedCallWideBits int
		if usedQueries != 0 {
			guards = blockGuards(fn, dynamicQueries)
		}
		var v lir.Value
		for bi := range fn.NumBlocks() {
			var facts uint64
			if guards != nil {
				facts = guards[bi]
			}
			factsRegBits := x86MaskRegBits(facts)
			bid := ssa.BlockID(bi)
			for vi := range fn.BlockNumValues(bid) {
				fn.FillValue(fn.BlockValueID(bid, vi), &v)
				req := x86OpRequirement(&v)
				if facts != 0 {
					guardedISA |= req & facts
					// Guarded 128-bit or wider vector work under AVX/AVX2/AVX-512
					// benefits from VEX/EVEX encoding in the specialized clone.
					if isVectorWork(&v) {
						guardedISA |= facts & x86VecGuardFeatures
					}
				} else if v.Op == lir.OpLLVMIntrinsic {
					unguardedIntrReq |= x86IntrinsicSymRequirement(v.AuxSym)
				}
				if callW := x86CallWideBits(cgu, fn, &v); callW > max(fnRegBits, factsRegBits) {
					if callW > unguardedCallWideBits {
						unguardedCallWideBits = callW
					}
				}
			}
		}

		// Strip features already guaranteed by baseline/fn attributes.
		guardedISA &^= fnFeats
		unguardedIntrReq &^= fnFeats
		if unguardedCallWideBits >= 512 && fnRegBits < 512 {
			guardedISA |= featAVX512
		} else if unguardedCallWideBits >= 256 && fnRegBits < 256 {
			guardedISA |= featAVX
		}

		// Case 1: Function has guarded feature regions -> emit FMV clones + dispatcher.
		if guardedISA != 0 {
			versionMasks := x86VersionMasks(guardedISA)
			var suffixes []string
			suffixes = append(suffixes, symbolPrefix+"guard_base")
			for _, m := range versionMasks {
				suffixes = append(suffixes, x86Suffix(m))
			}
			if err := checkSymbolCollisions(cgu, fn.Spec.Sym, suffixes); err != nil {
				return false, err
			}

			// Emit specialized clones from highest priority down to lowest while
			// tracking which predicates are mathematically ruled out along the
			// dispatcher's fall-through chain so every clone folds soundly.
			choices := make([]dispatchChoice, 0, len(versionMasks))
			var ruledOut uint64
			var priorMultiChecks []uint64
			for vi := len(versionMasks) - 1; vi >= 0; vi-- {
				m := versionMasks[vi]
				qBits := x86MinimalQueryBits(m)
				enabled := fnFeats | x86ExpandImplied(m)
				foldTrueBits := queryBaseline | x86ExpandImplied(m)
				falseBits := x86CloseRuledOut(ruledOut)
				for _, prevQ := range priorMultiChecks {
					rem := prevQ &^ foldTrueBits
					if rem != 0 && rem&(rem-1) == 0 {
						falseBits |= rem
					}
				}
				falseBits = x86CloseRuledOut(falseBits) &^ foldTrueBits

				cloneFold := make(map[string]bool, len(guaranteedFold)+len(x86Predicates))
				for k, v := range guaranteedFold {
					cloneFold[k] = v
				}
				for _, p := range x86Predicates {
					if foldTrueBits&p.bit != 0 {
						cloneFold[p.sym] = true
					} else if falseBits&p.bit != 0 {
						cloneFold[p.sym] = false
					}
				}

				featsStr := formatX86Features(m)
				cloneRegBits := x86TargetRegBits(spec, mergeFeatureStrings(fn.Spec.Platform.TargetFeatures, featsStr))
				cloneRewriter := func(c *lir.CGU, dst *lir.Func, b ssa.BlockID, orig *lir.Value, valMap []ssa.ValueID, isInvoke bool) (rewriteResult, bool) {
					if callW := x86CallWideBits(c, fn, orig); callW > cloneRegBits {
						return adapters.adaptWideCall(fn, dst, b, orig, valMap, callW, isInvoke), true
					}
					if enabled&featAVX512VPCLMULQDQ != 0 {
						if nid, ok := rewriteX86VPCLMUL(c, dst, b, orig, valMap); ok {
							return rewriteResult{valID: nid}, true
						}
						if orig.Op == lir.OpSIMD && lir.SIMDOp(orig.AuxInt) == lir.SIMDClmul {
							return rewriteResult{valID: leaves.outlineIntrinsic(dst, b, orig, valMap, formatX86Features(featAVX512VPCLMULQDQ))}, true
						}
					}
					if orig.Op == lir.OpLLVMIntrinsic {
						if req := x86IntrinsicSymRequirement(orig.AuxSym); req&^enabled != 0 {
							return rewriteResult{valID: leaves.outlineIntrinsic(dst, b, orig, valMap, formatX86Features(req))}, true
						}
					}
					return rewriteResult{}, false
				}
				cloneFn := cloneFuncFolded(cgu, fn, fn.Spec.Sym+x86Suffix(m), featsStr, cloneFold, cloneRewriter)
				cgu.Funcs = append(cgu.Funcs, cloneFn)
				choices = append(choices, dispatchChoice{
					querySyms: x86PredicateQuerySyms(qBits),
					targetSym: cloneFn.Spec.Sym,
				})

				if qBits&(qBits-1) == 0 {
					ruledOut |= qBits
				} else {
					priorMultiChecks = append(priorMultiChecks, qBits)
				}
			}

			// Emit the baseline fallback clone with every ruled-out predicate folded
			// to false (pruning dead AVX2/AVX-512 branches) and any remaining
			// feature-requiring intrinsics or wide calls safely adapted.
			baseFalseBits := x86CloseRuledOut(ruledOut) &^ queryBaseline
			baseFold := make(map[string]bool, len(guaranteedFold)+len(x86Predicates))
			for k, v := range guaranteedFold {
				baseFold[k] = v
			}
			for _, p := range x86Predicates {
				if baseFalseBits&p.bit != 0 {
					baseFold[p.sym] = false
				}
			}
			baseRewriter := func(c *lir.CGU, dst *lir.Func, b ssa.BlockID, orig *lir.Value, valMap []ssa.ValueID, isInvoke bool) (rewriteResult, bool) {
				if callW := x86CallWideBits(c, fn, orig); callW > fnRegBits {
					return adapters.adaptWideCall(fn, dst, b, orig, valMap, callW, isInvoke), true
				}
				if orig.Op == lir.OpLLVMIntrinsic {
					if req := x86IntrinsicSymRequirement(orig.AuxSym); req&^fnFeats != 0 {
						return rewriteResult{valID: leaves.outlineIntrinsic(dst, b, orig, valMap, formatX86Features(req))}, true
					}
				}
				return rewriteResult{}, false
			}
			baseClone := cloneFuncFolded(cgu, fn, fn.Spec.Sym+symbolPrefix+"guard_base", "", baseFold, baseRewriter)
			cgu.Funcs = append(cgu.Funcs, baseClone)

			disp := buildDispatcher(cgu, spec, fn, baseClone.Spec.Sym, choices)
			cgu.ReplaceFunc(idx, disp)
			stripDispatcherDebug(cgu, fn.Spec.Sym)
			changed = true
			continue
		}

		// Case 2: No dynamic FMV clones needed, but baseline-guaranteed queries,
		// unguarded feature-specific LLVM intrinsics, or wide calls need rewriting.
		hasGuaranteedQuery := false
		for sym := range guaranteedFold {
			if usedQueries&x86QuerySymToBit[sym] != 0 {
				hasGuaranteedQuery = true
				break
			}
		}
		if hasGuaranteedQuery || unguardedIntrReq != 0 || unguardedCallWideBits > fnRegBits {
			rewriter := func(c *lir.CGU, dst *lir.Func, b ssa.BlockID, orig *lir.Value, valMap []ssa.ValueID, isInvoke bool) (rewriteResult, bool) {
				if callW := x86CallWideBits(c, fn, orig); callW > fnRegBits {
					return adapters.adaptWideCall(fn, dst, b, orig, valMap, callW, isInvoke), true
				}
				if fnFeats&featAVX512VPCLMULQDQ != 0 {
					if nid, ok := rewriteX86VPCLMUL(c, dst, b, orig, valMap); ok {
						return rewriteResult{valID: nid}, true
					}
				}
				if orig.Op == lir.OpLLVMIntrinsic {
					if req := x86IntrinsicSymRequirement(orig.AuxSym); req&^fnFeats != 0 {
						return rewriteResult{valID: leaves.outlineIntrinsic(dst, b, orig, valMap, formatX86Features(req))}, true
					}
				}
				return rewriteResult{}, false
			}
			rewritten := cloneFuncFolded(cgu, fn, fn.Spec.Sym, "", guaranteedFold, rewriter)
			rewritten.Spec.Linkage = fn.Spec.Linkage
			rewritten.Spec.Vis = fn.Spec.Vis
			rewritten.Spec.Attr = fn.Spec.Attr
			rewritten.Spec.Section = fn.Spec.Section
			cgu.ReplaceFunc(idx, rewritten)
			changed = true
		}
	}
	return changed, nil
}

// layoutResultTuple builds the physical multi-result struct whose Go ABI
// offsets/size are preserved under LLVM's target layout: an unpacked struct
// when LLVM's natural layout agrees, otherwise an explicit-padding packed
// struct (e.g. RV32/Xtensa result tuples containing i64/f64).
func layoutResultTuple(cgu *lir.CGU, results []lir.TypeID) (lir.TypeID, []int) {
	plan := cgu.PlanGoResultTuple(results)
	i8 := findOrAddType(cgu, lir.PhysI8, 1, 1)
	out := make([]lir.TypeID, len(plan.Fields))
	pads := make([]bool, len(plan.Fields))
	for i, f := range plan.Fields {
		if f.IsPadding {
			out[i] = cgu.AddArrayType(i8, f.PadBytes)
			pads[i] = true
		} else {
			out[i] = f.TypeID
		}
	}
	return cgu.AddStructTypeWithPadding(plan.Size, plan.Align, plan.Packed, out, pads), plan.PhysIdx
}

// buildDispatcher creates a branch dispatcher keeping orig's exact symbol,
// linkage, visibility, signature, and section (retaining only orig's baseline
// or signature/Midway floor features). Each choice checks its runtime CPU
// feature query method(s) in priority order and forwards to the matching FMV clone.
func buildDispatcher(cgu *lir.CGU, targetSpec *target.Spec, orig *lir.Func, baseSym string, choices []dispatchChoice) *lir.Func {
	spec := orig.Spec
	disp := cgu.NewDetachedFunc(spec)
	b0 := disp.AddBlock()

	nParams := len(spec.Sig.Params)
	params := make([]ssa.ValueID, nParams)
	canTail := !spec.Sig.Variadic
	if targetSpec != nil && targetSpec.IsWindows() && x86SigWideBits(cgu, spec.Sig) > 0 {
		// On Windows x64, wide vector arguments are passed via caller-owned
		// indirect stack copies, so tail-calling would alias invalid frame slots.
		canTail = false
	}
	tlsParamIdx := -1
	for i, p := range spec.Sig.Params {
		params[i] = disp.AddValue(b0, lir.OpParam, p.TypeID, int64(i), "")
		if p.IsByVal() || p.IsSRet() {
			canTail = false
		}
		if p.IsSwiftSelf() {
			tlsParamIdx = i
		}
	}

	retT := findOrAddType(cgu, lir.PhysVoid, 0, 1)
	var retPhysIdx []int
	if len(spec.Sig.Results) == 1 {
		retT = spec.Sig.Results[0]
	} else if len(spec.Sig.Results) > 1 {
		retT, retPhysIdx = layoutResultTuple(cgu, spec.Sig.Results)
	}

	i1T := findOrAddType(cgu, lir.PhysI1, 1, 1)
	queryArgsFor := func(qSym string) ([]ssa.ValueID, lir.FuncSig, bool) {
		for bi := range orig.NumBlocks() {
			b := orig.Block(ssa.BlockID(bi))
			for vi := range b.NumValues() {
				v := orig.Value(b.ValueID(vi))
				if v.Op == lir.OpCall && v.AuxSym == qSym {
					cs, hasCS := orig.CallSig(v.ID)
					if v.NumArgs() == 0 {
						return nil, cs, hasCS
					}
					args := make([]ssa.ValueID, v.NumArgs())
					for ai := range v.NumArgs() {
						if hasCS && ai < len(cs.Params) && cs.Params[ai].IsSwiftSelf() && tlsParamIdx >= 0 {
							args[ai] = params[tlsParamIdx]
						} else {
							args[ai] = disp.AddValue(b0, lir.OpConstZero, v.Arg(ai).TypeID, 0, "")
						}
					}
					return args, cs, hasCS
				}
			}
		}
		emptyStructT := findOrAddEmptyStructType(cgu)
		if tlsParamIdx >= 0 {
			cs := lir.FuncSig{
				CallConv: lir.CCGo,
				Params:   []lir.ParamSpec{{TypeID: emptyStructT}, spec.Sig.Params[tlsParamIdx]},
				Results:  []lir.TypeID{i1T},
			}
			return []ssa.ValueID{disp.AddValue(b0, lir.OpConstZero, emptyStructT, 0, ""), params[tlsParamIdx]}, cs, true
		}
		return []ssa.ValueID{disp.AddValue(b0, lir.OpConstZero, emptyStructT, 0, "")}, lir.FuncSig{}, false
	}

	emitForward := func(blk ssa.BlockID, targetSym string) {
		call := disp.AddValue(blk, lir.OpCall, retT, int64(spec.Sig.CallConv), targetSym, params...)
		if spec.IsNoUnwind() {
			disp.Value(call).AddFlags(lir.FlagNoUnwind)
		}
		if canTail {
			disp.Value(call).AddFlags(lir.FlagTail)
		}
		if spec.Sig.CallConv != lir.CCGo || !canTail || tlsParamIdx >= 0 {
			disp.SetCallSig(call, spec.Sig)
		}
		switch len(spec.Sig.Results) {
		case 0:
			disp.SetBlock(blk, lir.BlockRet, nil, nil)
		case 1:
			disp.SetBlock(blk, lir.BlockRet, []ssa.ValueID{call}, nil)
		default:
			rets := make([]ssa.ValueID, len(spec.Sig.Results))
			for ri, rt := range spec.Sig.Results {
				idx := ri
				if ri < len(retPhysIdx) {
					idx = retPhysIdx[ri]
				}
				rets[ri] = disp.AddValue(blk, lir.OpSelectN, rt, int64(idx), "", call)
			}
			disp.SetBlock(blk, lir.BlockRet, rets, nil)
		}
	}

	curBlk := b0
	for _, ch := range choices {
		var cond ssa.ValueID
		for _, qSym := range ch.querySyms {
			qArgs, qCS, hasQCS := queryArgsFor(qSym)
			qCall := disp.AddValue(curBlk, lir.OpCall, i1T, int64(lir.CCGo), qSym, qArgs...)
			disp.Value(qCall).AddFlags(lir.FlagNoUnwind)
			if hasQCS {
				disp.SetCallSig(qCall, qCS)
			}
			if cond == ssa.NoValue {
				cond = qCall
			} else {
				cond = disp.AddValue(curBlk, lir.OpAnd, i1T, 0, "", cond, qCall)
			}
		}
		bMatch := disp.AddBlock()
		bNext := disp.AddBlock()
		disp.SetBlock(curBlk, lir.BlockIf, []ssa.ValueID{cond}, []ssa.BlockID{bMatch, bNext})
		emitForward(bMatch, ch.targetSym)
		curBlk = bNext
	}
	emitForward(curBlk, baseSym)
	return disp
}
