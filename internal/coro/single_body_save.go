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
// single-body coroutine function with O(S+V) code size and <= 1 ensureFrame
// call per function:
//   - fullMerge==true (narrow frames, S>=2): routes all edges into ONE shared
//     bCommon with slot Phis, 1 frame ensure/alloc, and 1 store per slot.
//   - saveBuf!=nil (wide/multi-site frames, S>=2): each edge passes ONLY
//     (mem, child, stateID) plus optional deferState/dstackAnchor/heapBox into
//     ONE shared bCommon that ensures/allocates the frame ONCE and copies
//     saveBuf -> frame in O(V) (1 OpMemCopy per region).
//   - singleAcyclic (S==1, !HasLoopSuspend): 1 direct OpCoroAllocFrame + spills.
type singleBodySaveCollector struct {
	coldSuspendMergeState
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
	deferStateIsStack bool
	deferStateTID     goir.TypeID
	saveBuf           *saveBufState
	dstackSlot        int
	dstackPtrTID      goir.TypeID
	inDStack          []ssa.ValueID
	extraPhiSlots     []int // rare slotCastHeapBox slots in saveBuf mode
	extraPhiVals      map[int][]ssa.ValueID
	clearablePtrSlots []int           // saveBuf ptrSlots dead at >= 1 suspend site
	clearableSlotBit  map[int]int     // frame slotIdx -> bit index in deadPtrMasks
	inDeadPtrMasks    [][]ssa.ValueID // per 64-bit word, per suspend edge
	u64TID            goir.TypeID
	inFrame           []ssa.ValueID // used only for single-site non-fullMerge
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
	saveBuf *saveBufState,
) *singleBodySaveCollector {
	fullMerge := saveBuf == nil && len(plan.sites) >= 2 && canFullMergeSingleBodySpills(plan)
	c := &singleBodySaveCollector{
		coldSuspendMergeState: initColdSuspendMergeState(fb, fn, plan, fullMerge),
		fb:                    fb,
		fn:                    fn,
		plan:                  plan,
		h:                     h,
		framePtrTID:           framePtrTID,
		slotTIDs:              slotTIDs,
		symResume:             symResume,
		symEnsureFrame:        h.internSym("__llgo.coro.ensureFrame"),
		suspSlot:              suspSlot,
		inFrameRaw:            inFrameRaw,
		inFramePtr:            inFramePtr,
		saveBuf:               saveBuf,
		dstackSlot:            -1,
	}
	if c.deferStateSlot >= 0 {
		if stTID, _, ok := deferStatePromoteInfo(h.pkg, fn, plan); ok {
			c.deferStateIsStack = true
			c.deferStateTID = stTID
		}
	}
	if saveBuf != nil {
		if plan.dstackAnchorVal != ssa.NoValue {
			if dsIdx, ok := plan.valToSlot[plan.dstackAnchorVal]; ok {
				c.dstackSlot = dsIdx
				c.dstackPtrTID = fn.Value(plan.dstackAnchorVal).TypeID()
			}
		}
		for si := range plan.layout.Slots {
			if plan.slotCast[si] == slotCastHeapBox {
				c.extraPhiSlots = append(c.extraPhiSlots, si)
				if c.extraPhiVals == nil {
					c.extraPhiVals = make(map[int][]ssa.ValueID)
				}
			}
		}
		deadEver := make(map[int]bool)
		for si := range plan.layout.Sites {
			for _, d := range plan.layout.Sites[si].DeadPtrSlot {
				deadEver[int(d)] = true
			}
		}
		for _, slotIdx := range saveBuf.ptrSlots {
			if deadEver[slotIdx] && !plan.isPreservedPtrSlot(slotIdx) {
				if c.clearableSlotBit == nil {
					c.clearableSlotBit = make(map[int]int)
				}
				c.clearableSlotBit[slotIdx] = len(c.clearablePtrSlots)
				c.clearablePtrSlots = append(c.clearablePtrSlots, slotIdx)
			}
		}
		if len(c.clearablePtrSlots) > 0 {
			c.u64TID = h.findOrAddBasic(goir.TypeUint64)
			c.inDeadPtrMasks = make([][]ssa.ValueID, (len(c.clearablePtrSlots)+63)/64)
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
	lookupVal := func(origV ssa.ValueID) (ssa.ValueID, error) {
		return e.lookupAt(nid, segTuples, origV)
	}
	if c.fullMerge {
		return c.addFullMergeEdge(c.fb, bEdge, curMem, newChildVal, si, c.plan, c.h, c.slotTIDs, lookupVal)
	}

	fl := c.plan.layout
	site := &fl.Sites[si]
	h := c.h

	if c.saveBuf != nil {
		// O(S+V) saveBuf hub: every site jumps straight into ONE shared bCommon
		// with ZERO per-site ensureFrame calls and ZERO per-site slot spills.
		c.inChild = append(c.inChild, newChildVal)
		c.inState = append(c.inState, c.fb.AddConstInt(bEdge, h.i32TID, int64(site.StateID)))

		var dsLiveVal, dstackLiveVal ssa.ValueID
		var extraLive map[int]ssa.ValueID
		if c.deferStateSlot >= 0 || c.dstackSlot >= 0 || len(c.extraPhiSlots) > 0 {
			for _, origV := range site.LiveAcross {
				if origV == c.deferStateOrigVal && c.deferStateSlot >= 0 {
					v, err := lookupVal(origV)
					if err != nil {
						return err
					}
					dsLiveVal = v
				} else if origV == c.plan.dstackAnchorVal && c.dstackSlot >= 0 {
					v, err := lookupVal(origV)
					if err != nil {
						return err
					}
					dstackLiveVal = v
				} else if len(c.extraPhiSlots) > 0 {
					slotIdx := c.plan.valToSlot[origV]
					if c.plan.slotCast[slotIdx] == slotCastHeapBox {
						v, err := lookupVal(origV)
						if err != nil {
							return err
						}
						if extraLive == nil {
							extraLive = make(map[int]ssa.ValueID, len(c.extraPhiSlots))
						}
						extraLive[slotIdx] = v
					}
				}
			}
		}
		if c.deferStateSlot >= 0 {
			if dsLiveVal != ssa.NoValue {
				c.inDeferState = append(c.inDeferState, dsLiveVal)
				c.deferStateAnyLive = true
			} else {
				c.inDeferState = append(c.inDeferState, c.fb.AddConstNil(bEdge, c.deferStatePtrTID))
				c.deferStateAllLive = false
			}
		}
		if c.dstackSlot >= 0 {
			if dstackLiveVal != ssa.NoValue {
				c.inDStack = append(c.inDStack, dstackLiveVal)
			} else {
				c.inDStack = append(c.inDStack, emitTypedZero(h.pkg, c.fb, bEdge, c.dstackPtrTID))
			}
		}
		for _, slotIdx := range c.extraPhiSlots {
			// Over-aligned values sharing a slotCastHeapBox slot may have
			// distinct GoIR types across sites; box on the cold edge so bCommon
			// merges uniform unsafe.Pointer (slotTIDs[slotIdx]) Phis.
			if v, ok := extraLive[slotIdx]; ok {
				var rawBox ssa.ValueID
				rawBox, curMem = emitHeapBoxValue(h, c.fb, bEdge, curMem, c.slotTIDs[slotIdx], v)
				c.extraPhiVals[slotIdx] = append(c.extraPhiVals[slotIdx], rawBox)
			} else {
				c.extraPhiVals[slotIdx] = append(c.extraPhiVals[slotIdx], c.fb.AddConstNil(bEdge, c.slotTIDs[slotIdx]))
			}
		}
		c.inMem = append(c.inMem, curMem)
		if len(c.clearablePtrSlots) > 0 {
			nWords := len(c.inDeadPtrMasks)
			masks := make([]uint64, nWords)
			for _, d := range site.DeadPtrSlot {
				if bit, ok := c.clearableSlotBit[int(d)]; ok {
					masks[bit>>6] |= uint64(1) << uint(bit&63)
				}
			}
			for w := range nWords {
				c.inDeadPtrMasks[w] = append(c.inDeadPtrMasks[w], c.fb.AddConstInt(bEdge, c.u64TID, int64(masks[w])))
			}
		}
		c.fb.SetBlock(bEdge, goir.Plain(c.bCommon))
		return nil
	}

	// Single-site direct mode (len(fl.Sites) == 1): 1 frame alloc/ensure + spills.
	var dsLiveVal ssa.ValueID
	if c.deferStateSlot >= 0 {
		for _, origV := range site.LiveAcross {
			if origV == c.deferStateOrigVal {
				v, err := lookupVal(origV)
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
	singleAcyclic := len(fl.Sites) == 1 && !fl.HasLoopSuspend()
	useEnsureHelper := !singleAcyclic && (!c.deferStateIsStack || c.plan.deferStateInline)
	if singleAcyclic {
		bSpill = bEdge
		allocRes, mAlloc := c.fb.Block(bEdge).AddMemOp(goir.OpCoroAllocFrame, curMem, fl.Size, 0, 0, []goir.TypeID{c.framePtrTID})
		fPtr = allocRes[0].ID()
		mSpill = mAlloc.ID()
		if dsLiveVal != ssa.NoValue && c.deferStateIsStack {
			_, mSpill = emitDeferStatePromote(c.fb, bEdge, mSpill, fPtr, dsLiveVal, c.deferStateTID, c.deferStatePtrTID, c.deferStateSlot, c.slotTIDs, c.plan, h, true)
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
		if dsLiveVal != ssa.NoValue && c.deferStateIsStack {
			_, mAfterAlloc = emitDeferStatePromote(c.fb, bAlloc, mAfterAlloc, newFrame, dsLiveVal, c.deferStateTID, c.deferStatePtrTID, c.deferStateSlot, c.slotTIDs, c.plan, h, true)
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
		lookupVal,
	)
	if err != nil {
		return err
	}

	c.inMem = append(c.inMem, mSpill)
	c.inFrame = append(c.inFrame, fPtr)
	c.inChild = append(c.inChild, newChildVal)
	c.inState = append(c.inState, c.fb.AddConstInt(bSpill, h.i32TID, int64(site.StateID)))
	c.fb.SetBlock(bSpill, goir.Plain(c.bCommon))
	return nil
}

func (c *singleBodySaveCollector) finalize(e *resumeEmitter) error {
	if len(c.inMem) == 0 {
		c.fb.SetBlock(c.bCommon, goir.Unreachable())
		return nil
	}
	h := c.h
	fl := c.plan.layout
	blk := c.bCommon

	m := phiOrSingle(c.fb, blk, h.memTID, c.inMem)
	childVal := phiOrSingle(c.fb, blk, h.uptrTID, c.inChild)
	stateVal := phiOrSingle(c.fb, blk, h.i32TID, c.inState)

	var framePtr ssa.ValueID
	var inlineDeferSt ssa.ValueID
	curBlk := blk

	if c.fullMerge || c.saveBuf != nil {
		var deferStVal ssa.ValueID
		if c.deferStateSlot >= 0 && c.deferStateAnyLive {
			deferStVal = phiOrSingle(c.fb, blk, c.deferStatePtrTID, c.inDeferState)
		}
		var dstackVal ssa.ValueID
		if c.saveBuf != nil && c.dstackSlot >= 0 {
			dstackVal = phiOrSingle(c.fb, blk, c.dstackPtrTID, c.inDStack)
		}
		var slotVals []ssa.ValueID
		if c.fullMerge {
			nSlots := len(fl.Slots)
			slotVals = make([]ssa.ValueID, nSlots)
			for slotIdx := range nSlots {
				if slotIdx == c.deferStateSlot {
					continue
				}
				slotVals[slotIdx] = phiOrSingle(c.fb, blk, c.slotTIDs[slotIdx], c.slotInVals[slotIdx])
			}
		}
		var extraVals map[int]ssa.ValueID
		if c.saveBuf != nil && len(c.extraPhiSlots) > 0 {
			extraVals = make(map[int]ssa.ValueID, len(c.extraPhiSlots))
			for _, slotIdx := range c.extraPhiSlots {
				extraVals[slotIdx] = phiOrSingle(c.fb, blk, c.slotTIDs[slotIdx], c.extraPhiVals[slotIdx])
			}
		}
		var deadPtrMasks []ssa.ValueID
		if c.saveBuf != nil && len(c.inDeadPtrMasks) > 0 {
			deadPtrMasks = make([]ssa.ValueID, len(c.inDeadPtrMasks))
			for w := range c.inDeadPtrMasks {
				deadPtrMasks[w] = phiOrSingle(c.fb, blk, c.u64TID, c.inDeadPtrMasks[w])
			}
		}

		// Obtain reused-or-allocated frame ONCE in bCommon:
		//   - Use 1 __llgo.coro.ensureFrame call when no out-of-line stack
		//     deferState promotion is needed (inline deferState is copied in bInitPub);
		//   - Otherwise emit 1 inline if inFrameRaw == nil { OpCoroAllocFrame + promote }.
		if !c.deferStateIsStack || c.plan.deferStateInline {
			szConst := c.fb.AddConstInt(blk, h.uintptrTID, fl.Size)
			fRawRes, mEnsure := c.fb.Block(blk).AddCall(m, c.symEnsureFrame, []goir.TypeID{h.uptrTID}, c.inFrameRaw, szConst)
			framePtr = c.fb.Block(blk).AddOp(goir.OpConvert, c.framePtrTID, ssa.NoValue, 0, 0, c.framePtrTID, fRawRes[0].ID()).ID()
			m = mEnsure.ID()
			if c.deferStateSlot >= 0 && c.deferStateAnyLive && c.deferStateIsStack && c.plan.deferStateInline {
				inlineDeferSt = deferStVal
			}
		} else {
			nilF := c.fb.AddConstNil(blk, h.uptrTID)
			needAlloc := c.fb.Block(blk).AddOp(goir.OpCmpEQ, h.boolTID, ssa.NoValue, 0, 0, 0, c.inFrameRaw, nilF).ID()
			reusePtr := c.fb.Block(blk).AddOp(goir.OpConvert, c.framePtrTID, ssa.NoValue, 0, 0, c.framePtrTID, c.inFrameRaw).ID()
			bAlloc := c.fb.AddBlock()
			bStore := c.fb.AddBlock()
			c.fb.SetBlock(blk, goir.If(needAlloc, bAlloc, bStore))

			allocRes, mAlloc := c.fb.Block(bAlloc).AddMemOp(goir.OpCoroAllocFrame, m, fl.Size, 0, 0, []goir.TypeID{c.framePtrTID})
			newFrame := allocRes[0].ID()
			mAllocEnd := mAlloc.ID()
			if c.deferStateSlot >= 0 && c.deferStateAnyLive && c.deferStateIsStack {
				bAlloc, mAllocEnd = emitCondDeferStatePromote(c.fb, bAlloc, mAllocEnd, newFrame, deferStVal, c.deferStateAllLive, c.deferStateTID, c.deferStatePtrTID, c.deferStateSlot, c.slotTIDs, c.plan, h)
			}
			c.fb.SetBlock(bAlloc, goir.Plain(bStore))

			m = c.fb.AddPhi(bStore, h.memTID, m, mAllocEnd)
			framePtr = c.fb.AddPhi(bStore, c.framePtrTID, reusePtr, newFrame)
			curBlk = bStore
		}

		// Store heap-allocated dynamic deferState pointer (if any).
		if c.deferStateSlot >= 0 && c.deferStateAnyLive && !c.deferStateIsStack {
			m = emitStoreSlot(h, c.fb, curBlk, m, framePtr, c.deferStateSlot, c.slotTIDs[c.deferStateSlot], deferStVal, c.plan.slotCast[c.deferStateSlot])
		}
		if c.saveBuf != nil {
			if c.dstackSlot >= 0 {
				m = emitStoreSlot(h, c.fb, curBlk, m, framePtr, c.dstackSlot, c.slotTIDs[c.dstackSlot], dstackVal, c.plan.slotCast[c.dstackSlot])
			}
			for _, slotIdx := range c.extraPhiSlots {
				m = emitStoreSlot(h, c.fb, curBlk, m, framePtr, slotIdx, c.slotTIDs[slotIdx], extraVals[slotIdx], slotCastNone)
			}
			m = c.saveBuf.emitSaveToFrame(c.fb, curBlk, m, framePtr)
			if len(c.clearablePtrSlots) > 0 {
				zero64 := c.fb.AddConstInt(curBlk, c.u64TID, 0)
				for k, slotIdx := range c.clearablePtrSlots {
					bitConst := c.fb.AddConstInt(curBlk, c.u64TID, int64(uint64(1)<<uint(k&63)))
					masked := c.fb.Block(curBlk).AddOp(goir.OpAnd, c.u64TID, ssa.NoValue, 0, 0, 0, deadPtrMasks[k>>6], bitConst).ID()
					isDead := c.fb.Block(curBlk).AddOp(goir.OpCmpNE, h.boolTID, ssa.NoValue, 0, 0, 0, masked, zero64).ID()
					bZero := c.fb.AddBlock()
					bNext := c.fb.AddBlock()
					c.fb.SetBlock(curBlk, goir.If(isDead, bZero, bNext))
					mZ := emitZeroSlot(h, c.fb, bZero, m, framePtr, slotIdx, c.slotTIDs[slotIdx])
					c.fb.SetBlock(bZero, goir.Plain(bNext))
					m = c.fb.AddPhi(bNext, h.memTID, m, mZ)
					curBlk = bNext
					zero64 = c.fb.AddConstInt(curBlk, c.u64TID, 0)
				}
			}
		} else {
			for slotIdx := range len(fl.Slots) {
				if slotIdx == c.deferStateSlot {
					continue
				}
				m = emitStoreSlot(h, c.fb, curBlk, m, framePtr, slotIdx, c.slotTIDs[slotIdx], slotVals[slotIdx], slotCastNone)
			}
		}
	} else {
		framePtr = phiOrSingle(c.fb, blk, c.framePtrTID, c.inFrame)
		if c.deferStateSlot >= 0 && c.deferStateIsStack && c.plan.deferStateInline && c.deferStateAnyLive {
			inlineDeferSt = phiOrSingle(c.fb, blk, c.deferStatePtrTID, c.inDeferState)
		}
	}

	// Shared header + publish/clear epilogue:
	//  1. Link frame.Child = childVal FIRST (zero GC root gap!).
	//  2. Store frame.State = stateVal.
	//  3. If initial suspend (inFrameRaw == nil): copy inline deferState,
	//     store Resume + Flags, and publish tls.suspFrame = frame; else
	//     clear tls.suspFrame = nil.
	cb := c.fb.Block(curBlk)
	childField := cb.AddOp(goir.OpFieldAddr, h.ptrTo(h.uptrTID), ssa.NoValue, 0, 0, 0, framePtr).ID()
	_, mChild := cb.AddMemOp(goir.OpStore, m, 0, 0, 0, nil, childField, childVal)
	stateField := cb.AddOp(goir.OpFieldAddr, h.ptrTo(h.i32TID), ssa.NoValue, 2, 0, 0, framePtr).ID()
	_, mState := cb.AddMemOp(goir.OpStore, mChild.ID(), 0, 0, 0, nil, stateField, stateVal)
	m = mState.ID()

	if len(fl.Sites) == 1 && !fl.HasLoopSuspend() {
		m = emitFrameHeaderResumeAndFlags(c.fb, curBlk, m, framePtr, ssa.NoValue, 0, false, c.symResume, c.fn, c.plan, h)
		emitPublishAndSuspend(c.fb, curBlk, m, framePtr, c.suspSlot, 0, c.fn.Sig(), h)
		return nil
	}

	nilChk := c.fb.AddConstNil(curBlk, h.uptrTID)
	isInitSusp := cb.AddOp(goir.OpCmpEQ, h.boolTID, ssa.NoValue, 0, 0, 0, c.inFrameRaw, nilChk).ID()
	bInitPub := c.fb.AddBlock()
	bResuspClr := c.fb.AddBlock()
	bRet := c.fb.AddBlock()
	c.fb.SetBlock(curBlk, goir.If(isInitSusp, bInitPub, bResuspClr))

	nilPub := c.fb.AddConstNil(bResuspClr, h.uptrTID)
	_, mClr := c.fb.Block(bResuspClr).AddMemOp(goir.OpStore, m, 0, 0, 0, nil, c.suspSlot, nilPub)
	c.fb.SetBlock(bResuspClr, goir.Plain(bRet))

	mInit := m
	if inlineDeferSt != ssa.NoValue {
		bInitPub, mInit = emitCondDeferStatePromote(c.fb, bInitPub, mInit, framePtr, inlineDeferSt, c.deferStateAllLive, c.deferStateTID, c.deferStatePtrTID, c.deferStateSlot, c.slotTIDs, c.plan, h)
	}
	mInit = emitFrameHeaderResumeAndFlags(c.fb, bInitPub, mInit, framePtr, ssa.NoValue, 0, false, c.symResume, c.fn, c.plan, h)
	bi := c.fb.Block(bInitPub)
	frameRawInit := bi.AddOp(goir.OpConvert, h.uptrTID, ssa.NoValue, 0, 0, h.uptrTID, framePtr).ID()
	_, mPub := bi.AddMemOp(goir.OpStore, mInit, 0, 0, 0, nil, c.suspSlot, frameRawInit)
	c.fb.SetBlock(bInitPub, goir.Plain(bRet))

	mRet := c.fb.AddPhi(bRet, h.memTID, mClr.ID(), mPub.ID())
	frameRawRet := c.fb.Block(bRet).AddOp(goir.OpConvert, h.uptrTID, ssa.NoValue, 0, 0, h.uptrTID, framePtr).ID()
	_, _ = c.fb.Block(bRet).AddMemOp(goir.OpCoroSuspend, mRet, 0, 0, 0, nil, frameRawRet)
	emitUndefRet(c.fb, bRet, c.fn.Sig())
	return nil
}
