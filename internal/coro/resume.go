package coro

import (
	"fmt"

	"github.com/xgo-dev/llgo/internal/bitvec"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

type segKey struct {
	origB  ssa.BlockID
	segIdx int
}

type resumeEdge struct {
	to          int // index into nodes slice
	origPredIdx int // >= 0 for original CFG edges into segIdx==0; -1 otherwise
}

type resumeNodeKind uint8

const (
	rnDispatch resumeNodeKind = iota
	rnDefault
	rnResumeEntry
	rnChildResusp
	rnChildDone
	rnSeg
)

type resumeNode struct {
	id         int
	kind       resumeNodeKind
	siteIdx    int         // valid for rnResumeEntry, rnChildResusp, rnChildDone
	origB      ssa.BlockID // valid for rnSeg
	segIdx     int         // valid for rnSeg (0..len(sitesInBlock))
	startPos   int         // inclusive instruction index in origB (rnSeg)
	endPos     int         // inclusive instruction index in origB (rnSeg; -1 if empty)
	endSiteIdx int         // >= 0 if rnSeg ends at a suspend site; -1 if it ends with origB's terminator
	succs      []resumeEdge
	preds      []resumeEdge // edge.to holds predecessor node ID; origPredIdx holds original pred index
	fbBlock    ssa.BlockID
}

// valScope is a parent-linked overlay mapping original SSA ValueIDs to their
// lowered ValueIDs in pkg.F$resume so single-predecessor segments inherit their
// predecessor's environment in O(1) without deep-copying live maps.
type valScope struct {
	parent *valScope
	vals   map[ssa.ValueID]ssa.ValueID
}

func newValScope(parent *valScope, hint int) *valScope {
	var m map[ssa.ValueID]ssa.ValueID
	if hint > 0 {
		m = make(map[ssa.ValueID]ssa.ValueID, hint)
	}
	return &valScope{parent: parent, vals: m}
}

func (s *valScope) get(id ssa.ValueID) (ssa.ValueID, bool) {
	for cur := s; cur != nil; cur = cur.parent {
		if cur.vals != nil {
			if v, ok := cur.vals[id]; ok {
				return v, true
			}
		}
	}
	return ssa.NoValue, false
}

func (s *valScope) set(id, val ssa.ValueID) {
	if s.vals == nil {
		s.vals = make(map[ssa.ValueID]ssa.ValueID)
	}
	s.vals[id] = val
}

type livePhiEntry struct {
	origVal ssa.ValueID
	newPhi  ssa.ValueID
	isOrig  bool // true for origPhisOf[nid] (uses origPredIdx); false for segLiveIn
}

type resumeGraph struct {
	nodes          []*resumeNode
	dispatchID     int
	defaultID      int
	resumeEntryIDs []int
	childResuspIDs []int
	childDoneIDs   []int
	rpoNodes       []int
}

type resumeSegLiveness struct {
	origPhisOf [][]ssa.ValueID
	origPhiSet []map[ssa.ValueID]bool
	segLiveIn  []bitvec.BitVec
}

// resumeEmitter holds per-function emission state while building pkg.F$resume
// across resume.go (dispatch & return) and suspend_site.go (per-site prelude,
// child reload, segment body, and re-suspension).
type resumeEmitter struct {
	work     *goir.Package
	fn       goir.Func
	plan     *funcPlan
	h        *coroHelpers
	fb       *goir.FuncBuilder
	slotTIDs []goir.TypeID

	g  *resumeGraph
	lv *resumeSegLiveness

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
	nodeVisited    []bool
	nodeOutMem     []ssa.ValueID
	nodeOutVal     []*valScope
	nodeMemPhi     []ssa.ValueID
	nodeDataPhis   [][]livePhiEntry
	nodeWiredPreds [][]resumeEdge

	siteChildVal     []ssa.ValueID
	siteRetSlotPtr   []ssa.ValueID
	siteRetStructTID []goir.TypeID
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

func (e *resumeEmitter) lookupVal(valEnv *valScope, origID ssa.ValueID) (ssa.ValueID, error) {
	if id, ok := valEnv.get(origID); ok {
		return id, nil
	}
	id, ok, err := e.getGlobalRemat(origID)
	if err != nil {
		return ssa.NoValue, err
	}
	if ok {
		return id, nil
	}
	return ssa.NoValue, fmt.Errorf("coro: %s$resume missing SSA binding for %s", e.fn.Sym(), origID)
}

func (e *resumeEmitter) buildBackEdgePhis(tgtID int, origPredIdx int, curMem ssa.ValueID, valEnv *valScope) ([]goir.PhiIncoming, error) {
	var incomings []goir.PhiIncoming
	if e.nodeMemPhi[tgtID] != ssa.NoValue {
		incomings = append(incomings, goir.PhiIncoming{
			Phi:   e.nodeMemPhi[tgtID],
			Value: curMem,
		})
	}
	for _, pe := range e.nodeDataPhis[tgtID] {
		var v ssa.ValueID
		var err error
		if pe.isOrig {
			origArg := e.fn.Value(pe.origVal).ArgID(origPredIdx)
			v, err = e.lookupVal(valEnv, origArg)
		} else {
			v, err = e.lookupVal(valEnv, pe.origVal)
		}
		if err != nil {
			return nil, err
		}
		incomings = append(incomings, goir.PhiIncoming{
			Phi:   pe.newPhi,
			Value: v,
		})
	}
	return incomings, nil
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

	// 1 & 2. Build abstract post-suspend segment graph and compute its RPO.
	g := buildResumeGraph(fn, plan)

	// 3. Compute exact backward live-in sets and active original Phis across segments.
	lv := computeResumeSegLiveness(fn, plan, g)

	// 4. Create FuncBuilder for package-private pkg.F$resume(tls, frame, retOut) -> int32.
	fb := work.NewFuncBuilder(fl.resumeSym, h.resumeSigTID)
	// Internal package-private policy: strip PolicyExported; set PolicyNoInline
	// when classified ResumeOptColdMinSize (Stage 6 lowers FrameLayout.ResumeOpt
	// to lir.AttrCold | lir.AttrOptSize).
	resPolicy := fn.Policy() &^ goir.PolicyExported
	if fl.ResumeCold() {
		resPolicy |= goir.PolicyNoInline
	}
	fb.SetPolicy(resPolicy)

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

	tlsStruct := fb.Block(b0).AddOp(goir.OpConvert, h.tlsPtrTID, ssa.NoValue, 0, 0, h.tlsPtrTID, pTLS).ID()
	suspSlot := fb.Block(b0).AddOp(goir.OpFieldAddr, h.ptrTo(h.uptrTID), ssa.NoValue, 1, 0, 0, tlsStruct).ID()
	framePtr := fb.Block(b0).AddOp(goir.OpConvert, framePtrTID, ssa.NoValue, 0, 0, framePtrTID, pFrameRaw).ID()
	childField := fb.Block(b0).AddOp(goir.OpFieldAddr, h.ptrTo(h.uptrTID), ssa.NoValue, 0, 0, 0, framePtr).ID()
	stateField := fb.Block(b0).AddOp(goir.OpFieldAddr, h.ptrTo(h.i32TID), ssa.NoValue, 2, 0, 0, framePtr).ID()

	stateRes, mStateLoad := fb.Block(b0).AddMemOp(goir.OpLoad, m0, 0, 0, 0, []goir.TypeID{h.i32TID}, stateField)
	mDispatch := mStateLoad.ID()

	swCases := make([]goir.SwitchCase, nSites)
	for si := range nSites {
		swCases[si] = goir.SwitchCase{
			Value:  int64(fl.Sites[si].StateID),
			Target: g.nodes[g.resumeEntryIDs[si]].fbBlock,
		}
	}
	fb.SetBlock(b0, goir.Switch(stateRes[0].ID(), g.nodes[g.defaultID].fbBlock, swCases...))
	fb.SetBlock(g.nodes[g.defaultID].fbBlock, goir.Unreachable())

	em := &resumeEmitter{
		work:             work,
		fn:               fn,
		plan:             plan,
		h:                h,
		fb:               fb,
		slotTIDs:         slotTIDs,
		g:                g,
		lv:               lv,
		b0:               b0,
		m0:               m0,
		mDispatch:        mDispatch,
		pTLS:             pTLS,
		pRetOut:          pRetOut,
		suspSlot:         suspSlot,
		framePtr:         framePtr,
		childField:       childField,
		stateField:       stateField,
		globalValMap:     make(map[ssa.ValueID]ssa.ValueID),
		nodeVisited:      make([]bool, len(g.nodes)),
		nodeOutMem:       make([]ssa.ValueID, len(g.nodes)),
		nodeOutVal:       make([]*valScope, len(g.nodes)),
		nodeMemPhi:       make([]ssa.ValueID, len(g.nodes)),
		nodeDataPhis:     make([][]livePhiEntry, len(g.nodes)),
		nodeWiredPreds:   make([][]resumeEdge, len(g.nodes)),
		siteChildVal:     make([]ssa.ValueID, nSites),
		siteRetSlotPtr:   make([]ssa.ValueID, nSites),
		siteRetStructTID: make([]goir.TypeID, nSites),
	}
	em.nodeVisited[g.dispatchID] = true
	em.nodeVisited[g.defaultID] = true

	// 5. Emit all remaining nodes in RPO order.
	for _, nid := range g.rpoNodes {
		if nid == g.dispatchID || nid == g.defaultID {
			continue
		}
		n := g.nodes[nid]
		var err error
		switch n.kind {
		case rnResumeEntry:
			em.emitResumeEntry(n)
		case rnChildResusp:
			em.emitChildResuspend(n)
		case rnChildDone:
			err = em.emitChildDone(n)
		case rnSeg:
			err = em.emitResumeSegment(n)
		}
		if err != nil {
			return err
		}
	}

	work.AddFunc(fb)
	return nil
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
	defaultID := addNode(&resumeNode{kind: rnDefault, endSiteIdx: -1})

	resumeEntryIDs := make([]int, nSites)
	childResuspIDs := make([]int, nSites)
	childDoneIDs := make([]int, nSites)
	for si := range nSites {
		resumeEntryIDs[si] = addNode(&resumeNode{kind: rnResumeEntry, siteIdx: si, endSiteIdx: -1})
		childResuspIDs[si] = addNode(&resumeNode{kind: rnChildResusp, siteIdx: si, endSiteIdx: -1})
		childDoneIDs[si] = addNode(&resumeNode{kind: rnChildDone, siteIdx: si, endSiteIdx: -1})
	}

	// Lazily create reachable rnSeg nodes starting from every resume continuation.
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
		nodes[from].succs = append(nodes[from].succs, resumeEdge{to: to, origPredIdx: origPredIdx})
		nodes[to].preds = append(nodes[to].preds, resumeEdge{to: from, origPredIdx: origPredIdx})
	}

	// Wire dispatch -> default + resumeEntry[0..K-1] -> (childResusp, childDone) -> continuation seg.
	link(dispatchID, defaultID, -1)
	for si := range nSites {
		link(dispatchID, resumeEntryIDs[si], -1)
		link(resumeEntryIDs[si], childResuspIDs[si], -1)
		link(resumeEntryIDs[si], childDoneIDs[si], -1)

		s := &plan.sites[si]
		blockSites := plan.sitesByBlock[s.block]
		posInBlock := 0
		for j, bsi := range blockSites {
			if bsi == si {
				posInBlock = j
				break
			}
		}
		contID := getOrAddSeg(s.block, posInBlock+1)
		link(childDoneIDs[si], contID, -1)
	}

	// Expand reachable rnSeg nodes along post-suspend CFG edges.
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
		nodes:          nodes,
		dispatchID:     dispatchID,
		defaultID:      defaultID,
		resumeEntryIDs: resumeEntryIDs,
		childResuspIDs: childResuspIDs,
		childDoneIDs:   childDoneIDs,
		rpoNodes:       computeAbstractRPO(nodes, dispatchID),
	}
}

func computeResumeSegLiveness(fn goir.Func, plan *funcPlan, g *resumeGraph) *resumeSegLiveness {
	fl := plan.layout
	nodes := g.nodes
	rpoNodes := g.rpoNodes
	nOrigVals := fn.NumValues()
	isResumeDataTracked := func(vid ssa.ValueID) bool {
		return isSpillTrackedValue(fn, vid, plan.uncondRemat)
	}

	origPhisOf := make([][]ssa.ValueID, len(nodes))
	origPhiSet := make([]map[ssa.ValueID]bool, len(nodes))
	activeOrigPhi := make([]map[ssa.ValueID]bool, len(nodes))
	segDef := make([]bitvec.BitVec, len(nodes))
	segRawUse := make([]bitvec.BitVec, len(nodes))
	segLiveIn := make([]bitvec.BitVec, len(nodes))
	segLiveOut := make([]bitvec.BitVec, len(nodes))

	for _, nid := range rpoNodes {
		n := nodes[nid]
		segDef[nid] = bitvec.New(int32(nOrigVals))
		segRawUse[nid] = bitvec.New(int32(nOrigVals))
		segLiveIn[nid] = bitvec.New(int32(nOrigVals))
		segLiveOut[nid] = bitvec.New(int32(nOrigVals))

		switch n.kind {
		case rnChildDone:
			s := &plan.sites[n.siteIdx]
			if s.resultsUsed {
				for _, rp := range s.resultProjs {
					if isResumeDataTracked(rp) {
						segDef[nid].Set(int32(rp))
					}
				}
			}
			for _, lv := range fl.Sites[n.siteIdx].LiveAcross {
				if isResumeDataTracked(lv) {
					segDef[nid].Set(int32(lv))
				}
			}
			for _, rv := range s.rematValues {
				if isResumeDataTracked(rv) {
					segDef[nid].Set(int32(rv))
				}
			}
		case rnSeg:
			ob := fn.Block(n.origB)
			if n.segIdx == 0 {
				for pos := range ob.NumValues() {
					vid := ob.ValueID(pos)
					v := fn.Value(vid)
					if v.Op() != goir.OpPhi {
						break
					}
					if isResumeDataTracked(vid) {
						origPhisOf[nid] = append(origPhisOf[nid], vid)
						if origPhiSet[nid] == nil {
							origPhiSet[nid] = make(map[ssa.ValueID]bool)
							activeOrigPhi[nid] = make(map[ssa.ValueID]bool)
						}
						origPhiSet[nid][vid] = true
					}
				}
			}
			for pos := n.startPos; pos <= n.endPos && pos < ob.NumValues(); pos++ {
				vid := ob.ValueID(pos)
				v := fn.Value(vid)
				if v.Op() == goir.OpInitMem || v.Op() == goir.OpParam || v.Op() == goir.OpPhi {
					continue
				}
				for ai := range v.NumArgs() {
					arg := v.ArgID(ai)
					if isResumeDataTracked(arg) && !segDef[nid].Get(int32(arg)) {
						segRawUse[nid].Set(int32(arg))
					}
				}
				if isResumeDataTracked(vid) {
					segDef[nid].Set(int32(vid))
				}
			}
			if n.endSiteIdx >= 0 {
				for _, lv := range fl.Sites[n.endSiteIdx].LiveAcross {
					if isResumeDataTracked(lv) && !segDef[nid].Get(int32(lv)) {
						segRawUse[nid].Set(int32(lv))
					}
				}
			} else {
				for ci := range ob.NumControls() {
					ctrl := ob.Control(ci)
					if isResumeDataTracked(ctrl) && !segDef[nid].Get(int32(ctrl)) {
						segRawUse[nid].Set(int32(ctrl))
					}
				}
			}
			for _, pid := range origPhisOf[nid] {
				if segRawUse[nid].Get(int32(pid)) {
					activeOrigPhi[nid][pid] = true
				}
				segDef[nid].Set(int32(pid))
			}
			segLiveIn[nid].AndNot(segRawUse[nid], segDef[nid])
		}
	}

	tmpOut := bitvec.New(int32(nOrigVals))
	tmpIn := bitvec.New(int32(nOrigVals))
	changed := true
	for changed {
		changed = false
		for i := len(rpoNodes) - 1; i >= 0; i-- {
			nid := rpoNodes[i]
			n := nodes[nid]
			if n.kind != rnSeg && n.kind != rnChildDone {
				continue
			}
			tmpOut.Clear()
			for _, edge := range n.succs {
				s := edge.to
				tmpOut.Or(tmpOut, segLiveIn[s])
				if len(origPhisOf[s]) > 0 && edge.origPredIdx >= 0 {
					for _, pid := range origPhisOf[s] {
						if !activeOrigPhi[s][pid] {
							continue
						}
						arg := fn.Value(pid).ArgID(edge.origPredIdx)
						if isResumeDataTracked(arg) {
							tmpOut.Set(int32(arg))
						}
					}
				}
			}
			for _, pid := range origPhisOf[nid] {
				if !activeOrigPhi[nid][pid] && (segRawUse[nid].Get(int32(pid)) || tmpOut.Get(int32(pid))) {
					activeOrigPhi[nid][pid] = true
					changed = true
				}
			}
			tmpIn.Or(segRawUse[nid], tmpOut)
			tmpIn.AndNot(tmpIn, segDef[nid])
			if !bvEqual(segLiveOut[nid], tmpOut) {
				segLiveOut[nid].Copy(tmpOut)
				changed = true
			}
			if !bvEqual(segLiveIn[nid], tmpIn) {
				segLiveIn[nid].Copy(tmpIn)
				changed = true
			}
		}
	}
	for _, nid := range rpoNodes {
		if len(origPhisOf[nid]) == 0 {
			continue
		}
		kept := origPhisOf[nid][:0]
		for _, pid := range origPhisOf[nid] {
			if activeOrigPhi[nid][pid] {
				kept = append(kept, pid)
			}
		}
		origPhisOf[nid] = kept
	}

	return &resumeSegLiveness{
		origPhisOf: origPhisOf,
		origPhiSet: origPhiSet,
		segLiveIn:  segLiveIn,
	}
}

// emitResumeReturn lowers an original BlockRet inside pkg.F$resume:
//   - For void functions: returns CoroDone (0) immediately without self-free.
//   - For non-void functions: checks retOut != nil, stores final Go result(s)
//     into *retOut ONLY when retOut != nil, and returns CoroDone (0) without
//     self-freeing frame (Holder-Unlinks-Before-Free contract).
func emitResumeReturn(
	fb *goir.FuncBuilder,
	blk ssa.BlockID,
	curMem ssa.ValueID,
	pRetOut ssa.ValueID,
	fn goir.Func,
	ob goir.Block,
	h *coroHelpers,
	mapVal func(ssa.ValueID) (ssa.ValueID, error),
) error {
	sig := fn.Sig()
	nRes := sig.NumResults()
	if nRes == 0 {
		cDone := fb.AddConstInt(blk, h.i32TID, int64(CoroDone))
		fb.SetBlock(blk, goir.Ret(cDone))
		return nil
	}

	rets := make([]ssa.ValueID, nRes)
	for i := range nRes {
		v, err := mapVal(ob.Control(i))
		if err != nil {
			return err
		}
		rets[i] = v
	}

	nilPtr := fb.AddConstNil(blk, h.uptrTID)
	hasRetOut := fb.Block(blk).AddOp(goir.OpCmpNE, h.boolTID, ssa.NoValue, 0, 0, 0, pRetOut, nilPtr).ID()

	bStore := fb.AddBlock()
	bDone := fb.AddBlock()
	fb.SetBlock(blk, goir.If(hasRetOut, bStore, bDone))

	bs := fb.Block(bStore)
	mStore := curMem
	if nRes == 1 {
		rPtrTID := h.ptrTo(sig.ResultID(0))
		typedOut := bs.AddOp(goir.OpConvert, rPtrTID, ssa.NoValue, 0, 0, rPtrTID, pRetOut)
		_, mNext := bs.AddMemOp(goir.OpStore, mStore, 0, 0, 0, nil, typedOut.ID(), rets[0])
		mStore = mNext.ID()
	} else {
		resTypes := make([]goir.TypeID, nRes)
		for i := range nRes {
			resTypes[i] = sig.ResultID(i)
		}
		stTID := h.multiRetStructType(resTypes)
		stPtrTID := h.ptrTo(stTID)
		typedOut := bs.AddOp(goir.OpConvert, stPtrTID, ssa.NoValue, 0, 0, stPtrTID, pRetOut)
		for i := range nRes {
			fPtr := bs.AddOp(goir.OpFieldAddr, h.ptrTo(resTypes[i]), ssa.NoValue, int64(i), 0, 0, typedOut.ID())
			_, mNext := bs.AddMemOp(goir.OpStore, mStore, 0, 0, 0, nil, fPtr.ID(), rets[i])
			mStore = mNext.ID()
		}
	}
	fb.SetBlock(bStore, goir.Plain(bDone))

	// bDone performs no memory operations, so no dead memory OpPhi is emitted.
	cDone := fb.AddConstInt(bDone, h.i32TID, int64(CoroDone))
	fb.SetBlock(bDone, goir.Ret(cDone))
	return nil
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

func bvEqual(a, b bitvec.BitVec) bool {
	if a.N != b.N || len(a.B) != len(b.B) {
		return false
	}
	for i := range a.B {
		if a.B[i] != b.B[i] {
			return false
		}
	}
	return true
}
