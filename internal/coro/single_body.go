package coro

import (
	"fmt"
	"slices"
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
	singleBodyMaxHotLoopInsts = 64
	singleBodyMaxHotLoopSites = 3
)

// buildBaseOccupiedSyms snapshots all pre-existing function and global symbol
// names in pkg (plus deterministic $deferUnwind helper names for defer-bearing
// functions) into a read-only lookup set. Because allocateResumeSym never
// mutates this set, resume symbol allocation is strictly deterministic,
// idempotent across repeated FrameAnalyzer.Analyze calls, order-independent
// across functions, and identical between FrameAnalyzer and LowerInto.
func buildBaseOccupiedSyms(pkg *goir.Package) map[string]bool {
	if pkg == nil {
		return nil
	}
	occ := make(map[string]bool, pkg.NumFuncs()+pkg.NumGlobals())
	for fi := range pkg.NumFuncs() {
		fn := pkg.FuncAt(fi)
		if !fn.Valid() {
			continue
		}
		sym := fn.Sym()
		occ[sym] = true
		if fn.IsDefined() && fn.HasFeature(goir.FeatHasDefer) {
			occ[sym+DeferUnwindSymSuffix] = true
		}
	}
	for gi := range pkg.NumGlobals() {
		if sym := pkg.Global(gi).Sym; sym != "" {
			occ[sym] = true
		}
	}
	return occ
}

// allocateResumeSym chooses a canonical, non-colliding companion resume symbol
// for ownerSym using the read-only baseOccupied snapshot of pkg's functions and
// globals. Rejecting any candidate whose exact name, "$resume"-stripped stem,
// or "$sb$resume"-stripped stem belongs to another occupied symbol guarantees
// global injectivity across all owners in pkg with zero query-order dependence.
func allocateResumeSym(baseOccupied map[string]bool, ownerSym string, singleBody bool) string {
	suffix := ResumeSymSuffix
	if singleBody {
		suffix = SingleBodyResumeSymSuffix
	}
	cand := ownerSym + suffix
	collides := func(sym string) bool {
		if baseOccupied[sym] {
			return true
		}
		if stem, ok := strings.CutSuffix(sym, ResumeSymSuffix); ok && stem != ownerSym && baseOccupied[stem] {
			return true
		}
		if stem, ok := strings.CutSuffix(sym, SingleBodyResumeSymSuffix); ok && stem != ownerSym && baseOccupied[stem] {
			return true
		}
		return false
	}
	for idx := 1; collides(cand); idx++ {
		cand = fmt.Sprintf("%s$c%d%s", ownerSym, idx, suffix)
	}
	return cand
}

// applySingleBodyLayout checks whether fn should use single-body lowering and,
// when selected, marks plan.layout as single-body with a non-colliding
// "$sb$resume" symbol. Shared by FrameAnalyzer.Analyze and LowerInto.
func applySingleBodyLayout(pkg *goir.Package, baseOccupied map[string]bool, fn goir.Func, plan *funcPlan) bool {
	if !shouldUseSingleBody(pkg, fn, plan) {
		return false
	}
	plan.layout.isSingleBody = true
	plan.layout.resumeSym = allocateResumeSym(baseOccupied, fn.Sym(), true)
	return true
}

func shouldUseSingleBody(work *goir.Package, fn goir.Func, plan *funcPlan) bool {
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
	if plan.deferUnwindSym != "" && fn.NumResultSlots() > 0 && coroDeferMayRecover(work, plan.deferUnwindSym) {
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
	if plan.deferUnwindSym != "" && totalInsts < singleBodyDeferMinInsts {
		return false
	}
	if plan.layout.HasLoopSuspend() {
		// Keep loop-suspending functions (up to 20 sites) on dual-body lowering
		// so hot loop CFGs stay 100% reducible for LLVM loop optimizations and
		// register allocation; their cold $resume bodies use Cold+MinSize.
		return len(plan.sites) > 20
	}
	if len(plan.sites) >= 2 {
		return totalInsts >= singleBodyMultiSiteMinInsts
	}
	return totalInsts >= singleBodyMinInsts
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

func buildSingleBodyGraph(fn goir.Func, plan *funcPlan) *resumeGraph {
	nSites := len(plan.sites)
	var nodes []*resumeNode
	addNode := func(n *resumeNode) int {
		n.id = len(nodes)
		nodes = append(nodes, n)
		return n.id
	}

	entryID := addNode(&resumeNode{kind: rnEntry, endSiteIdx: -1})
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

	entrySegID := getOrAddSeg(0, 0)
	link(entryID, dispatchID, -1)
	link(entryID, entrySegID, -1)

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
		entryID:      entryID,
		entrySegID:   entrySegID,
		dispatchID:   dispatchID,
		defaultID:    defaultID,
		childDoneIDs: childDoneIDs,
		rpoNodes:     computeAbstractRPO(nodes, entryID),
	}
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
) error {
	fl := plan.layout
	nSites := len(plan.sites)

	g := buildSingleBodyGraph(fn, plan)
	ssaPlan, err := planResumeSSAImpl(fn, plan, g, true)
	if err != nil {
		return err
	}

	fb := fn.CloneInto(work)
	fb.ResetCFG()
	fn.CopyInlSites(fb)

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
	if plan.deferUnwindSym != "" && fn.NumResultSlots() > 0 && coroDeferMayRecover(work, plan.deferUnwindSym) {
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

	if plan.deferUnwindSym != "" && plan.deferStateVal != ssa.NoValue {
		if stSlot, ok := plan.valToSlot[plan.deferStateVal]; ok {
			stTID := fn.Value(plan.deferStateVal).TypeID()
			symResUnwind := buildResumeUnwindFunc(work, fn, h, plan.deferUnwindSym, stTID)
			var stVal ssa.ValueID
			if plan.deferStateInline {
				stVal = fb.Block(bDisp).AddOp(goir.OpFieldAddr, stTID, ssa.NoValue, int64(4+stSlot), 0, 0, inFramePtr).ID()
			} else {
				stVal, mCur = emitLoadSlot(h, fb, bDisp, mCur, inFramePtr, stSlot, slotTIDs[stSlot], stTID, plan.slotCast[stSlot])
			}
			_, mPush := fb.Block(bDisp).AddMemOp(goir.OpDeferPush, mCur, 0, symResUnwind, 0, nil, tlsRaw, inFrameRaw, stVal)
			mCur = mPush.ID()
		}
	}

	// Allocate transient retSlot(s) inside bDisp so the sync fast path executes
	// zero retSlot memset instructions.
	siteRetSlotPtr, siteRetSlotType, siteRetSlotAllocType, mAfterSlots := allocResumeRetSlots(work, fb, bDisp, mCur, plan, h)
	mCur = mAfterSlots

	var stateVal ssa.ValueID
	if nSites > 1 {
		stateRes, mStateLoad := fb.Block(bDisp).AddMemOp(goir.OpLoad, mCur, 0, 0, 0, []goir.TypeID{h.i32TID}, stateField)
		stateVal = stateRes[0].ID()
		mCur = mStateLoad.ID()
	}
	if g.defaultID >= 0 {
		fb.SetBlock(g.nodes[g.defaultID].fbBlock, goir.Unreachable())
	}

	bDrive, retSlotArg := emitRetSlotPreDriveSwitch(fb, bDisp, g, fl, stateVal, siteRetSlotPtr, h)
	bd := fb.Block(bDrive)
	childRes, mChildLoad := bd.AddMemOp(goir.OpLoad, mCur, 0, 0, 0, []goir.TypeID{h.uptrTID}, childField)
	childVal := childRes[0].ID()
	childHdr := bd.AddOp(goir.OpConvert, h.hdrPtrTID, ssa.NoValue, 0, 0, h.hdrPtrTID, childVal)
	childResumePtr := bd.AddOp(goir.OpFieldAddr, h.ptrTo(h.uintptrTID), ssa.NoValue, 1, 0, 0, childHdr.ID())
	childPCRes, mPCLoad := bd.AddMemOp(goir.OpLoad, mChildLoad.ID(), 0, 0, 0, []goir.TypeID{h.uintptrTID}, childResumePtr.ID())
	childResumeFn := bd.AddOp(goir.OpConvert, h.resumeSigTID, ssa.NoValue, 0, 0, h.resumeSigTID, childPCRes[0].ID())

	statusRes, mInv := bd.AddMemOp(goir.OpCallIndirect, mPCLoad.ID(), 0, 0, 0, []goir.TypeID{h.i32TID},
		childResumeFn.ID(), tlsRaw, childVal, retSlotArg)
	statusRes[0].Arg(0).AddFlags(goir.FlagDirectCall)
	cDone := fb.AddConstInt(bDrive, h.i32TID, int64(CoroDone))
	isResusp := bd.AddOp(goir.OpCmpNE, h.boolTID, ssa.NoValue, 0, 0, 0, statusRes[0].ID(), cDone).ID()

	bResusp := fb.AddBlock()
	bDoneCommon := fb.AddBlock()
	fb.SetBlock(bDrive, goir.If(isResusp, bResusp, bDoneCommon))

	// Child re-suspended (status != 0): inFramePtr.Child remains non-nil, so
	// returning undef immediately signals CoroSuspended to F$resume.
	emitUndefRet(fb, bResusp, fn.Sig())

	// Holder-Unlinks-Before-Free: store inFramePtr.Child = nil FIRST, free SECOND.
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
	symResume := h.internSym(fl.resumeSym)

	sbSave := newSingleBodySaveCollector(fb, fn, plan, h, framePtrTID, slotTIDs, symResume, suspSlot, inFrameRaw, inFramePtr)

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
		sbSave:               sbSave,
		namedResCellSlots:    namedResCellSlots,
	}

	// Bind original OpParams on entryID.
	ob0 := fn.Block(0)
	for pos := range ob0.NumValues() {
		vid := ob0.ValueID(pos)
		v := fn.Value(vid)
		if v.Op() == goir.OpParam {
			em.bindLocal(g.entryID, vid, fb.Param(int(v.AuxInt())))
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

	// Remap VarDebug entries uniquely defined in entryID or entrySeg.
	// Single-body functions never contain recover() (checked by
	// shouldUseSingleBody), so explicit ResultSlots are unneeded and would
	// violate GoIR's entry-block b0 requirement for allocations inside entrySeg.
	remap := func(id ssa.ValueID) ssa.ValueID {
		if av, ok := ssaPlan.curDef[g.entryID][id]; ok {
			if gid := em.absGoIR[ssaPlan.deref(av)]; gid != ssa.NoValue {
				return gid
			}
		}
		if av, ok := ssaPlan.curDef[g.entrySegID][id]; ok {
			if gid := em.absGoIR[ssaPlan.deref(av)]; gid != ssa.NoValue {
				return gid
			}
		}
		return ssa.NoValue
	}
	fn.RemapVars(fb, remap)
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

	if plan.deferUnwindSym != "" && coroDeferMayRecover(work, plan.deferUnwindSym) {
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
		nilRet := fb.AddConstNil(bDone, h.uptrTID)
		hasOut := fb.Block(bDone).AddOp(goir.OpCmpNE, h.boolTID, ssa.NoValue, 0, 0, 0, pRetOut, nilRet).ID()
		bStore := fb.AddBlock()
		bRetDone := fb.AddBlock()
		fb.SetBlock(bDone, goir.If(hasOut, bStore, bRetDone))

		bs := fb.Block(bStore)
		mSt := mChildLoad.ID()
		if nRes == 1 {
			rPtrTID := h.ptrTo(resTypes[0])
			typedOut := bs.AddOp(goir.OpConvert, rPtrTID, ssa.NoValue, 0, 0, rPtrTID, pRetOut).ID()
			_, mNext := bs.AddMemOp(goir.OpStore, mSt, 0, 0, 0, nil, typedOut, callRes[0].ID())
			mSt = mNext.ID()
		} else {
			stTID := h.multiRetStructType(resTypes)
			stPtrTID := h.ptrTo(stTID)
			typedOut := bs.AddOp(goir.OpConvert, stPtrTID, ssa.NoValue, 0, 0, stPtrTID, pRetOut).ID()
			for i := range nRes {
				fPtr := bs.AddOp(goir.OpFieldAddr, h.ptrTo(resTypes[i]), ssa.NoValue, int64(i), 0, 0, typedOut).ID()
				_, mNext := bs.AddMemOp(goir.OpStore, mSt, 0, 0, 0, nil, fPtr, callRes[i].ID())
				mSt = mNext.ID()
			}
		}
		fb.SetBlock(bStore, goir.Plain(bRetDone))
		fb.SetBlock(bRetDone, goir.Ret(fb.AddConstInt(bRetDone, h.i32TID, int64(CoroDone))))
	}

	work.AddFunc(fb)
	return nil
}
