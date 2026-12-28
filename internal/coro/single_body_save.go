package coro

import (
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func allocResumeRetSlots(
	work *goir.Package,
	fb *goir.FuncBuilder,
	allocBlk ssa.BlockID,
	mCur ssa.ValueID,
	plan *funcPlan,
	h *coroHelpers,
) (siteRetSlotPtr []ssa.ValueID, siteRetSlotType []goir.TypeID, siteRetSlotAllocType []goir.TypeID, mOut ssa.ValueID) {
	nSites := len(plan.sites)
	siteRetSlotPtr = make([]ssa.ValueID, nSites)
	siteRetSlotType = make([]goir.TypeID, nSites)
	siteRetSlotAllocType = make([]goir.TypeID, nSites)

	u64TID := h.findOrAddBasic(goir.TypeUint64)
	u64Align := work.Type(u64TID).Align()
	isSmallScalarUsed := make([]bool, nSites)
	var (
		maxSmallSize    int64
		singleSmallTID  goir.TypeID
		multiSmallTypes bool
	)
	for si := range nSites {
		s := &plan.sites[si]
		if len(s.resultTypes) == 0 || !s.resultsUsed {
			continue
		}
		var slotTID goir.TypeID
		if len(s.resultTypes) == 1 {
			slotTID = s.resultTypes[0]
		} else {
			slotTID = h.multiRetStructType(s.resultTypes)
		}
		siteRetSlotType[si] = slotTID
		st := work.Type(slotTID)
		if !st.HasPointers() {
			if sz := st.Size(); sz > 0 && sz <= CoroCursorMaxRetBytes && st.Align() <= u64Align {
				isSmallScalarUsed[si] = true
				if sz > maxSmallSize {
					maxSmallSize = sz
				}
				if singleSmallTID == 0 {
					singleSmallTID = slotTID
				} else if !work.Type(singleSmallTID).Identical(st) {
					multiSmallTypes = true
				}
			}
		}
	}

	var (
		smallBufPtr      ssa.ValueID
		smallBufAllocTID goir.TypeID
	)
	if singleSmallTID != 0 {
		if !multiSmallTypes {
			smallBufAllocTID = singleSmallTID
		} else {
			nWords := (maxSmallSize + 7) / 8
			smallBufAllocTID = work.AddArrayType(u64TID, nWords)
		}
		slotRes, mSlot := fb.Block(allocBlk).AddMemOp(goir.OpAlloc, mCur, 0, 0, smallBufAllocTID, []goir.TypeID{h.ptrTo(smallBufAllocTID)})
		mCur = mSlot.ID()
		smallBufPtr = slotRes[0].ID()
	}

	retSlotByType := make(map[goir.TypeID]ssa.ValueID)
	for si := range nSites {
		s := &plan.sites[si]
		if len(s.resultTypes) == 0 || !s.resultsUsed {
			continue
		}
		if isSmallScalarUsed[si] {
			siteRetSlotPtr[si] = smallBufPtr
			siteRetSlotAllocType[si] = smallBufAllocTID
			continue
		}
		slotTID := siteRetSlotType[si]
		slotPtr, exists := retSlotByType[slotTID]
		if !exists {
			slotRes, mSlot := fb.Block(allocBlk).AddMemOp(goir.OpAlloc, mCur, 0, 0, slotTID, []goir.TypeID{h.ptrTo(slotTID)})
			mCur = mSlot.ID()
			slotPtr = slotRes[0].ID()
			retSlotByType[slotTID] = slotPtr
		}
		siteRetSlotPtr[si] = slotPtr
		siteRetSlotAllocType[si] = slotTID
	}
	return siteRetSlotPtr, siteRetSlotType, siteRetSlotAllocType, mCur
}

func emitRetSlotPreDriveSwitch(
	fb *goir.FuncBuilder,
	dispBlk ssa.BlockID,
	g *resumeGraph,
	fl *FrameLayout,
	stateVal ssa.ValueID,
	siteRetSlotPtr []ssa.ValueID,
	h *coroHelpers,
) (bDrive ssa.BlockID, retSlotArg ssa.ValueID) {
	nSites := len(siteRetSlotPtr)
	groupOfSite := make([]int, nSites)
	var groupSlots []ssa.ValueID
	groupIndex := make(map[ssa.ValueID]int)
	for si := range nSites {
		slot := siteRetSlotPtr[si]
		gi, ok := groupIndex[slot]
		if !ok {
			gi = len(groupSlots)
			groupIndex[slot] = gi
			groupSlots = append(groupSlots, slot)
		}
		groupOfSite[si] = gi
	}

	if len(groupSlots) == 1 {
		bDrive = dispBlk
		if groupSlots[0] == ssa.NoValue {
			retSlotArg = fb.AddConstNil(dispBlk, h.uptrTID)
		} else {
			retSlotArg = fb.Block(dispBlk).AddOp(goir.OpConvert, h.uptrTID, ssa.NoValue, 0, 0, h.uptrTID, groupSlots[0]).ID()
		}
		return bDrive, retSlotArg
	}
	bDrive = fb.AddBlock()
	pickBlks := make([]ssa.BlockID, len(groupSlots))
	pickArgs := make([]ssa.ValueID, len(groupSlots))
	for gi, slot := range groupSlots {
		pb := fb.AddBlock()
		pickBlks[gi] = pb
		if slot == ssa.NoValue {
			pickArgs[gi] = fb.AddConstNil(pb, h.uptrTID)
		} else {
			pickArgs[gi] = fb.Block(pb).AddOp(goir.OpConvert, h.uptrTID, ssa.NoValue, 0, 0, h.uptrTID, slot).ID()
		}
	}
	preCases := make([]goir.SwitchCase, nSites)
	for si := range nSites {
		preCases[si] = goir.SwitchCase{
			Value:  int64(fl.Sites[si].StateID),
			Target: pickBlks[groupOfSite[si]],
		}
	}
	fb.SetBlock(dispBlk, goir.Switch(stateVal, g.nodes[g.defaultID].fbBlock, preCases...))
	for _, pb := range pickBlks {
		fb.SetBlock(pb, goir.Plain(bDrive))
	}
	retSlotArg = fb.AddPhi(bDrive, h.uptrTID, pickArgs...)
	return bDrive, retSlotArg
}

// singleBodySaveCollector handles cold suspend and re-suspend paths in a
// single-body coroutine function:
//   - For narrow/medium frames (fullMerge==true): routes all suspend sites into
//     ONE shared bCommon block (1 OpCoroAllocFrame, 1 header init, 1 spill
//     block, 1 publish/clear epilogue).
//   - For wide frames (fullMerge==false): performs per-site direct spills into
//     an allocated-or-reused frame and jumps into ONE shared bEpilogue block
//     (hoisting header stores, tls.suspFrame publish/clear, and undef return).
type singleBodySaveCollector struct {
	fullMerge         bool
	fb                *goir.FuncBuilder
	fn                goir.Func
	plan              *funcPlan
	h                 *coroHelpers
	framePtrTID       goir.TypeID
	slotTIDs          []goir.TypeID
	symResume         goir.SymID
	symEnsureFrame    goir.SymID
	suspSlot          ssa.ValueID
	inFrameRaw        ssa.ValueID
	inFramePtr        ssa.ValueID
	deferStateSlot    int
	deferStateOrigVal ssa.ValueID
	deferStatePtrTID  goir.TypeID
	deferStateIsStack bool

	// Shared target block (bCommon when fullMerge, bEpilogue otherwise).
	bTarget ssa.BlockID
	inMem   []ssa.ValueID
	inFrame []ssa.ValueID // used only when !fullMerge
	inChild []ssa.ValueID
	inState []ssa.ValueID

	// Full-merge slot inputs.
	inDeferState      []ssa.ValueID
	deferStateAnyLive bool
	deferStateAllLive bool
	slotInVals        [][]ssa.ValueID
}

func newSingleBodySaveCollector(
	fb *goir.FuncBuilder,
	fn goir.Func,
	plan *funcPlan,
	h *coroHelpers,
	framePtrTID goir.TypeID,
	slotTIDs []goir.TypeID,
	symResume goir.SymID,
	suspSlot ssa.ValueID,
	inFrameRaw ssa.ValueID,
	inFramePtr ssa.ValueID,
) *singleBodySaveCollector {
	fullMerge := len(plan.sites) >= 2 && canFullMergeSingleBodySpills(plan)
	c := &singleBodySaveCollector{
		fullMerge:         fullMerge,
		fb:                fb,
		fn:                fn,
		plan:              plan,
		h:                 h,
		framePtrTID:       framePtrTID,
		slotTIDs:          slotTIDs,
		symResume:         symResume,
		symEnsureFrame:    h.internSym("__llgo.coro.ensureFrame"),
		suspSlot:          suspSlot,
		inFrameRaw:        inFrameRaw,
		inFramePtr:        inFramePtr,
		deferStateSlot:    -1,
		deferStateOrigVal: plan.deferStateVal,
		deferStateAllLive: true,
		bTarget:           fb.AddBlock(),
	}
	if fullMerge {
		c.slotInVals = make([][]ssa.ValueID, len(plan.layout.Slots))
	}
	if plan.deferStateVal != ssa.NoValue {
		if dsSlot, ok := plan.valToSlot[plan.deferStateVal]; ok {
			c.deferStateSlot = dsSlot
			c.deferStatePtrTID = fn.Value(plan.deferStateVal).TypeID()
			stOrig := fn.Value(plan.deferStateVal)
			c.deferStateIsStack = stOrig.Op() == goir.OpSelectN && stOrig.NumArgs() > 0 && stOrig.Arg(0).Op() == goir.OpAlloc
		}
	}
	return c
}

func (c *singleBodySaveCollector) addEdge(
	e *resumeEmitter,
	bEdge ssa.BlockID,
	curMem ssa.ValueID,
	newChildVal ssa.ValueID,
	si int,
	nid int,
	segTuples map[ssa.ValueID]ssa.ValueID,
) error {
	fl := c.plan.layout
	site := &fl.Sites[si]
	h := c.h

	if c.fullMerge {
		b := c.fb.Block(bEdge)
		c.inMem = append(c.inMem, curMem)
		c.inChild = append(c.inChild, newChildVal)
		c.inState = append(c.inState, c.fb.AddConstInt(bEdge, h.i32TID, int64(site.StateID)))

		nSlots := len(fl.Slots)
		liveBySlot := make([]ssa.ValueID, nSlots)
		for i := range liveBySlot {
			liveBySlot[i] = ssa.NoValue
		}
		for _, origV := range site.LiveAcross {
			liveBySlot[c.plan.valToSlot[origV]] = origV
		}

		if c.deferStateSlot >= 0 {
			origDS := liveBySlot[c.deferStateSlot]
			if origDS == c.deferStateOrigVal && origDS != ssa.NoValue {
				v, err := e.lookupAt(nid, segTuples, origDS)
				if err != nil {
					return err
				}
				c.inDeferState = append(c.inDeferState, v)
				c.deferStateAnyLive = true
			} else {
				c.inDeferState = append(c.inDeferState, c.fb.AddConstNil(bEdge, c.deferStatePtrTID))
				c.deferStateAllLive = false
			}
		}

		for slotIdx := range nSlots {
			if slotIdx == c.deferStateSlot {
				continue
			}
			origV := liveBySlot[slotIdx]
			tid := c.slotTIDs[slotIdx]
			if origV != ssa.NoValue {
				v, err := e.lookupAt(nid, segTuples, origV)
				if err != nil {
					return err
				}
				if !c.fb.Value(v).Type().Identical(h.pkg.Type(tid)) {
					v = b.AddOp(goir.OpConvert, tid, ssa.NoValue, 0, 0, tid, v).ID()
				}
				c.slotInVals[slotIdx] = append(c.slotInVals[slotIdx], v)
			} else if fl.Slots[slotIdx].hasPtr {
				c.slotInVals[slotIdx] = append(c.slotInVals[slotIdx], emitTypedZero(h.pkg, c.fb, bEdge, tid))
			} else {
				c.slotInVals[slotIdx] = append(c.slotInVals[slotIdx], c.fb.AddUndef(bEdge, tid))
			}
		}

		c.fb.SetBlock(bEdge, goir.Plain(c.bTarget))
		return nil
	}

	// Wide-frame mode: obtain reused-or-allocated frame, spill only this site's
	// live slots (skipping dead-ptr zeroing since coroAllocFrame returns zeroed
	// memory and rnChildDone clears clearable pointer slots), then jump to bTarget.
	var dsLiveVal ssa.ValueID
	if c.deferStateSlot >= 0 {
		for _, origV := range site.LiveAcross {
			if origV == c.deferStateOrigVal {
				v, err := e.lookupAt(nid, segTuples, origV)
				if err != nil {
					return err
				}
				dsLiveVal = v
				break
			}
		}
	}

	var (
		bSpill ssa.BlockID
		mSpill ssa.ValueID
		fPtr   ssa.ValueID
	)
	// For single-site acyclic functions, the sole suspend edge is unreachable
	// from bDisp (inFrameRaw is provably nil), so allocate directly with
	// OpCoroAllocFrame and emit straight-line initial publish with zero branch.
	singleAcyclic := len(fl.Sites) == 1 && !fl.HasLoopSuspend()
	useEnsureHelper := !singleAcyclic && (!c.deferStateIsStack || c.plan.deferStateInline)
	if singleAcyclic {
		bSpill = bEdge
		allocRes, mAlloc := c.fb.Block(bEdge).AddMemOp(goir.OpCoroAllocFrame, curMem, fl.Size, 0, 0, []goir.TypeID{c.framePtrTID})
		fPtr = allocRes[0].ID()
		mSpill = mAlloc.ID()
		if dsLiveVal != ssa.NoValue {
			mSpill = c.emitDeferStateOnInitialAlloc(bEdge, mSpill, fPtr, dsLiveVal)
		}
	} else if useEnsureHelper {
		bSpill = bEdge
		szConst := c.fb.AddConstInt(bEdge, h.uintptrTID, fl.Size)
		fRawRes, mEnsure := c.fb.Block(bEdge).AddCall(curMem, c.symEnsureFrame, []goir.TypeID{h.uptrTID}, c.inFrameRaw, szConst)
		fPtr = c.fb.Block(bEdge).AddOp(goir.OpConvert, c.framePtrTID, ssa.NoValue, 0, 0, c.framePtrTID, fRawRes[0].ID()).ID()
		mSpill = mEnsure.ID()
		if c.deferStateSlot >= 0 && c.deferStateIsStack && c.plan.deferStateInline {
			if dsLiveVal != ssa.NoValue {
				c.inDeferState = append(c.inDeferState, dsLiveVal)
				c.deferStateAnyLive = true
			} else {
				c.inDeferState = append(c.inDeferState, c.fb.AddConstNil(bEdge, c.deferStatePtrTID))
				c.deferStateAllLive = false
			}
		}
	} else {
		nilF := c.fb.AddConstNil(bEdge, h.uptrTID)
		needAlloc := c.fb.Block(bEdge).AddOp(goir.OpCmpEQ, h.boolTID, ssa.NoValue, 0, 0, 0, c.inFrameRaw, nilF).ID()
		reusePtr := c.fb.Block(bEdge).AddOp(goir.OpConvert, c.framePtrTID, ssa.NoValue, 0, 0, c.framePtrTID, c.inFrameRaw).ID()
		bAlloc := c.fb.AddBlock()
		bSpill = c.fb.AddBlock()
		c.fb.SetBlock(bEdge, goir.If(needAlloc, bAlloc, bSpill))

		allocRes, mAlloc := c.fb.Block(bAlloc).AddMemOp(goir.OpCoroAllocFrame, curMem, fl.Size, 0, 0, []goir.TypeID{c.framePtrTID})
		newFrame := allocRes[0].ID()
		mAfterAlloc := mAlloc.ID()
		if dsLiveVal != ssa.NoValue {
			mAfterAlloc = c.emitDeferStateOnInitialAlloc(bAlloc, mAfterAlloc, newFrame, dsLiveVal)
		}
		c.fb.SetBlock(bAlloc, goir.Plain(bSpill))

		mSpill = c.fb.AddPhi(bSpill, h.memTID, curMem, mAfterAlloc)
		fPtr = c.fb.AddPhi(bSpill, c.framePtrTID, reusePtr, newFrame)
	}

	skipDefer := func(origV ssa.ValueID) bool {
		return c.deferStateIsStack && origV == c.deferStateOrigVal && c.deferStateSlot >= 0
	}
	mSpill, err := emitSpillAndZeroDead(
		h, c.fb, bSpill, mSpill, fPtr, site, c.plan, c.slotTIDs,
		skipDefer,
		func(int32) bool { return true },
		func(origV ssa.ValueID) (ssa.ValueID, error) {
			return e.lookupAt(nid, segTuples, origV)
		},
	)
	if err != nil {
		return err
	}

	c.inMem = append(c.inMem, mSpill)
	c.inFrame = append(c.inFrame, fPtr)
	c.inChild = append(c.inChild, newChildVal)
	c.inState = append(c.inState, c.fb.AddConstInt(bSpill, h.i32TID, int64(site.StateID)))
	c.fb.SetBlock(bSpill, goir.Plain(c.bTarget))
	return nil
}

func (c *singleBodySaveCollector) emitDeferStateOnInitialAlloc(
	blk ssa.BlockID,
	curMem ssa.ValueID,
	newFrame ssa.ValueID,
	deferStVal ssa.ValueID,
) ssa.ValueID {
	stOrig := c.fn.Value(c.deferStateOrigVal)
	isStackAlloc := stOrig.Op() == goir.OpSelectN && stOrig.NumArgs() > 0 && stOrig.Arg(0).Op() == goir.OpAlloc
	if !isStackAlloc {
		return curMem
	}
	stTID := stOrig.Arg(0).AuxType()
	stPtrTID := stOrig.TypeID()
	stSz := c.h.pkg.Type(stTID).Size()
	pb := c.fb.Block(blk)
	if c.plan.deferStateInline {
		dstPtr := pb.AddOp(goir.OpFieldAddr, stPtrTID, ssa.NoValue, int64(4+c.deferStateSlot), 0, 0, newFrame).ID()
		_, mCopy := pb.AddMemOp(goir.OpMemCopy, curMem, stSz, 0, 0, nil, dstPtr, deferStVal)
		return mCopy.ID()
	}
	heapRes, mHeap := pb.AddMemOp(goir.OpHeapAlloc, curMem, 0, 0, stTID, []goir.TypeID{stPtrTID})
	if stTID != 0 && !c.h.pkg.Type(stTID).HasPointers() {
		heapRes[0].Arg(0).AddFlags(goir.FlagNoScan)
	}
	heapSt := heapRes[0].ID()
	_, mCopy := pb.AddMemOp(goir.OpMemCopy, mHeap.ID(), stSz, 0, 0, nil, heapSt, deferStVal)
	return emitStoreSlot(c.h, c.fb, blk, mCopy.ID(), newFrame, c.deferStateSlot, c.slotTIDs[c.deferStateSlot], heapSt, c.plan.slotCast[c.deferStateSlot])
}

func (c *singleBodySaveCollector) finalize(e *resumeEmitter) error {
	if len(c.inMem) == 0 {
		c.fb.SetBlock(c.bTarget, goir.Unreachable())
		return nil
	}
	h := c.h
	fl := c.plan.layout
	blk := c.bTarget

	m := phiOrSingle(c.fb, blk, h.memTID, c.inMem)
	childVal := phiOrSingle(c.fb, blk, h.uptrTID, c.inChild)
	stateVal := phiOrSingle(c.fb, blk, h.i32TID, c.inState)

	var framePtr ssa.ValueID
	var wideInlineDeferSt ssa.ValueID
	curBlk := blk

	if c.fullMerge {
		var deferStVal ssa.ValueID
		if c.deferStateSlot >= 0 && c.deferStateAnyLive {
			deferStVal = phiOrSingle(c.fb, blk, c.deferStatePtrTID, c.inDeferState)
		}
		nSlots := len(fl.Slots)
		slotVals := make([]ssa.ValueID, nSlots)
		for slotIdx := range nSlots {
			if slotIdx == c.deferStateSlot {
				continue
			}
			slotVals[slotIdx] = phiOrSingle(c.fb, blk, c.slotTIDs[slotIdx], c.slotInVals[slotIdx])
		}

		// Allocate frame lazily iff inFrameRaw == nil (initial suspend).
		nilF := c.fb.AddConstNil(blk, h.uptrTID)
		needAlloc := c.fb.Block(blk).AddOp(goir.OpCmpEQ, h.boolTID, ssa.NoValue, 0, 0, 0, c.inFrameRaw, nilF).ID()
		reusePtr := c.fb.Block(blk).AddOp(goir.OpConvert, c.framePtrTID, ssa.NoValue, 0, 0, c.framePtrTID, c.inFrameRaw).ID()
		bAlloc := c.fb.AddBlock()
		bStore := c.fb.AddBlock()
		c.fb.SetBlock(blk, goir.If(needAlloc, bAlloc, bStore))

		// Keep tls.suspFrame == childVal rooted across OpCoroAllocFrame.
		allocRes, mAlloc := c.fb.Block(bAlloc).AddMemOp(goir.OpCoroAllocFrame, m, fl.Size, 0, 0, []goir.TypeID{c.framePtrTID})
		newFrame := allocRes[0].ID()
		mAllocEnd := mAlloc.ID()
		if c.deferStateSlot >= 0 && c.deferStateAnyLive {
			stOrig := c.fn.Value(c.deferStateOrigVal)
			isStackAlloc := stOrig.Op() == goir.OpSelectN && stOrig.NumArgs() > 0 && stOrig.Arg(0).Op() == goir.OpAlloc
			if isStackAlloc {
				if c.deferStateAllLive {
					mAllocEnd = c.emitDeferStateOnInitialAlloc(bAlloc, mAllocEnd, newFrame, deferStVal)
				} else {
					nilSt := c.fb.AddConstNil(bAlloc, c.deferStatePtrTID)
					hasDS := c.fb.Block(bAlloc).AddOp(goir.OpCmpNE, h.boolTID, ssa.NoValue, 0, 0, 0, deferStVal, nilSt).ID()
					bPromo := c.fb.AddBlock()
					bAfterP := c.fb.AddBlock()
					c.fb.SetBlock(bAlloc, goir.If(hasDS, bPromo, bAfterP))
					mPromo := c.emitDeferStateOnInitialAlloc(bPromo, mAllocEnd, newFrame, deferStVal)
					c.fb.SetBlock(bPromo, goir.Plain(bAfterP))
					mAllocEnd = c.fb.AddPhi(bAfterP, h.memTID, mAllocEnd, mPromo)
					bAlloc = bAfterP
				}
			}
		}
		c.fb.SetBlock(bAlloc, goir.Plain(bStore))

		m = c.fb.AddPhi(bStore, h.memTID, m, mAllocEnd)
		framePtr = c.fb.AddPhi(bStore, c.framePtrTID, reusePtr, newFrame)
		curBlk = bStore

		// Store heap-allocated dynamic deferState pointer (if any) + all slots.
		if c.deferStateSlot >= 0 && c.deferStateAnyLive {
			stOrig := c.fn.Value(c.deferStateOrigVal)
			isStackAlloc := stOrig.Op() == goir.OpSelectN && stOrig.NumArgs() > 0 && stOrig.Arg(0).Op() == goir.OpAlloc
			if !isStackAlloc {
				m = emitStoreSlot(h, c.fb, curBlk, m, framePtr, c.deferStateSlot, c.slotTIDs[c.deferStateSlot], deferStVal, c.plan.slotCast[c.deferStateSlot])
			}
		}
		for slotIdx := range nSlots {
			if slotIdx == c.deferStateSlot {
				continue
			}
			m = emitStoreSlot(h, c.fb, curBlk, m, framePtr, slotIdx, c.slotTIDs[slotIdx], slotVals[slotIdx], slotCastNone)
		}
	} else {
		framePtr = phiOrSingle(c.fb, blk, c.framePtrTID, c.inFrame)
		if c.deferStateSlot >= 0 && c.deferStateIsStack && c.plan.deferStateInline && c.deferStateAnyLive {
			wideInlineDeferSt = phiOrSingle(c.fb, blk, c.deferStatePtrTID, c.inDeferState)
		}
	}

	// Shared header + publish/clear epilogue:
	//  1. Link frame.Child = childVal FIRST (zero GC root gap!).
	//  2. Store frame.State = stateVal.
	//  3. If initial suspend (inFrameRaw == nil): copy inline deferState (wide
	//     mode), store Resume + Flags, and publish tls.suspFrame = frame; else
	//     clear tls.suspFrame = nil.
	cb := c.fb.Block(curBlk)
	childField := cb.AddOp(goir.OpFieldAddr, h.ptrTo(h.uptrTID), ssa.NoValue, 0, 0, 0, framePtr).ID()
	_, mChild := cb.AddMemOp(goir.OpStore, m, 0, 0, 0, nil, childField, childVal)
	stateField := cb.AddOp(goir.OpFieldAddr, h.ptrTo(h.i32TID), ssa.NoValue, 2, 0, 0, framePtr).ID()
	_, mState := cb.AddMemOp(goir.OpStore, mChild.ID(), 0, 0, 0, nil, stateField, stateVal)
	m = mState.ID()

	singleAcyclic := len(fl.Sites) == 1 && !fl.HasLoopSuspend()
	var (
		bInitPub ssa.BlockID
		bRet     ssa.BlockID
		mInit    ssa.ValueID
	)
	if singleAcyclic {
		bInitPub = curBlk
		mInit = m
	} else {
		nilChk := c.fb.AddConstNil(curBlk, h.uptrTID)
		isInitSusp := cb.AddOp(goir.OpCmpEQ, h.boolTID, ssa.NoValue, 0, 0, 0, c.inFrameRaw, nilChk).ID()
		bInitPub = c.fb.AddBlock()
		bResuspClr := c.fb.AddBlock()
		bRet = c.fb.AddBlock()
		c.fb.SetBlock(curBlk, goir.If(isInitSusp, bInitPub, bResuspClr))

		nilPub := c.fb.AddConstNil(bResuspClr, h.uptrTID)
		_, mClr := c.fb.Block(bResuspClr).AddMemOp(goir.OpStore, m, 0, 0, 0, nil, c.suspSlot, nilPub)
		c.fb.SetBlock(bResuspClr, goir.Plain(bRet))

		mInit = m
		if wideInlineDeferSt != ssa.NoValue {
			if c.deferStateAllLive {
				mInit = c.emitDeferStateOnInitialAlloc(bInitPub, mInit, framePtr, wideInlineDeferSt)
			} else {
				nilSt := c.fb.AddConstNil(bInitPub, c.deferStatePtrTID)
				hasDS := c.fb.Block(bInitPub).AddOp(goir.OpCmpNE, h.boolTID, ssa.NoValue, 0, 0, 0, wideInlineDeferSt, nilSt).ID()
				bCopy := c.fb.AddBlock()
				bAfterCopy := c.fb.AddBlock()
				c.fb.SetBlock(bInitPub, goir.If(hasDS, bCopy, bAfterCopy))
				mCopy := c.emitDeferStateOnInitialAlloc(bCopy, mInit, framePtr, wideInlineDeferSt)
				c.fb.SetBlock(bCopy, goir.Plain(bAfterCopy))
				mInit = c.fb.AddPhi(bAfterCopy, h.memTID, mInit, mCopy)
				bInitPub = bAfterCopy
			}
		}
		bi := c.fb.Block(bInitPub)
		resumeFnAddr := bi.AddOp(goir.OpFuncAddr, h.resumeSigTID, ssa.NoValue, 0, c.symResume, 0)
		resumePC := bi.AddOp(goir.OpConvert, h.uintptrTID, ssa.NoValue, 0, 0, h.uintptrTID, resumeFnAddr.ID())
		resumeField := bi.AddOp(goir.OpFieldAddr, h.ptrTo(h.uintptrTID), ssa.NoValue, 1, 0, 0, framePtr)
		_, mResume := bi.AddMemOp(goir.OpStore, mInit, 0, 0, 0, nil, resumeField.ID(), resumePC.ID())
		mInit = mResume.ID()
		frameFlags := computeInitialFrameFlags(c.fn, c.plan, h)
		if frameFlags != 0 {
			flagsConst := c.fb.AddConstInt(bInitPub, h.u32TID, int64(frameFlags))
			flagsField := bi.AddOp(goir.OpFieldAddr, h.ptrTo(h.u32TID), ssa.NoValue, 3, 0, 0, framePtr)
			_, mFlags := bi.AddMemOp(goir.OpStore, mInit, 0, 0, 0, nil, flagsField.ID(), flagsConst)
			mInit = mFlags.ID()
		}
		frameRawInit := bi.AddOp(goir.OpConvert, h.uptrTID, ssa.NoValue, 0, 0, h.uptrTID, framePtr).ID()
		_, mPub := bi.AddMemOp(goir.OpStore, mInit, 0, 0, 0, nil, c.suspSlot, frameRawInit)
		c.fb.SetBlock(bInitPub, goir.Plain(bRet))

		mRet := c.fb.AddPhi(bRet, h.memTID, mClr.ID(), mPub.ID())
		frameRawRet := c.fb.Block(bRet).AddOp(goir.OpConvert, h.uptrTID, ssa.NoValue, 0, 0, h.uptrTID, framePtr).ID()
		_, _ = c.fb.Block(bRet).AddMemOp(goir.OpCoroSuspend, mRet, 0, 0, 0, nil, frameRawRet)
		emitUndefRet(c.fb, bRet, c.fn.Sig())
		return nil
	}

	bi := c.fb.Block(bInitPub)
	resumeFnAddr := bi.AddOp(goir.OpFuncAddr, h.resumeSigTID, ssa.NoValue, 0, c.symResume, 0)
	resumePC := bi.AddOp(goir.OpConvert, h.uintptrTID, ssa.NoValue, 0, 0, h.uintptrTID, resumeFnAddr.ID())
	resumeField := bi.AddOp(goir.OpFieldAddr, h.ptrTo(h.uintptrTID), ssa.NoValue, 1, 0, 0, framePtr)
	_, mResume := bi.AddMemOp(goir.OpStore, mInit, 0, 0, 0, nil, resumeField.ID(), resumePC.ID())
	mInit = mResume.ID()
	frameFlags := computeInitialFrameFlags(c.fn, c.plan, h)
	if frameFlags != 0 {
		flagsConst := c.fb.AddConstInt(bInitPub, h.u32TID, int64(frameFlags))
		flagsField := bi.AddOp(goir.OpFieldAddr, h.ptrTo(h.u32TID), ssa.NoValue, 3, 0, 0, framePtr)
		_, mFlags := bi.AddMemOp(goir.OpStore, mInit, 0, 0, 0, nil, flagsField.ID(), flagsConst)
		mInit = mFlags.ID()
	}
	frameRawInit := bi.AddOp(goir.OpConvert, h.uptrTID, ssa.NoValue, 0, 0, h.uptrTID, framePtr).ID()
	_, mPub := bi.AddMemOp(goir.OpStore, mInit, 0, 0, 0, nil, c.suspSlot, frameRawInit)
	_, _ = bi.AddMemOp(goir.OpCoroSuspend, mPub.ID(), 0, 0, 0, nil, frameRawInit)
	emitUndefRet(c.fb, bInitPub, c.fn.Sig())
	return nil
}
