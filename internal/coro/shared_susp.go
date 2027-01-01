package coro

import (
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

func emitFrameHeaderResumeAndFlags(
	fb *goir.FuncBuilder,
	blk ssa.BlockID,
	m, framePtr ssa.ValueID,
	stateVal ssa.ValueID,
	stateID int32,
	emitState bool,
	symResume goir.SymID,
	fn goir.Func,
	plan *funcPlan,
	h *coroHelpers,
) ssa.ValueID {
	b := fb.Block(blk)
	resumeFnAddr := b.AddOp(goir.OpFuncAddr, h.resumeSigTID, ssa.NoValue, 0, symResume, 0)
	resumePC := b.AddOp(goir.OpConvert, h.uintptrTID, ssa.NoValue, 0, 0, h.uintptrTID, resumeFnAddr.ID())
	resumeField := b.AddOp(goir.OpFieldAddr, h.ptrTo(h.uintptrTID), ssa.NoValue, 1, 0, 0, framePtr)
	_, mResume := b.AddMemOp(goir.OpStore, m, 0, 0, 0, nil, resumeField.ID(), resumePC.ID())
	m = mResume.ID()
	if emitState {
		if stateVal == ssa.NoValue {
			stateVal = fb.AddConstInt(blk, h.i32TID, int64(stateID))
		}
		stateField := b.AddOp(goir.OpFieldAddr, h.ptrTo(h.i32TID), ssa.NoValue, 2, 0, 0, framePtr)
		_, mState := b.AddMemOp(goir.OpStore, m, 0, 0, 0, nil, stateField.ID(), stateVal)
		m = mState.ID()
	}
	if frameFlags := computeInitialFrameFlags(fn, plan, h); frameFlags != 0 {
		flagsConst := fb.AddConstInt(blk, h.u32TID, int64(frameFlags))
		flagsField := b.AddOp(goir.OpFieldAddr, h.ptrTo(h.u32TID), ssa.NoValue, 3, 0, 0, framePtr)
		_, mFlags := b.AddMemOp(goir.OpStore, m, 0, 0, 0, nil, flagsField.ID(), flagsConst)
		m = mFlags.ID()
	}
	return m
}

func emitPublishAndSuspend(
	fb *goir.FuncBuilder,
	blk ssa.BlockID,
	m, framePtr, suspSlot ssa.ValueID,
	stateID int64,
	sig goir.Type,
	h *coroHelpers,
) {
	cb := fb.Block(blk)
	frameRaw := cb.AddOp(goir.OpConvert, h.uptrTID, ssa.NoValue, 0, 0, h.uptrTID, framePtr).ID()
	_, mPub := cb.AddMemOp(goir.OpStore, m, 0, 0, 0, nil, suspSlot, frameRaw)
	_, _ = cb.AddMemOp(goir.OpCoroSuspend, mPub.ID(), stateID, 0, 0, nil, frameRaw)
	emitUndefRet(fb, blk, sig)
}

func emitDeferStatePromote(
	fb *goir.FuncBuilder,
	blk ssa.BlockID,
	curMem, framePtr, deferStVal ssa.ValueID,
	stTID, stPtrTID goir.TypeID,
	dsSlot int,
	slotTIDs []goir.TypeID,
	plan *funcPlan,
	h *coroHelpers,
	storeToSlot bool,
) (heapSt, nextMem ssa.ValueID) {
	stSz := h.pkg.Type(stTID).Size()
	pb := fb.Block(blk)
	if plan.deferStateInline {
		dstPtr := pb.AddOp(goir.OpFieldAddr, stPtrTID, ssa.NoValue, int64(4+dsSlot), 0, 0, framePtr).ID()
		_, mCopy := pb.AddMemOp(goir.OpMemCopy, curMem, stSz, 0, 0, nil, dstPtr, deferStVal)
		return ssa.NoValue, mCopy.ID()
	}
	heapRes, mHeap := pb.AddMemOp(goir.OpHeapAlloc, curMem, 0, 0, stTID, []goir.TypeID{stPtrTID})
	if stTID != 0 && !h.pkg.Type(stTID).HasPointers() {
		heapRes[0].Arg(0).AddFlags(goir.FlagNoScan)
	}
	heapSt = heapRes[0].ID()
	_, mCopy := pb.AddMemOp(goir.OpMemCopy, mHeap.ID(), stSz, 0, 0, nil, heapSt, deferStVal)
	nextMem = mCopy.ID()
	if storeToSlot {
		nextMem = emitStoreSlot(h, fb, blk, nextMem, framePtr, dsSlot, slotTIDs[dsSlot], heapSt, plan.slotCast[dsSlot])
	}
	return heapSt, nextMem
}

func emitCondDeferStatePromote(
	fb *goir.FuncBuilder,
	curBlk ssa.BlockID,
	curMem, framePtr, deferStVal ssa.ValueID,
	allLive bool,
	stTID, stPtrTID goir.TypeID,
	dsSlot int,
	slotTIDs []goir.TypeID,
	plan *funcPlan,
	h *coroHelpers,
) (ssa.BlockID, ssa.ValueID) {
	if allLive {
		_, m := emitDeferStatePromote(fb, curBlk, curMem, framePtr, deferStVal, stTID, stPtrTID, dsSlot, slotTIDs, plan, h, true)
		return curBlk, m
	}
	nilSt := fb.AddConstNil(curBlk, stPtrTID)
	hasDS := fb.Block(curBlk).AddOp(goir.OpCmpNE, h.boolTID, ssa.NoValue, 0, 0, 0, deferStVal, nilSt).ID()
	bPromo := fb.AddBlock()
	bAfter := fb.AddBlock()
	fb.SetBlock(curBlk, goir.If(hasDS, bPromo, bAfter))
	_, mPromo := emitDeferStatePromote(fb, bPromo, curMem, framePtr, deferStVal, stTID, stPtrTID, dsSlot, slotTIDs, plan, h, true)
	fb.SetBlock(bPromo, goir.Plain(bAfter))
	return bAfter, fb.AddPhi(bAfter, h.memTID, curMem, mPromo)
}

// coldSuspendMergeState holds the shared cold-suspend Phi collector state used
// by both sharedSuspCollector (dual-body) and singleBodySaveCollector (single-body).
type coldSuspendMergeState struct {
	bCommon           ssa.BlockID
	fullMerge         bool
	inMem             []ssa.ValueID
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

func initColdSuspendMergeState(fb *goir.FuncBuilder, fn goir.Func, plan *funcPlan, fullMerge bool) coldSuspendMergeState {
	m := coldSuspendMergeState{
		bCommon:           fb.AddBlock(),
		fullMerge:         fullMerge,
		deferStateSlot:    -1,
		deferStateOrigVal: plan.deferStateVal,
		deferStateAllLive: true,
	}
	if fullMerge {
		m.slotInVals = make([][]ssa.ValueID, len(plan.layout.Slots))
	}
	if plan.deferStateVal != ssa.NoValue {
		if dsSlot, ok := plan.valToSlot[plan.deferStateVal]; ok {
			m.deferStateSlot = dsSlot
			m.deferStatePtrTID = fn.Value(plan.deferStateVal).TypeID()
		}
	}
	return m
}

func (m *coldSuspendMergeState) addFullMergeEdge(
	fb *goir.FuncBuilder,
	bEdge ssa.BlockID,
	curMem, childVal ssa.ValueID,
	si int,
	plan *funcPlan,
	h *coroHelpers,
	slotTIDs []goir.TypeID,
	lookupVal func(ssa.ValueID) (ssa.ValueID, error),
) error {
	fl := plan.layout
	site := &fl.Sites[si]
	b := fb.Block(bEdge)

	m.inMem = append(m.inMem, curMem)
	m.inChild = append(m.inChild, childVal)
	m.inState = append(m.inState, fb.AddConstInt(bEdge, h.i32TID, int64(site.StateID)))

	nSlots := len(fl.Slots)
	liveBySlot := make([]ssa.ValueID, nSlots)
	for i := range liveBySlot {
		liveBySlot[i] = ssa.NoValue
	}
	for _, origV := range site.LiveAcross {
		liveBySlot[plan.valToSlot[origV]] = origV
	}

	if m.deferStateSlot >= 0 {
		origDS := liveBySlot[m.deferStateSlot]
		if origDS == m.deferStateOrigVal && origDS != ssa.NoValue {
			dsVal, err := lookupVal(origDS)
			if err != nil {
				return err
			}
			m.inDeferState = append(m.inDeferState, dsVal)
			m.deferStateAnyLive = true
		} else {
			m.inDeferState = append(m.inDeferState, fb.AddConstNil(bEdge, m.deferStatePtrTID))
			m.deferStateAllLive = false
		}
	}

	for slotIdx := range nSlots {
		if slotIdx == m.deferStateSlot {
			continue
		}
		origV := liveBySlot[slotIdx]
		tid := slotTIDs[slotIdx]
		if origV != ssa.NoValue {
			v, err := lookupVal(origV)
			if err != nil {
				return err
			}
			if !fb.Value(v).Type().Identical(h.pkg.Type(tid)) {
				v = b.AddOp(goir.OpConvert, tid, ssa.NoValue, 0, 0, tid, v).ID()
			}
			m.slotInVals[slotIdx] = append(m.slotInVals[slotIdx], v)
		} else {
			// Emit typed zero for EVERY dead slot (pointers, sunk dstack
			// anchors, and scalars) so OpUndef never overwrites zero-initialized
			// coroutine frame slots with uninitialized stack/register garbage
			// that breaks rtUnwindCoroFrameDStackIf or conservatively pins heap
			// objects during coroutine frame scanning.
			m.slotInVals[slotIdx] = append(m.slotInVals[slotIdx], emitTypedZero(h.pkg, fb, bEdge, tid))
		}
	}

	fb.SetBlock(bEdge, goir.Plain(m.bCommon))
	return nil
}

// sharedSuspCollector merges K >= 2 cold suspend blocks in pkg.F into ONE
// shared bCommon block. When fullMerge is true (narrow/medium frames with >= 3
// sites), OpCoroAllocFrame and all frame spills are hoisted into bCommon; when
// fullMerge is false (wide frames with >= 2 sites), each edge allocates its
// frame and spills its live values before jumping to ONE shared header+publish
// +suspend+return epilogue in bCommon.
type sharedSuspCollector struct {
	coldSuspendMergeState
	inFramePtr []ssa.ValueID
	inSuspSlot []ssa.ValueID
}

func newSharedSuspCollector(fb *goir.FuncBuilder, fn goir.Func, plan *funcPlan, fullMerge bool) *sharedSuspCollector {
	return &sharedSuspCollector{
		coldSuspendMergeState: initColdSuspendMergeState(fb, fn, plan, fullMerge),
	}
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
	lookupVal func(ssa.ValueID) (ssa.ValueID, error),
) error {
	if c.fullMerge {
		c.inSuspSlot = append(c.inSuspSlot, suspSlot)
		return c.addFullMergeEdge(fb, bEdge, curMem, childVal, si, plan, h, slotTIDs, lookupVal)
	}

	fl := plan.layout
	site := &fl.Sites[si]
	b := fb.Block(bEdge)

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
				dsVal, err := lookupVal(c.deferStateOrigVal)
				if err != nil {
					return err
				}
				heapDeferState, m = emitDeferStatePromote(fb, bEdge, m, framePtr, dsVal, stTID, stPtrTID, c.deferStateSlot, slotTIDs, plan, h, false)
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
		return lookupVal(origV)
	})
	if err != nil {
		return err
	}
	if c.deferStateSlot >= 0 && plan.deferStateInline {
		if hasDS {
			dsVal, err := lookupVal(c.deferStateOrigVal)
			if err != nil {
				return err
			}
			c.inDeferState = append(c.inDeferState, dsVal)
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
	m = emitFrameHeaderResumeAndFlags(fb, bCommon, mChild.ID(), framePtr, stateVal, 0, true, symResume, fn, plan, h)

	curBlk := bCommon

	// 3. Lazily promote stack/param $deferState once on the cold suspend path.
	if c.deferStateSlot >= 0 && c.deferStateAnyLive {
		if stTID, stPtrTID, needsPromo := deferStatePromoteInfo(h.pkg, fn, plan); needsPromo {
			curBlk, m = emitCondDeferStatePromote(fb, curBlk, m, framePtr, deferStVal, c.deferStateAllLive, stTID, stPtrTID, c.deferStateSlot, slotTIDs, plan, h)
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

	// 5 & 6. Publish tls.suspFrame = frame, emit OpCoroSuspend, and return undef.
	emitPublishAndSuspend(fb, curBlk, m, framePtr, suspSlot, 0, fn.Sig(), h)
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
