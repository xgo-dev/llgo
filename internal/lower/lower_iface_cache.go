package lower

import (
	"fmt"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func (fl *funcLowerer) canUseItabCache() bool {
	if fl.pl.opts.Target != nil && (fl.pl.opts.Target.IsFreestanding() || fl.pl.opts.Target.IsWasm()) {
		return false
	}
	return fl.tl.addrSize >= 4 && fl.tl.addrSize == fl.tl.wordSize
}

// emitCachedAssertI2ITab emits a per-call-site 1-word tagged atomic inline itab
// cache around runtime.assertI2ITab for interface-to-non-empty-interface
// assertions and narrowing conversions.
//
// Cache word encoding (single atomic word, zero torn reads):
//   - 0: uninitialized
//   - even non-zero: positive *rtABIITab (hit when cachedTab.typ == srcTyp)
//   - odd (srcTyp | 1): confirmed negative assertion for srcTyp (result = nil)
//
// Both *rtABIType and *rtABIITab are permanently GC-rooted in runtime.itabCache
// (and runtime.itabOverflowHead on overflow), so the cache word is noscan.
func (fl *funcLowerer) emitCachedAssertI2ITab(
	rttiPtr, isEface ssa.ValueID,
	isEfaceVal int64,
	tab ssa.ValueID,
	v goir.Value,
) ssa.ValueID {
	if !fl.canUseItabCache() {
		outTab := fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.ptrT, 0, "runtime.assertI2ITab", rttiPtr, isEface, tab)
		fl.setValDebug(outTab, v)
		fl.markSafepoint(outTab, nil)
		fl.wrapDeferInvokeIfNeeded(outTab)
		return outTab
	}

	cacheSym := fmt.Sprintf("%s.$itabCache.%d", fl.goFn.Sym(), fl.itabCacheSeq)
	fl.itabCacheSeq++
	if !fl.pl.seenGlobals[cacheSym] {
		fl.pl.seenGlobals[cacheSym] = true
		fl.pl.cgu.Globals = append(fl.pl.cgu.Globals, lir.Global{
			Sym:     cacheSym,
			TypeID:  fl.tl.wordT,
			Linkage: lir.LinkInternal,
			Vis:     lir.VisHidden,
			Const:   false,
			Align:   int32(fl.tl.addrSize),
		})
	}

	bEntry := fl.curBlk
	nullPtr := fl.lirFn.AddValue(bEntry, lir.OpConstNull, fl.tl.ptrT, 0, "")
	tabNonNil := fl.lirFn.AddValue(bEntry, lir.OpICmp, fl.tl.i1T, lir.ICmpNE, "", tab, nullPtr)
	bExtract := fl.lirFn.AddBlock()
	bDone := fl.lirFn.AddBlock()
	phiVals := make([]ssa.ValueID, 0, 5)

	fl.lirFn.SetBlock(bEntry, lir.BlockIf, []ssa.ValueID{tabNonNil}, []ssa.BlockID{bExtract, bDone})
	phiVals = append(phiVals, nullPtr)

	bProbe := bExtract
	srcTyp := tab
	if isEfaceVal == 0 {
		typSlot := fl.lirFn.AddValue(bExtract, lir.OpFieldPtr, fl.tl.ptrT, fl.tl.wordSize, "itab.typ", tab)
		srcTyp = fl.lirFn.AddValue(bExtract, lir.OpLoad, fl.tl.ptrT, fl.tl.addrSize, "", typSlot)
		srcTypNonNil := fl.lirFn.AddValue(bExtract, lir.OpICmp, fl.tl.i1T, lir.ICmpNE, "", srcTyp, nullPtr)
		bProbe = fl.lirFn.AddBlock()
		fl.lirFn.SetBlock(bExtract, lir.BlockIf, []ssa.ValueID{srcTypNonNil}, []ssa.BlockID{bProbe, bDone})
		phiVals = append(phiVals, nullPtr)
	}

	cacheAddr := fl.lirFn.AddValue(bProbe, lir.OpSymAddr, fl.tl.ptrT, 0, cacheSym)
	entry := fl.lirFn.AddValue(bProbe, lir.OpAtomicLoad, fl.tl.wordT, lir.AtomicAcquire, "", cacheAddr)
	zero := fl.lirFn.AddValue(bProbe, lir.OpConstInt, fl.tl.wordT, 0, "")
	one := fl.lirFn.AddValue(bProbe, lir.OpConstInt, fl.tl.wordT, 1, "")
	lowBit := fl.lirFn.AddValue(bProbe, lir.OpAnd, fl.tl.wordT, 0, "", entry, one)
	isNeg := fl.lirFn.AddValue(bProbe, lir.OpICmp, fl.tl.i1T, lir.ICmpNE, "", lowBit, zero)
	bCheckNeg := fl.lirFn.AddBlock()
	bCheckPos := fl.lirFn.AddBlock()
	bMiss := fl.lirFn.AddBlock()
	fl.lirFn.SetBlock(bProbe, lir.BlockIf, []ssa.ValueID{isNeg}, []ssa.BlockID{bCheckNeg, bCheckPos})

	// Positive cache path: entry != 0 && (entry & 1) == 0 && entry.typ == srcTyp.
	isNonZero := fl.lirFn.AddValue(bCheckPos, lir.OpICmp, fl.tl.i1T, lir.ICmpNE, "", entry, zero)
	cTrue1 := fl.lirFn.AddValue(bCheckPos, lir.OpConstInt, fl.tl.i1T, 1, "")
	expectNonZero := fl.lirFn.AddValue(bCheckPos, lir.OpLLVMIntrinsic, fl.tl.i1T, 0, "llvm.expect.i1", isNonZero, cTrue1)
	bPosTyp := fl.lirFn.AddBlock()
	fl.lirFn.SetBlock(bCheckPos, lir.BlockIf, []ssa.ValueID{expectNonZero}, []ssa.BlockID{bPosTyp, bMiss})

	cachedTab := fl.lirFn.AddValue(bPosTyp, lir.OpIntToPtr, fl.tl.ptrT, 0, "", entry)
	cachedTypSlot := fl.lirFn.AddValue(bPosTyp, lir.OpFieldPtr, fl.tl.ptrT, fl.tl.wordSize, "itab.typ", cachedTab)
	cachedTyp := fl.lirFn.AddValue(bPosTyp, lir.OpLoad, fl.tl.ptrT, fl.tl.addrSize, "", cachedTypSlot)
	posHit := fl.lirFn.AddValue(bPosTyp, lir.OpICmp, fl.tl.i1T, lir.ICmpEQ, "", cachedTyp, srcTyp)
	cTrue2 := fl.lirFn.AddValue(bPosTyp, lir.OpConstInt, fl.tl.i1T, 1, "")
	expectPosHit := fl.lirFn.AddValue(bPosTyp, lir.OpLLVMIntrinsic, fl.tl.i1T, 0, "llvm.expect.i1", posHit, cTrue2)
	fl.lirFn.SetBlock(bPosTyp, lir.BlockIf, []ssa.ValueID{expectPosHit}, []ssa.BlockID{bDone, bMiss})
	phiVals = append(phiVals, cachedTab)

	// Negative cache path: (entry & 1) == 1 && entry == (uintptr(srcTyp) | 1).
	srcTypInt := fl.lirFn.AddValue(bCheckNeg, lir.OpPtrToInt, fl.tl.wordT, 0, "", srcTyp)
	wantNeg := fl.lirFn.AddValue(bCheckNeg, lir.OpOr, fl.tl.wordT, 0, "", srcTypInt, one)
	negHit := fl.lirFn.AddValue(bCheckNeg, lir.OpICmp, fl.tl.i1T, lir.ICmpEQ, "", entry, wantNeg)
	fl.lirFn.SetBlock(bCheckNeg, lir.BlockIf, []ssa.ValueID{negHit}, []ssa.BlockID{bDone, bMiss})
	phiVals = append(phiVals, nullPtr)

	// Cold cache miss path: resolve via runtime.assertI2ITab and publish atomically.
	fl.curBlk = bMiss
	missTab := fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.ptrT, 0, "runtime.assertI2ITab", rttiPtr, isEface, tab)
	fl.setValDebug(missTab, v)
	fl.markSafepoint(missTab, nil)
	fl.wrapDeferInvokeIfNeeded(missTab)
	missNonNil := fl.lirFn.AddValue(fl.curBlk, lir.OpICmp, fl.tl.i1T, lir.ICmpNE, "", missTab, nullPtr)
	missTabInt := fl.lirFn.AddValue(fl.curBlk, lir.OpPtrToInt, fl.tl.wordT, 0, "", missTab)
	missSrcTypInt := fl.lirFn.AddValue(fl.curBlk, lir.OpPtrToInt, fl.tl.wordT, 0, "", srcTyp)
	missNegEntry := fl.lirFn.AddValue(fl.curBlk, lir.OpOr, fl.tl.wordT, 0, "", missSrcTypInt, one)
	storeVal := fl.lirFn.AddValue(fl.curBlk, lir.OpSelect, fl.tl.wordT, 0, "", missNonNil, missTabInt, missNegEntry)
	fl.lirFn.AddValue(fl.curBlk, lir.OpAtomicStore, fl.tl.voidT, lir.AtomicRelease, "", cacheAddr, storeVal)
	fl.lirFn.SetBlock(fl.curBlk, lir.BlockPlain, nil, []ssa.BlockID{bDone})
	phiVals = append(phiVals, missTab)

	fl.curBlk = bDone
	return fl.lirFn.AddValue(bDone, lir.OpPhi, fl.tl.ptrT, 0, "", phiVals...)
}
