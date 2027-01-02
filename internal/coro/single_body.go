package coro

import (
	"strings"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

const (
	// singleBodyMinInsts keeps tiny functions (including efficiency-gate
	// primitives and small mutex wrappers) on dual-body lowering so fast paths
	// avoid any entry tls.suspFrame dispatch branch.
	singleBodyMinInsts = 32
	// singleBodyMultiSiteMinInsts lowers multi-site acyclic functions with a
	// slightly smaller body threshold since dual-body duplication scales with
	// suspend-site count.
	singleBodyMultiSiteMinInsts = 24
	// singleBodyDeferMinInsts accounts for desugared defer-drain scaffolding
	// so compact defer-bearing functions stay on dual-body while medium/large
	// defer-bearing functions (whose duplication dominates binary size) use
	// single-body lowering.
	singleBodyDeferMinInsts = 48
	// singleBodyMaxHotLoopInsts keeps compact loop-suspending functions (such as
	// tight channel/select loops and sync.Mutex.lockSlow) on dual-body lowering
	// so their fast-path loops remain 100% reducible.
	singleBodyMaxHotLoopInsts = 20
	singleBodyMaxHotLoopSites = 2
	// Under -O2, keep only compact suspend-free fast-path functions and compact
	// hot loop-suspending primitives on dual-body lowering, sized by
	// post-suspend instructions (the actual body duplicated into $resume) so
	// fast-path wrappers with tiny $resume tails stay fast while medium/large
	// functions use single-body lowering with a single shared suspend hub.
	singleBodyO2FastPathTinyPostInsts = 40
	singleBodyO2CompactMaxPostInsts   = 72
	singleBodyO2CompactMaxSites       = 3
)

func shouldUseSingleBody(work *goir.Package, fn goir.Func, plan *funcPlan, opts Options) bool {
	if work == nil || plan == nil || plan.layout == nil || len(plan.sites) == 0 {
		return false
	}
	if work.PkgPath() == "runtime" || isEffGateMutexSym(fn.Sym()) ||
		strings.HasSuffix(fn.Sym(), DeferUnwindSymSuffix) ||
		strings.HasSuffix(fn.Sym(), ".$deferChain") {
		return false
	}
	sig := fn.Sig()
	if !sig.Valid() || sig.IsNativeFunc() {
		return false
	}
	if coroFuncHasRecover(fn) {
		return false
	}
	if plan.deferMayRecover && fn.NumResultSlots() > 0 {
		nRes := min(fn.NumResultSlots(), sig.NumResults())
		for ri := range nRes {
			rs := fn.ResultSlot(ri)
			if rs == ssa.NoValue || sig.Result(ri).Size() == 0 {
				continue
			}
			if _, ok := plan.valToSlot[rs]; !ok {
				return false
			}
		}
	}
	for i := range sig.NumParams() {
		if sig.Param(i).Size() > 4096 {
			return false
		}
	}

	totalInsts := countReachableNonPlumbingInsts(fn, plan.dt.RPO())
	postInsts := plan.layout.PostSuspendInsts()
	if opts.DisableOpt {
		// Under -O0 / -gcflags=-N, FastISel/RegAllocFast gives every SSA value
		// and Phi its own stack slot; keep loop-suspending, fast-path, and
		// large functions on dual-body lowering to avoid recursive stack-frame
		// bloat while preserving compact acyclic single-body lowering.
		if plan.layout.HasLoopSuspend() || hasSuspendFreeFastPath(fn, plan) || postInsts > 256 {
			return false
		}
		if len(plan.sites) >= 2 {
			return totalInsts >= singleBodyMultiSiteMinInsts
		}
		return totalInsts >= singleBodyMinInsts
	}
	if !opts.OptimizeSize && plan.deferUnwindSym != "" && totalInsts < singleBodyDeferMinInsts {
		return false
	}
	// Under -O2, keep compact suspend-free fast-path functions (sync.Pool.Get,
	// sync.Map.Load, bufio.Reader.ReadByte, fast-path dispatchers whose $resume
	// tail is tiny) on dual-body lowering; medium/large functions use
	// single-body lowering to eliminate full-body $resume duplication.
	if !opts.OptimizeSize && hasSuspendFreeFastPath(fn, plan) &&
		(postInsts <= singleBodyO2FastPathTinyPostInsts ||
			(postInsts <= singleBodyO2CompactMaxPostInsts && len(plan.sites) <= singleBodyO2CompactMaxSites)) {
		return false
	}
	if plan.layout.HasLoopSuspend() {
		if opts.OptimizeSize {
			return totalInsts > singleBodyMaxHotLoopInsts || len(plan.sites) > singleBodyMaxHotLoopSites
		}
		// Under -O2, keep compact hot loop-suspending primitives (tight
		// channel/select loops, sync.Mutex.lockSlow) on dual-body; route
		// medium/large loop-suspending functions to single-body lowering.
		return postInsts > singleBodyO2CompactMaxPostInsts || len(plan.sites) > singleBodyO2CompactMaxSites
	}
	if opts.OptimizeSize {
		// Under -Os/-Oz, route all eligible acyclic coroutines to single-body
		// lowering (no dual-body size floor).
		return true
	}
	if len(plan.sites) >= 2 {
		return totalInsts >= singleBodyMultiSiteMinInsts
	}
	return totalInsts >= singleBodyMinInsts
}

func hasSuspendFreeFastPath(fn goir.Func, plan *funcPlan) bool {
	if fn.NumBlocks() == 0 || len(plan.sitesByBlock[0]) > 0 {
		return false
	}
	vis := make([]bool, fn.NumBlocks())
	vis[0] = true
	queue := []ssa.BlockID{0}
	for head := 0; head < len(queue); head++ {
		cur := queue[head]
		b := fn.Block(cur)
		if b.Kind() == goir.BlockRet {
			return true
		}
		for si := range b.NumSuccs() {
			succ := b.Succ(si)
			if int(succ) >= len(vis) || vis[succ] || len(plan.sitesByBlock[succ]) > 0 {
				continue
			}
			vis[succ] = true
			queue = append(queue, succ)
		}
	}
	return false
}

func countReachableNonPlumbingInsts(fn goir.Func, rpo []ssa.BlockID) int {
	n := 0
	for _, bid := range rpo {
		b := fn.Block(bid)
		for vi := range b.NumValues() {
			if !isPlumbingOp(fn.Value(b.ValueID(vi)).Op()) {
				n++
			}
		}
	}
	return n
}

func computePostSuspendBlocks(fn goir.Func, sites []siteInfo, reachable []bool) map[ssa.BlockID]bool {
	post := make(map[ssa.BlockID]bool)
	var queue []ssa.BlockID
	enqueueSuccs := func(bid ssa.BlockID) {
		b := fn.Block(bid)
		for i := range b.NumSuccs() {
			if succ := b.Succ(i); int(succ) < len(reachable) && reachable[succ] && !post[succ] {
				post[succ] = true
				queue = append(queue, succ)
			}
		}
	}
	for _, s := range sites {
		enqueueSuccs(s.block)
	}
	for head := 0; head < len(queue); head++ {
		enqueueSuccs(queue[head])
	}
	return post
}

func isPlumbingOp(op goir.Op) bool {
	switch op {
	case goir.OpInvalid, goir.OpInitMem, goir.OpParam, goir.OpPhi, goir.OpSelectN:
		return true
	}
	return false
}

func countPostSuspendInsts(fn goir.Func, sites []siteInfo, sitesByBlock map[ssa.BlockID][]int, postSuspendBlocks map[ssa.BlockID]bool) int {
	count := 0
	for bid := range postSuspendBlocks {
		b := fn.Block(bid)
		for i := range b.NumValues() {
			if !isPlumbingOp(fn.Value(b.ValueID(i)).Op()) {
				count++
			}
		}
	}
	for bid, siteIdxs := range sitesByBlock {
		if postSuspendBlocks[bid] || len(siteIdxs) == 0 {
			continue
		}
		startPos := sites[siteIdxs[0]].splitEndPos + 1
		b := fn.Block(bid)
		for i := startPos; i < b.NumValues(); i++ {
			if !isPlumbingOp(fn.Value(b.ValueID(i)).Op()) {
				count++
			}
		}
	}
	return count
}

// lowerSingleBodyFunc lowers a suspending function into ONE shared body on
// pkg.F (preserving the exact Go signature, zero sync-path allocations, and
// exact sync-path stack depth) plus a tiny package-private pkg.F$resume
// trampoline that passes the resumed frame through tls.suspFrame.
func lowerSingleBodyFunc(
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

	g := buildResumeGraph(fn, plan, true)
	ssaPlan, err := planResumeSSAImpl(fn, plan, g, true)
	if err != nil {
		return err
	}

	fb := fn.CloneInto(work)
	fb.ResetCFG()
	fn.CopyInlSites(fb)
	fn.CopyScopes(fb)

	for _, nid := range g.rpoNodes {
		g.nodes[nid].fbBlock = fb.AddBlock()
	}

	b0 := g.nodes[g.entryID].fbBlock
	bDisp := g.nodes[g.dispatchID].fbBlock
	m0 := fb.InitMem()

	// 1. Entry block b0: bind params, read tls.suspFrame, and jump to cold
	//    bDispatch iff non-nil (resume path) else fall straight into origB0.
	tlsRes, mTLS := fb.Block(b0).AddCall(m0, h.symTLSPtr, []goir.TypeID{h.uptrTID})
	tlsRaw := tlsRes[0].ID()
	tlsStruct := fb.Block(b0).AddOp(goir.OpConvert, h.tlsPtrTID, ssa.NoValue, 0, 0, h.tlsPtrTID, tlsRaw).ID()
	suspSlot := fb.Block(b0).AddOp(goir.OpFieldAddr, h.ptrTo(h.uptrTID), ssa.NoValue, 1, 0, 0, tlsStruct).ID()
	inFrameRes, mInLoad := fb.Block(b0).AddMemOp(goir.OpLoad, mTLS.ID(), 0, 0, 0, []goir.TypeID{h.uptrTID}, suspSlot)
	inFrameRaw := inFrameRes[0].ID()
	mAfterEntry := mInLoad.ID()

	// For recovering defer-bearing functions with named result slots, allocate
	// zero-initialized b0 pointer cells holding each promoted *resT address so
	// lower_defer's bRecRet reads live named results on both sync and resume paths.
	type namedResCell struct {
		origRS   ssa.ValueID
		slotIdx  int
		rsTID    goir.TypeID
		cellSlot ssa.ValueID
	}
	var namedResCells []namedResCell
	var namedResCellSlots map[ssa.ValueID]ssa.ValueID
	if plan.deferMayRecover && fn.NumResultSlots() > 0 {
		sig := fn.Sig()
		nRes := min(fn.NumResultSlots(), sig.NumResults())
		namedResCellSlots = make(map[ssa.ValueID]ssa.ValueID, nRes)
		for ri := range nRes {
			rs := fn.ResultSlot(ri)
			if rs == ssa.NoValue || sig.Result(ri).Size() == 0 {
				continue
			}
			slotIdx, ok := plan.valToSlot[rs]
			if !ok {
				continue
			}
			rsTID := fn.Value(rs).TypeID()
			cellRes, mCell := fb.Block(b0).AddMemOp(goir.OpAlloc, mAfterEntry, 0, 0, rsTID, []goir.TypeID{h.ptrTo(rsTID)})
			mAfterEntry = mCell.ID()
			cellSlot := cellRes[0].ID()
			namedResCells = append(namedResCells, namedResCell{
				origRS:   rs,
				slotIdx:  slotIdx,
				rsTID:    rsTID,
				cellSlot: cellSlot,
			})
			namedResCellSlots[rs] = cellSlot
		}
	}

	var saveBuf *saveBufState
	if plan.useSaveBuf {
		saveBuf, mAfterEntry = newSaveBufState(work, fn, plan, h, fb, b0, mAfterEntry, slotTIDs)
	}

	nilUptr0 := fb.AddConstNil(b0, h.uptrTID)
	isResumeVal := fb.Block(b0).AddOp(goir.OpCmpNE, h.boolTID, ssa.NoValue, 0, 0, 0, inFrameRaw, nilUptr0)
	isResumeVal.AddFlags(goir.FlagUnlikely)
	fb.SetBlock(b0, goir.If(isResumeVal.ID(), bDisp, g.nodes[g.entrySegID].fbBlock))

	// 2. Dispatch block bDisp (entered strictly when inFrameRaw != nil):
	//    immediately clear tls.suspFrame = nil before any safepoint, drive the
	//    hoisted child.ResumeFn once, unlink+free child, and dispatch on state.
	nilClear := fb.AddConstNil(bDisp, h.uptrTID)
	_, mClear := fb.Block(bDisp).AddMemOp(goir.OpStore, mAfterEntry, 0, 0, 0, nil, suspSlot, nilClear)
	mCur := mClear.ID()

	inFramePtr := fb.Block(bDisp).AddOp(goir.OpConvert, framePtrTID, ssa.NoValue, 0, 0, framePtrTID, inFrameRaw).ID()
	childField := fb.Block(bDisp).AddOp(goir.OpFieldAddr, h.ptrTo(h.uptrTID), ssa.NoValue, 0, 0, 0, inFramePtr).ID()
	var stateField ssa.ValueID
	if nSites > 1 {
		stateField = fb.Block(bDisp).AddOp(goir.OpFieldAddr, h.ptrTo(h.i32TID), ssa.NoValue, 2, 0, 0, inFramePtr).ID()
	}
	for _, nrc := range namedResCells {
		var loaded ssa.ValueID
		loaded, mCur = emitLoadSlot(h, fb, bDisp, mCur, inFramePtr, nrc.slotIdx, slotTIDs[nrc.slotIdx], nrc.rsTID, plan.slotCast[nrc.slotIdx])
		_, mSt := fb.Block(bDisp).AddMemOp(goir.OpStore, mCur, 0, 0, 0, nil, nrc.cellSlot, loaded)
		mCur = mSt.ID()
	}

	mCur = emitDeferUnwindPush(work, fn, plan, h, fb, bDisp, mCur, tlsRaw, inFrameRaw, inFramePtr, slotTIDs, baseOccupied)
	nodeReachesSafepoint := computeResumeSafepointReach(fn, g)
	var onChildDone func(blk ssa.BlockID, m ssa.ValueID) ssa.ValueID
	if saveBuf != nil {
		anyChildDoneSafepoint := false
		for _, cid := range g.childDoneIDs {
			if nodeReachesSafepoint[cid] {
				anyChildDoneSafepoint = true
				break
			}
		}
		onChildDone = func(blk ssa.BlockID, m ssa.ValueID) ssa.ValueID {
			return saveBuf.emitRestoreFromFrameAndClear(fb, blk, m, inFramePtr, anyChildDoneSafepoint)
		}
	}
	siteRetSlotPtr, siteRetSlotType, siteRetSlotAllocType, mDispatch := emitHoistedChildDrive(
		work, fn, plan, h, fb, g, bDisp, mCur, tlsRaw, childField, stateField, true, onChildDone,
	)

	symResume := h.internSym(fl.resumeSym)

	sbSave := newSingleBodySaveCollector(fb, fn, plan, h, framePtrTID, slotTIDs, symResume, suspSlot, inFrameRaw, inFramePtr, saveBuf)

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
		pTLS:                 tlsRaw,
		suspSlot:             suspSlot,
		framePtr:             inFramePtr,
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
		singleBody:           true,
		origDefMap:           make(map[ssa.ValueID]ssa.ValueID),
		sbSave:               sbSave,
		saveBuf:              saveBuf,
		namedResCellSlots:    namedResCellSlots,
	}

	// Bind original OpParams on entryID.
	ob0 := fn.Block(0)
	for pos := range ob0.NumValues() {
		vid := ob0.ValueID(pos)
		v := fn.Value(vid)
		if v.Op() == goir.OpParam {
			pVal := fb.Param(int(v.AuxInt()))
			em.bindLocal(g.entryID, vid, pVal)
			em.origDefMap[vid] = pVal
		}
	}
	em.absGoIR[ssaPlan.memOut[g.entryID]] = mAfterEntry
	em.absGoIR[ssaPlan.memOut[g.dispatchID]] = mDispatch
	em.nodeVisited[g.entryID] = true
	em.nodeVisited[g.dispatchID] = true
	if g.defaultID >= 0 {
		em.nodeVisited[g.defaultID] = true
	}
	em.nodeWiredPreds[g.entrySegID] = append(em.nodeWiredPreds[g.entrySegID], resumeEdge{
		to:          g.entryID,
		slot:        g.nodes[g.entryID].succs[1].slot,
		origPredIdx: -1,
	})

	for _, nid := range g.rpoNodes {
		if nid == g.entryID || nid == g.dispatchID || nid == g.defaultID {
			continue
		}
		n := g.nodes[nid]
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
	if err := sbSave.finalize(em); err != nil {
		return err
	}

	// Remap VarDebug entries strictly to their original definitions in entryID
	// or rnSeg (never rnChildDone frame reloads), falling back to the defining
	// rnSeg's curDef only for simplified original OpPhis. Single-body functions
	// never contain recover() (checked by shouldUseSingleBody), so explicit
	// ResultSlots are unneeded and would violate GoIR's entry-block b0
	// requirement for allocations inside entrySeg.
	origPhiSeg := make(map[ssa.BlockID]int)
	origExitSegIdx := make(map[ssa.BlockID]int)
	origExitBlk := make(map[ssa.BlockID]ssa.BlockID)
	for _, nid := range g.rpoNodes {
		n := g.nodes[nid]
		if n.kind == rnSeg {
			if n.segIdx == 0 {
				origPhiSeg[n.origB] = nid
			}
			if prev, ok := origExitSegIdx[n.origB]; !ok || n.segIdx >= prev {
				origExitSegIdx[n.origB] = n.segIdx
				origExitBlk[n.origB] = n.fbBlock
			}
		}
	}
	remap := func(id ssa.ValueID) ssa.ValueID {
		if gid, ok := em.origDefMap[id]; ok && gid != ssa.NoValue {
			return gid
		}
		if origV := fn.Value(id); origV.Op() == goir.OpPhi {
			if nid, ok := origPhiSeg[origV.BlockID()]; ok {
				if av, ok := ssaPlan.curDef[nid][id]; ok {
					if gid := em.absGoIR[ssaPlan.deref(av)]; gid != ssa.NoValue {
						return gid
					}
				}
			}
		}
		return ssa.NoValue
	}
	lookupBlk := func(b ssa.BlockID) ssa.BlockID {
		if nb, ok := origExitBlk[b]; ok {
			return nb
		}
		return ssa.NoBlock
	}
	fn.RemapVarsWith(fb, remap, goir.RemapVarUpdateSimple(remap, lookupBlk))
	work.ReplaceFunc(fb)

	return buildSingleBodyResumeTrampoline(work, fn, plan, h)
}

func emitUndefRet(fb *goir.FuncBuilder, blk ssa.BlockID, sig goir.Type) {
	nRes := sig.NumResults()
	var rets []ssa.ValueID
	if nRes > 0 {
		rets = make([]ssa.ValueID, nRes)
		for ri := range nRes {
			rets[ri] = fb.AddUndef(blk, sig.ResultID(ri))
		}
	}
	fb.SetBlock(blk, goir.Ret(rets...))
}

// buildSingleBodyResumeTrampoline synthesizes the tiny package-private
// pkg.F$resume(tls, frame, retOut) -> int32 trampoline for a single-body
// lowered function:
//  1. Publishes tls.suspFrame = frame (zero safepoints before F clears it).
//  2. Calls pkg.F with zero/undef dummy arguments (tagged FlagNoInline during lowering).
//  3. Checks frame.Child != nil -> returns CoroSuspended (1).
//  4. Stores results into *retOut (if non-nil) and returns CoroDone (0).
func buildSingleBodyResumeTrampoline(
	work *goir.Package,
	fn goir.Func,
	plan *funcPlan,
	h *coroHelpers,
) error {
	fl := plan.layout
	fb := work.NewFuncBuilder(fl.resumeSym, h.resumeSigTID)
	fb.SetPolicy((fn.Policy() &^ goir.PolicyExported) | goir.PolicyNoInline | goir.PolicyWrapper | goir.PolicyCoroResume)
	fb.SetLoc(fn.Loc())

	b0 := fb.AddBlock()
	bSusp := fb.AddBlock()
	bDone := fb.AddBlock()

	m0 := fb.InitMem()
	pTLS := fb.Param(0)
	pFrameRaw := fb.Param(1)
	pRetOut := fb.Param(2)

	sig := fn.Sig()
	nParams := sig.NumParams()
	callArgs := make([]ssa.ValueID, nParams)
	for i := range nParams {
		ptID := sig.ParamID(i)
		if work.Type(ptID).HasPointers() {
			callArgs[i] = emitTypedZero(work, fb, b0, ptID)
		} else {
			callArgs[i] = fb.AddUndef(b0, ptID)
		}
	}

	tlsStruct := fb.Block(b0).AddOp(goir.OpConvert, h.tlsPtrTID, ssa.NoValue, 0, 0, h.tlsPtrTID, pTLS).ID()
	suspSlot := fb.Block(b0).AddOp(goir.OpFieldAddr, h.ptrTo(h.uptrTID), ssa.NoValue, 1, 0, 0, tlsStruct).ID()
	_, mSet := fb.Block(b0).AddMemOp(goir.OpStore, m0, 0, 0, 0, nil, suspSlot, pFrameRaw)

	nRes := sig.NumResults()
	var resTypes []goir.TypeID
	if nRes > 0 {
		resTypes = make([]goir.TypeID, nRes)
		for i := range nRes {
			resTypes[i] = sig.ResultID(i)
		}
	}
	symOrig := h.internSym(fn.Sym())
	callRes, mCall := fb.Block(b0).AddCall(mSet.ID(), symOrig, resTypes, callArgs...)

	hdrPtr := fb.Block(b0).AddOp(goir.OpConvert, h.hdrPtrTID, ssa.NoValue, 0, 0, h.hdrPtrTID, pFrameRaw).ID()
	childField := fb.Block(b0).AddOp(goir.OpFieldAddr, h.ptrTo(h.uptrTID), ssa.NoValue, 0, 0, 0, hdrPtr).ID()
	childRes, mChildLoad := fb.Block(b0).AddMemOp(goir.OpLoad, mCall.ID(), 0, 0, 0, []goir.TypeID{h.uptrTID}, childField)
	nilUptr := fb.AddConstNil(b0, h.uptrTID)
	isSusp := fb.Block(b0).AddOp(goir.OpCmpNE, h.boolTID, ssa.NoValue, 0, 0, 0, childRes[0].ID(), nilUptr).ID()
	fb.SetBlock(b0, goir.If(isSusp, bSusp, bDone))

	if plan.deferMayRecover {
		// If a deferred callee recovered during resume and rtWrapRecoveredSuspend
		// rewrote frame.Resume = rtForwardWrapResumePC (wrapping a suspended
		// post-recover defer or direct-unwind completion), return child.State
		// (0 for direct-completed wrap, 1 for suspended defer wrap).
		bNormalSusp := fb.AddBlock()
		bWrapStatus := fb.AddBlock()
		bsu := fb.Block(bSusp)
		resFld := bsu.AddOp(goir.OpFieldAddr, h.ptrTo(h.uintptrTID), ssa.NoValue, 1, 0, 0, hdrPtr).ID()
		curPCRes, mPC := bsu.AddMemOp(goir.OpLoad, mChildLoad.ID(), 0, 0, 0, []goir.TypeID{h.uintptrTID}, resFld)
		selfAddr := bsu.AddOp(goir.OpFuncAddr, h.resumeSigTID, ssa.NoValue, 0, h.internSym(fl.resumeSym), 0).ID()
		selfPC := bsu.AddOp(goir.OpConvert, h.uintptrTID, ssa.NoValue, 0, 0, h.uintptrTID, selfAddr).ID()
		samePC := bsu.AddOp(goir.OpCmpEQ, h.boolTID, ssa.NoValue, 0, 0, 0, curPCRes[0].ID(), selfPC).ID()
		fb.SetBlock(bSusp, goir.If(samePC, bNormalSusp, bWrapStatus))

		fb.SetBlock(bNormalSusp, goir.Ret(fb.AddConstInt(bNormalSusp, h.i32TID, int64(CoroSuspended))))

		bw := fb.Block(bWrapStatus)
		cHdr := bw.AddOp(goir.OpConvert, h.hdrPtrTID, ssa.NoValue, 0, 0, h.hdrPtrTID, childRes[0].ID()).ID()
		cStFld := bw.AddOp(goir.OpFieldAddr, h.ptrTo(h.i32TID), ssa.NoValue, 2, 0, 0, cHdr).ID()
		cStRes, _ := bw.AddMemOp(goir.OpLoad, mPC.ID(), 0, 0, 0, []goir.TypeID{h.i32TID}, cStFld)
		fb.SetBlock(bWrapStatus, goir.Ret(cStRes[0].ID()))
	} else {
		fb.SetBlock(bSusp, goir.Ret(fb.AddConstInt(bSusp, h.i32TID, int64(CoroSuspended))))
	}

	if nRes == 0 {
		fb.SetBlock(bDone, goir.Ret(fb.AddConstInt(bDone, h.i32TID, int64(CoroDone))))
	} else {
		rets := make([]ssa.ValueID, nRes)
		for i := range nRes {
			rets[i] = callRes[i].ID()
		}
		emitStoreRetOutAndDone(fb, bDone, mChildLoad.ID(), pRetOut, sig, rets, h)
	}

	work.AddFunc(fb)
	return nil
}
