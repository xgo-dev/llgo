package coro

import (
	"os"
	"strings"

	"github.com/xgo-dev/llgo/internal/bitvec"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
)

const (
	SymRuntimeDStackPush = "runtime.dstackPush"
	SymRuntimeDStackPop  = "runtime.dstackPop"
)

func canUseDStack(work *goir.Package, opts Options) bool {
	if work == nil || opts.Mode != ModeStackless || opts.DisableDStack {
		return false
	}
	if work.WordSize() != 8 || work.AddrSize() != 8 {
		return false
	}
	pp := work.PkgPath()
	if pp == "runtime" || strings.HasPrefix(pp, "internal/runtime/") {
		return false
	}
	return os.Getenv("LLGO_NO_DSTACK") == ""
}

type dstackItemKind uint8

const (
	dstackItemAlloc dstackItemKind = iota
	dstackItemSlice
	dstackItemIface
	dstackItemClosure
	dstackItemConvert
)

type dstackItem struct {
	vid      ssa.ValueID
	kind     dstackItemKind
	slotOff  int64
	slotSize int64
	itemMask uint64      // bits in frame bitmap belonging to this item
	ptrTID   goir.TypeID // *elemT for OpHeapAlloc
	lenArg   ssa.ValueID // OpSliceMake len arg
	capArg   ssa.ValueID // OpSliceMake cap arg
}

func dstackMarkTypePtrs(t goir.Type, baseOff int64, uintptrEscapes bool, bm *uint64) bool {
	if !t.Valid() || (!t.HasPointers() && !uintptrEscapes) {
		return true
	}
	ok := true
	visitFramePtrWords(t, baseOff, 8, uintptrEscapes, func(w int64) {
		if w < 0 || w >= 64 {
			ok = false
			return
		}
		*bm |= uint64(1) << uint(w)
	})
	return ok
}

func dstackResultDataType(v goir.Value) goir.Type {
	t := v.Type()
	if goir.IsTupleWithTrailingMem(t) {
		return t.TupleElem(0)
	}
	return t
}

func dstackAllocElemType(pkg *goir.Package, v goir.Value) goir.Type {
	if v.AuxType() != 0 {
		return pkg.Type(v.AuxType())
	}
	rt := dstackResultDataType(v)
	if rt.Valid() && rt.Kind() == goir.TypePointer {
		return rt.Elem()
	}
	return goir.Type{}
}

func computeCycleBlocks(fn goir.Func, rpo []ssa.BlockID) []bool {
	n := fn.NumBlocks()
	inCycle := make([]bool, n)
	for _, L := range fn.Loops() {
		for _, b := range L.Blocks {
			if int(b) < n {
				inCycle[b] = true
			}
		}
	}
	state := make([]uint8, n)
	var stack []ssa.BlockID
	var dfs func(b ssa.BlockID)
	dfs = func(b ssa.BlockID) {
		state[b] = 1
		stack = append(stack, b)
		blk := fn.Block(b)
		for si := range blk.NumSuccs() {
			succ := blk.Succ(si)
			if state[succ] == 0 {
				dfs(succ)
			} else if state[succ] == 1 {
				for i := len(stack) - 1; i >= 0; i-- {
					inCycle[stack[i]] = true
					if stack[i] == succ {
						break
					}
				}
			}
		}
		stack = stack[:len(stack)-1]
		state[b] = 2
	}
	if len(rpo) > 0 {
		dfs(rpo[0])
	}
	return inCycle
}

func collectDStackItems(
	work *goir.Package,
	fn goir.Func,
	rpo []ssa.BlockID,
	h *coroHelpers,
) ([]dstackItem, map[ssa.ValueID]int, int64, uint64) {
	resultSlotAllocs := goir.ResultSlotExclusions(fn)

	uintptrEscapes := fn.HasUintptrEscapes()
	var items []dstackItem
	itemByVal := make(map[ssa.ValueID]int)
	var payOff int64
	var bitmap uint64

	for _, bid := range rpo {
		b := fn.Block(bid)
		for vi := range b.NumValues() {
			vid := b.ValueID(vi)
			v := fn.Value(vid)
			if !v.HasFlag(goir.FlagCrossSuspend) || v.HasFlag(goir.FlagDStackSlot) {
				continue
			}
			switch v.Op() {
			case goir.OpHeapAlloc:
				if resultSlotAllocs[vid] {
					continue
				}
				elemT := dstackAllocElemType(work, v)
				if !elemT.Valid() || elemT.Size() <= 0 || elemT.Align() > 16 {
					continue
				}
				off := alignUp(payOff, max(elemT.Align(), 1))
				if off+elemT.Size() > gc.DStackMaxPayloadBytes {
					continue
				}
				bm := bitmap
				if !dstackMarkTypePtrs(elemT, off, uintptrEscapes, &bm) {
					continue
				}
				ptrTID := dstackResultDataType(v).ID()
				if ptrTID == 0 || work.Type(ptrTID).Kind() != goir.TypePointer {
					ptrTID = h.ptrTo(elemT.ID())
				}
				itemByVal[vid] = len(items)
				items = append(items, dstackItem{vid: vid, kind: dstackItemAlloc, slotOff: off, slotSize: elemT.Size(), itemMask: bm &^ bitmap, ptrTID: ptrTID})
				payOff, bitmap = off+elemT.Size(), bm

			case goir.OpSliceMake:
				if v.NumArgs() != 1 && v.NumArgs() != 2 {
					continue
				}
				if v.NumArgs() == 2 {
					if k := v.Arg(0).Type().Kind(); k == goir.TypePointer || k == goir.TypeUnsafePtr {
						continue
					}
				}
				sliceT := dstackResultDataType(v)
				var elemT goir.Type
				if sliceT.Valid() && sliceT.Kind() == goir.TypeSlice {
					elemT = sliceT.Elem()
				} else if v.AuxType() != 0 {
					if t := work.Type(v.AuxType()); t.Kind() == goir.TypeSlice {
						elemT = t.Elem()
					} else {
						elemT = t
					}
				}
				if !elemT.Valid() || elemT.Size() <= 0 || elemT.Align() > 16 {
					continue
				}
				lenArg, capArg := v.ArgID(0), v.ArgID(0)
				if v.NumArgs() == 2 {
					capArg = v.ArgID(1)
				}
				capV := fn.Value(capArg)
				if capV.Op() != goir.OpConstInt || capV.AuxInt() <= 0 || capV.AuxInt() > gc.DStackMaxPayloadBytes/elemT.Size() {
					continue
				}
				capN := capV.AuxInt()
				backingSz := capN * elemT.Size()
				off := alignUp(payOff, max(elemT.Align(), 1))
				if off+backingSz > gc.DStackMaxPayloadBytes {
					continue
				}
				bm, bmOK := bitmap, true
				if elemT.HasPointers() || uintptrEscapes {
					for ci := range capN {
						if !dstackMarkTypePtrs(elemT, off+ci*elemT.Size(), uintptrEscapes, &bm) {
							bmOK = false
							break
						}
					}
				}
				if !bmOK {
					continue
				}
				itemByVal[vid] = len(items)
				items = append(items, dstackItem{vid: vid, kind: dstackItemSlice, slotOff: off, slotSize: backingSz, itemMask: bm &^ bitmap, lenArg: lenArg, capArg: capArg})
				payOff, bitmap = off+backingSz, bm

			case goir.OpMakeIface:
				if v.NumArgs() != 1 {
					continue
				}
				srcT := work.Type(v.AuxType())
				if v.AuxType() == 0 {
					srcT = v.Arg(0).Type()
				}
				if !srcT.Valid() || srcT.Kind() == goir.TypeInterface || srcT.Size() <= 0 ||
					srcT.Align() > 16 || goir.IsDirectIface(srcT) || goir.IsStaticBoxedConcreteMakeIface(v) {
					continue
				}
				off := alignUp(payOff, max(srcT.Align(), 1))
				if off+srcT.Size() > gc.DStackMaxPayloadBytes {
					continue
				}
				bm := bitmap
				if !dstackMarkTypePtrs(srcT, off, uintptrEscapes, &bm) {
					continue
				}
				itemByVal[vid] = len(items)
				items = append(items, dstackItem{vid: vid, kind: dstackItemIface, slotOff: off, slotSize: srcT.Size(), itemMask: bm &^ bitmap})
				payOff, bitmap = off+srcT.Size(), bm

			case goir.OpMakeClosure:
				if goir.IsZeroAllocClosure(v) || v.NumArgs() == 0 {
					continue
				}
				envAlign := int64(1)
				for ai := range v.NumArgs() {
					if a := max(v.Arg(ai).Type().Align(), 1); a > envAlign {
						envAlign = a
					}
				}
				slotAlign := max(int64(8), envAlign)
				if slotAlign > 16 {
					continue
				}
				off := alignUp(payOff, slotAlign)
				envOff := alignUp(8, envAlign)
				bm, bmOK := bitmap, true
				for ai := range v.NumArgs() {
					ft := v.Arg(ai).Type()
					envOff = alignUp(envOff, max(ft.Align(), 1))
					if !dstackMarkTypePtrs(ft, off+envOff, uintptrEscapes, &bm) {
						bmOK = false
						break
					}
					envOff += ft.Size()
				}
				totalSz := alignUp(envOff, slotAlign)
				if !bmOK || totalSz <= 0 || off+totalSz > gc.DStackMaxPayloadBytes {
					continue
				}
				itemByVal[vid] = len(items)
				items = append(items, dstackItem{vid: vid, kind: dstackItemClosure, slotOff: off, slotSize: totalSz, itemMask: bm &^ bitmap})
				payOff, bitmap = off+totalSz, bm

			case goir.OpConvert:
				if v.NumArgs() != 1 {
					continue
				}
				srcT, dstT := v.Arg(0).Type(), dstackResultDataType(v)
				var bufSz int64
				if srcT.Kind() == goir.TypeString && dstT.Kind() == goir.TypeSlice && dstT.Elem().Kind() == goir.TypeUint8 {
					if v.Arg(0).Op() == goir.OpConstString {
						n := int64(len(v.Arg(0).SymName()))
						if n == 0 || n > goir.MaxStackConstStringBytes {
							continue
						}
						bufSz = n
					} else {
						bufSz = goir.StackTmpBufBytes
					}
				} else if srcT.Kind() == goir.TypeSlice && srcT.Elem().Kind() == goir.TypeUint8 && dstT.Kind() == goir.TypeString {
					bufSz = goir.StackTmpBufBytes
				} else {
					continue
				}
				if payOff+bufSz > gc.DStackMaxPayloadBytes {
					continue
				}
				itemByVal[vid] = len(items)
				items = append(items, dstackItem{vid: vid, kind: dstackItemConvert, slotOff: payOff, slotSize: bufSz})
				payOff += bufSz
			}
		}
	}
	return items, itemByVal, alignUp(payOff, 8), bitmap
}

// lowerDStackForFunc packs eligible FlagCrossSuspend allocations in fn into a
// single Per-G LIFO dstack frame pushed at b0 and popped before every reachable
// BlockRet. Functions without eligible cross-suspend allocations are untouched
// (zero instructions, zero frame bytes, zero overhead).
func lowerDStackForFunc(
	work *goir.Package,
	fn goir.Func,
	h *coroHelpers,
	facts *ipa.ProgramFacts,
	localMaySusp map[string]bool,
	opts Options,
) (goir.Func, bool, error) {
	if !canUseDStack(work, opts) || !fn.Valid() || !fn.IsDefined() {
		return fn, false, nil
	}
	rpo := fn.DomTree().RPO()
	if len(rpo) == 0 {
		return fn, false, nil
	}
	scan := scanFuncSuspendInfoWithLocal(work, fn, rpo, facts, localMaySusp)
	if len(scan.sites) == 0 {
		return fn, false, nil
	}

	items, itemByVal, payAligned, bitmap := collectDStackItems(work, fn, rpo, h)
	if len(items) == 0 {
		return fn, false, nil
	}

	inCycle := computeCycleBlocks(fn, rpo)
	bmPlan := planDStackBitmaps(work, fn, rpo, items, itemByVal, bitmap, facts)
	rw := newCoroCFGRewriter(work, fn, rpo)
	fb := rw.fb()
	symPush := h.internSym(SymRuntimeDStackPush)
	symPop := h.internSym(SymRuntimeDStackPop)
	u64TID := h.findOrAddBasic(goir.TypeUint64)
	var u64PtrTID goir.TypeID
	if len(bmPlan.storeBefore) > 0 {
		u64PtrTID = h.ptrTo(u64TID)
	}
	var dsFrame ssa.ValueID

	copyDebug := func(dst, src goir.Value) {
		if loc := src.Loc(); loc.FileIdx != 0 || loc.Line != 0 || loc.Col != 0 {
			dst.SetLoc(loc)
		}
		if site := src.InlSite(); site != 0 {
			dst.SetInlSite(site)
		}
	}

	for _, obid := range rpo {
		ob := fn.Block(obid)
		nbid, curMem, err := rw.beginBlock(obid, nil)
		if err != nil {
			return fn, false, err
		}
		nb := fb.Block(nbid)
		if obid == 0 {
			szC := nb.AddConstInt(h.uintptrTID, payAligned)
			bmC := nb.AddConstInt(u64TID, int64(bmPlan.initBitmap))
			res, mNext := nb.AddCall(curMem, symPush, []goir.TypeID{h.uptrTID}, szC.ID(), bmC.ID())
			// Store the unmanaged dstack frame handle as non-GC uintptr so
			// spilling it across suspend sites adds zero GC pointer slots.
			dsFrame = nb.AddOp(goir.OpConvert, h.uintptrTID, ssa.NoValue, 0, 0, h.uintptrTID, res[0].ID()).ID()
			curMem = mNext.ID()
		}

		for vi := range ob.NumValues() {
			ovid := ob.ValueID(vi)
			ov := fn.Value(ovid)
			op := ov.Op()
			if op == goir.OpInitMem || op == goir.OpParam || op == goir.OpPhi {
				continue
			}
			if mapped, ok := rw.rw.ResolveSelectN(ov); ok {
				rw.mapVal(ovid, mapped)
				if ov.IsMemory() {
					curMem = mapped
				}
				continue
			}

			if newBM, upd := bmPlan.storeBefore[ovid]; upd {
				dsBase := nb.AddOp(goir.OpConvert, h.uptrTID, ssa.NoValue, 0, 0, h.uptrTID, dsFrame)
				bmOffC := nb.AddConstInt(h.uintptrTID, gc.DStackFrameBitmapOffset)
				bmRawPtr := nb.AddOp(goir.OpPtrAdd, h.uptrTID, ssa.NoValue, 0, 0, 0, dsBase.ID(), bmOffC.ID())
				bmPtr := nb.AddOp(goir.OpConvert, u64PtrTID, ssa.NoValue, 0, 0, u64PtrTID, bmRawPtr.ID())
				bmVal := nb.AddConstInt(u64TID, int64(newBM))
				_, mSt := nb.AddMemOp(goir.OpStore, curMem, 0, 0, 0, nil, bmPtr.ID(), bmVal.ID())
				curMem = mSt.ID()
			}

			if idx, packed := itemByVal[ovid]; packed {
				it := items[idx]
				dsBase := nb.AddOp(goir.OpConvert, h.uptrTID, ssa.NoValue, 0, 0, h.uptrTID, dsFrame)
				offC := nb.AddConstInt(h.uintptrTID, gc.DStackFrameHeaderSize+it.slotOff)
				rawPtr := nb.AddOp(goir.OpPtrAdd, h.uptrTID, ssa.NoValue, 0, 0, 0, dsBase.ID(), offC.ID())
				memIn := ssa.NoValue
				if ov.MemoryArg() != ssa.NoValue {
					memIn = curMem
				}
				switch it.kind {
				case dstackItemAlloc:
					typedPtr := nb.AddOp(goir.OpConvert, it.ptrTID, ssa.NoValue, 0, 0, it.ptrTID, rawPtr.ID())
					if inCycle[obid] {
						_, mClr := nb.AddMemOp(goir.OpMemZero, curMem, it.slotSize, 0, 0, nil, typedPtr.ID())
						curMem = mClr.ID()
					}
					if ov.Type().IsTuple() {
						rw.rw.MapTuple(ovid, []ssa.ValueID{typedPtr.ID(), curMem})
					} else {
						rw.mapVal(ovid, typedPtr.ID())
					}
					continue

				case dstackItemSlice:
					if inCycle[obid] {
						_, mClr := nb.AddMemOp(goir.OpMemZero, curMem, it.slotSize, 0, 0, nil, rawPtr.ID())
						curMem = mClr.ID()
						if ov.MemoryArg() != ssa.NoValue {
							memIn = curMem
						}
					}
					mLen, err := rw.lookup(it.lenArg)
					if err != nil {
						return fn, false, err
					}
					mCap, err := rw.lookup(it.capArg)
					if err != nil {
						return fn, false, err
					}
					nv := nb.AddOp(goir.OpSliceMake, ov.TypeID(), memIn, ov.AuxInt(), ov.AuxSym(), ov.AuxType(), rawPtr.ID(), mLen, mCap)
					nv.SetFlags((ov.Flags() &^ goir.FlagCrossSuspend) | goir.FlagDStackSlot)
					copyDebug(nv, ov)
					rw.mapVal(ovid, nv.ID())
					if ov.IsMemory() {
						curMem = nv.ID()
					}
					continue

				case dstackItemIface, dstackItemConvert:
					mSrc, err := rw.lookup(ov.ArgID(0))
					if err != nil {
						return fn, false, err
					}
					nv := nb.AddOp(op, ov.TypeID(), memIn, ov.AuxInt(), ov.AuxSym(), ov.AuxType(), mSrc, rawPtr.ID())
					nv.SetFlags((ov.Flags() &^ goir.FlagCrossSuspend) | goir.FlagDStackSlot)
					copyDebug(nv, ov)
					rw.mapVal(ovid, nv.ID())
					if ov.IsMemory() {
						curMem = nv.ID()
					}
					continue

				case dstackItemClosure:
					args := make([]ssa.ValueID, ov.NumArgs()+1)
					for ai := range ov.NumArgs() {
						ma, err := rw.lookup(ov.ArgID(ai))
						if err != nil {
							return fn, false, err
						}
						args[ai] = ma
					}
					args[ov.NumArgs()] = rawPtr.ID()
					nv := nb.AddOp(goir.OpMakeClosure, ov.TypeID(), memIn, ov.AuxInt(), ov.AuxSym(), ov.AuxType(), args...)
					nv.SetFlags((ov.Flags() &^ goir.FlagCrossSuspend) | goir.FlagDStackSlot)
					copyDebug(nv, ov)
					rw.mapVal(ovid, nv.ID())
					if ov.IsMemory() {
						curMem = nv.ID()
					}
					continue
				}
			}

			if _, curMem, err = rw.clone(nbid, ov, curMem, false, nil); err != nil {
				return fn, false, err
			}
		}

		if ob.Kind() == goir.BlockRet {
			popPtr := nb.AddOp(goir.OpConvert, h.uptrTID, ssa.NoValue, 0, 0, h.uptrTID, dsFrame)
			_, mPop := nb.AddCall(curMem, symPop, nil, popPtr.ID())
			curMem = mPop.ID()
		}

		if err := rw.finishBlock(obid, nbid, curMem); err != nil {
			return fn, false, err
		}
	}

	rw.finish(nil)
	return work.Func(fn.Sym()), true, nil
}

// findDStackAnchorInEntry detects the entry-block runtime.dstackPush uintptr
// anchor emitted by lowerDStackForFunc, returning its uintptr ValueID.
func findDStackAnchorInEntry(fn goir.Func) ssa.ValueID {
	if !fn.Valid() || fn.NumBlocks() == 0 {
		return ssa.NoValue
	}
	b0 := fn.Block(0)
	for vi := range b0.NumValues() {
		vid := b0.ValueID(vi)
		v := fn.Value(vid)
		if v.Op() != goir.OpCall || v.SymName() != SymRuntimeDStackPush {
			continue
		}
		rawVal := vid
		if v.Type().IsTuple() {
			rawVal, _ = goir.FindAdjacentTupleProjs(b0, vi, vid)
		}
		if rawVal == ssa.NoValue {
			return ssa.NoValue
		}
		// Prefer the immediately following uintptr OpConvert emitted by lowerDStackForFunc.
		for j := vi + 1; j < b0.NumValues(); j++ {
			cv := fn.Value(b0.ValueID(j))
			if cv.Op() == goir.OpConvert && cv.NumArgs() == 1 && cv.ArgID(0) == rawVal && cv.Type().Kind() == goir.TypeUintptr {
				return cv.ID()
			}
		}
		return rawVal
	}
	return ssa.NoValue
}

func markDStackAnchorLive(fn goir.Func, rawLive []bitvec.BitVec) ssa.ValueID {
	anchor := findDStackAnchorInEntry(fn)
	if anchor == ssa.NoValue {
		return ssa.NoValue
	}
	for si := range rawLive {
		rawLive[si].Set(int32(anchor))
	}
	return anchor
}
