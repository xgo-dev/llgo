package coro

import (
	"strings"

	"github.com/xgo-dev/llgo/internal/bitvec"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
)

const (
	SymRuntimeDStackPush    = "runtime.dstackPush"
	SymRuntimeDStackPushOff = "runtime.dstackPushOff"
	SymRuntimeDStackPop     = "runtime.dstackPop"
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
	return true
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
	loopInfo := fn.LoopInfo()
	if loopInfo.HasNaturalLoops() {
		for bi := range n {
			if loopInfo.IsInLoop(ssa.BlockID(bi)) {
				inCycle[bi] = true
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
	facts *ipa.ProgramFacts,
) ([]dstackItem, map[ssa.ValueID]int, int64, uint64, uint32) {
	resultSlotAllocs := dstackResultSlotExclusions(work, fn, rpo, facts)

	uintptrEscapes := fn.HasUintptrEscapes()
	var cands []dstackCand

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
				if !elemT.Valid() || elemT.Size() <= 0 || elemT.Size() > gc.DStackMaxPayloadBytes || elemT.Align() > 16 {
					continue
				}
				c := dstackCand{
					vid:   vid,
					kind:  dstackItemAlloc,
					size:  elemT.Size(),
					align: max(elemT.Align(), 1),
				}
				if !collectRelPtrWords(elemT, 0, uintptrEscapes, &c.relPtrWords) || !finalizeCandPtrWords(&c) {
					continue
				}
				ptrTID := dstackResultDataType(v).ID()
				if ptrTID == 0 || work.Type(ptrTID).Kind() != goir.TypePointer {
					ptrTID = h.ptrTo(elemT.ID())
				}
				c.ptrTID = ptrTID
				cands = append(cands, c)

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
				c := dstackCand{
					vid:    vid,
					kind:   dstackItemSlice,
					size:   backingSz,
					align:  max(elemT.Align(), 1),
					lenArg: lenArg,
					capArg: capArg,
				}
				ptrOK := true
				if elemT.HasPointers() || uintptrEscapes {
					for ci := range capN {
						if !collectRelPtrWords(elemT, ci*elemT.Size(), uintptrEscapes, &c.relPtrWords) {
							ptrOK = false
							break
						}
					}
				}
				if !ptrOK || !finalizeCandPtrWords(&c) {
					continue
				}
				cands = append(cands, c)

			case goir.OpMakeIface:
				if v.NumArgs() != 1 {
					continue
				}
				srcT := work.Type(v.AuxType())
				if v.AuxType() == 0 {
					srcT = v.Arg(0).Type()
				}
				if !srcT.Valid() || srcT.Kind() == goir.TypeInterface || srcT.Size() <= 0 ||
					srcT.Size() > gc.DStackMaxPayloadBytes || srcT.Align() > 16 ||
					goir.IsDirectIface(srcT) || goir.IsStaticBoxedConcreteMakeIface(v) {
					continue
				}
				c := dstackCand{
					vid:   vid,
					kind:  dstackItemIface,
					size:  srcT.Size(),
					align: max(srcT.Align(), 1),
				}
				if !collectRelPtrWords(srcT, 0, uintptrEscapes, &c.relPtrWords) || !finalizeCandPtrWords(&c) {
					continue
				}
				cands = append(cands, c)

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
				envOff := alignUp(8, envAlign)
				c := dstackCand{
					vid:   vid,
					kind:  dstackItemClosure,
					align: slotAlign,
				}
				ptrOK := true
				for ai := range v.NumArgs() {
					ft := v.Arg(ai).Type()
					envOff = alignUp(envOff, max(ft.Align(), 1))
					if !collectRelPtrWords(ft, envOff, uintptrEscapes, &c.relPtrWords) {
						ptrOK = false
						break
					}
					envOff += ft.Size()
				}
				totalSz := alignUp(envOff, slotAlign)
				if !ptrOK || totalSz <= 0 || totalSz > gc.DStackMaxPayloadBytes {
					continue
				}
				c.size = totalSz
				if !finalizeCandPtrWords(&c) {
					continue
				}
				cands = append(cands, c)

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
				c := dstackCand{
					vid:   vid,
					kind:  dstackItemConvert,
					size:  bufSz,
					align: 1,
				}
				_ = finalizeCandPtrWords(&c)
				cands = append(cands, c)
			}
		}
	}
	return packDStackCands(cands)
}

func domLCABlocks(dt *ssa.DomTree, a, b ssa.BlockID) ssa.BlockID {
	for a != b && !dt.Dominates(a, b) {
		next := dt.IDom(a)
		if next == ssa.NoBlock || next == a {
			return 0
		}
		a = next
	}
	return a
}

// computeDStackPushBlock chooses the deepest block pushBlk that dominates all
// dstack items and dynamic bitmap updates, lies outside any CFG cycle, and
// forms a single-entry region (dominates every block reachable from pushBlk).
// Non-dstack early-return fast paths outside pushBlk execute zero dstackPush
// and zero dstackPop calls.
func computeDStackPushBlock(fn goir.Func, dt *ssa.DomTree, items []dstackItem, bmPlan dstackBitmapPlan, inCycle []bool) ssa.BlockID {
	if len(items) == 0 {
		return 0
	}
	pushBlk := fn.ValueBlock(items[0].vid)
	for _, it := range items[1:] {
		pushBlk = domLCABlocks(dt, pushBlk, fn.ValueBlock(it.vid))
	}
	for spID := range bmPlan.storeBefore {
		pushBlk = domLCABlocks(dt, pushBlk, fn.ValueBlock(spID))
	}
	nBlocks := fn.NumBlocks()
	vis := make([]bool, nBlocks)
	queue := make([]ssa.BlockID, 0, nBlocks)
	for pushBlk != 0 {
		if inCycle[pushBlk] {
			next := dt.IDom(pushBlk)
			if next == ssa.NoBlock || next == pushBlk {
				return 0
			}
			pushBlk = next
			continue
		}
		clear(vis)
		queue = queue[:0]
		vis[pushBlk] = true
		queue = append(queue, pushBlk)
		nonDom := ssa.NoBlock
		for head := 0; head < len(queue) && nonDom == ssa.NoBlock; head++ {
			cur := fn.Block(queue[head])
			for si := range cur.NumSuccs() {
				succ := cur.Succ(si)
				if int(succ) >= nBlocks || vis[succ] {
					continue
				}
				if !dt.Dominates(pushBlk, succ) {
					nonDom = succ
					break
				}
				vis[succ] = true
				queue = append(queue, succ)
			}
		}
		if nonDom == ssa.NoBlock {
			break
		}
		pushBlk = domLCABlocks(dt, pushBlk, nonDom)
	}
	return pushBlk
}

// hasItemFreeReturnFrom reports whether a normal BlockRet is reachable from
// pushBlk without visiting any block in itemBlocks.
func hasItemFreeReturnFrom(fn goir.Func, pushBlk ssa.BlockID, itemBlocks []bool) bool {
	if int(pushBlk) < len(itemBlocks) && itemBlocks[pushBlk] {
		return false
	}
	n := fn.NumBlocks()
	vis := make([]bool, n)
	queue := make([]ssa.BlockID, 0, n)
	vis[pushBlk] = true
	queue = append(queue, pushBlk)
	for head := 0; head < len(queue); head++ {
		cur := fn.Block(queue[head])
		if cur.Kind() == goir.BlockRet {
			return true
		}
		for si := range cur.NumSuccs() {
			succ := cur.Succ(si)
			if int(succ) >= n || vis[succ] || itemBlocks[succ] {
				continue
			}
			vis[succ] = true
			queue = append(queue, succ)
		}
	}
	return false
}

// dstackPushWorthwhile reports whether emitting a dstack frame at pushBlk is
// profitable. Loop-carried items always justify hoisting out of the cycle;
// non-loop items must not force an unconditional dstack push+zero+pop onto
// item-free fast-return paths (such as switch dispatchers or error branches).
func dstackPushWorthwhile(fn goir.Func, pushBlk ssa.BlockID, items []dstackItem, inCycle []bool) bool {
	if len(items) == 0 {
		return false
	}
	itemBlocks := make([]bool, fn.NumBlocks())
	for _, it := range items {
		b := fn.ValueBlock(it.vid)
		if int(b) < len(inCycle) && inCycle[b] {
			return true
		}
		if int(b) < len(itemBlocks) {
			itemBlocks[b] = true
		}
	}
	return !hasItemFreeReturnFrom(fn, pushBlk, itemBlocks)
}

// lowerDStackForFunc packs eligible FlagCrossSuspend allocations in fn into a
// single Per-G LIFO dstack frame pushed at the deepest single-entry dominator
// pushBlk (skipping non-dstack early-return fast paths) and popped before every
// reachable BlockRet dominated by pushBlk. Functions without eligible
// cross-suspend allocations are untouched (zero instructions, zero frame bytes,
// zero overhead).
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
	dt := fn.DomTree()
	rpo := dt.RPO()
	if len(rpo) == 0 {
		return fn, false, nil
	}
	scan := scanFuncSuspendInfoWithLocal(work, fn, rpo, facts, localMaySusp)
	if len(scan.sites) == 0 {
		return fn, false, nil
	}

	items, itemByVal, payAligned, bitmap, ptrBaseWord := collectDStackItems(work, fn, rpo, h, facts)
	if len(items) == 0 {
		return fn, false, nil
	}

	inCycle := computeCycleBlocks(fn, rpo)
	bmPlan := planDStackBitmaps(work, fn, rpo, items, itemByVal, bitmap, facts)
	pushBlk := computeDStackPushBlock(fn, dt, items, bmPlan, inCycle)
	if !dstackPushWorthwhile(fn, pushBlk, items, inCycle) {
		return fn, false, nil
	}
	rw := newCoroCFGRewriter(work, fn, rpo)
	fb := rw.fb()
	useExtPush := ptrBaseWord > 0 || payAligned > gc.DStackMaxPayloadBytes
	symPush := h.internSym(SymRuntimeDStackPush)
	var u32TID goir.TypeID
	if useExtPush {
		symPush = h.internSym(SymRuntimeDStackPushOff)
		u32TID = h.findOrAddBasic(goir.TypeUint32)
	}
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
		if obid == pushBlk {
			szC := nb.AddConstInt(h.uintptrTID, payAligned)
			bmC := nb.AddConstInt(u64TID, int64(bmPlan.initBitmap))
			var res []goir.Value
			var mNext goir.Value
			if useExtPush {
				baseC := nb.AddConstInt(u32TID, int64(ptrBaseWord))
				res, mNext = nb.AddCall(curMem, symPush, []goir.TypeID{h.uptrTID}, szC.ID(), bmC.ID(), baseC.ID())
			} else {
				res, mNext = nb.AddCall(curMem, symPush, []goir.TypeID{h.uptrTID}, szC.ID(), bmC.ID())
			}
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

		if ob.Kind() == goir.BlockRet && dt.Dominates(pushBlk, obid) {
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

// findDStackAnchor detects the runtime.dstackPush uintptr anchor emitted by
// lowerDStackForFunc (in entry b0 or a sunk single-entry dominator pushBlk),
// returning its uintptr ValueID and defining block.
func findDStackAnchor(fn goir.Func, rpo []ssa.BlockID) (ssa.ValueID, ssa.BlockID) {
	if !fn.Valid() || fn.NumBlocks() == 0 {
		return ssa.NoValue, ssa.NoBlock
	}
	for _, bid := range rpo {
		b := fn.Block(bid)
		for vi := range b.NumValues() {
			vid := b.ValueID(vi)
			v := fn.Value(vid)
			if v.Op() != goir.OpCall || (v.SymName() != SymRuntimeDStackPush && v.SymName() != SymRuntimeDStackPushOff) {
				continue
			}
			rawVal := vid
			if v.Type().IsTuple() {
				rawVal, _ = goir.FindAdjacentTupleProjs(b, vi, vid)
			}
			if rawVal == ssa.NoValue {
				return ssa.NoValue, ssa.NoBlock
			}
			// Prefer the immediately following uintptr OpConvert emitted by lowerDStackForFunc.
			for j := vi + 1; j < b.NumValues(); j++ {
				cv := fn.Value(b.ValueID(j))
				if cv.Op() == goir.OpConvert && cv.NumArgs() == 1 && cv.ArgID(0) == rawVal && cv.Type().Kind() == goir.TypeUintptr {
					return cv.ID(), bid
				}
			}
			return rawVal, bid
		}
	}
	return ssa.NoValue, ssa.NoBlock
}

func markDStackAnchorLive(fn goir.Func, dt *ssa.DomTree, rpo []ssa.BlockID, sites []siteInfo, rawLive []bitvec.BitVec) ssa.ValueID {
	anchor, pushBlk := findDStackAnchor(fn, rpo)
	if anchor == ssa.NoValue {
		return ssa.NoValue
	}
	for si := range rawLive {
		if dt.Dominates(pushBlk, sites[si].block) {
			rawLive[si].Set(int32(anchor))
		}
	}
	return anchor
}
