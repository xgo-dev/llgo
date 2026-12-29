package coro

import (
	"fmt"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func (e *resumeEmitter) emitChildDone(n *resumeNode) error {
	nid := n.id
	blk := n.fbBlock
	b := e.fb.Block(blk)
	si := n.siteIdx
	s := &e.plan.sites[si]
	site := &e.plan.layout.Sites[si]
	h := e.h
	m := e.absGoIR[e.ssa.memOut[e.g.dispatchID]]

	// 1. Read retSlot (its sole valid read window, iff non-nil).
	if s.resultsUsed && e.siteRetSlotPtr[si] != ssa.NoValue {
		slotPtr := e.siteRetSlotPtr[si]
		if e.siteRetSlotAllocType[si] != e.siteRetSlotType[si] {
			rawPtr := b.AddOp(goir.OpConvert, h.uptrTID, ssa.NoValue, 0, 0, h.uptrTID, slotPtr).ID()
			slotPtr = b.AddOp(goir.OpConvert, h.ptrTo(e.siteRetSlotType[si]), ssa.NoValue, 0, 0, h.ptrTo(e.siteRetSlotType[si]), rawPtr).ID()
		}
		if len(s.resultTypes) == 1 {
			if proj := s.resultProjs[0]; proj != ssa.NoValue && e.ssa.isValDemanded(nid, proj) {
				rRes, mRead := b.AddMemOp(goir.OpLoad, m, 0, 0, 0, []goir.TypeID{s.resultTypes[0]}, slotPtr)
				m = mRead.ID()
				e.bindLocal(nid, proj, rRes[0].ID())
			}
		} else {
			for ri, rTID := range s.resultTypes {
				proj := s.resultProjs[ri]
				if proj == ssa.NoValue || !e.ssa.isValDemanded(nid, proj) {
					continue
				}
				rfPtr := b.AddOp(goir.OpFieldAddr, h.ptrTo(rTID), ssa.NoValue, int64(ri), 0, 0, slotPtr)
				rRes, mRead := b.AddMemOp(goir.OpLoad, m, 0, 0, 0, []goir.TypeID{rTID}, rfPtr.ID())
				m = mRead.ID()
				e.bindLocal(nid, proj, rRes[0].ID())
			}
		}
		// Large-aggregate retSlots (>64B) are registered in ShadowFrame.Ranges
		// during LIR lowering; zero pointer-bearing large retSlots right after
		// reading so stale pointers are never retained across post-suspend calls.
		// Small retSlots are excluded as transient by collectTransientResumeRetSlots.
		if slotTID := e.siteRetSlotType[si]; slotTID != 0 {
			if st := e.work.Type(slotTID); st.Valid() && st.HasPointers() && st.Size() > 64 {
				_, mClr := b.AddMemOp(goir.OpMemZero, m, st.Size(), 0, 0, nil, e.siteRetSlotPtr[si])
				m = mClr.ID()
			}
		}
	}

	// 4. Reload ONLY demanded values live across this suspend site from frame,
	//    and immediately clear non-result pointer-bearing spill slots when a GC
	//    safepoint is reachable before returning CoroDone so dead heap objects
	//    are never pinned in an active coroutine frame across post-resume calls.
	//    When no safepoint/call/panic/resuspend is reachable before CoroDone,
	//    the parent immediately unlinks and frees this frame upon return, so
	//    clearing pointer slots here is provably dead.
	needClearPtrs := e.nodeReachesSafepoint[nid]
	var clearPtrCount int
	for _, origV := range site.LiveAcross {
		slotIdx := e.plan.valToSlot[origV]
		if e.ssa.isValDemanded(nid, origV) {
			if e.plan.deferStateInline && origV == e.plan.deferStateVal {
				stPtrTID := e.fn.Value(origV).TypeID()
				stAddr := b.AddOp(goir.OpFieldAddr, stPtrTID, ssa.NoValue, int64(4+slotIdx), 0, 0, e.framePtr).ID()
				e.bindLocal(nid, origV, stAddr)
			} else {
				loaded, mLoad := emitLoadSlot(h, e.fb, blk, m, e.framePtr, slotIdx, e.slotTIDs[slotIdx], e.fn.Value(origV).TypeID(), e.plan.slotCast[slotIdx])
				m = mLoad
				e.bindLocal(nid, origV, loaded)
			}
		}
		if needClearPtrs && slotIdx >= 0 && slotIdx < len(e.plan.layout.Slots) &&
			e.plan.layout.Slots[slotIdx].hasPtr && !e.plan.isPreservedPtrSlot(slotIdx) {
			clearPtrCount++
		}
	}
	if clearPtrCount > 0 {
		// In single-body mode (zero frame-resident slots), all clearable pointer
		// slots form one contiguous byte span right after preserved slots; clear
		// wide frames with a single OpMemZero instead of N per-slot zero stores.
		usedBulk := false
		if e.singleBody && clearPtrCount >= 4 {
			fl := e.plan.layout
			firstClear, lastClear := -1, -1
			for si, sl := range fl.Slots {
				if !sl.hasPtr {
					break
				}
				if e.plan.isPreservedPtrSlot(si) {
					continue
				}
				if firstClear < 0 {
					firstClear = si
				}
				lastClear = si
			}
			if firstClear >= 0 && lastClear >= firstClear {
				span := fl.Slots[lastClear].Offset + fl.Slots[lastClear].Size - fl.Slots[firstClear].Offset
				if span > 0 {
					dst := b.AddOp(goir.OpFieldAddr, h.ptrTo(e.slotTIDs[firstClear]), ssa.NoValue, int64(4+firstClear), 0, 0, e.framePtr).ID()
					_, mZero := b.AddMemOp(goir.OpMemZero, m, span, 0, 0, nil, dst)
					m = mZero.ID()
					usedBulk = true
				}
			}
		}
		if !usedBulk {
			for _, origV := range site.LiveAcross {
				slotIdx := e.plan.valToSlot[origV]
				if slotIdx >= 0 && slotIdx < len(e.plan.layout.Slots) &&
					e.plan.layout.Slots[slotIdx].hasPtr && !e.plan.isPreservedPtrSlot(slotIdx) {
					m = emitZeroSlot(h, e.fb, blk, m, e.framePtr, slotIdx, e.slotTIDs[slotIdx])
				}
			}
		}
	}

	// 5. Rematerialize ONLY demanded conditionally-pruned pure offsets/projections in topological order.
	for _, rv := range s.rematValues {
		if !e.ssa.isValDemanded(nid, rv) {
			continue
		}
		newID, mNext, err := cloneInstruction(e.work, e.fb, blk, e.fn.Value(rv), m, false, func(old ssa.ValueID) (ssa.ValueID, error) {
			return e.lookupAt(nid, nil, old)
		})
		if err != nil {
			return err
		}
		m = mNext
		e.bindLocal(nid, rv, newID)
	}

	e.absGoIR[e.ssa.memOut[nid]] = m
	e.nodeVisited[nid] = true

	tgt := n.succs[0]
	spec, err := e.wireEdge(goir.Plain(e.g.nodes[tgt.to].fbBlock), 0, nid, tgt)
	if err != nil {
		return err
	}
	e.fb.SetBlock(blk, spec)
	return nil
}

func (e *resumeEmitter) emitResumeSegment(n *resumeNode) error {
	nid := n.id
	blk := n.fbBlock
	b := e.fb.Block(blk)
	ob := e.fn.Block(n.origB)
	h := e.h
	wp := e.nodeWiredPreds[nid]

	var curMem ssa.ValueID
	if mPhi := e.ssa.memPhi[nid]; mPhi != nil {
		memArgs := make([]ssa.ValueID, len(wp))
		for i, pe := range wp {
			mv, err := e.goirValForAbs(mPhi.args[pe.slot])
			if err != nil {
				return err
			}
			memArgs[i] = mv
		}
		newMPhi := e.fb.AddPhi(blk, h.memTID, memArgs...)
		e.absGoIR[mPhi.id] = newMPhi
		curMem = newMPhi
	} else {
		var err error
		curMem, err = e.goirValForAbs(e.ssa.memIn[nid])
		if err != nil {
			return err
		}
	}

	// Emit ONLY surviving non-trivial data Phis planned by planResumeSSA.
	for _, phi := range e.ssa.activePhis[nid] {
		args := make([]ssa.ValueID, len(wp))
		for i, pe := range wp {
			v, err := e.goirValForAbs(phi.args[pe.slot])
			if err != nil {
				return err
			}
			args[i] = v
		}
		newPhi := e.fb.AddPhi(blk, e.fn.Value(phi.origVal).TypeID(), args...)
		e.absGoIR[phi.id] = newPhi
	}

	// Emit segment instructions (promoting unsafe OpAlloc -> OpHeapAlloc).
	var segTuples map[ssa.ValueID]ssa.ValueID
	type pendingResStore struct {
		cellSlot ssa.ValueID
		val      ssa.ValueID
	}
	var pendingRes map[ssa.ValueID]pendingResStore
	for pos := n.startPos; pos <= n.endPos && pos < ob.NumValues(); pos++ {
		vid := ob.ValueID(pos)
		v := e.fn.Value(vid)
		if v.Op() == goir.OpInitMem || v.Op() == goir.OpParam || v.Op() == goir.OpPhi {
			continue
		}
		newID, nextMem, err := cloneInstruction(e.work, e.fb, blk, v, curMem, e.plan.promotedAllocs[vid], func(old ssa.ValueID) (ssa.ValueID, error) {
			return e.lookupAt(nid, segTuples, old)
		})
		if err != nil {
			return err
		}
		if v.Type().IsTuple() {
			if segTuples == nil {
				segTuples = make(map[ssa.ValueID]ssa.ValueID)
			}
			segTuples[vid] = newID
		} else {
			e.bindLocal(nid, vid, newID)
			if cellSlot, ok := e.namedResCellSlots[vid]; ok && nid == e.g.entrySegID {
				if v.Op() == goir.OpSelectN && v.NumArgs() > 0 && v.Arg(0).Type().IsTuple() {
					if pendingRes == nil {
						pendingRes = make(map[ssa.ValueID]pendingResStore)
					}
					pendingRes[v.ArgID(0)] = pendingResStore{cellSlot: cellSlot, val: newID}
				} else {
					_, mSt := b.AddMemOp(goir.OpStore, nextMem, 0, 0, 0, nil, cellSlot, newID)
					nextMem = mSt.ID()
				}
			}
			if pendingRes != nil && v.IsMemory() && v.Op() == goir.OpSelectN && v.NumArgs() > 0 {
				if ps, ok := pendingRes[v.ArgID(0)]; ok {
					delete(pendingRes, v.ArgID(0))
					_, mSt := b.AddMemOp(goir.OpStore, nextMem, 0, 0, 0, nil, ps.cellSlot, ps.val)
					nextMem = mSt.ID()
				}
			}
		}
		curMem = nextMem
	}

	// Terminate rnSeg:
	if n.endSiteIdx >= 0 {
		newChildRes, mLoad := b.AddMemOp(goir.OpLoad, curMem, 0, 0, 0, []goir.TypeID{h.uptrTID}, e.suspSlot)
		curMem = mLoad.ID()
		newChildVal := newChildRes[0].ID()
		nilUptr := e.fb.AddConstNil(blk, h.uptrTID)
		isSuspVal := b.AddOp(goir.OpCmpNE, h.boolTID, ssa.NoValue, 0, 0, 0, newChildVal, nilUptr)
		isSuspVal.AddFlags(goir.FlagUnlikely)
		isSusp := isSuspVal.ID()

		bResusp := e.fb.AddBlock()
		contEdge := n.succs[0]

		e.absGoIR[e.ssa.memOut[nid]] = curMem
		e.nodeVisited[nid] = true

		spec, err := e.wireEdge(goir.If(isSusp, bResusp, e.g.nodes[contEdge.to].fbBlock), 1, nid, contEdge)
		if err != nil {
			return err
		}
		e.fb.SetBlock(blk, spec)
		return e.emitResumeResuspend(bResusp, curMem, newChildVal, n.endSiteIdx, nid, segTuples)
	}

	if mo := e.ssa.memOut[nid]; mo != 0 {
		e.absGoIR[mo] = curMem
	}
	e.nodeVisited[nid] = true

	switch ob.Kind() {
	case goir.BlockRet:
		return e.emitResumeReturn(blk, curMem, ob, nid, segTuples)
	case goir.BlockExit:
		payload, err := e.lookupAt(nid, segTuples, ob.Control(0))
		if err != nil {
			return err
		}
		e.fb.SetBlock(blk, goir.Exit(payload))
		e.fb.SetBlockLoc(blk, ob.TermLoc(), ob.TermInlSite())
		return nil
	case goir.BlockUnreachable:
		e.fb.SetBlock(blk, goir.Unreachable())
		return nil
	default:
		var spec goir.BlockSpec
		switch ob.Kind() {
		case goir.BlockPlain:
			spec = goir.Plain(e.g.nodes[n.succs[0].to].fbBlock)
		case goir.BlockIf:
			cond, err := e.lookupAt(nid, segTuples, ob.Control(0))
			if err != nil {
				return err
			}
			spec = goir.If(cond, e.g.nodes[n.succs[0].to].fbBlock, e.g.nodes[n.succs[1].to].fbBlock)
		case goir.BlockSwitch:
			tag, err := e.lookupAt(nid, segTuples, ob.Control(0))
			if err != nil {
				return err
			}
			cases := make([]goir.SwitchCase, ob.NumSwitchCases())
			for ci := range cases {
				cases[ci] = goir.SwitchCase{
					Value:  ob.SwitchCase(ci),
					Target: e.g.nodes[n.succs[1+ci].to].fbBlock,
				}
			}
			spec = goir.Switch(tag, e.g.nodes[n.succs[0].to].fbBlock, cases...)
		default:
			return fmt.Errorf("coro: unsupported block kind %s in %s$resume", ob.Kind(), e.fn.Sym())
		}
		var err error
		for edgeIdx, edge := range n.succs {
			if spec, err = e.wireEdge(spec, edgeIdx, nid, edge); err != nil {
				return err
			}
		}
		e.fb.SetBlock(blk, spec)
		e.fb.SetBlockLoc(blk, ob.TermLoc(), ob.TermInlSite())
		return nil
	}
}

// emitResumeResuspend handles a subsequent suspend site inside pkg.F$resume:
//  1. Stores frame.Child = newChild FIRST (frame is already rooted via g.rootFrame).
//  2. Clears tls.suspFrame = nil SECOND (zero GC root gap, preserving tls.suspFrame==nil on return).
//  3. Conditionally stores frame.State = site.StateID when frame.State is not
//     already guaranteed to hold site.StateID along every incoming path from b0.
//  4. Spills ONLY site.LiveAcross values directly into frame.
//  5. Zeroes all site.DeadPtrSlot pointer slots.
//  6. Emits OpCoroSuspend and returns CoroSuspended (1) without writing *retOut or freeing frame.
func (e *resumeEmitter) emitResumeResuspend(bResusp ssa.BlockID, curMem, newChildVal ssa.ValueID, si, nid int, segTuples map[ssa.ValueID]ssa.ValueID) error {
	if e.sbSave != nil {
		return e.sbSave.addEdge(e, bResusp, curMem, newChildVal, si, nid, segTuples)
	}
	if e.sharedResusp != nil {
		return e.sharedResusp.addEdge(e, bResusp, curMem, newChildVal, si, nid, segTuples)
	}
	b := e.fb.Block(bResusp)
	site := &e.plan.layout.Sites[si]
	h := e.h
	m := curMem

	// 1. Link frame.Child = newChild FIRST.
	_, mChild := b.AddMemOp(goir.OpStore, m, 0, 0, 0, nil, e.childField, newChildVal)
	m = mChild.ID()

	// 2. Clear tls.suspFrame = nil SECOND.
	nilUptr := e.fb.AddConstNil(bResusp, h.uptrTID)
	_, mClear := b.AddMemOp(goir.OpStore, m, 0, 0, 0, nil, e.suspSlot, nilUptr)
	m = mClear.ID()

	// 3. Store updated frame.State = site.StateID unless frame.State is already
	//    proven equal to site.StateID along every incoming path from b0.
	if !e.ssa.alreadyAtState(nid, site.StateID) {
		stateConst := e.fb.AddConstInt(bResusp, h.i32TID, int64(site.StateID))
		_, mState := b.AddMemOp(goir.OpStore, m, 0, 0, 0, nil, e.stateField, stateConst)
		m = mState.ID()
	}

	// 4 & 5. Spill only newly-computed/modified live values and zero only
	// potentially non-nil dead pointer slots before re-suspending.
	var err error
	m, err = emitSpillAndZeroDead(
		h, e.fb, bResusp, m, e.framePtr, site, e.plan, e.slotTIDs,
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

	// 6. Emit OpCoroSuspend marker and return 1 (CoroSuspended).
	frameRaw := b.AddOp(goir.OpConvert, h.uptrTID, ssa.NoValue, 0, 0, h.uptrTID, e.framePtr).ID()
	_, _ = b.AddMemOp(goir.OpCoroSuspend, m, int64(site.StateID), 0, 0, nil, frameRaw)

	cSusp := e.fb.AddConstInt(bResusp, h.i32TID, int64(CoroSuspended))
	e.fb.SetBlock(bResusp, goir.Ret(cSusp))
	return nil
}

// emitResumeReturn lowers an original BlockRet inside pkg.F$resume:
//   - For void functions: returns CoroDone (0) immediately without self-free.
//   - For non-void functions: checks retOut != nil, stores final Go result(s)
//     into *retOut ONLY when retOut != nil, and returns CoroDone (0) without
//     self-freeing frame (Holder-Unlinks-Before-Free contract).
func (e *resumeEmitter) emitResumeReturn(blk ssa.BlockID, curMem ssa.ValueID, ob goir.Block, nid int, segTuples map[ssa.ValueID]ssa.ValueID) error {
	sig := e.fn.Sig()
	nRes := sig.NumResults()
	if e.singleBody {
		var rets []ssa.ValueID
		if nRes > 0 {
			rets = make([]ssa.ValueID, nRes)
			for i := range nRes {
				v, err := e.lookupAt(nid, segTuples, ob.Control(i))
				if err != nil {
					return err
				}
				rets[i] = v
			}
		}
		e.fb.SetBlock(blk, goir.Ret(rets...))
		e.fb.SetBlockLoc(blk, ob.TermLoc(), ob.TermInlSite())
		return nil
	}
	h := e.h
	if nRes == 0 {
		cDone := e.fb.AddConstInt(blk, h.i32TID, int64(CoroDone))
		e.fb.SetBlock(blk, goir.Ret(cDone))
		e.fb.SetBlockLoc(blk, ob.TermLoc(), ob.TermInlSite())
		return nil
	}

	rets := make([]ssa.ValueID, nRes)
	for i := range nRes {
		v, err := e.lookupAt(nid, segTuples, ob.Control(i))
		if err != nil {
			return err
		}
		rets[i] = v
	}

	if e.retMergeBlk == ssa.NoBlock {
		e.retMergeBlk = e.fb.AddBlock()
		e.retMergeInVals = make([][]ssa.ValueID, nRes)
		e.retMergeLoc = ob.TermLoc()
		e.retMergeInlSite = ob.TermInlSite()
	}
	e.retMergeInMem = append(e.retMergeInMem, curMem)
	for i := range nRes {
		e.retMergeInVals[i] = append(e.retMergeInVals[i], rets[i])
	}
	e.fb.SetBlock(blk, goir.Plain(e.retMergeBlk))
	e.fb.SetBlockLoc(blk, ob.TermLoc(), ob.TermInlSite())
	return nil
}

// emitStoreRetOutAndDone checks pRetOut != nil, stores non-void Go return
// values into *pRetOut when non-nil, and returns CoroDone (0) in the join block.
func emitStoreRetOutAndDone(
	fb *goir.FuncBuilder,
	blk ssa.BlockID,
	curMem, pRetOut ssa.ValueID,
	sig goir.Type,
	rets []ssa.ValueID,
	h *coroHelpers,
) ssa.BlockID {
	nilPtr := fb.AddConstNil(blk, h.uptrTID)
	hasRetOut := fb.Block(blk).AddOp(goir.OpCmpNE, h.boolTID, ssa.NoValue, 0, 0, 0, pRetOut, nilPtr).ID()

	bStore := fb.AddBlock()
	bDone := fb.AddBlock()
	fb.SetBlock(blk, goir.If(hasRetOut, bStore, bDone))

	bs := fb.Block(bStore)
	mStore := curMem
	if len(rets) == 1 {
		rPtrTID := h.ptrTo(sig.ResultID(0))
		typedOut := bs.AddOp(goir.OpConvert, rPtrTID, ssa.NoValue, 0, 0, rPtrTID, pRetOut)
		_, mNext := bs.AddMemOp(goir.OpStore, mStore, 0, 0, 0, nil, typedOut.ID(), rets[0])
		mStore = mNext.ID()
	} else {
		resTypes := make([]goir.TypeID, len(rets))
		for i := range rets {
			resTypes[i] = sig.ResultID(i)
		}
		stTID := h.multiRetStructType(resTypes)
		stPtrTID := h.ptrTo(stTID)
		typedOut := bs.AddOp(goir.OpConvert, stPtrTID, ssa.NoValue, 0, 0, stPtrTID, pRetOut)
		for i := range rets {
			fPtr := bs.AddOp(goir.OpFieldAddr, h.ptrTo(resTypes[i]), ssa.NoValue, int64(i), 0, 0, typedOut.ID())
			_, mNext := bs.AddMemOp(goir.OpStore, mStore, 0, 0, 0, nil, fPtr.ID(), rets[i])
			mStore = mNext.ID()
		}
	}
	fb.SetBlock(bStore, goir.Plain(bDone))
	// bDone performs no memory operations, so no dead memory OpPhi is emitted.
	fb.SetBlock(bDone, goir.Ret(fb.AddConstInt(bDone, h.i32TID, int64(CoroDone))))
	return bDone
}

// finalizeResumeReturn emits a single shared return epilogue block checking
// retOut != nil, writing *retOut, and returning CoroDone (0) across all
// post-suspend BlockRet sites in pkg.F$resume.
func (e *resumeEmitter) finalizeResumeReturn() {
	if e.retMergeBlk == ssa.NoBlock {
		return
	}
	sig := e.fn.Sig()
	nRes := sig.NumResults()
	h := e.h
	blk := e.retMergeBlk

	var curMem ssa.ValueID
	rets := make([]ssa.ValueID, nRes)
	if len(e.retMergeInMem) == 1 {
		curMem = e.retMergeInMem[0]
		for i := range nRes {
			rets[i] = e.retMergeInVals[i][0]
		}
	} else {
		curMem = e.fb.AddPhi(blk, h.memTID, e.retMergeInMem...)
		for i := range nRes {
			rets[i] = e.fb.AddPhi(blk, sig.ResultID(i), e.retMergeInVals[i]...)
		}
	}

	bDone := emitStoreRetOutAndDone(e.fb, blk, curMem, e.pRetOut, sig, rets, h)
	if len(e.retMergeInMem) == 1 {
		e.fb.SetBlockLoc(bDone, e.retMergeLoc, e.retMergeInlSite)
	}
}

type deferPushInfo struct {
	block      ssa.BlockID
	pos        int
	val        ssa.ValueID
	handleVal  ssa.ValueID // data handle produced by OpDeferPush, if any
	maySuspend bool
}

type funcSuspendScan struct {
	deferPushes       []deferPushInfo
	hasDeferRun       bool
	hasNonDStackAlloc bool
	uncondRemat       map[ssa.ValueID]bool
	sites             []siteInfo
	sitesByBlock      map[ssa.BlockID][]int
}

func scanFuncSuspendInfo(
	pkg *goir.Package,
	fn goir.Func,
	rpo []ssa.BlockID,
	facts *ipa.ProgramFacts,
) funcSuspendScan {
	return scanFuncSuspendInfoWithLocal(pkg, fn, rpo, facts, nil)
}

// scanFuncSuspendInfoWithLocal merges defer-push collection, suspend-site
// discovery, unconditional-remat classification, and native-stack OpAlloc
// detection into one RPO pass over reachable instructions (ignoring suspend
// sites inside statically-dead constant branches such as `if boring.Enabled`).
func scanFuncSuspendInfoWithLocal(
	pkg *goir.Package,
	fn goir.Func,
	rpo []ssa.BlockID,
	facts *ipa.ProgramFacts,
	localMaySusp map[string]bool,
) funcSuspendScan {
	pkgPath := ""
	if pkg != nil {
		pkgPath = pkg.PkgPath()
	}
	constLive := goir.ConstReachableBlocks(fn)
	type siteCand struct {
		block      ssa.BlockID
		pos        int
		vid        ssa.ValueID
		isDeferRun bool
	}

	var deferPushes []deferPushInfo
	var pushByHandle map[ssa.ValueID]deferPushInfo
	var uncondRemat map[ssa.ValueID]bool
	var cands []siteCand
	hasSuspDefer := false
	hasDeferRun := false
	hasNonDStackAlloc := false

	for _, bid := range rpo {
		b := fn.Block(bid)
		blkLive := int(bid) < len(constLive) && constLive[bid]
		for pos := range b.NumValues() {
			vid := b.ValueID(pos)
			v := fn.Value(vid)
			op := v.Op()

			if isUncondRematOp(op) {
				if uncondRemat == nil {
					uncondRemat = make(map[ssa.ValueID]bool)
				}
				uncondRemat[vid] = true
				continue
			}

			switch op {
			case goir.OpAlloc:
				if !v.UsesDStack() {
					hasNonDStackAlloc = true
				}
			case goir.OpDeferPush:
				if !blkLive {
					continue
				}
				sym := v.SymName()
				maySusp := true
				if sym != "" {
					maySusp = lookupLocalOrFactMaySuspend(pkg, facts, localMaySusp, sym)
				}
				if maySusp {
					hasSuspDefer = true
				}
				var handle ssa.ValueID
				if v.Type().IsTuple() {
					handle, _ = goir.FindAdjacentTupleProjs(b, pos, vid)
				} else if !v.IsMemory() {
					handle = vid
				}
				dp := deferPushInfo{
					block:      bid,
					pos:        pos,
					val:        vid,
					handleVal:  handle,
					maySuspend: maySusp,
				}
				deferPushes = append(deferPushes, dp)
				if handle != ssa.NoValue {
					if pushByHandle == nil {
						pushByHandle = make(map[ssa.ValueID]deferPushInfo)
					}
					pushByHandle[handle] = dp
				}
			case goir.OpDeferRun:
				if !blkLive {
					continue
				}
				hasDeferRun = true
				cands = append(cands, siteCand{block: bid, pos: pos, vid: vid, isDeferRun: true})
			default:
				if blkLive && isNonDeferSuspendOp(pkg, pkgPath, fn, v, facts, localMaySusp) {
					cands = append(cands, siteCand{block: bid, pos: pos, vid: vid})
				}
			}
		}
	}

	var sites []siteInfo
	var sitesByBlock map[ssa.BlockID][]int
	for _, c := range cands {
		v := fn.Value(c.vid)
		if c.isDeferRun {
			susp := hasSuspDefer
			if v.NumArgs() > 0 && pushByHandle != nil {
				if dp, ok := pushByHandle[v.ArgID(0)]; ok {
					susp = dp.maySuspend
				}
			}
			if !susp {
				continue
			}
		}

		b := fn.Block(c.block)
		splitEnd := c.pos
		var resProjs []ssa.ValueID
		var resTypes []goir.TypeID
		if v.Type().IsTuple() {
			nRes := v.Type().NumTupleElems() - 1
			resProjs = make([]ssa.ValueID, nRes)
			resTypes = make([]goir.TypeID, nRes)
			for ri := range nRes {
				resTypes[ri] = v.Type().TupleElemID(ri)
			}
			for j := c.pos + 1; j < b.NumValues(); j++ {
				pvid := b.ValueID(j)
				pv := fn.Value(pvid)
				if pv.Op() == goir.OpSelectN && pv.ArgID(0) == c.vid {
					idx := int(pv.AuxInt())
					if idx >= 0 && idx < nRes && !pv.IsMemory() {
						resProjs[idx] = pvid
					}
					splitEnd = j
				} else if pv.Op() != goir.OpSelectN {
					break
				}
			}
		} else if !v.IsMemory() {
			resProjs = []ssa.ValueID{c.vid}
			resTypes = []goir.TypeID{v.TypeID()}
		}

		if sitesByBlock == nil {
			sitesByBlock = make(map[ssa.BlockID][]int)
		}
		si := len(sites)
		sites = append(sites, siteInfo{
			block:       c.block,
			callVal:     c.vid,
			callPos:     c.pos,
			splitEndPos: splitEnd,
			resultProjs: resProjs,
			resultTypes: resTypes,
		})
		sitesByBlock[c.block] = append(sitesByBlock[c.block], si)
	}

	return funcSuspendScan{
		deferPushes:       deferPushes,
		hasDeferRun:       hasDeferRun,
		uncondRemat:       uncondRemat,
		hasNonDStackAlloc: hasNonDStackAlloc,
		sites:             sites,
		sitesByBlock:      sitesByBlock,
	}
}

func isNonDeferSuspendOp(pkg *goir.Package, pkgPath string, fn goir.Func, v goir.Value, facts *ipa.ProgramFacts, localMaySusp map[string]bool) bool {
	return ipa.ValueMaySuspend(pkg, fn, v, facts, func(sym string) bool {
		return lookupLocalOrFactMaySuspend(pkg, facts, localMaySusp, sym)
	}, false)
}
