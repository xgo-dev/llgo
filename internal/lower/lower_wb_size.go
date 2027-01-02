package lower

import (
	"strings"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

const (
	sizeCoalesceWBMaxSpan         int64 = 256
	sizeCoalesceStaticPairMaxSpan int64 = 64
)

func (fl *funcLowerer) useCompactSinglePtrWB() bool {
	return fl.pl.opts.InlineRuntimeHooks && !fl.pl.opts.DisableOpt &&
		(fl.pl.opts.OptimizeSize || fl.pl.opts.MinSize) &&
		!fl.isCurGoBlockInLoop() &&
		fl.pl.pkg.PkgPath() != "runtime" &&
		TargetSupportsPreserveMostCC(fl.pl.opts.Target)
}

func (fl *funcLowerer) emitFreshPostOnlyStore(v goir.Value, dstPtr, srcVal ssa.ValueID, valT goir.Type, align int64) {
	if isLargeAggregate(valT) {
		sz := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.wordT, valT.Size(), "")
		mm := fl.lirFn.AddValue(fl.curBlk, lir.OpMemmove, fl.tl.voidT, align, "", dstPtr, srcVal, sz)
		fl.setValDebug(mm, v)
		fl.emitFreshRangeWB(dstPtr, 0, valT.Size())
		return
	}
	st := fl.lirFn.AddValue(fl.curBlk, lir.OpStore, fl.tl.voidT, align, "", dstPtr, srcVal)
	fl.setValDebug(st, v)
	if fl.useCompactSinglePtrWB() {
		if isSingleGoPtrKind(valT) {
			wb := fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.voidT, 0, "__llgo.pm.gcShadeCheck", srcVal)
			fl.lirFn.Value(wb).AddFlags(lir.FlagNoUnwind)
			return
		}
		if _, path, ok := fl.tl.singlePtrLeaf(valT); ok {
			if leafVal, ok := fl.extractPtrLeaf(srcVal, path); ok {
				wb := fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.voidT, 0, "__llgo.pm.gcShadeCheck", leafVal)
				fl.lirFn.Value(wb).AddFlags(lir.FlagNoUnwind)
				return
			}
		}
	}
	fl.emitFreshRangeWB(dstPtr, 0, valT.Size())
}

// tryEmitCompactStaticWBStore shrinks non-fresh heap stores whose RHS is
// provably static/nil under -Os/-Oz (non-loop):
//   - single-pointer / single-pointer-leaf: 1-arg __llgo.pm.gcDelCheck(leafDst)
//   - multi-pointer / large aggregate: pre-only Yuasa gcWriteBarrierRange
func (fl *funcLowerer) tryEmitCompactStaticWBStore(v goir.Value, dstPtr, srcVal ssa.ValueID, valT goir.Type, align int64) bool {
	if !fl.pl.opts.GCCaps.NeedsWriteBarrier || !valT.HasPointers() ||
		fl.noWBSet[dstPtr] || fl.stackAllocSet[dstPtr] || fl.suppressWriteBarrier() ||
		!(fl.pl.opts.OptimizeSize || fl.pl.opts.MinSize) || fl.isCurGoBlockInLoop() {
		return false
	}
	if v.NumArgs() < 2 || !fl.isStaticNonHeapGoIRValue(v.Arg(1), nil) {
		return false
	}
	if !isLargeAggregate(valT) && fl.useCompactSinglePtrWB() {
		if isSingleGoPtrKind(valT) {
			wb := fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.voidT, 0, "__llgo.pm.gcDelCheck", dstPtr)
			fl.lirFn.Value(wb).AddFlags(lir.FlagNoUnwind)
			st := fl.lirFn.AddValue(fl.curBlk, lir.OpStore, fl.tl.voidT, align, "", dstPtr, srcVal)
			fl.setValDebug(st, v)
			return true
		}
		if byteOff, _, ok := fl.tl.singlePtrLeaf(valT); ok {
			leafDst := dstPtr
			if byteOff > 0 {
				leafDst = fl.lirFn.AddValue(fl.curBlk, lir.OpFieldPtr, fl.tl.ptrT, byteOff, "", dstPtr)
			}
			wb := fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.voidT, 0, "__llgo.pm.gcDelCheck", leafDst)
			fl.lirFn.Value(wb).AddFlags(lir.FlagNoUnwind)
			st := fl.lirFn.AddValue(fl.curBlk, lir.OpStore, fl.tl.voidT, align, "", dstPtr, srcVal)
			fl.setValDebug(st, v)
			return true
		}
	}
	if isLargeAggregate(valT) || !isSingleGoPtrKind(valT) {
		if !isLargeAggregate(valT) {
			if _, _, single := fl.tl.singlePtrLeaf(valT); single {
				return false
			}
		}
		fl.emitFreshRangeWB(dstPtr, 0, valT.Size())
		if isLargeAggregate(valT) {
			sz := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.wordT, valT.Size(), "")
			mm := fl.lirFn.AddValue(fl.curBlk, lir.OpMemmove, fl.tl.voidT, align, "", dstPtr, srcVal, sz)
			fl.setValDebug(mm, v)
		} else {
			st := fl.lirFn.AddValue(fl.curBlk, lir.OpStore, fl.tl.voidT, align, "", dstPtr, srcVal)
			fl.setValDebug(st, v)
		}
		return true
	}
	return false
}

type freshMapKeyState struct {
	strKeys map[string]bool
	intKeys map[int64]bool
}

// planFreshMapDistinctKeyWBs tracks unescaped OpMapMake values in a single
// basic block across distinct constant string or integer keys. When an
// OpMapAssign inserts a guaranteed-new constant key into an unescaped fresh
// map, runtime.mapassign returns a freshly zeroed slot:
//   - static non-heap values elide all write barriers (markFreshSkipWB),
//   - dynamic multi-pointer aggregates replace pre+post range barriers with a
//     single post-store Dijkstra range barrier (markFreshPostOnlyWB).
func (fl *funcLowerer) planFreshMapDistinctKeyWBs(
	gb goir.Block,
	untouched map[string]bool,
	staticAllocs map[ssa.ValueID]bool,
) {
	nVals := gb.NumValues()
	var freshMaps map[ssa.ValueID]*freshMapKeyState
	for vi := range nVals {
		w := gb.Value(vi)
		switch w.Op() {
		case goir.OpSelectN:
			if w.AuxInt() == 0 && w.NumArgs() > 0 && w.Arg(0).Op() == goir.OpMapMake {
				if freshMaps == nil {
					freshMaps = make(map[ssa.ValueID]*freshMapKeyState)
				}
				freshMaps[w.ID()] = &freshMapKeyState{}
			}
			continue
		case goir.OpMapMake:
			if !w.Type().IsTuple() {
				if freshMaps == nil {
					freshMaps = make(map[ssa.ValueID]*freshMapKeyState)
				}
				freshMaps[w.ID()] = &freshMapKeyState{}
			}
			continue
		case goir.OpMapAssign:
			if w.NumArgs() >= 3 && freshMaps != nil {
				mid := w.ArgID(0)
				delete(freshMaps, w.ArgID(1))
				delete(freshMaps, w.ArgID(2))
				st := freshMaps[mid]
				if st == nil {
					continue
				}
				keyV := w.Arg(1)
				isNewConstKey := false
				switch keyV.Op() {
				case goir.OpConstString:
					ks := keyV.SymName()
					if st.strKeys == nil {
						st.strKeys = make(map[string]bool)
					}
					if !st.strKeys[ks] {
						st.strKeys[ks] = true
						isNewConstKey = true
					}
				case goir.OpConstInt:
					ki := keyV.AuxInt()
					if st.intKeys == nil {
						st.intKeys = make(map[int64]bool)
					}
					if !st.intKeys[ki] {
						st.intKeys[ki] = true
						isNewConstKey = true
					}
				default:
					// A dynamic key could alias subsequent constant keys.
					delete(freshMaps, mid)
					continue
				}
				if !isNewConstKey || fl.freshSkipWB[w.ID()] {
					continue
				}
				valV := w.Arg(2)
				valT := valV.Type()
				if !valT.HasPointers() {
					continue
				}
				if fl.isStaticNonHeapWithAllocs(valV, untouched, staticAllocs, 0) {
					fl.markFreshSkipWB(w.ID())
				} else if !isSingleGoPtrKind(valT) {
					if _, _, isSingle := fl.tl.singlePtrLeaf(valT); !isSingle || isLargeAggregate(valT) {
						fl.markFreshPostOnlyWB(w.ID())
					}
				}
			}
			continue
		}
		if freshMaps != nil {
			for ai := range w.NumArgs() {
				delete(freshMaps, w.ArgID(ai))
			}
		}
	}
}

func isPureNoTrapNoLoadForWBCoalesce(fl *funcLowerer, w goir.Value) bool {
	switch w.Op() {
	case goir.OpConstInt, goir.OpConstFloat, goir.OpConstString,
		goir.OpConstNil, goir.OpConstZero, goir.OpUndef,
		goir.OpGlobalAddr, goir.OpFuncAddr,
		goir.OpFieldAddr, goir.OpIndexAddr, goir.OpPtrAdd,
		goir.OpSliceLen, goir.OpSliceCap, goir.OpSlicePtr, goir.OpSliceSub,
		goir.OpStringLen, goir.OpStringPtr,
		goir.OpIfaceData, goir.OpIfaceType,
		goir.OpMakeTuple, goir.OpSelectN,
		goir.OpAdd, goir.OpSub, goir.OpMul,
		goir.OpAnd, goir.OpOr, goir.OpXor, goir.OpAndNot,
		goir.OpNeg, goir.OpNot,
		goir.OpCmpEQ, goir.OpCmpNE, goir.OpCmpLT, goir.OpCmpLE, goir.OpCmpGT, goir.OpCmpGE:
		return true
	case goir.OpNilCheck:
		return w.HasFlag(goir.FlagNonNil) || fl.elidedNilCheck[w.ID()]
	case goir.OpConvert:
		if w.NumArgs() == 0 {
			return false
		}
		sk, dk := w.Arg(0).Type().Kind(), w.Type().Kind()
		return (sk == goir.TypePointer || sk == goir.TypeUnsafePtr) &&
			(dk == goir.TypePointer || dk == goir.TypeUnsafePtr)
	default:
		return false
	}
}

func resolveConstBaseOffset(v goir.Value) (ssa.ValueID, int64, bool) {
	off := int64(0)
	cur := v
	for depth := 0; depth < 6 && cur.Valid(); depth++ {
		switch cur.Op() {
		case goir.OpFieldAddr:
			if cur.NumArgs() == 0 {
				return ssa.NoValue, 0, false
			}
			argT := cur.Arg(0).Type()
			fIdx := int(cur.AuxInt())
			if argT.Kind() != goir.TypePointer || argT.Elem().Kind() != goir.TypeStruct ||
				fIdx < 0 || fIdx >= argT.Elem().NumFields() {
				return ssa.NoValue, 0, false
			}
			off += argT.Elem().Field(fIdx).Offset
			cur = cur.Arg(0)
		case goir.OpIndexAddr:
			if cur.NumArgs() < 2 {
				return ssa.NoValue, 0, false
			}
			idxV := cur.Arg(1)
			argT := cur.Arg(0).Type()
			if idxV.Op() != goir.OpConstInt || idxV.AuxInt() < 0 || argT.Kind() != goir.TypePointer {
				return ssa.NoValue, 0, false
			}
			var stride int64
			if argT.Elem().Kind() == goir.TypeArray {
				stride = argT.Elem().Elem().Size()
			} else if cur.Type().Kind() == goir.TypePointer {
				stride = cur.Type().Elem().Size()
			} else {
				return ssa.NoValue, 0, false
			}
			off += idxV.AuxInt() * stride
			cur = cur.Arg(0)
		case goir.OpConvert:
			if cur.NumArgs() == 0 {
				return ssa.NoValue, 0, false
			}
			sk, dk := cur.Arg(0).Type().Kind(), cur.Type().Kind()
			if (sk == goir.TypePointer || sk == goir.TypeUnsafePtr) &&
				(dk == goir.TypePointer || dk == goir.TypeUnsafePtr) {
				cur = cur.Arg(0)
				continue
			}
			return cur.ID(), off, true
		default:
			return cur.ID(), off, true
		}
	}
	return ssa.NoValue, 0, false
}

// planSizeCoalescedWBs coalesces non-loop straight-line runs of non-fresh
// pointer-bearing stores targeting constant offsets of the same base pointer
// under -Os/-Oz only (zero -O2/-O3 codegen change):
//   - K >= 2 all-static/nil stores: 1 pre-only Yuasa runtime.gcWriteBarrierRange
//   - K >= 3 mixed/dynamic stores: 1 pre + 1 post runtime.gcWriteBarrierRange
func (fl *funcLowerer) planSizeCoalescedWBs(gb goir.Block) {
	if !fl.pl.opts.GCCaps.NeedsWriteBarrier || fl.suppressWriteBarrier() ||
		!(fl.pl.opts.OptimizeSize || fl.pl.opts.MinSize) || fl.isCurGoBlockInLoop() {
		return
	}
	type runStore struct {
		id          ssa.ValueID
		pLo         int64
		pHi         int64
		implicitNil bool
	}
	var runBase ssa.ValueID = ssa.NoValue
	var run []runStore
	allStatic := true
	flush := func() {
		active := run
		preOnly := allStatic && len(active) >= 2
		if !preOnly && len(active) > 0 && active[0].implicitNil {
			active = active[1:]
		}
		if (preOnly || len(active) >= 3) && runBase != ssa.NoValue {
			minOff, maxEnd := active[0].pLo, active[0].pHi
			for _, rs := range active[1:] {
				if rs.pLo < minOff {
					minOff = rs.pLo
				}
				if rs.pHi > maxEnd {
					maxEnd = rs.pHi
				}
			}
			span := maxEnd - minOff
			maxSpan := sizeCoalesceWBMaxSpan
			if preOnly && len(active) == 2 {
				maxSpan = sizeCoalesceStaticPairMaxSpan
			}
			ws := fl.tl.wordSize
			if minOff >= 0 && span > 0 && span <= maxSpan && maxEnd <= implicitNilPageBytes &&
				ws > 0 && minOff%ws == 0 && span%ws == 0 {
				for _, rs := range active {
					fl.markFreshSkipWB(rs.id)
				}
				rec := freshRangeWB{baseGoID: runBase, off: minOff, size: span}
				if fl.freshRangePre == nil {
					fl.freshRangePre = make(map[ssa.ValueID]freshRangeWB)
				}
				fl.freshRangePre[active[0].id] = rec
				if !preOnly {
					if fl.freshRangeFlush == nil {
						fl.freshRangeFlush = make(map[ssa.ValueID]freshRangeWB)
					}
					fl.freshRangeFlush[active[len(active)-1].id] = rec
				}
			}
		}
		runBase = ssa.NoValue
		run = run[:0]
		allStatic = true
	}

	nVals := gb.NumValues()
	for vi := range nVals {
		w := gb.Value(vi)
		if w.Op() == goir.OpStore && w.NumArgs() >= 2 {
			valT := w.Arg(1).Type()
			baseID, off, ok := resolveConstBaseOffset(w.Arg(0))
			if !ok || off < 0 || valT.Size() <= 0 || isLargeAggregate(valT) {
				flush()
				continue
			}
			if _, isLocal := rootLocalAllocDataID(w.Arg(0)); isLocal {
				flush()
				continue
			}
			if fl.isResumeFn || fl.isResumeUnwindFn {
				if baseID == fl.resumeTLSGoParam || baseID == fl.resumeFrmGoParam {
					flush()
					continue
				}
			}
			if !valT.HasPointers() {
				if runBase != ssa.NoValue && baseID != runBase {
					flush()
				}
				continue
			}
			if fl.freshSkipWB[w.ID()] || fl.freshPostOnlyWB[w.ID()] {
				flush()
				continue
			}
			isImpNil := fl.implicitNilGuard[w.ID()]
			if isImpNil && len(run) > 0 {
				flush()
			}
			if fl.freshRangeFlush != nil {
				if _, has := fl.freshRangeFlush[w.ID()]; has {
					flush()
					continue
				}
			}
			pLo, pHi := off, off+valT.Size()
			if !isSingleGoPtrKind(valT) {
				if leafOff, _, ok := fl.tl.singlePtrLeaf(valT); ok {
					pLo = off + leafOff
					pHi = pLo + fl.tl.wordSize
				}
			}
			if runBase != ssa.NoValue && baseID != runBase {
				flush()
			}
			if !fl.isStaticNonHeapGoIRValue(w.Arg(1), nil) {
				allStatic = false
			}
			runBase = baseID
			run = append(run, runStore{id: w.ID(), pLo: pLo, pHi: pHi, implicitNil: isImpNil})
			continue
		}
		if len(run) > 0 && !isPureNoTrapNoLoadForWBCoalesce(fl, w) {
			flush()
		}
	}
	flush()
}

func (fl *funcLowerer) isPkgInitEntryBlock(bid ssa.BlockID) bool {
	if bid == 0 {
		return true
	}
	b0 := fl.goFn.BlockAt(0)
	if b0.Kind() != goir.BlockIf || b0.NumSuccs() != 2 {
		return false
	}
	if b0.Succ(0) != bid && b0.Succ(1) != bid {
		return false
	}
	if fl.goFn.Block(bid).NumPreds() != 1 {
		return false
	}
	for vi := range b0.NumValues() {
		switch b0.Value(vi).Op() {
		case goir.OpInitMem, goir.OpGlobalAddr, goir.OpLoad, goir.OpSelectN,
			goir.OpConstInt, goir.OpConstZero, goir.OpConstNil,
			goir.OpCmpEQ, goir.OpCmpNE, goir.OpNot, goir.OpConvert:
		default:
			return false
		}
	}
	return true
}

func isSafeInitDepSkipPkg(pkgPath string) bool {
	switch pkgPath {
	case "runtime", "sync", "os", "syscall", "time", "reflect", "net":
		return false
	}
	return !strings.HasPrefix(pkgPath, "internal/") && !strings.HasPrefix(pkgPath, "runtime/")
}
