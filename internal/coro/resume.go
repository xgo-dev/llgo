package coro

import (
	"fmt"
	"slices"
	"strings"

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
	rnEntry resumeNodeKind = iota
	rnDispatch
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
	entryID      int // >= 0 only in single-body mode
	entrySegID   int // >= 0 only in single-body mode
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
	singleBody           bool
	origDefMap           map[ssa.ValueID]ssa.ValueID
	sbSave               *singleBodySaveCollector
	saveBuf              *saveBufState
	curSegSaveVals       map[ssa.ValueID]ssa.ValueID
	namedResCellSlots    map[ssa.ValueID]ssa.ValueID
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
	if e.curSegSaveVals != nil {
		if id, ok := e.curSegSaveVals[origID]; ok {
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
		mv, ok := e.saveBuf.edgeMem(edge.to, edge.slot)
		if !ok {
			var err error
			mv, err = e.goirValForAbs(mPhi.args[edge.slot])
			if err != nil {
				return spec, err
			}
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
	if e.saveBuf != nil {
		if targetPhis := e.saveBuf.emittedOrigPhis[edge.to]; len(targetPhis) > 0 && edge.origPredIdx >= 0 {
			if edgeArgs := e.saveBuf.predOrigPhiArgs[fromID][edge.origPredIdx]; len(edgeArgs) > 0 {
				for _, origPhi := range e.saveBuf.origPhisByBlock[e.g.nodes[edge.to].origB] {
					if emittedPhi, ok := targetPhis[origPhi]; ok {
						if val, okV := edgeArgs[origPhi]; okV {
							inc = append(inc, goir.PhiIncoming{Phi: emittedPhi, Value: val})
						}
					}
				}
			}
		}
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
	baseOccupied map[string]bool,
) error {
	fl := plan.layout
	nSites := len(plan.sites)

	// 1 & 2. Build abstract post-suspend segment graph and plan minimal Braun SSA Phis.
	g := buildResumeGraph(fn, plan, false)
	ssaPlan, err := planResumeSSA(fn, plan, g)
	if err != nil {
		return err
	}

	// 3. Create FuncBuilder for package-private pkg.F$resume(tls, frame, retOut) -> int32.
	fb := work.NewFuncBuilder(fl.resumeSym, h.resumeSigTID)
	resPolicy := (fn.Policy() &^ goir.PolicyExported) | goir.PolicyCoroResume
	if fl.ResumeCold() {
		resPolicy |= goir.PolicyNoInline
	}
	fb.SetPolicy(resPolicy)
	fb.SetLoc(fn.Loc())
	fn.CopyInlSites(fb)
	fn.CopyScopes(fb)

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

	mCur := emitDeferUnwindPush(work, fn, plan, h, fb, b0, m0, pTLS, pFrameRaw, framePtr, slotTIDs, baseOccupied)
	siteRetSlotPtr, siteRetSlotType, siteRetSlotAllocType, mDispatch := emitHoistedChildDrive(
		work, fn, plan, h, fb, g, b0, mCur, pTLS, childField, stateField, false, nil,
	)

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
//     runtime.rtFreeCoroChain(child) SECOND (Holder-Unlinks-Before-Free),
//     freeing child and any defer-free descendant frames beneath it.
//  2. Clears tls.suspFrame = nil.
//  3. Calls pkg.F$deferUnwind(st) to drain all remaining active defers LIFO.
func buildResumeUnwindFunc(
	work *goir.Package,
	fn goir.Func,
	h *coroHelpers,
	deferUnwindSym string,
	statePtrTID goir.TypeID,
	baseOccupied map[string]bool,
) goir.SymID {
	resUnwindSym := allocateResumeUnwindSym(baseOccupied, fn.Sym())
	isDeferUnwind := isSelfUnwindFunc(fn)
	isDeferChain := fn.IsWrapper() && strings.HasSuffix(fn.Sym(), ".$deferChain")
	sigTID := work.AddFuncType([]goir.TypeID{h.uptrTID, h.uptrTID, statePtrTID}, nil, 0, false)
	symResUnwind := h.internSym(resUnwindSym)
	symDeferUnwind := h.internSym(deferUnwindSym)

	fb := work.NewFuncBuilder(resUnwindSym, sigTID)
	fb.SetPolicy((fn.Policy() &^ goir.PolicyExported) | goir.PolicyNoInline | goir.PolicyWrapper | goir.PolicyCoroResumeUnwind)

	b0 := fb.AddBlock()
	bFree := fb.AddBlock()
	bDrain := fb.AddBlock()

	m0 := fb.InitMem()
	pTLS := fb.Param(0)
	pFrameRaw := fb.Param(1)
	pState := fb.Param(2)

	mCur := m0
	if isDeferUnwind {
		// Supersede the enclosing panicDeferWrapFrame's outer panic (or carry
		// Goexit) when a nested panic/Goexit unwinds into F$deferUnwind$resume
		// or pkg.$deferChain$resume's own landingpad.
		symSupersede := h.internSym(SymRuntimeEHSupersedePanicDeferChild)
		chainBit := int64(0)
		if isDeferChain {
			chainBit = 1
		}
		isChainVal := fb.AddConstInt(b0, h.boolTID, chainBit)
		_, mSuper := fb.Block(b0).AddCall(mCur, symSupersede, nil, pFrameRaw, isChainVal)
		mCur = mSuper.ID()
	}

	hdrPtr := fb.Block(b0).AddOp(goir.OpConvert, h.hdrPtrTID, ssa.NoValue, 0, 0, h.hdrPtrTID, pFrameRaw).ID()
	childField := fb.Block(b0).AddOp(goir.OpFieldAddr, h.ptrTo(h.uptrTID), ssa.NoValue, 0, 0, 0, hdrPtr).ID()
	childRes, mLoad := fb.Block(b0).AddMemOp(goir.OpLoad, mCur, 0, 0, 0, []goir.TypeID{h.uptrTID}, childField)
	m0Out := mLoad.ID()
	childVal := childRes[0].ID()
	nilUptr := fb.AddConstNil(b0, h.uptrTID)
	hasChild := fb.Block(b0).AddOp(goir.OpCmpNE, h.boolTID, ssa.NoValue, 0, 0, 0, childVal, nilUptr).ID()
	fb.SetBlock(b0, goir.If(hasChild, bFree, bDrain))

	// Holder-Unlinks-Before-Free: store frame.Child = nil FIRST, free entire
	// unwinding descendant chain SECOND (covers defer-free intermediate frames).
	nilChild := fb.AddConstNil(bFree, h.uptrTID)
	_, mUnlink := fb.Block(bFree).AddMemOp(goir.OpStore, m0Out, 0, 0, 0, nil, childField, nilChild)
	_, mFree := fb.Block(bFree).AddCall(mUnlink.ID(), h.symFreeCoroChain, nil, childVal)
	fb.SetBlock(bFree, goir.Plain(bDrain))

	// bDrain: clear tls.suspFrame = nil and drain remaining active defers.
	mJoin := fb.AddPhi(bDrain, h.memTID, m0Out, mFree.ID())
	tlsStruct := fb.Block(bDrain).AddOp(goir.OpConvert, h.tlsPtrTID, ssa.NoValue, 0, 0, h.tlsPtrTID, pTLS).ID()
	suspSlot := fb.Block(bDrain).AddOp(goir.OpFieldAddr, h.ptrTo(h.uptrTID), ssa.NoValue, 1, 0, 0, tlsStruct).ID()
	nilSusp := fb.AddConstNil(bDrain, h.uptrTID)
	_, mClear := fb.Block(bDrain).AddMemOp(goir.OpStore, mJoin, 0, 0, 0, nil, suspSlot, nilSusp)
	if isDeferUnwind {
		nilState := fb.AddConstNil(bDrain, statePtrTID)
		hasState := fb.Block(bDrain).AddOp(goir.OpCmpNE, h.boolTID, ssa.NoValue, 0, 0, 0, pState, nilState).ID()
		bCall := fb.AddBlock()
		bDone := fb.AddBlock()
		fb.SetBlock(bDrain, goir.If(hasState, bCall, bDone))
		_, _ = fb.Block(bCall).AddCall(mClear.ID(), symDeferUnwind, nil, pState)
		fb.SetBlock(bCall, goir.Plain(bDone))
		fb.SetBlock(bDone, goir.Ret())
	} else {
		_, _ = fb.Block(bDrain).AddCall(mClear.ID(), symDeferUnwind, nil, pState)
		fb.SetBlock(bDrain, goir.Ret())
	}

	work.AddFunc(fb)
	return symResUnwind
}

func emitDeferUnwindPush(
	work *goir.Package,
	fn goir.Func,
	plan *funcPlan,
	h *coroHelpers,
	fb *goir.FuncBuilder,
	blk ssa.BlockID,
	mCur, pTLS, pFrameRaw, framePtr ssa.ValueID,
	slotTIDs []goir.TypeID,
	baseOccupied map[string]bool,
) ssa.ValueID {
	if plan.deferUnwindSym == "" || plan.deferStateVal == ssa.NoValue {
		return mCur
	}
	stSlot, ok := plan.valToSlot[plan.deferStateVal]
	if !ok {
		return mCur
	}
	stTID := fn.Value(plan.deferStateVal).TypeID()
	symResUnwind := buildResumeUnwindFunc(work, fn, h, plan.deferUnwindSym, stTID, baseOccupied)
	var stVal ssa.ValueID
	if plan.deferStateInline {
		stVal = fb.Block(blk).AddOp(goir.OpFieldAddr, stTID, ssa.NoValue, int64(4+stSlot), 0, 0, framePtr).ID()
	} else {
		stVal, mCur = emitLoadSlot(h, fb, blk, mCur, framePtr, stSlot, slotTIDs[stSlot], stTID, plan.slotCast[stSlot])
	}
	_, mPush := fb.Block(blk).AddMemOp(goir.OpDeferPush, mCur, 0, symResUnwind, 0, nil, pTLS, pFrameRaw, stVal)
	return mPush.ID()
}

// emitHoistedChildDrive allocates resume return slots, drives child.ResumeFn
// once on dispBlk, checks status != CoroDone, unlinks frame.Child = nil before
// calling runtime.coroFreeFrame(child), and dispatches to each site's childDone.
func emitHoistedChildDrive(
	work *goir.Package,
	fn goir.Func,
	plan *funcPlan,
	h *coroHelpers,
	fb *goir.FuncBuilder,
	g *resumeGraph,
	dispBlk ssa.BlockID,
	mCur, pTLS, childField, stateField ssa.ValueID,
	singleBody bool,
	onChildDone func(ssa.BlockID, ssa.ValueID) ssa.ValueID,
) ([]ssa.ValueID, []goir.TypeID, []goir.TypeID, ssa.ValueID) {
	fl := plan.layout
	nSites := len(plan.sites)

	siteRetSlotPtr, siteRetSlotType, siteRetSlotAllocType, mCur := allocResumeRetSlots(work, fb, dispBlk, mCur, plan, h)

	var stateVal ssa.ValueID
	if nSites > 1 {
		stateRes, mStateLoad := fb.Block(dispBlk).AddMemOp(goir.OpLoad, mCur, 0, 0, 0, []goir.TypeID{h.i32TID}, stateField)
		stateVal = stateRes[0].ID()
		mCur = mStateLoad.ID()
	}
	if g.defaultID >= 0 {
		fb.SetBlock(g.nodes[g.defaultID].fbBlock, goir.Unreachable())
	}

	bDrive, retSlotArg := emitRetSlotPreDriveSwitch(fb, dispBlk, g, fl, stateVal, siteRetSlotPtr, h)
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

	if singleBody {
		emitUndefRet(fb, bResusp, fn.Sig())
	} else {
		cSusp := fb.AddConstInt(bResusp, h.i32TID, int64(CoroSuspended))
		fb.SetBlock(bResusp, goir.Ret(cSusp))
	}

	nilChild := fb.AddConstNil(bDoneCommon, h.uptrTID)
	_, mUnlink := fb.Block(bDoneCommon).AddMemOp(goir.OpStore, mInv.ID(), 0, 0, 0, nil, childField, nilChild)
	_, mFree := fb.Block(bDoneCommon).AddCall(mUnlink.ID(), h.symCoroFreeFrame, nil, childVal)
	mDispatch := mFree.ID()
	if onChildDone != nil {
		mDispatch = onChildDone(bDoneCommon, mDispatch)
	}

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
	return siteRetSlotPtr, siteRetSlotType, siteRetSlotAllocType, mDispatch
}

func buildResumeGraph(fn goir.Func, plan *funcPlan, singleBody bool) *resumeGraph {
	nSites := len(plan.sites)
	var nodes []*resumeNode
	addNode := func(n *resumeNode) int {
		n.id = len(nodes)
		nodes = append(nodes, n)
		return n.id
	}

	entryID := -1
	entrySegID := -1
	if singleBody {
		entryID = addNode(&resumeNode{kind: rnEntry, endSiteIdx: -1})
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

	if singleBody {
		entrySegID = getOrAddSeg(0, 0)
		link(entryID, dispatchID, -1)
		link(entryID, entrySegID, -1)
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

	root := dispatchID
	if singleBody {
		root = entryID
	}
	return &resumeGraph{
		nodes:        nodes,
		entryID:      entryID,
		entrySegID:   entrySegID,
		dispatchID:   dispatchID,
		defaultID:    defaultID,
		childDoneIDs: childDoneIDs,
		rpoNodes:     computeAbstractRPO(nodes, root),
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
