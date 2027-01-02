package lower

import (
	"strings"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// canUseFaultB1ImplicitNil reports whether a defer- or dstack-owning function
// under HasPanicOnFault() is guaranteed to receive a Decision B1 fault
// landingpad (no native Tier-3 catch and at least one guaranteed Tier-2
// unwinding invoke), allowing hardware page-0 nil checks at zero extra LSDA cost.
func (fl *funcLowerer) canUseFaultB1ImplicitNil(rpo []ssa.BlockID) bool {
	if fl.pl.facts == nil || !fl.pl.facts.HasPanicOnFault() || fl.hasBlockingC {
		return false
	}
	pkgPath := fl.pl.pkg.PkgPath()
	enclosingNoPanic := fl.enclosingFuncNoPanic()
	hasGuaranteedTier2Invoke := false
	for _, bid := range rpo {
		gb := fl.goFn.Block(bid)
		for vi := range gb.NumValues() {
			v := gb.Value(vi)
			switch v.Op() {
			case goir.OpForeignCall:
				return false
			case goir.OpCallIndirect:
				if v.NumArgs() > 0 && v.Arg(0).Type().IsNativeFunc() {
					return false
				}
				if !enclosingNoPanic && !v.HasFlag(goir.FlagDirectCall) && v.NumArgs() > 0 &&
					fl.pl.facts.FuncSigMayPanicForPkg(pkgPath, goir.CanonicalFuncSigKey(v.Arg(0).Type())) {
					hasGuaranteedTier2Invoke = true
				}
			case goir.OpCall:
				sym := v.SymName()
				if callee := fl.pl.pkg.Func(sym); callee.Valid() && callee.Sig().IsNativeFunc() {
					return false
				}
				if !enclosingNoPanic && !hasGuaranteedTier2Invoke && isGuaranteedTier2MayPanicGoCall(fl.pl.facts, sym) {
					hasGuaranteedTier2Invoke = true
				}
			case goir.OpIfaceCall:
				if !enclosingNoPanic && fl.pl.facts.IfaceSlotForPkg(pkgPath, goir.IfaceCallSlotKey(v)).MayPanic() {
					hasGuaranteedTier2Invoke = true
				}
			case goir.OpPanic:
				hasGuaranteedTier2Invoke = true
			}
		}
	}
	return hasGuaranteedTier2Invoke
}

func isGuaranteedTier2MayPanicGoCall(facts *ipa.ProgramFacts, sym string) bool {
	if sym == "" || facts == nil {
		return false
	}
	for _, pfx := range []string{
		"runtime.", "runtime/", "internal/runtime/", "sync/atomic.",
		"math.", "math/bits.", "crypto/internal/constanttime.",
		"simd/", "device/", "C.", "llvm.", "__llgo", "gojs.", "unsafe.",
	} {
		if strings.HasPrefix(sym, pfx) {
			return false
		}
	}
	ff := facts.Func(sym)
	return ff.Reachable() && ff.MayPanic()
}

// inlineAtomicIntrinsicAccessSize returns the accessed byte width (>0) when w
// is a goir.OpCall lowered inline by target.TryLowerStdIntrinsic into a single
// hardware lir.OpAtomicLoad/Store/RMW/CmpXchg on Arg(0) with zero write barrier.
func inlineAtomicIntrinsicAccessSize(w goir.Value, wordSize, addrSize int64) int64 {
	sym, nargs := w.SymName(), w.NumArgs()
	switch sym {
	case "sync/atomic.LoadInt32", "sync/atomic.LoadUint32",
		"internal/runtime/atomic.Load", "internal/runtime/atomic.Loadint32", "internal/runtime/atomic.LoadAcq":
		if nargs == 1 {
			return 4
		}
	case "sync/atomic.StoreInt32", "sync/atomic.StoreUint32",
		"internal/runtime/atomic.Store", "internal/runtime/atomic.Storeint32", "internal/runtime/atomic.StoreRel",
		"sync/atomic.AddInt32", "sync/atomic.AddUint32", "internal/runtime/atomic.Xadd", "internal/runtime/atomic.Xaddint32",
		"sync/atomic.SwapInt32", "sync/atomic.SwapUint32", "internal/runtime/atomic.Xchg", "internal/runtime/atomic.Xchgint32":
		if nargs == 2 {
			return 4
		}
	case "sync/atomic.CompareAndSwapInt32", "sync/atomic.CompareAndSwapUint32",
		"internal/runtime/atomic.Cas", "internal/runtime/atomic.Casint32", "internal/runtime/atomic.CasRel":
		if nargs == 3 {
			return 4
		}
	case "sync/atomic.LoadInt64", "sync/atomic.LoadUint64",
		"internal/runtime/atomic.Load64", "internal/runtime/atomic.Loadint64", "internal/runtime/atomic.LoadAcq64":
		if wordSize == 8 && nargs == 1 {
			return 8
		}
	case "sync/atomic.StoreInt64", "sync/atomic.StoreUint64",
		"internal/runtime/atomic.Store64", "internal/runtime/atomic.Storeint64", "internal/runtime/atomic.StoreRel64",
		"sync/atomic.AddInt64", "sync/atomic.AddUint64", "internal/runtime/atomic.Xadd64", "internal/runtime/atomic.Xaddint64",
		"sync/atomic.SwapInt64", "sync/atomic.SwapUint64", "internal/runtime/atomic.Xchg64", "internal/runtime/atomic.Xchgint64":
		if wordSize == 8 && nargs == 2 {
			return 8
		}
	case "sync/atomic.CompareAndSwapInt64", "sync/atomic.CompareAndSwapUint64",
		"internal/runtime/atomic.Cas64", "internal/runtime/atomic.Casint64":
		if wordSize == 8 && nargs == 3 {
			return 8
		}
	case "sync/atomic.LoadUintptr", "internal/runtime/atomic.Loaduintptr", "internal/runtime/atomic.Loaduint",
		"internal/runtime/atomic.LoadAcquintptr":
		if nargs == 1 {
			return wordSize
		}
	case "sync/atomic.StoreUintptr", "internal/runtime/atomic.Storeuintptr", "internal/runtime/atomic.StoreReluintptr",
		"sync/atomic.AddUintptr", "internal/runtime/atomic.Xadduintptr",
		"sync/atomic.SwapUintptr", "internal/runtime/atomic.Xchguintptr":
		if nargs == 2 {
			return wordSize
		}
	case "sync/atomic.CompareAndSwapUintptr", "internal/runtime/atomic.Casuintptr":
		if nargs == 3 {
			return wordSize
		}
	case "sync/atomic.LoadPointer", "internal/runtime/atomic.Loadp":
		if addrSize == wordSize && nargs == 1 {
			return addrSize
		}
	}
	return 0
}

// findGuaranteedFollowingNilCheck reports whether an OpIfaceType(nonEmptyIface)
// producing typePtrID at gb.Value(pos) is immediately followed along a straight-
// line single-predecessor path by OpNilCheck(typePtrID) with no intervening side
// effects or trapping ops, so emitItabType's *(tab + wordSize) load can absorb
// both the tab != nil branch and the explicit panicNil check.
func (fl *funcLowerer) findGuaranteedFollowingNilCheck(
	bid ssa.BlockID,
	gb goir.Block,
	pos int,
	typePtrID ssa.ValueID,
	elided map[ssa.ValueID]bool,
	inReach []bool,
) (ssa.ValueID, bool) {
	curBID, curGB, startPos := bid, gb, pos+1
	var seenBlks [4]ssa.BlockID
	for hop := range 4 {
		seenBlks[hop] = curBID
		for j := startPos; j < curGB.NumValues(); j++ {
			w := curGB.Value(j)
			switch w.Op() {
			case goir.OpNilCheck:
				if w.NumArgs() >= 1 && w.ArgID(0) == typePtrID {
					if !w.HasFlag(goir.FlagNonNil) {
						return w.ID(), true
					}
					return ssa.NoValue, false
				}
				if !w.HasFlag(goir.FlagNonNil) && !elided[w.ID()] {
					return ssa.NoValue, false
				}
			case goir.OpBoundsCheck, goir.OpSliceBoundsCheck:
				if !w.HasFlag(goir.FlagInBounds) {
					return ssa.NoValue, false
				}
			case goir.OpLoad:
				if w.NumArgs() >= 1 && fl.isGuaranteedNonNilLoadAddr(w.Arg(0)) {
					continue
				}
				return ssa.NoValue, false
			case goir.OpConstInt, goir.OpConstFloat, goir.OpConstString,
				goir.OpConstNil, goir.OpConstZero, goir.OpUndef,
				goir.OpGlobalAddr, goir.OpFuncAddr,
				goir.OpFieldAddr, goir.OpIndexAddr, goir.OpPtrAdd,
				goir.OpSelectN, goir.OpMakeTuple,
				goir.OpSliceLen, goir.OpSliceCap, goir.OpSlicePtr, goir.OpSliceSub,
				goir.OpStringLen, goir.OpStringPtr,
				goir.OpIfaceType, goir.OpIfaceData,
				goir.OpAdd, goir.OpSub, goir.OpMul,
				goir.OpAnd, goir.OpOr, goir.OpXor, goir.OpAndNot,
				goir.OpNeg, goir.OpNot,
				goir.OpCmpEQ, goir.OpCmpNE, goir.OpCmpLT, goir.OpCmpLE, goir.OpCmpGT, goir.OpCmpGE:
			default:
				return ssa.NoValue, false
			}
		}
		if curGB.Kind() != goir.BlockPlain || curGB.NumSuccs() != 1 {
			break
		}
		nextID := curGB.Succ(0)
		for k := 0; k <= hop; k++ {
			if seenBlks[k] == nextID {
				return ssa.NoValue, false
			}
		}
		nextGB := fl.goFn.Block(nextID)
		reachPreds := 0
		for pi := range nextGB.NumPreds() {
			p := nextGB.PredEdge(pi).Block()
			if int(p) < len(inReach) && inReach[p] {
				reachPreds++
			}
		}
		if reachPreds != 1 || (nextGB.NumValues() > 0 && nextGB.Value(0).Op() == goir.OpPhi) {
			break
		}
		curBID, curGB, startPos = nextID, nextGB, 0
	}
	return ssa.NoValue, false
}

// stampPairedIfaceTypeNilCheckDebug copies the exact source location and inline
// site of the elided OpNilCheck(OpIfaceType) onto the faulting itab.typ OpLoad
// so hardware nil-interface panics report the exact call/dereference line
// (e.g. devirtualized multiline interface calls where OpIfaceType carries no Loc).
func (fl *funcLowerer) stampPairedIfaceTypeNilCheckDebug(loadID ssa.ValueID, beforeVals int) {
	if !fl.pl.opts.DebugInfo || fl.lirFn.NumValues() <= beforeVals {
		return
	}
	resID := ssa.ValueID(fl.lirFn.NumValues() - 1)
	gb := fl.goFn.Block(fl.curGoBlk)
	pos := -1
	typePtrID := ssa.NoValue
	for i := range gb.NumValues() {
		gv := gb.Value(i)
		if gv.Op() == goir.OpIfaceType && fl.valMap[gv.ID()] == resID {
			pos = i
			typePtrID = gv.ID()
			break
		}
	}
	if pos < 0 {
		return
	}
	curGB, startPos := gb, pos+1
	for range 4 {
		for j := startPos; j < curGB.NumValues(); j++ {
			w := curGB.Value(j)
			if w.Op() == goir.OpNilCheck && w.NumArgs() >= 1 && w.ArgID(0) == typePtrID {
				loc := fl.pl.mapLoc(w.Loc())
				hasLoc := loc.FileIdx != 0 || loc.Line != 0 || loc.Col != 0
				inl := w.InlSite()
				stamp := func(vid ssa.ValueID) {
					if hasLoc {
						fl.lirFn.Value(vid).SetLoc(loc)
					}
					if inl != 0 {
						fl.lirFn.Value(vid).SetInlSite(inl)
					}
				}
				stamp(loadID)
				if int(loadID)-1 >= beforeVals && fl.lirFn.ValOp(loadID-1) == lir.OpFieldPtr {
					stamp(loadID - 1)
				}
				return
			}
		}
		if curGB.Kind() != goir.BlockPlain || curGB.NumSuccs() != 1 {
			return
		}
		curGB = fl.goFn.Block(curGB.Succ(0))
		startPos = 0
	}
}
