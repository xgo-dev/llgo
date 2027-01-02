package lower

import (
	"strings"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func (fl *funcLowerer) isEntryDomBlock(bid ssa.BlockID) bool {
	return bid == 0 || fl.entryDomBlks[bid]
}

func skipInlineTLABForFunc(pkgPath string, fn *lir.Func) bool {
	if fn.Spec.Attr&(lir.AttrCold|lir.AttrMinSize|lir.AttrOptSize) != 0 {
		return true
	}
	sym := fn.Spec.Sym
	return strings.HasSuffix(sym, ".init") || strings.Contains(sym, ".init#") ||
		strings.Contains(sym, ".init$p") || isLowerPureVarInitSym(pkgPath, sym) ||
		strings.HasSuffix(sym, "$resumeUnwind")
}

// canInlineTLABBump reports whether an OpHeapAlloc of allocT can safely emit
// the inline register-pinned %tls -> mcache TLAB bump fast path with a cold
// preserve_mostcc refill fallback.
func (fl *funcLowerer) canInlineTLABBump(allocT goir.Type) bool {
	opts := fl.pl.opts
	if !opts.InlineRuntimeHooks || opts.DisableOpt || opts.DisableInline ||
		opts.OptimizeSize || opts.MinSize || opts.Sanitizer {
		return false
	}
	if fl.pl.pkg.PkgPath() == "runtime" {
		return false
	}
	if !opts.GCCaps.NeedsShadowRoots || !opts.GCCaps.NeedsWriteBarrier {
		return false
	}
	if opts.Target == nil || opts.Target.IsFreestanding() || !TargetSupportsSwiftSelfTLS(opts.Target) {
		return false
	}
	if fl.tl.wordSize != 8 || fl.tl.addrSize != 8 {
		return false
	}
	if fl.inColdBlock || fl.goFn.IsNoSplit() || skipInlineTLABForFunc(fl.pl.pkg.PkgPath(), fl.lirFn) {
		return false
	}
	sz := allocT.Size()
	return sz > 0 && sz <= gc.TLABMaxInlineSize
}

// allocTypeAllPtrWords reports whether every word in [0, allocT.Size()) is a
// GC pointer word. Free/swept slots in small scan spans default to all-1s
// heapBits (with trailing size-class padding zeroed), so all-pointer objects
// can bump directly from the scan TLAB with exact precision and zero bitmap
// writes; mixed pointer/scalar objects route through runtime.gcAlloc so
// gcSetSmallHeapBits records exact pointer bitmaps.
func (fl *funcLowerer) allocTypeAllPtrWords(allocT goir.Type) bool {
	sz := allocT.Size()
	if sz <= 0 || sz > gc.TLABMaxInlineSize {
		return false
	}
	wordSz := fl.tl.wordSize
	nWords := (sz + wordSz - 1) / wordSz
	if nWords <= 0 || nWords > 64 {
		return false
	}
	var mask uint64
	goir.VisitPtrWords(allocT, 0, wordSz, func(wordIdx int64) {
		if wordIdx >= 0 && wordIdx < nWords {
			mask |= uint64(1) << uint(wordIdx)
		}
	})
	want := ^uint64(0)
	if nWords < 64 {
		want = (uint64(1) << uint(nWords)) - 1
	}
	return mask == want
}

func (fl *funcLowerer) lowerHeapAlloc(v goir.Value) error {
	allocT := fl.allocElemType(v)
	if allocT.Size() == 0 {
		lid := fl.lirFn.AddValue(fl.curBlk, lir.OpSymAddr, fl.tl.ptrT, 0, "runtime.gcZeroBase")
		fl.bindSingleOrTuple(v, lid)
		return nil
	}
	noscan := v.HasFlag(goir.FlagNoScan) || !allocT.HasPointers()
	if fl.canInlineTLABBump(allocT) && (noscan || fl.allocTypeAllPtrWords(allocT)) {
		if bin, elemSize, ok := gc.TLABSmallBin(allocT.Size(), noscan); ok {
			return fl.emitInlineTLABBump(v, allocT, noscan, bin, elemSize)
		}
	}
	szVal := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.wordT, max(allocT.Size(), 1), "")
	var callID ssa.ValueID
	if noscan {
		callID = fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.ptrT, 0, "runtime.gcAllocNoScan", szVal)
	} else {
		rttiSym := fl.pl.typeGCRTTISym(allocT)
		rttiPtr := fl.lirFn.AddValue(fl.curBlk, lir.OpSymAddr, fl.tl.ptrT, 0, rttiSym)
		callID = fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.ptrT, 0, "runtime.gcAlloc", szVal, rttiPtr)
	}
	fl.setValDebug(callID, v)
	fl.lirFn.Value(callID).AddFlags(lir.FlagNoUnwind)
	fl.markSafepoint(callID, nil)
	resTypes := fl.dataResultTypes(v)
	if len(resTypes) > 0 {
		fl.registerGCRoot(callID, resTypes[0].ID())
	}
	fl.bindSingleOrTuple(v, callID)
	return nil
}

// emitInlineTLABBump lowers a constant small (<= 512 B) OpHeapAlloc into a
// lock-free inline TLAB bump over gTLS.mcache[bin] with an unlikely cold
// fallback to runtime.gcAlloc / runtime.gcAllocNoScan (which applyPreserveMostSlowPaths
// routes through a preserve_mostcc thunk).
//
// Invariants matched against runtime/gc_mcache.go & pprof_sampling.go:
//   - gTLS.mcache sits at gc.TLSLayout.MCacheOffset (48 on LP64) and points to
//     mState.tlab[0] (SoA [2][48]unsafe.Pointer, or nil before M attach / after detach).
//   - Each bin holds cur at tlab[0][bin] (offset bin*8) and endRaw at
//     tlab[1][bin] (offset (48+bin)*8), preventing 128-bit pair-load STLF stalls.
//   - During concurrent GC mark (gcPhase == 1), STW1 flushes all TLABs to
//     {nil, nil} and maxRun == 1 keeps them empty, so cur < endRaw fails
//     automatically with zero extra mark-phase branches.
//   - Scan bins (ns == 0) are always pre-zeroed (bit 0 of endRaw is always 0).
//   - Dirty noscan bins (ns == 1) tag bit 0 of endRaw; zeroed noscan allocs
//     require (endRaw & 1) == 0 && cur < endRaw.
//   - When MemProfileRate is in [1, TLABMemProfileDirectMaxRate], direct
//     per-alloc profiling routes through the cold slow path.
func (fl *funcLowerer) emitInlineTLABBump(v goir.Value, allocT goir.Type, noscan bool, bin int, elemSize int64) error {
	tlsLayout := gc.TLSLayoutForTarget(fl.tl.wordSize, fl.tl.addrSize)
	curOff := gc.TLABCurOffset(bin, fl.tl.addrSize)
	endOff := gc.TLABEndOffset(bin, fl.tl.addrSize)

	needMProfGuard := !fl.pl.opts.DisableMemProfile
	if needMProfGuard && !fl.pl.seenGlobals["runtime.MemProfileRate"] {
		vis := lir.VisDefault
		if fl.pl.opts.HideInternalSymbols && !fl.pl.opts.Target.IsWindows() {
			vis = lir.VisHidden
		}
		fl.pl.addGlobal(lir.Global{
			Sym:        "runtime.MemProfileRate",
			TypeID:     fl.tl.wordT,
			Linkage:    lir.LinkExternal,
			Vis:        vis,
			Align:      int32(fl.tl.wordAlign),
			ExternDecl: true,
		})
	}

	bEntry := fl.curBlk
	bCheck := fl.lirFn.AddBlock()
	bFast := fl.lirFn.AddBlock()
	bSlow := fl.lirFn.AddBlock()
	bMerge := fl.lirFn.AddBlock()

	// Entry guard: load gTLS.mcache (and runtime.MemProfileRate when MemProfile
	// is not pruned); bypass inline TLAB if mcache == nil or direct sampling is active.
	tlsVal := fl.emitTLSLoad(bEntry)
	mcacheSlot := fl.lirFn.AddValue(bEntry, lir.OpFieldPtr, fl.tl.ptrT, tlsLayout.MCacheOffset, "tls.mcache", tlsVal)
	fl.lirFn.Value(mcacheSlot).AddFlags(lir.FlagInBounds)
	tlab := fl.lirFn.AddValue(bEntry, lir.OpLoad, fl.tl.ptrT, fl.tl.addrSize, "", mcacheSlot)
	nullP := fl.lirFn.AddValue(bEntry, lir.OpConstNull, fl.tl.ptrT, 0, "")
	skipFast := fl.lirFn.AddValue(bEntry, lir.OpICmp, fl.tl.i1T, lir.ICmpEQ, "", tlab, nullP)

	if needMProfGuard {
		mprofAddr := fl.lirFn.AddValue(bEntry, lir.OpSymAddr, fl.tl.ptrT, 0, "runtime.MemProfileRate")
		mprofRate := fl.lirFn.AddValue(bEntry, lir.OpLoad, fl.tl.wordT, fl.tl.wordAlign, "", mprofAddr)
		c1 := fl.lirFn.AddValue(bEntry, lir.OpConstInt, fl.tl.wordT, 1, "")
		rateSub1 := fl.lirFn.AddValue(bEntry, lir.OpISub, fl.tl.wordT, 0, "", mprofRate, c1)
		cDirectMax := fl.lirFn.AddValue(bEntry, lir.OpConstInt, fl.tl.wordT, gc.TLABMemProfileDirectMaxRate, "")
		mprofDirect := fl.lirFn.AddValue(bEntry, lir.OpICmp, fl.tl.i1T, lir.ICmpULT, "", rateSub1, cDirectMax)
		skipFast = fl.lirFn.AddValue(bEntry, lir.OpOr, fl.tl.i1T, 0, "", skipFast, mprofDirect)
	}
	cFalse := fl.lirFn.AddValue(bEntry, lir.OpConstInt, fl.tl.i1T, 0, "")
	unlikelySkip := fl.lirFn.AddValue(bEntry, lir.OpLLVMIntrinsic, fl.tl.i1T, 0, "llvm.expect.i1", skipFast, cFalse)
	fl.lirFn.SetBlock(bEntry, lir.BlockIf, []ssa.ValueID{unlikelySkip}, []ssa.BlockID{bSlow, bCheck})

	// Bin check: load cur = tlab[0][bin] and endRaw = tlab[1][bin].
	curSlot := fl.lirFn.AddValue(bCheck, lir.OpFieldPtr, fl.tl.ptrT, curOff, "tlab.cur", tlab)
	fl.lirFn.Value(curSlot).AddFlags(lir.FlagInBounds)
	endSlot := fl.lirFn.AddValue(bCheck, lir.OpFieldPtr, fl.tl.ptrT, endOff, "tlab.end", tlab)
	fl.lirFn.Value(endSlot).AddFlags(lir.FlagInBounds)
	p := fl.lirFn.AddValue(bCheck, lir.OpLoad, fl.tl.ptrT, fl.tl.addrSize, "", curSlot)
	endRaw := fl.lirFn.AddValue(bCheck, lir.OpLoad, fl.tl.ptrT, fl.tl.addrSize, "", endSlot)
	pInt := fl.lirFn.AddValue(bCheck, lir.OpPtrToInt, fl.tl.wordT, 0, "", p)
	endInt := fl.lirFn.AddValue(bCheck, lir.OpPtrToInt, fl.tl.wordT, 0, "", endRaw)
	canBump := fl.lirFn.AddValue(bCheck, lir.OpICmp, fl.tl.i1T, lir.ICmpULT, "", pInt, endInt)
	if noscan {
		// Dirty noscan TLABs tag bit 0 of endRaw; fall back to slow zeroing path.
		oneW := fl.lirFn.AddValue(bCheck, lir.OpConstInt, fl.tl.wordT, 1, "")
		zeroW := fl.lirFn.AddValue(bCheck, lir.OpConstInt, fl.tl.wordT, 0, "")
		dirtyBit := fl.lirFn.AddValue(bCheck, lir.OpAnd, fl.tl.wordT, 0, "", endInt, oneW)
		clean := fl.lirFn.AddValue(bCheck, lir.OpICmp, fl.tl.i1T, lir.ICmpEQ, "", dirtyBit, zeroW)
		canBump = fl.lirFn.AddValue(bCheck, lir.OpAnd, fl.tl.i1T, 0, "", clean, canBump)
	}
	cTrue := fl.lirFn.AddValue(bCheck, lir.OpConstInt, fl.tl.i1T, 1, "")
	likelyBump := fl.lirFn.AddValue(bCheck, lir.OpLLVMIntrinsic, fl.tl.i1T, 0, "llvm.expect.i1", canBump, cTrue)
	fl.lirFn.SetBlock(bCheck, lir.BlockIf, []ssa.ValueID{likelyBump}, []ssa.BlockID{bFast, bSlow})

	// Fast bump: advance tlab[0][bin] = p + elemSize (zero safepoints, zero calls).
	nextP := fl.lirFn.AddValue(bFast, lir.OpFieldPtr, fl.tl.ptrT, elemSize, "", p)
	fl.lirFn.Value(nextP).AddFlags(lir.FlagInBounds)
	_ = fl.lirFn.AddValue(bFast, lir.OpStore, fl.tl.voidT, fl.tl.addrSize, "", curSlot, nextP)
	fl.lirFn.SetBlock(bFast, lir.BlockPlain, nil, []ssa.BlockID{bMerge})

	// Cold slow path: refill, mark-phase black alloc, assist, dirty noscan, or MemProfile.
	szVal := fl.lirFn.AddValue(bSlow, lir.OpConstInt, fl.tl.wordT, max(allocT.Size(), 1), "")
	var slowPtr ssa.ValueID
	if noscan {
		slowPtr = fl.lirFn.AddValue(bSlow, lir.OpCall, fl.tl.ptrT, 0, "runtime.gcAllocNoScan", szVal)
	} else {
		rttiSym := fl.pl.typeGCRTTISym(allocT)
		rttiPtr := fl.lirFn.AddValue(bSlow, lir.OpSymAddr, fl.tl.ptrT, 0, rttiSym)
		slowPtr = fl.lirFn.AddValue(bSlow, lir.OpCall, fl.tl.ptrT, 0, "runtime.gcAlloc", szVal, rttiPtr)
	}
	fl.setValDebug(slowPtr, v)
	fl.lirFn.Value(slowPtr).AddFlags(lir.FlagNoUnwind | lir.FlagCold)
	fl.markSafepoint(slowPtr, nil)
	fl.lirFn.SetBlock(bSlow, lir.BlockPlain, nil, []ssa.BlockID{bMerge})

	// Merge: predecessor order strictly [bFast, bSlow]. Because the TLAB hammock
	// contains only FlagNoUnwind ops, bMerge inherits entry-block dominance over
	// any subsequent defer landingpad / recover drain block.
	if fl.isEntryDomBlock(bEntry) {
		if fl.entryDomBlks == nil {
			fl.entryDomBlks = make(map[ssa.BlockID]bool, 4)
		}
		fl.entryDomBlks[bMerge] = true
	}
	fl.curBlk = bMerge
	ptrPhi := fl.lirFn.AddValue(bMerge, lir.OpPhi, fl.tl.ptrT, 0, "", p, slowPtr)
	fl.setValDebug(ptrPhi, v)
	resTypes := fl.dataResultTypes(v)
	if len(resTypes) > 0 {
		fl.registerGCRoot(ptrPhi, resTypes[0].ID())
	}
	fl.bindSingleOrTuple(v, ptrPhi)
	return nil
}

// tryLowerUninitSliceMake lowers an allocating FlagNoZero OpSliceMake (proven
// pointer-free, cap == len, and immediately overwritten by copy(dst, src)) to
// runtime.gcAllocNoScanUninit (when len is unconditionally in [0, maxElems]) or
// runtime.makesliceNoScanUninit (when len still requires makeslice range checks).
func (fl *funcLowerer) tryLowerUninitSliceMake(v goir.Value, elemT goir.Type, lenVal, capVal ssa.ValueID) (ssa.ValueID, bool) {
	if !v.HasFlag(goir.FlagNoZero) || elemT.HasPointers() || elemT.Size() <= 0 || lenVal != capVal {
		return ssa.NoValue, false
	}
	elemSz := elemT.Size()
	lenGo := v.Arg(0)
	directUninit := false
	switch lenGo.Op() {
	case goir.OpSliceLen:
		if lenGo.NumArgs() >= 1 && lenGo.Arg(0).Type().Kind() == goir.TypeSlice &&
			lenGo.Arg(0).Type().Elem().Valid() && lenGo.Arg(0).Type().Elem().Size() >= elemSz {
			directUninit = true
		}
	case goir.OpStringLen:
		if elemSz == 1 {
			directUninit = true
		}
	case goir.OpConstInt:
		if lenGo.AuxInt() > 0 && lenGo.AuxInt() <= fl.maxSliceElems(elemSz) {
			directUninit = true
		}
	}
	if directUninit {
		byteLen := lenVal
		if elemSz != 1 {
			elemSzVal := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.wordT, elemSz, "")
			byteLen = fl.lirFn.AddValue(fl.curBlk, lir.OpIMul, fl.tl.wordT, 0, "", lenVal, elemSzVal)
		}
		ptrVal := fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.ptrT, 0, "runtime.gcAllocNoScanUninit", byteLen)
		fl.setValDebug(ptrVal, v)
		fl.lirFn.Value(ptrVal).AddFlags(lir.FlagNoUnwind)
		fl.markSafepoint(ptrVal, nil)
		return ptrVal, true
	}
	elemSzVal := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.wordT, elemSz, "")
	ptrVal := fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.ptrT, 0, "runtime.makesliceNoScanUninit", elemSzVal, lenVal)
	fl.setValDebug(ptrVal, v)
	fl.markSafepoint(ptrVal, nil)
	fl.wrapDeferInvokeIfNeeded(ptrVal)
	return ptrVal, true
}
