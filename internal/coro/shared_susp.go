package coro

import (
	"fmt"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func deferStatePromoteInfo(pkg *goir.Package, fn goir.Func, plan *funcPlan) (stTID, stPtrTID goir.TypeID, ok bool) {
	if plan == nil || plan.deferStateVal == ssa.NoValue {
		return 0, 0, false
	}
	stOrig := fn.Value(plan.deferStateVal)
	if stOrig.Op() == goir.OpSelectN && stOrig.NumArgs() > 0 && stOrig.Arg(0).Op() == goir.OpAlloc {
		return stOrig.Arg(0).AuxType(), stOrig.TypeID(), true
	}
	if plan.deferStateByParam && stOrig.Op() == goir.OpParam {
		ptrTID := stOrig.TypeID()
		pt := pkg.Type(ptrTID)
		if pt.Valid() && pt.Kind() == goir.TypePointer && pt.Elem().Valid() && pt.Elem().Size() > 0 {
			return pt.Elem().ID(), ptrTID, true
		}
	}
	return 0, 0, false
}

func phiOrSingle(fb *goir.FuncBuilder, blk ssa.BlockID, tid goir.TypeID, vals []ssa.ValueID) ssa.ValueID {
	if len(vals) == 0 {
		return ssa.NoValue
	}
	first := vals[0]
	allSame := true
	for i := 1; i < len(vals); i++ {
		if vals[i] != first {
			allSame = false
			break
		}
	}
	if allSame {
		return first
	}
	return fb.AddPhi(blk, tid, vals...)
}

// sharedSuspCollector merges K >= 2 cold suspend blocks in pkg.F into ONE
// shared bCommon block. When fullMerge is true (narrow/medium frames with >= 3
// sites), OpCoroAllocFrame and all frame spills are hoisted into bCommon; when
// fullMerge is false (wide frames with >= 2 sites), each edge allocates its
// frame and spills its live values before jumping to ONE shared header+publish
// +suspend+return epilogue in bCommon.
type sharedSuspCollector struct {
	bCommon           ssa.BlockID
	fullMerge         bool
	inMem             []ssa.ValueID
	inFramePtr        []ssa.ValueID
	inSuspSlot        []ssa.ValueID
	inChild           []ssa.ValueID
	inState           []ssa.ValueID
	deferStateSlot    int
	deferStateOrigVal ssa.ValueID
	deferStatePtrTID  goir.TypeID
	inDeferState      []ssa.ValueID
	deferStateAnyLive bool
	deferStateAllLive bool
	slotInVals        [][]ssa.ValueID
}

func newSharedSuspCollector(fb *goir.FuncBuilder, fn goir.Func, plan *funcPlan, fullMerge bool) *sharedSuspCollector {
	nSlots := len(plan.layout.Slots)
	c := &sharedSuspCollector{
		bCommon:           fb.AddBlock(),
		fullMerge:         fullMerge,
		deferStateSlot:    -1,
		deferStateOrigVal: plan.deferStateVal,
		deferStateAllLive: true,
	}
	if fullMerge {
		c.slotInVals = make([][]ssa.ValueID, nSlots)
	}
	if plan.deferStateVal != ssa.NoValue {
		if dsSlot, ok := plan.valToSlot[plan.deferStateVal]; ok {
			c.deferStateSlot = dsSlot
			c.deferStatePtrTID = fn.Value(plan.deferStateVal).TypeID()
		}
	}
	return c
}

func (c *sharedSuspCollector) addEdge(
	fb *goir.FuncBuilder,
	bEdge ssa.BlockID,
	curMem ssa.ValueID,
	suspSlot ssa.ValueID,
	childVal ssa.ValueID,
	si int,
	fn goir.Func,
	plan *funcPlan,
	h *coroHelpers,
	framePtrTID goir.TypeID,
	slotTIDs []goir.TypeID,
	valMap []ssa.ValueID,
) error {
	fl := plan.layout
	site := &fl.Sites[si]
	b := fb.Block(bEdge)

	if !c.fullMerge {
		allocRes, mAlloc := b.AddMemOp(goir.OpCoroAllocFrame, curMem, fl.Size, 0, 0, []goir.TypeID{framePtrTID})
		m := mAlloc.ID()
		framePtr := allocRes[0].ID()

		var heapDeferState ssa.ValueID
		hasDS := false
		if c.deferStateSlot >= 0 {
			for _, origV := range site.LiveAcross {
				if origV == c.deferStateOrigVal {
					hasDS = true
					break
				}
			}
			if hasDS && !plan.deferStateInline {
				if stTID, stPtrTID, ok := deferStatePromoteInfo(h.pkg, fn, plan); ok {
					stSz := h.pkg.Type(stTID).Size()
					heapRes, mHeap := b.AddMemOp(goir.OpHeapAlloc, m, 0, 0, stTID, []goir.TypeID{stPtrTID})
					if stTID != 0 && !h.pkg.Type(stTID).HasPointers() {
						heapRes[0].Arg(0).AddFlags(goir.FlagNoScan)
					}
					heapDeferState = heapRes[0].ID()
					_, mCopy := b.AddMemOp(goir.OpMemCopy, mHeap.ID(), stSz, 0, 0, nil, heapDeferState, valMap[c.deferStateOrigVal])
					m = mCopy.ID()
				}
			}
		}
		var skipSpill func(ssa.ValueID) bool
		if plan.deferStateInline {
			skipSpill = func(origV ssa.ValueID) bool { return origV == plan.deferStateVal }
		}
		var err error
		m, err = emitSpillAndZeroDead(h, fb, bEdge, m, framePtr, site, plan, slotTIDs, skipSpill, func(int32) bool { return true }, func(origV ssa.ValueID) (ssa.ValueID, error) {
			if origV == plan.deferStateVal && heapDeferState != ssa.NoValue {
				return heapDeferState, nil
			}
			if int(origV) >= len(valMap) || valMap[origV] == ssa.NoValue {
				return ssa.NoValue, fmt.Errorf("coro: %s missing SSA binding for live spill %s", fn.Sym(), origV)
			}
			return valMap[origV], nil
		})
		if err != nil {
			return err
		}
		if c.deferStateSlot >= 0 && plan.deferStateInline {
			if hasDS {
				c.inDeferState = append(c.inDeferState, valMap[c.deferStateOrigVal])
				c.deferStateAnyLive = true
			} else {
				c.inDeferState = append(c.inDeferState, fb.AddConstNil(bEdge, c.deferStatePtrTID))
				c.deferStateAllLive = false
			}
		}
		c.inMem = append(c.inMem, m)
		c.inFramePtr = append(c.inFramePtr, framePtr)
		c.inSuspSlot = append(c.inSuspSlot, suspSlot)
		c.inChild = append(c.inChild, childVal)
		c.inState = append(c.inState, fb.AddConstInt(bEdge, h.i32TID, int64(site.StateID)))
		fb.SetBlock(bEdge, goir.Plain(c.bCommon))
		return nil
	}

	c.inMem = append(c.inMem, curMem)
	c.inSuspSlot = append(c.inSuspSlot, suspSlot)
	c.inChild = append(c.inChild, childVal)
	c.inState = append(c.inState, fb.AddConstInt(bEdge, h.i32TID, int64(site.StateID)))

	nSlots := len(fl.Slots)
	liveBySlot := make([]ssa.ValueID, nSlots)
	for i := range liveBySlot {
		liveBySlot[i] = ssa.NoValue
	}
	for _, origV := range site.LiveAcross {
		slotIdx := plan.valToSlot[origV]
		liveBySlot[slotIdx] = origV
	}

	if c.deferStateSlot >= 0 {
		origDS := liveBySlot[c.deferStateSlot]
		if origDS == c.deferStateOrigVal && origDS != ssa.NoValue {
			if int(origDS) >= len(valMap) || valMap[origDS] == ssa.NoValue {
				return fmt.Errorf("coro: %s missing SSA binding for deferState %s", fn.Sym(), origDS)
			}
			c.inDeferState = append(c.inDeferState, valMap[origDS])
			c.deferStateAnyLive = true
		} else {
			c.inDeferState = append(c.inDeferState, fb.AddConstNil(bEdge, c.deferStatePtrTID))
			c.deferStateAllLive = false
		}
	}

	for slotIdx := range nSlots {
		if slotIdx == c.deferStateSlot {
			continue
		}
		origV := liveBySlot[slotIdx]
		tid := slotTIDs[slotIdx]
		if origV != ssa.NoValue {
			if int(origV) >= len(valMap) || valMap[origV] == ssa.NoValue {
				return fmt.Errorf("coro: %s missing SSA binding for live spill %s", fn.Sym(), origV)
			}
			v := valMap[origV]
			if !fb.Value(v).Type().Identical(h.pkg.Type(tid)) {
				v = b.AddOp(goir.OpConvert, tid, ssa.NoValue, 0, 0, tid, v).ID()
			}
			c.slotInVals[slotIdx] = append(c.slotInVals[slotIdx], v)
		} else if fl.Slots[slotIdx].hasPtr {
			c.slotInVals[slotIdx] = append(c.slotInVals[slotIdx], emitTypedZero(h.pkg, fb, bEdge, tid))
		} else {
			c.slotInVals[slotIdx] = append(c.slotInVals[slotIdx], fb.AddUndef(bEdge, tid))
		}
	}

	fb.SetBlock(bEdge, goir.Plain(c.bCommon))
	return nil
}

func (c *sharedSuspCollector) finalize(
	fb *goir.FuncBuilder,
	fn goir.Func,
	plan *funcPlan,
	h *coroHelpers,
	framePtrTID goir.TypeID,
	slotTIDs []goir.TypeID,
	symResume goir.SymID,
) error {
	if len(c.inMem) == 0 {
		fb.SetBlock(c.bCommon, goir.Unreachable())
		return nil
	}
	fl := plan.layout
	bCommon := c.bCommon

	m := phiOrSingle(fb, bCommon, h.memTID, c.inMem)
	suspSlot := phiOrSingle(fb, bCommon, h.ptrTo(h.uptrTID), c.inSuspSlot)
	childVal := phiOrSingle(fb, bCommon, h.uptrTID, c.inChild)
	stateVal := phiOrSingle(fb, bCommon, h.i32TID, c.inState)

	var deferStVal ssa.ValueID
	if c.deferStateSlot >= 0 && c.deferStateAnyLive {
		deferStVal = phiOrSingle(fb, bCommon, c.deferStatePtrTID, c.inDeferState)
	}
	var framePtr ssa.ValueID
	if !c.fullMerge {
		framePtr = phiOrSingle(fb, bCommon, framePtrTID, c.inFramePtr)
	}
	var slotVals []ssa.ValueID
	if c.fullMerge {
		nSlots := len(fl.Slots)
		slotVals = make([]ssa.ValueID, nSlots)
		for slotIdx := range nSlots {
			if slotIdx == c.deferStateSlot {
				continue
			}
			slotVals[slotIdx] = phiOrSingle(fb, bCommon, slotTIDs[slotIdx], c.slotInVals[slotIdx])
		}
	}

	b := fb.Block(bCommon)

	// 1. Single OpCoroAllocFrame (in fullMerge mode) with tls.suspFrame == childVal still GC-rooted.
	if c.fullMerge {
		allocRes, mAlloc := b.AddMemOp(goir.OpCoroAllocFrame, m, fl.Size, 0, 0, []goir.TypeID{framePtrTID})
		m = mAlloc.ID()
		framePtr = allocRes[0].ID()
	}

	// 2. Initialize CoroFrameHeader: Child @0, Resume @ws, State @2*ws, Flags @2*ws+4.
	childField := b.AddOp(goir.OpFieldAddr, h.ptrTo(h.uptrTID), ssa.NoValue, 0, 0, 0, framePtr)
	_, mChild := b.AddMemOp(goir.OpStore, m, 0, 0, 0, nil, childField.ID(), childVal)
	m = mChild.ID()

	resumeFnAddr := b.AddOp(goir.OpFuncAddr, h.resumeSigTID, ssa.NoValue, 0, symResume, 0)
	resumePC := b.AddOp(goir.OpConvert, h.uintptrTID, ssa.NoValue, 0, 0, h.uintptrTID, resumeFnAddr.ID())
	resumeField := b.AddOp(goir.OpFieldAddr, h.ptrTo(h.uintptrTID), ssa.NoValue, 1, 0, 0, framePtr)
	_, mResume := b.AddMemOp(goir.OpStore, m, 0, 0, 0, nil, resumeField.ID(), resumePC.ID())
	m = mResume.ID()

	stateField := b.AddOp(goir.OpFieldAddr, h.ptrTo(h.i32TID), ssa.NoValue, 2, 0, 0, framePtr)
	_, mState := b.AddMemOp(goir.OpStore, m, 0, 0, 0, nil, stateField.ID(), stateVal)
	m = mState.ID()

	frameFlags := computeInitialFrameFlags(fn, plan, h)
	if frameFlags != 0 {
		flagsConst := fb.AddConstInt(bCommon, h.u32TID, int64(frameFlags))
		flagsField := b.AddOp(goir.OpFieldAddr, h.ptrTo(h.u32TID), ssa.NoValue, 3, 0, 0, framePtr)
		_, mFlags := b.AddMemOp(goir.OpStore, m, 0, 0, 0, nil, flagsField.ID(), flagsConst)
		m = mFlags.ID()
	}

	curBlk := bCommon

	// 3. Lazily promote stack/param $deferState once on the cold suspend path.
	if c.deferStateSlot >= 0 && c.deferStateAnyLive {
		if stTID, stPtrTID, needsPromo := deferStatePromoteInfo(h.pkg, fn, plan); needsPromo {
			stSz := h.pkg.Type(stTID).Size()
			emitPromo := func(blk ssa.BlockID, memIn ssa.ValueID) ssa.ValueID {
				pb := fb.Block(blk)
				if plan.deferStateInline {
					dstPtr := pb.AddOp(goir.OpFieldAddr, stPtrTID, ssa.NoValue, int64(4+c.deferStateSlot), 0, 0, framePtr).ID()
					_, mCopy := pb.AddMemOp(goir.OpMemCopy, memIn, stSz, 0, 0, nil, dstPtr, deferStVal)
					return mCopy.ID()
				}
				heapRes, mHeap := pb.AddMemOp(goir.OpHeapAlloc, memIn, 0, 0, stTID, []goir.TypeID{stPtrTID})
				if stTID != 0 && !h.pkg.Type(stTID).HasPointers() {
					heapRes[0].Arg(0).AddFlags(goir.FlagNoScan)
				}
				heapSt := heapRes[0].ID()
				_, mCopy := pb.AddMemOp(goir.OpMemCopy, mHeap.ID(), stSz, 0, 0, nil, heapSt, deferStVal)
				return emitStoreSlot(h, fb, blk, mCopy.ID(), framePtr, c.deferStateSlot, slotTIDs[c.deferStateSlot], heapSt, plan.slotCast[c.deferStateSlot])
			}
			if c.deferStateAllLive {
				m = emitPromo(curBlk, m)
			} else {
				nilSt := fb.AddConstNil(curBlk, stPtrTID)
				hasDS := fb.Block(curBlk).AddOp(goir.OpCmpNE, h.boolTID, ssa.NoValue, 0, 0, 0, deferStVal, nilSt).ID()
				bPromo := fb.AddBlock()
				bAfter := fb.AddBlock()
				fb.SetBlock(curBlk, goir.If(hasDS, bPromo, bAfter))
				mPromo := emitPromo(bPromo, m)
				fb.SetBlock(bPromo, goir.Plain(bAfter))
				m = fb.AddPhi(bAfter, h.memTID, m, mPromo)
				curBlk = bAfter
			}
		} else {
			m = emitStoreSlot(h, fb, curBlk, m, framePtr, c.deferStateSlot, slotTIDs[c.deferStateSlot], deferStVal, plan.slotCast[c.deferStateSlot])
		}
	}

	// 4. Spill every non-deferState frame slot ONCE (in fullMerge mode).
	if c.fullMerge {
		for slotIdx := range len(fl.Slots) {
			if slotIdx == c.deferStateSlot {
				continue
			}
			m = emitStoreSlot(h, fb, curBlk, m, framePtr, slotIdx, slotTIDs[slotIdx], slotVals[slotIdx], slotCastNone)
		}
	}

	// 5. Publish tls.suspFrame = frame STRICTLY AFTER frame.Child = childVal & spills.
	cb := fb.Block(curBlk)
	frameRaw := cb.AddOp(goir.OpConvert, h.uptrTID, ssa.NoValue, 0, 0, h.uptrTID, framePtr).ID()
	_, mPub := cb.AddMemOp(goir.OpStore, m, 0, 0, 0, nil, suspSlot, frameRaw)
	m = mPub.ID()

	// 6. Emit OpCoroSuspend marker and return undef results.
	_, _ = cb.AddMemOp(goir.OpCoroSuspend, m, 0, 0, 0, nil, frameRaw)

	sig := fn.Sig()
	nRes := sig.NumResults()
	var rets []ssa.ValueID
	if nRes > 0 {
		rets = make([]ssa.ValueID, nRes)
		for ri := range nRes {
			rets[ri] = fb.AddUndef(curBlk, sig.ResultID(ri))
		}
	}
	fb.SetBlock(curBlk, goir.Ret(rets...))
	return nil
}

// sharedResuspCollector merges >= 3 re-suspend epilogues in pkg.F$resume into
// ONE shared bResuspCommon block (passing only 3 scalars: m, newChild, stateID).
// Per-site spills remain strictly on bEdge (ZERO dead-slot zero-inits, ZERO
// spill Phi register pressure), while collapsing K copies of (frame.Child +
// writeBarrier, tls.suspFrame = nil, frame.State, OpCoroSuspend, Ret(1)) to 1.
type sharedResuspCollector struct {
	bCommon       ssa.BlockID
	anyStateStore bool
	inMem         []ssa.ValueID
	inChild       []ssa.ValueID
	inState       []ssa.ValueID
}

func newSharedResuspCollector(fb *goir.FuncBuilder, plan *funcPlan, g *resumeGraph, ssaPlan *resumeSSAPlan) *sharedResuspCollector {
	fl := plan.layout
	nResusp := 0
	anyStateStore := false
	for _, nid := range g.rpoNodes {
		n := g.nodes[nid]
		if n.kind != rnSeg || n.endSiteIdx < 0 {
			continue
		}
		nResusp++
		site := &fl.Sites[n.endSiteIdx]
		if !ssaPlan.alreadyAtState(nid, site.StateID) {
			anyStateStore = true
		}
	}
	if nResusp < 3 {
		return nil
	}
	return &sharedResuspCollector{
		bCommon:       fb.AddBlock(),
		anyStateStore: anyStateStore,
	}
}

func (c *sharedResuspCollector) addEdge(
	e *resumeEmitter,
	bEdge ssa.BlockID,
	curMem ssa.ValueID,
	newChildVal ssa.ValueID,
	si int,
	nid int,
	segTuples map[ssa.ValueID]ssa.ValueID,
) error {
	site := &e.plan.layout.Sites[si]
	h := e.h
	// Spill ONLY newly-computed/modified live values and zero ONLY potentially
	// non-nil dead pointer slots directly into framePtr before jumping to the
	// shared bResuspCommon header+publish+return epilogue.
	m, err := emitSpillAndZeroDead(
		h, e.fb, bEdge, curMem, e.framePtr, site, e.plan, e.slotTIDs,
		func(origV ssa.ValueID) bool {
			return (e.plan.deferStateInline && origV == e.plan.deferStateVal) || e.ssa.alreadyInFrame(nid, origV)
		},
		func(slotIdx int32) bool { return e.ssa.alreadyZeroSlot(nid, slotIdx) },
		func(origV ssa.ValueID) (ssa.ValueID, error) {
			return e.lookupAt(nid, segTuples, origV)
		},
	)
	if err != nil {
		return err
	}

	c.inMem = append(c.inMem, m)
	c.inChild = append(c.inChild, newChildVal)
	if c.anyStateStore {
		c.inState = append(c.inState, e.fb.AddConstInt(bEdge, h.i32TID, int64(site.StateID)))
	}
	e.fb.SetBlock(bEdge, goir.Plain(c.bCommon))
	return nil
}

func (c *sharedResuspCollector) finalize(e *resumeEmitter) {
	if c == nil {
		return
	}
	if len(c.inMem) == 0 {
		e.fb.SetBlock(c.bCommon, goir.Unreachable())
		return
	}
	h := e.h
	blk := c.bCommon

	m := phiOrSingle(e.fb, blk, h.memTID, c.inMem)
	childVal := phiOrSingle(e.fb, blk, h.uptrTID, c.inChild)
	var stateVal ssa.ValueID
	if c.anyStateStore {
		stateVal = phiOrSingle(e.fb, blk, h.i32TID, c.inState)
	}

	b := e.fb.Block(blk)

	// 1. Link frame.Child = newChild FIRST.
	_, mChild := b.AddMemOp(goir.OpStore, m, 0, 0, 0, nil, e.childField, childVal)
	m = mChild.ID()

	// 2. Clear tls.suspFrame = nil SECOND (zero GC root gap!).
	nilUptr := e.fb.AddConstNil(blk, h.uptrTID)
	_, mClear := b.AddMemOp(goir.OpStore, m, 0, 0, 0, nil, e.suspSlot, nilUptr)
	m = mClear.ID()

	// 3. Store updated frame.State once if needed.
	if c.anyStateStore {
		_, mState := b.AddMemOp(goir.OpStore, m, 0, 0, 0, nil, e.stateField, stateVal)
		m = mState.ID()
	}

	// 4. Emit OpCoroSuspend marker and return CoroSuspended (1).
	frameRaw := b.AddOp(goir.OpConvert, h.uptrTID, ssa.NoValue, 0, 0, h.uptrTID, e.framePtr).ID()
	_, _ = b.AddMemOp(goir.OpCoroSuspend, m, 0, 0, 0, nil, frameRaw)

	cSusp := e.fb.AddConstInt(blk, h.i32TID, int64(CoroSuspended))
	e.fb.SetBlock(blk, goir.Ret(cSusp))
}
