package coro

import (
	"fmt"
	"slices"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

type segKey struct {
	origB  ssa.BlockID
	segIdx int
}

type resumeEdge struct {
	to          int // target node ID (in succs) or source node ID (in preds)
	slot        int // reverse index: in succs, index into target's preds; in preds, index into source's succs
	origPredIdx int // >= 0 for original CFG edges into segIdx==0; -1 otherwise
}

type resumeNodeKind uint8

const (
	rnDispatch resumeNodeKind = iota
	rnDefault
	rnChildDone
	rnSeg
)

type resumeNode struct {
	id         int
	kind       resumeNodeKind
	siteIdx    int         // valid for rnChildDone
	origB      ssa.BlockID // valid for rnSeg
	segIdx     int         // valid for rnSeg (0..len(sitesInBlock))
	startPos   int         // inclusive instruction index in origB (rnSeg)
	endPos     int         // inclusive instruction index in origB (rnSeg; -1 if empty)
	endSiteIdx int         // >= 0 if rnSeg ends at a suspend site; -1 if it ends with origB's terminator
	succs      []resumeEdge
	preds      []resumeEdge
	fbBlock    ssa.BlockID
}

type resumeGraph struct {
	nodes        []*resumeNode
	dispatchID   int
	defaultID    int // -1 when nSites == 1
	childDoneIDs []int
	rpoNodes     []int
}

// resumeEmitter holds per-function emission state while building pkg.F$resume
// across resume.go (dispatch & graph) and suspend_site.go (per-site prelude,
// child reload, segment body, re-suspension, and return).
type resumeEmitter struct {
	work     *goir.Package
	fn       goir.Func
	plan     *funcPlan
	h        *coroHelpers
	fb       *goir.FuncBuilder
	slotTIDs []goir.TypeID

	g   *resumeGraph
	ssa *resumeSSAPlan

	b0         ssa.BlockID
	m0         ssa.ValueID
	mDispatch  ssa.ValueID
	pTLS       ssa.ValueID
	pRetOut    ssa.ValueID
	suspSlot   ssa.ValueID
	framePtr   ssa.ValueID
	childField ssa.ValueID
	stateField ssa.ValueID

	globalValMap   map[ssa.ValueID]ssa.ValueID
	absGoIR        []ssa.ValueID // absVal -> emitted GoIR ValueID (data & memory)
	nodeVisited    []bool
	nodeWiredPreds [][]resumeEdge

	siteRetSlotPtr       []ssa.ValueID
	siteRetSlotType      []goir.TypeID
	siteRetSlotAllocType []goir.TypeID

	retMergeBlk     ssa.BlockID
	retMergeInMem   []ssa.ValueID
	retMergeInVals  [][]ssa.ValueID
	retMergeLoc     goir.SrcLoc
	retMergeInlSite int32

	nodeReachesSafepoint []bool
	sharedResusp         *sharedResuspCollector
}

func (e *resumeEmitter) getGlobalRemat(origID ssa.ValueID) (ssa.ValueID, bool, error) {
	if id, ok := e.globalValMap[origID]; ok {
		return id, true, nil
	}
	v := e.fn.Value(origID)
	if e.plan.uncondRemat[origID] {
		newID, _, err := cloneInstruction(e.work, e.fb, e.b0, v, e.m0, false, nil)
		if err != nil {
			return ssa.NoValue, false, err
		}
		e.globalValMap[origID] = newID
		return newID, true, nil
	}
	if !v.IsMemory() && v.Type().Valid() && !v.Type().IsTuple() && v.Type().Kind() != goir.TypeVoid && v.Type().Size() == 0 {
		z := emitTypedZero(e.work, e.fb, e.b0, v.TypeID())
		e.globalValMap[origID] = z
		return z, true, nil
	}
	return ssa.NoValue, false, nil
}

func (e *resumeEmitter) goirValForAbs(av absVal) (ssa.ValueID, error) {
	av = e.ssa.deref(av)
	if av == 0 {
		return ssa.NoValue, fmt.Errorf("coro: %s$resume unresolved abstract SSA value", e.fn.Sym())
	}
	if id := e.absGoIR[av]; id != ssa.NoValue {
		return id, nil
	}
	if origID, ok := e.ssa.globalOrig[av]; ok {
		id, found, err := e.getGlobalRemat(origID)
		if err != nil {
			return ssa.NoValue, err
		}
		if found {
			e.absGoIR[av] = id
			return id, nil
		}
	}
	return ssa.NoValue, fmt.Errorf("coro: %s$resume missing emitted GoIR value for absVal %d", e.fn.Sym(), av)
}

func (e *resumeEmitter) lookupAt(nid int, segTuples map[ssa.ValueID]ssa.ValueID, origID ssa.ValueID) (ssa.ValueID, error) {
	if segTuples != nil {
		if id, ok := segTuples[origID]; ok {
			return id, nil
		}
	}
	if av, ok := e.ssa.curDef[nid][origID]; ok {
		return e.goirValForAbs(av)
	}
	if id, ok, err := e.getGlobalRemat(origID); err != nil || ok {
		return id, err
	}
	return ssa.NoValue, fmt.Errorf("coro: %s$resume missing SSA binding for %s", e.fn.Sym(), origID)
}

func (e *resumeEmitter) bindLocal(nid int, origID, goirID ssa.ValueID) {
	if av, ok := e.ssa.curDef[nid][origID]; ok {
		e.absGoIR[av] = goirID
	}
}

func (e *resumeEmitter) wireEdge(spec goir.BlockSpec, edgeIdx, fromID int, edge resumeEdge) (goir.BlockSpec, error) {
	if !e.nodeVisited[edge.to] {
		e.nodeWiredPreds[edge.to] = append(e.nodeWiredPreds[edge.to], resumeEdge{to: fromID, slot: edge.slot, origPredIdx: edge.origPredIdx})
		return spec, nil
	}
	var inc []goir.PhiIncoming
	if mPhi := e.ssa.memPhi[edge.to]; mPhi != nil {
		mv, err := e.goirValForAbs(mPhi.args[edge.slot])
		if err != nil {
			return spec, err
		}
		inc = append(inc, goir.PhiIncoming{Phi: e.absGoIR[mPhi.id], Value: mv})
	}
	for _, phi := range e.ssa.activePhis[edge.to] {
		v, err := e.goirValForAbs(phi.args[edge.slot])
		if err != nil {
			return spec, err
		}
		inc = append(inc, goir.PhiIncoming{Phi: e.absGoIR[phi.id], Value: v})
	}
	if len(inc) > 0 {
		spec = spec.WithEdgePhis(edgeIdx, inc...)
	}
	return spec, nil
}

// buildResumeFunc constructs the single package-private resume state machine
// pkg.F$resume(tls, frame, retOut unsafe.Pointer) -> int32 (0=CoroDone, 1=CoroSuspended):
//   - Dispatches on frame.State via BlockSwitch to each resume site k.
//   - Drives child.ResumeFn(tls, child, &retSlot) (passing nil when result discarded).
//   - On status != 0: returns 1 immediately (no retSlot read, no defer, no frame free).
//   - On status == 0: unlinks frame.Child = nil FIRST, calls runtime.coroFreeFrame(child)
//     SECOND (Holder-Unlinks-Before-Free!), reads retSlot (if non-nil), reloads live spills,
//     rematerializes pure offsets/projections, and continues into post-suspend CFG.
//   - On subsequent suspend site s2: stores frame.Child = newChild FIRST, clears
//     tls.suspFrame = nil SECOND, updates frame.State = s2, spills live values, zeroes
//     DeadPtrSlots, emits OpCoroSuspend, and returns 1.
//   - On normal completion: writes *retOut iff retOut != nil and returns 0 without self-free.
//   - Records Proposal 03, section 3.1 hot vs Cold+MinSize classification on FrameLayout
//     (and sets goir.PolicyNoInline in GoIR when ResumeOptColdMinSize).
func buildResumeFunc(
	work *goir.Package,
	fn goir.Func,
	plan *funcPlan,
	h *coroHelpers,
	framePtrTID goir.TypeID,
	slotTIDs []goir.TypeID,
) error {
	fl := plan.layout
	nSites := len(plan.sites)

	// 1 & 2. Build abstract post-suspend segment graph and plan minimal Braun SSA Phis.
	g := buildResumeGraph(fn, plan)
	ssaPlan, err := planResumeSSA(fn, plan, g)
	if err != nil {
		return err
	}

	// 3. Create FuncBuilder for package-private pkg.F$resume(tls, frame, retOut) -> int32.
	fb := work.NewFuncBuilder(fl.resumeSym, h.resumeSigTID)
	resPolicy := fn.Policy() &^ goir.PolicyExported
	if fl.ResumeCold() {
		resPolicy |= goir.PolicyNoInline
	}
	fb.SetPolicy(resPolicy)
	fb.SetLoc(fn.Loc())
	fn.CopyInlSites(fb)

	// Allocate blocks in RPO order so dispatchID is strictly b0 (BlockID 0).
	for _, nid := range g.rpoNodes {
		g.nodes[nid].fbBlock = fb.AddBlock()
	}

	// Populate b0 (dispatch): params, typed tls/frame, state load, and BlockSwitch.
	b0 := g.nodes[g.dispatchID].fbBlock
	m0 := fb.InitMem()
	pTLS := fb.Param(0)
	pFrameRaw := fb.Param(1)
	pRetOut := fb.Param(2)

	needsSuspSlot := false
	for _, nid := range g.rpoNodes {
		n := g.nodes[nid]
		if n.kind == rnSeg && n.endSiteIdx >= 0 {
			needsSuspSlot = true
			break
		}
	}
	// Single-site invariant: when nSites == 1, b0 does not dispatch on
	// frame.State and the sole rnChildDone seeds resuspendState with
	// Sites[0].StateID, so every reachable re-suspend site satisfies
	// alreadyAtState and never reads or writes frame.State. Multi-site
	// $resume functions always read frame.State in the entry dispatch.
	needsStateField := nSites > 1

	var suspSlot, stateField ssa.ValueID
	if needsSuspSlot {
		tlsStruct := fb.Block(b0).AddOp(goir.OpConvert, h.tlsPtrTID, ssa.NoValue, 0, 0, h.tlsPtrTID, pTLS).ID()
		suspSlot = fb.Block(b0).AddOp(goir.OpFieldAddr, h.ptrTo(h.uptrTID), ssa.NoValue, 1, 0, 0, tlsStruct).ID()
	}
	framePtr := fb.Block(b0).AddOp(goir.OpConvert, framePtrTID, ssa.NoValue, 0, 0, framePtrTID, pFrameRaw).ID()
	childField := fb.Block(b0).AddOp(goir.OpFieldAddr, h.ptrTo(h.uptrTID), ssa.NoValue, 0, 0, 0, framePtr).ID()
	if needsStateField {
		stateField = fb.Block(b0).AddOp(goir.OpFieldAddr, h.ptrTo(h.i32TID), ssa.NoValue, 2, 0, 0, framePtr).ID()
	}

	mCur := m0
	if plan.deferUnwindSym != "" && plan.deferStateVal != ssa.NoValue {
		if stSlot, ok := plan.valToSlot[plan.deferStateVal]; ok {
			stTID := fn.Value(plan.deferStateVal).TypeID()
			symResUnwind := buildResumeUnwindFunc(work, fn, h, plan.deferUnwindSym, stTID)
			var stVal ssa.ValueID
			if plan.deferStateInline {
				stVal = fb.Block(b0).AddOp(goir.OpFieldAddr, stTID, ssa.NoValue, int64(4+stSlot), 0, 0, framePtr).ID()
			} else {
				stVal, mCur = emitLoadSlot(h, fb, b0, mCur, framePtr, stSlot, slotTIDs[stSlot], stTID, plan.slotCast[stSlot])
			}
			_, mPush := fb.Block(b0).AddMemOp(goir.OpDeferPush, mCur, 0, symResUnwind, 0, nil, pTLS, pFrameRaw, stVal)
			mCur = mPush.ID()
		}
	}

	// Share a single transient small (<= 64B) pointer-free stack retSlot buffer
	// across distinct small pointer-free used return types (eliminating per-type
	// OpAllocs and pre-drive BlockSwitches across scalar results). Keep typed
	// per-type OpAllocs whenever a result type contains pointers (so GC scanning
	// stays accurate even if transient-slot elision does not apply) or exceeds
	// 64B (for ShadowFrame.Ranges + OpMemZero), and pass nil retOut for void and
	// discarded suspend sites (so leaf resumes such as leafChanSendResume never
	// write into a shared buffer).
	siteRetSlotPtr := make([]ssa.ValueID, nSites)
	siteRetSlotType := make([]goir.TypeID, nSites)
	siteRetSlotAllocType := make([]goir.TypeID, nSites)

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
		slotRes, mSlot := fb.Block(b0).AddMemOp(goir.OpAlloc, mCur, 0, 0, smallBufAllocTID, []goir.TypeID{h.ptrTo(smallBufAllocTID)})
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
			slotRes, mSlot := fb.Block(b0).AddMemOp(goir.OpAlloc, mCur, 0, 0, slotTID, []goir.TypeID{h.ptrTo(slotTID)})
			mCur = mSlot.ID()
			slotPtr = slotRes[0].ID()
			retSlotByType[slotTID] = slotPtr
		}
		siteRetSlotPtr[si] = slotPtr
		siteRetSlotAllocType[si] = slotTID
	}

	var stateVal ssa.ValueID
	if nSites > 1 {
		stateRes, mStateLoad := fb.Block(b0).AddMemOp(goir.OpLoad, mCur, 0, 0, 0, []goir.TypeID{h.i32TID}, stateField)
		stateVal = stateRes[0].ID()
		mCur = mStateLoad.ID()
	}

	if g.defaultID >= 0 {
		fb.SetBlock(g.nodes[g.defaultID].fbBlock, goir.Unreachable())
	}

	// Hoist child.Resume(tls, child, retSlotArg), status != 0 return,
	// Holder-Unlinks-Before-Free (frame.Child = nil), and runtime.coroFreeFrame
	// ONCE before dispatching on frame.State to each site's reload/continuation.
	// This avoids duplicating N invokes, N coroFreeFrame calls, and 2N safepoints
	// across multi-site $resume state machines.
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

	var bDrive ssa.BlockID
	var retSlotArg ssa.ValueID
	if len(groupSlots) == 1 {
		bDrive = b0
		if groupSlots[0] == ssa.NoValue {
			retSlotArg = fb.AddConstNil(b0, h.uptrTID)
		} else {
			retSlotArg = fb.Block(b0).AddOp(goir.OpConvert, h.uptrTID, ssa.NoValue, 0, 0, h.uptrTID, groupSlots[0]).ID()
		}
	} else {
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
		fb.SetBlock(b0, goir.Switch(stateVal, g.nodes[g.defaultID].fbBlock, preCases...))
		for _, pb := range pickBlks {
			fb.SetBlock(pb, goir.Plain(bDrive))
		}
		retSlotArg = fb.AddPhi(bDrive, h.uptrTID, pickArgs...)
	}

	// Single hoisted child.ResumeFn(tls, child, retSlotArg) call + status check.
	bd := fb.Block(bDrive)
	childRes, mChildLoad := bd.AddMemOp(goir.OpLoad, mCur, 0, 0, 0, []goir.TypeID{h.uptrTID}, childField)
	childVal := childRes[0].ID()
	childHdr := bd.AddOp(goir.OpConvert, h.hdrPtrTID, ssa.NoValue, 0, 0, h.hdrPtrTID, childVal)
	childResumePtr := bd.AddOp(goir.OpFieldAddr, h.ptrTo(h.uintptrTID), ssa.NoValue, 1, 0, 0, childHdr.ID())
	childPCRes, mPCLoad := bd.AddMemOp(goir.OpLoad, mChildLoad.ID(), 0, 0, 0, []goir.TypeID{h.uintptrTID}, childResumePtr.ID())
	childResumeFn := bd.AddOp(goir.OpConvert, h.resumeSigTID, ssa.NoValue, 0, 0, h.resumeSigTID, childPCRes[0].ID())

	statusRes, mInv := bd.AddMemOp(goir.OpCallIndirect, mPCLoad.ID(), 0, 0, 0, []goir.TypeID{h.i32TID},
		childResumeFn.ID(), pTLS, childVal, retSlotArg)
	statusRes[0].Arg(0).AddFlags(goir.FlagDirectCall)
	cDone := fb.AddConstInt(bDrive, h.i32TID, int64(CoroDone))
	isResusp := bd.AddOp(goir.OpCmpNE, h.boolTID, ssa.NoValue, 0, 0, 0, statusRes[0].ID(), cDone).ID()

	bResusp := fb.AddBlock()
	bDoneCommon := fb.AddBlock()
	fb.SetBlock(bDrive, goir.If(isResusp, bResusp, bDoneCommon))

	// Child re-suspended (status != 0): return CoroSuspended (1) immediately.
	cSusp := fb.AddConstInt(bResusp, h.i32TID, int64(CoroSuspended))
	fb.SetBlock(bResusp, goir.Ret(cSusp))

	// Holder-Unlinks-Before-Free (Proposal 03, section 3.1):
	//   1. Unlink frame.Child = nil FIRST!
	//   2. Call runtime.coroFreeFrame(child) SECOND!
	nilChild := fb.AddConstNil(bDoneCommon, h.uptrTID)
	_, mUnlink := fb.Block(bDoneCommon).AddMemOp(goir.OpStore, mInv.ID(), 0, 0, 0, nil, childField, nilChild)
	_, mFree := fb.Block(bDoneCommon).AddCall(mUnlink.ID(), h.symCoroFreeFrame, nil, childVal)
	mDispatch := mFree.ID()

	if nSites == 1 {
		fb.SetBlock(bDoneCommon, goir.Plain(g.nodes[g.childDoneIDs[0]].fbBlock))
	} else {
		swCases := make([]goir.SwitchCase, nSites)
		for si := range nSites {
			swCases[si] = goir.SwitchCase{
				Value:  int64(fl.Sites[si].StateID),
				Target: g.nodes[g.childDoneIDs[si]].fbBlock,
			}
		}
		fb.SetBlock(bDoneCommon, goir.Switch(stateVal, g.nodes[g.defaultID].fbBlock, swCases...))
	}

	nodeReachesSafepoint := computeResumeSafepointReach(fn, g)
	sharedResusp := newSharedResuspCollector(fb, plan, g, ssaPlan)

	em := &resumeEmitter{
		work:                 work,
		fn:                   fn,
		plan:                 plan,
		h:                    h,
		fb:                   fb,
		slotTIDs:             slotTIDs,
		g:                    g,
		ssa:                  ssaPlan,
		b0:                   b0,
		m0:                   m0,
		mDispatch:            mDispatch,
		pTLS:                 pTLS,
		pRetOut:              pRetOut,
		suspSlot:             suspSlot,
		framePtr:             framePtr,
		childField:           childField,
		stateField:           stateField,
		globalValMap:         make(map[ssa.ValueID]ssa.ValueID),
		absGoIR:              make([]ssa.ValueID, ssaPlan.numVals+1),
		nodeVisited:          make([]bool, len(g.nodes)),
		nodeWiredPreds:       make([][]resumeEdge, len(g.nodes)),
		siteRetSlotPtr:       siteRetSlotPtr,
		siteRetSlotType:      siteRetSlotType,
		siteRetSlotAllocType: siteRetSlotAllocType,
		retMergeBlk:          ssa.NoBlock,
		nodeReachesSafepoint: nodeReachesSafepoint,
		sharedResusp:         sharedResusp,
	}
	em.absGoIR[ssaPlan.memOut[g.dispatchID]] = mDispatch
	em.nodeVisited[g.dispatchID] = true
	if g.defaultID >= 0 {
		em.nodeVisited[g.defaultID] = true
	}

	// 4. Emit all remaining nodes in RPO order.
	for _, nid := range g.rpoNodes {
		if nid == g.dispatchID || nid == g.defaultID {
			continue
		}
		n := g.nodes[nid]
		var err error
		switch n.kind {
		case rnChildDone:
			err = em.emitChildDone(n)
		case rnSeg:
			err = em.emitResumeSegment(n)
		}
		if err != nil {
			return err
		}
	}
	em.finalizeResumeReturn()
	em.sharedResusp.finalize(em)

	work.AddFunc(fb)
	return nil
}

// buildResumeUnwindFunc synthesizes package-private
// pkg.F$resumeUnwind(tls, frameRaw unsafe.Pointer, st *F$deferState) registered
// via OpDeferPush in pkg.F$resume's entry block so LIR lowering emits unwind
// landingpads around child.ResumeFn and all post-suspend calls/panics:
//  1. If frame.Child != nil: unlinks frame.Child = nil FIRST, then calls
//     runtime.coroFreeFrame(child) SECOND (Holder-Unlinks-Before-Free).
//  2. Clears tls.suspFrame = nil.
//  3. Calls pkg.F$deferUnwind(st) to drain all remaining active defers LIFO.
func buildResumeUnwindFunc(
	work *goir.Package,
	fn goir.Func,
	h *coroHelpers,
	deferUnwindSym string,
	statePtrTID goir.TypeID,
) goir.SymID {
	resUnwindSym := fn.Sym() + ResumeUnwindSymSuffix
	sigTID := work.AddFuncType([]goir.TypeID{h.uptrTID, h.uptrTID, statePtrTID}, nil, 0, false)
	symResUnwind := h.internSym(resUnwindSym)
	symDeferUnwind := h.internSym(deferUnwindSym)

	fb := work.NewFuncBuilder(resUnwindSym, sigTID)
	fb.SetPolicy((fn.Policy() &^ goir.PolicyExported) | goir.PolicyNoInline)

	b0 := fb.AddBlock()
	bFree := fb.AddBlock()
	bDrain := fb.AddBlock()

	m0 := fb.InitMem()
	pTLS := fb.Param(0)
	pFrameRaw := fb.Param(1)
	pState := fb.Param(2)

	hdrPtr := fb.Block(b0).AddOp(goir.OpConvert, h.hdrPtrTID, ssa.NoValue, 0, 0, h.hdrPtrTID, pFrameRaw).ID()
	childField := fb.Block(b0).AddOp(goir.OpFieldAddr, h.ptrTo(h.uptrTID), ssa.NoValue, 0, 0, 0, hdrPtr).ID()
	childRes, mLoad := fb.Block(b0).AddMemOp(goir.OpLoad, m0, 0, 0, 0, []goir.TypeID{h.uptrTID}, childField)
	m0Out := mLoad.ID()
	childVal := childRes[0].ID()
	nilUptr := fb.AddConstNil(b0, h.uptrTID)
	hasChild := fb.Block(b0).AddOp(goir.OpCmpNE, h.boolTID, ssa.NoValue, 0, 0, 0, childVal, nilUptr).ID()
	fb.SetBlock(b0, goir.If(hasChild, bFree, bDrain))

	// Holder-Unlinks-Before-Free: store frame.Child = nil FIRST, free SECOND.
	nilChild := fb.AddConstNil(bFree, h.uptrTID)
	_, mUnlink := fb.Block(bFree).AddMemOp(goir.OpStore, m0Out, 0, 0, 0, nil, childField, nilChild)
	_, mFree := fb.Block(bFree).AddCall(mUnlink.ID(), h.symCoroFreeFrame, nil, childVal)
	fb.SetBlock(bFree, goir.Plain(bDrain))

	// bDrain: clear tls.suspFrame = nil and drain remaining active defers.
	mJoin := fb.AddPhi(bDrain, h.memTID, m0Out, mFree.ID())
	tlsStruct := fb.Block(bDrain).AddOp(goir.OpConvert, h.tlsPtrTID, ssa.NoValue, 0, 0, h.tlsPtrTID, pTLS).ID()
	suspSlot := fb.Block(bDrain).AddOp(goir.OpFieldAddr, h.ptrTo(h.uptrTID), ssa.NoValue, 1, 0, 0, tlsStruct).ID()
	nilSusp := fb.AddConstNil(bDrain, h.uptrTID)
	_, mClear := fb.Block(bDrain).AddMemOp(goir.OpStore, mJoin, 0, 0, 0, nil, suspSlot, nilSusp)
	_, _ = fb.Block(bDrain).AddCall(mClear.ID(), symDeferUnwind, nil, pState)
	fb.SetBlock(bDrain, goir.Ret())

	if work.Func(resUnwindSym).Valid() {
		work.ReplaceFunc(fb)
	} else {
		work.AddFunc(fb)
	}
	return symResUnwind
}

func buildResumeGraph(fn goir.Func, plan *funcPlan) *resumeGraph {
	nSites := len(plan.sites)
	var nodes []*resumeNode
	addNode := func(n *resumeNode) int {
		n.id = len(nodes)
		nodes = append(nodes, n)
		return n.id
	}

	dispatchID := addNode(&resumeNode{kind: rnDispatch, endSiteIdx: -1})
	defaultID := -1
	if nSites > 1 {
		defaultID = addNode(&resumeNode{kind: rnDefault, endSiteIdx: -1})
	}

	childDoneIDs := make([]int, nSites)
	for si := range nSites {
		childDoneIDs[si] = addNode(&resumeNode{kind: rnChildDone, siteIdx: si, endSiteIdx: -1})
	}

	segNodeMap := make(map[segKey]int)
	var segQueue []int
	getOrAddSeg := func(origB ssa.BlockID, segIdx int) int {
		k := segKey{origB: origB, segIdx: segIdx}
		if id, ok := segNodeMap[k]; ok {
			return id
		}
		ob := fn.Block(origB)
		blockSites := plan.sitesByBlock[origB]
		nBlockSites := len(blockSites)

		startPos := 0
		if segIdx > 0 {
			startPos = plan.sites[blockSites[segIdx-1]].splitEndPos + 1
		}
		endPos := ob.NumValues() - 1
		endSiteIdx := -1
		if segIdx < nBlockSites {
			endSiteIdx = blockSites[segIdx]
			endPos = plan.sites[endSiteIdx].splitEndPos
		}

		id := addNode(&resumeNode{
			kind:       rnSeg,
			origB:      origB,
			segIdx:     segIdx,
			startPos:   startPos,
			endPos:     endPos,
			endSiteIdx: endSiteIdx,
		})
		segNodeMap[k] = id
		segQueue = append(segQueue, id)
		return id
	}

	link := func(from, to, origPredIdx int) {
		succSlot := len(nodes[from].succs)
		predSlot := len(nodes[to].preds)
		nodes[from].succs = append(nodes[from].succs, resumeEdge{to: to, slot: predSlot, origPredIdx: origPredIdx})
		nodes[to].preds = append(nodes[to].preds, resumeEdge{to: from, slot: succSlot, origPredIdx: origPredIdx})
	}

	if defaultID >= 0 {
		link(dispatchID, defaultID, -1)
	}
	for si := range nSites {
		link(dispatchID, childDoneIDs[si], -1)

		s := &plan.sites[si]
		posInBlock := slices.Index(plan.sitesByBlock[s.block], si)
		contID := getOrAddSeg(s.block, posInBlock+1)
		link(childDoneIDs[si], contID, -1)
	}

	for head := 0; head < len(segQueue); head++ {
		nid := segQueue[head]
		n := nodes[nid]
		if n.endSiteIdx >= 0 {
			nextSeg := getOrAddSeg(n.origB, n.segIdx+1)
			link(nid, nextSeg, -1)
			continue
		}
		ob := fn.Block(n.origB)
		for edgeIdx := range ob.NumSuccs() {
			se := ob.SuccEdge(edgeIdx)
			tgtSeg := getOrAddSeg(se.Block(), 0)
			link(nid, tgtSeg, se.Index())
		}
	}

	return &resumeGraph{
		nodes:        nodes,
		dispatchID:   dispatchID,
		defaultID:    defaultID,
		childDoneIDs: childDoneIDs,
		rpoNodes:     computeAbstractRPO(nodes, dispatchID),
	}
}

func computeAbstractRPO(nodes []*resumeNode, root int) []int {
	type frame struct {
		id  int
		idx int
	}
	seen := make([]bool, len(nodes))
	post := make([]int, 0, len(nodes))
	stack := []frame{{id: root}}
	seen[root] = true
	for len(stack) > 0 {
		tos := len(stack) - 1
		id := stack[tos].id
		if i := stack[tos].idx; i < len(nodes[id].succs) {
			stack[tos].idx++
			s := nodes[id].succs[i].to
			if !seen[s] {
				seen[s] = true
				stack = append(stack, frame{id: s})
			}
			continue
		}
		post = append(post, id)
		stack = stack[:tos]
	}
	rpo := make([]int, len(post))
	for i, id := range post {
		rpo[len(post)-1-i] = id
	}
	return rpo
}
