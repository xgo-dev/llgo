package coro

import (
	"fmt"
	"slices"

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

	// 1. Build the abstract segment graph of all post-suspend reachable nodes.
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
			// Ends at a suspend site: fast non-suspending path continues to segIdx+1.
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

	// 2. Compute RPO of the abstract resume graph rooted at dispatchID.
	rpoNodes := computeAbstractRPO(nodes, dispatchID)

	// 3. Compute exact backward live-in sets of original SSA values across segments.
	//    Unconditionally rematerializable values and zero-sized values live in b0.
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
				// Re-suspension at endSiteIdx spills LiveAcross values.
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
			// Mark original Phis defined in segDef AFTER collecting segRawUse so
			// direct uses inside nid activate those Phis immediately.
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
	// Prune inactive original Phis so dead Phis are never emitted in $resume.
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
	for _, nid := range rpoNodes {
		nodes[nid].fbBlock = fb.AddBlock()
	}

	// Populate b0 (dispatch): params, typed tls/frame, hoisted uncond constants,
	// state load, and BlockSwitch to bResumeEntry[0..K-1].
	b0 := nodes[dispatchID].fbBlock
	m0 := fb.InitMem()
	pTLS := fb.Param(0)
	pFrameRaw := fb.Param(1)
	pRetOut := fb.Param(2)

	tlsStruct := fb.Block(b0).AddOp(goir.OpConvert, h.tlsPtrTID, ssa.NoValue, 0, 0, h.tlsPtrTID, pTLS).ID()
	suspSlot := fb.Block(b0).AddOp(goir.OpFieldAddr, h.ptrTo(h.uptrTID), ssa.NoValue, 1, 0, 0, tlsStruct).ID()
	framePtr := fb.Block(b0).AddOp(goir.OpConvert, framePtrTID, ssa.NoValue, 0, 0, framePtrTID, pFrameRaw).ID()
	childField := fb.Block(b0).AddOp(goir.OpFieldAddr, h.ptrTo(h.uptrTID), ssa.NoValue, 0, 0, 0, framePtr).ID()
	stateField := fb.Block(b0).AddOp(goir.OpFieldAddr, h.ptrTo(h.i32TID), ssa.NoValue, 2, 0, 0, framePtr).ID()

	// Pre-materialize any unconditionally rematerializable (constants, symbol addrs)
	// and zero-sized original values once in dominating b0 on demand.
	globalValMap := make(map[ssa.ValueID]ssa.ValueID)
	getGlobalRemat := func(origID ssa.ValueID) (ssa.ValueID, bool, error) {
		if id, ok := globalValMap[origID]; ok {
			return id, true, nil
		}
		v := fn.Value(origID)
		if plan.uncondRemat[origID] {
			newID, _, err := cloneInstruction(work, fb, b0, v, m0, false, nil)
			if err != nil {
				return ssa.NoValue, false, err
			}
			globalValMap[origID] = newID
			return newID, true, nil
		}
		if !v.IsMemory() && v.Type().Valid() && !v.Type().IsTuple() && v.Type().Kind() != goir.TypeVoid && v.Type().Size() == 0 {
			z := emitTypedZero(work, fb, b0, v.TypeID())
			globalValMap[origID] = z
			return z, true, nil
		}
		return ssa.NoValue, false, nil
	}

	stateRes, mStateLoad := fb.Block(b0).AddMemOp(goir.OpLoad, m0, 0, 0, 0, []goir.TypeID{h.i32TID}, stateField)
	mDispatch := mStateLoad.ID()

	swCases := make([]goir.SwitchCase, nSites)
	for si := range nSites {
		swCases[si] = goir.SwitchCase{
			Value:  int64(fl.Sites[si].StateID),
			Target: nodes[resumeEntryIDs[si]].fbBlock,
		}
	}
	fb.SetBlock(b0, goir.Switch(stateRes[0].ID(), nodes[defaultID].fbBlock, swCases...))

	// Emit unreachable default block.
	fb.SetBlock(nodes[defaultID].fbBlock, goir.Unreachable())

	// Per-node emission state for RPO SSA reconstruction.
	type livePhiEntry struct {
		origVal ssa.ValueID
		newPhi  ssa.ValueID
		isOrig  bool // true for origPhisOf[nid] (uses origPredIdx); false for segLiveIn
	}
	nodeVisited := make([]bool, len(nodes))
	nodeVisited[dispatchID] = true
	nodeVisited[defaultID] = true

	nodeOutMem := make([]ssa.ValueID, len(nodes))
	nodeOutVal := make([]*valScope, len(nodes))
	nodeMemPhi := make([]ssa.ValueID, len(nodes))
	nodeDataPhis := make([][]livePhiEntry, len(nodes))
	nodeWiredPreds := make([][]resumeEdge, len(nodes))

	// Per-site resume prelude state carried from rnResumeEntry -> rnChildDone.
	siteChildVal := make([]ssa.ValueID, nSites)
	siteRetSlotPtr := make([]ssa.ValueID, nSites)
	siteRetStructTID := make([]goir.TypeID, nSites)

	lookupVal := func(valEnv *valScope, origID ssa.ValueID) (ssa.ValueID, error) {
		if id, ok := valEnv.get(origID); ok {
			return id, nil
		}
		id, ok, err := getGlobalRemat(origID)
		if err != nil {
			return ssa.NoValue, err
		}
		if ok {
			return id, nil
		}
		return ssa.NoValue, fmt.Errorf("coro: %s$resume missing SSA binding for %s", fn.Sym(), origID)
	}

	buildBackEdgePhis := func(tgtID int, origPredIdx int, curMem ssa.ValueID, valEnv *valScope) ([]goir.PhiIncoming, error) {
		var incomings []goir.PhiIncoming
		if nodeMemPhi[tgtID] != ssa.NoValue {
			incomings = append(incomings, goir.PhiIncoming{
				Phi:   nodeMemPhi[tgtID],
				Value: curMem,
			})
		}
		for _, pe := range nodeDataPhis[tgtID] {
			var v ssa.ValueID
			var err error
			if pe.isOrig {
				origArg := fn.Value(pe.origVal).ArgID(origPredIdx)
				v, err = lookupVal(valEnv, origArg)
			} else {
				v, err = lookupVal(valEnv, pe.origVal)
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

	// 5. Emit all remaining nodes in RPO order.
	for _, nid := range rpoNodes {
		if nid == dispatchID || nid == defaultID {
			continue
		}
		n := nodes[nid]
		blk := n.fbBlock
		b := fb.Block(blk)

		switch n.kind {
		case rnResumeEntry:
			si := n.siteIdx
			s := &plan.sites[si]
			m := mDispatch

			// Load child pointer from frame.Child and resume PC from child.Resume.
			childRes, m1 := b.AddMemOp(goir.OpLoad, m, 0, 0, 0, []goir.TypeID{h.uptrTID}, childField)
			m = m1.ID()
			childVal := childRes[0].ID()
			siteChildVal[si] = childVal

			childHdr := b.AddOp(goir.OpConvert, h.hdrPtrTID, ssa.NoValue, 0, 0, h.hdrPtrTID, childVal)
			childResumePtr := b.AddOp(goir.OpFieldAddr, h.ptrTo(h.uintptrTID), ssa.NoValue, 1, 0, 0, childHdr.ID())
			childPCRes, m2 := b.AddMemOp(goir.OpLoad, m, 0, 0, 0, []goir.TypeID{h.uintptrTID}, childResumePtr.ID())
			m = m2.ID()
			childResumeFn := b.AddOp(goir.OpConvert, h.resumeSigTID, ssa.NoValue, 0, 0, h.resumeSigTID, childPCRes[0].ID())

			// Allocate lexical stack &retSlot iff the call returns used results;
			// otherwise pass nil (explicit discarded-result contract, Proposal 03, section 3.1).
			var retSlotArg ssa.ValueID
			if !s.resultsUsed || len(s.resultTypes) == 0 {
				retSlotArg = fb.AddConstNil(blk, h.uptrTID)
			} else if len(s.resultTypes) == 1 {
				rTID := s.resultTypes[0]
				rPtrTID := h.ptrTo(rTID)
				slotRes, mSlot := b.AddMemOp(goir.OpAlloc, m, 0, 0, rTID, []goir.TypeID{rPtrTID})
				m = mSlot.ID()
				siteRetSlotPtr[si] = slotRes[0].ID()
				retSlotArg = b.AddOp(goir.OpConvert, h.uptrTID, ssa.NoValue, 0, 0, h.uptrTID, slotRes[0].ID()).ID()
			} else {
				stTID := h.multiRetStructType(s.resultTypes)
				stPtrTID := h.ptrTo(stTID)
				siteRetStructTID[si] = stTID
				slotRes, mSlot := b.AddMemOp(goir.OpAlloc, m, 0, 0, stTID, []goir.TypeID{stPtrTID})
				m = mSlot.ID()
				siteRetSlotPtr[si] = slotRes[0].ID()
				retSlotArg = b.AddOp(goir.OpConvert, h.uptrTID, ssa.NoValue, 0, 0, h.uptrTID, slotRes[0].ID()).ID()
			}

			// Drive child.ResumeFn(tls, child, retSlotArg) -> int32.
			statusRes, mInv := b.AddMemOp(goir.OpCallIndirect, m, 0, 0, 0, []goir.TypeID{h.i32TID},
				childResumeFn.ID(), pTLS, childVal, retSlotArg)
			m = mInv.ID()
			cDone := fb.AddConstInt(blk, h.i32TID, int64(CoroDone))
			isResusp := b.AddOp(goir.OpCmpNE, h.boolTID, ssa.NoValue, 0, 0, 0, statusRes[0].ID(), cDone).ID()

			nodeOutMem[nid] = m
			nodeVisited[nid] = true
			fb.SetBlock(blk, goir.If(isResusp, nodes[childResuspIDs[si]].fbBlock, nodes[childDoneIDs[si]].fbBlock))

		case rnChildResusp:
			// Child re-suspended (status != 0): return CoroSuspended (1) immediately
			// WITHOUT reading retSlot, running defers, or freeing frame!
			cSusp := fb.AddConstInt(blk, h.i32TID, int64(CoroSuspended))
			nodeVisited[nid] = true
			fb.SetBlock(blk, goir.Ret(cSusp))

		case rnChildDone:
			si := n.siteIdx
			s := &plan.sites[si]
			site := &fl.Sites[si]
			m := nodeOutMem[resumeEntryIDs[si]]
			childVal := siteChildVal[si]
			valEnv := newValScope(nil, len(site.LiveAcross)+len(s.resultProjs)+len(s.rematValues))

			// Holder-Unlinks-Before-Free (Proposal 03, section 3.1):
			//   1. Unlink frame.Child = nil FIRST!
			//   2. Call runtime.coroFreeFrame(child) SECOND!
			nilChild := fb.AddConstNil(blk, h.uptrTID)
			_, mUnlink := b.AddMemOp(goir.OpStore, m, 0, 0, 0, nil, childField, nilChild)
			m = mUnlink.ID()
			_, mFree := b.AddCall(m, h.symCoroFreeFrame, nil, childVal)
			m = mFree.ID()

			// 3. Read retSlot (its sole valid read window, iff non-nil).
			if s.resultsUsed && siteRetSlotPtr[si] != ssa.NoValue {
				if len(s.resultTypes) == 1 {
					rRes, mRead := b.AddMemOp(goir.OpLoad, m, 0, 0, 0, []goir.TypeID{s.resultTypes[0]}, siteRetSlotPtr[si])
					m = mRead.ID()
					if s.resultProjs[0] != ssa.NoValue {
						valEnv.set(s.resultProjs[0], rRes[0].ID())
					}
				} else {
					for ri, rTID := range s.resultTypes {
						rfPtr := b.AddOp(goir.OpFieldAddr, h.ptrTo(rTID), ssa.NoValue, int64(ri), 0, 0, siteRetSlotPtr[si])
						rRes, mRead := b.AddMemOp(goir.OpLoad, m, 0, 0, 0, []goir.TypeID{rTID}, rfPtr.ID())
						m = mRead.ID()
						if s.resultProjs[ri] != ssa.NoValue {
							valEnv.set(s.resultProjs[ri], rRes[0].ID())
						}
					}
				}
			}

			// 4. Reload ONLY values live across this suspend site from frame.
			for _, origV := range site.LiveAcross {
				slotIdx := plan.valToSlot[origV]
				loaded, mLoad := emitLoadSlot(h, fb, blk, m, framePtr, slotIdx, slotTIDs[slotIdx], fn.Value(origV).TypeID())
				m = mLoad
				valEnv.set(origV, loaded)
			}

			// 5. Rematerialize conditionally-pruned pure offsets/projections in topological order.
			for _, rv := range s.rematValues {
				newID, mNext, err := cloneInstruction(work, fb, blk, fn.Value(rv), m, false, func(old ssa.ValueID) (ssa.ValueID, error) {
					return lookupVal(valEnv, old)
				})
				if err != nil {
					return err
				}
				m = mNext
				valEnv.set(rv, newID)
			}

			nodeOutMem[nid] = m
			nodeOutVal[nid] = valEnv
			nodeVisited[nid] = true

			tgt := n.succs[0]
			spec := goir.Plain(nodes[tgt.to].fbBlock)
			if nodeVisited[tgt.to] {
				inc, err := buildBackEdgePhis(tgt.to, tgt.origPredIdx, m, valEnv)
				if err != nil {
					return err
				}
				if len(inc) > 0 {
					spec = spec.WithEdgePhis(0, inc...)
				}
			} else {
				nodeWiredPreds[tgt.to] = append(nodeWiredPreds[tgt.to], resumeEdge{to: nid, origPredIdx: tgt.origPredIdx})
			}
			fb.SetBlock(blk, spec)

		case rnSeg:
			ob := fn.Block(n.origB)
			var curMem ssa.ValueID
			var valEnv *valScope

			if len(n.preds) == 1 {
				pe := n.preds[0]
				predID := pe.to
				curMem = nodeOutMem[predID]
				// Parent-linked overlay inherits predID's scope in O(1) without deep copy.
				valEnv = newValScope(nodeOutVal[predID], 0)
				// Original Phis of origB resolve directly along the single reachable incoming edge.
				if n.segIdx == 0 && len(origPhisOf[nid]) > 0 {
					// Read all incoming Phi values from predOutVal before mutating valEnv
					// so parallel Phi swaps remain simultaneous.
					resolved := make([]ssa.ValueID, len(origPhisOf[nid]))
					for i, pid := range origPhisOf[nid] {
						origArg := fn.Value(pid).ArgID(pe.origPredIdx)
						v, err := lookupVal(nodeOutVal[predID], origArg)
						if err != nil {
							return err
						}
						resolved[i] = v
					}
					for i, pid := range origPhisOf[nid] {
						valEnv.set(pid, resolved[i])
					}
				}
			} else {
				// Multi-pred segment: root scope populated with live-in Phis and original block Phis.
				valEnv = newValScope(nil, len(origPhisOf[nid])+8)
				wp := nodeWiredPreds[nid]
				memArgs := make([]ssa.ValueID, len(wp))
				for i, pe := range wp {
					memArgs[i] = nodeOutMem[pe.to]
				}
				mPhi := fb.AddPhi(blk, h.memTID, memArgs...)
				nodeMemPhi[nid] = mPhi
				curMem = mPhi

				// Create Phis for all live-in tracked original values (sorted deterministically).
				var liveInVals []ssa.ValueID
				for u := segLiveIn[nid].Next(0); u >= 0; u = segLiveIn[nid].Next(u + 1) {
					vid := ssa.ValueID(u)
					if origPhiSet[nid][vid] {
						continue
					}
					liveInVals = append(liveInVals, vid)
				}
				slices.Sort(liveInVals)

				for _, origV := range liveInVals {
					args := make([]ssa.ValueID, len(wp))
					for i, pe := range wp {
						v, err := lookupVal(nodeOutVal[pe.to], origV)
						if err != nil {
							return err
						}
						args[i] = v
					}
					newPhi := fb.AddPhi(blk, fn.Value(origV).TypeID(), args...)
					valEnv.set(origV, newPhi)
					nodeDataPhis[nid] = append(nodeDataPhis[nid], livePhiEntry{
						origVal: origV,
						newPhi:  newPhi,
						isOrig:  false,
					})
				}

				// Create Phis for original non-memory OpPhi nodes of origB (when segIdx == 0).
				for _, pid := range origPhisOf[nid] {
					origPhiV := fn.Value(pid)
					args := make([]ssa.ValueID, len(wp))
					for i, pe := range wp {
						origArg := origPhiV.ArgID(pe.origPredIdx)
						v, err := lookupVal(nodeOutVal[pe.to], origArg)
						if err != nil {
							return err
						}
						args[i] = v
					}
					newPhi := fb.AddPhi(blk, origPhiV.TypeID(), args...)
					valEnv.set(pid, newPhi)
					nodeDataPhis[nid] = append(nodeDataPhis[nid], livePhiEntry{
						origVal: pid,
						newPhi:  newPhi,
						isOrig:  true,
					})
				}
			}

			// Emit segment instructions (promoting unsafe OpAlloc -> OpHeapAlloc).
			for pos := n.startPos; pos <= n.endPos && pos < ob.NumValues(); pos++ {
				vid := ob.ValueID(pos)
				v := fn.Value(vid)
				if v.Op() == goir.OpInitMem || v.Op() == goir.OpParam || v.Op() == goir.OpPhi {
					continue
				}
				newID, nextMem, err := cloneInstruction(work, fb, blk, v, curMem, plan.promotedAllocs[vid], func(old ssa.ValueID) (ssa.ValueID, error) {
					return lookupVal(valEnv, old)
				})
				if err != nil {
					return err
				}
				valEnv.set(vid, newID)
				curMem = nextMem
			}

			// Terminate rnSeg:
			if n.endSiteIdx >= 0 {
				// Subsequent suspend site inside $resume:
				// Check tls.suspFrame != nil -> if suspended, update frame.Child = newChild
				// FIRST, clear tls.suspFrame = nil SECOND, store State, spill live values,
				// zero DeadPtrSlots, and return 1 (CoroSuspended).
				newChildRes, mLoad := b.AddMemOp(goir.OpLoad, curMem, 0, 0, 0, []goir.TypeID{h.uptrTID}, suspSlot)
				curMem = mLoad.ID()
				newChildVal := newChildRes[0].ID()
				nilUptr := fb.AddConstNil(blk, h.uptrTID)
				isSusp := b.AddOp(goir.OpCmpNE, h.boolTID, ssa.NoValue, 0, 0, 0, newChildVal, nilUptr).ID()

				bResusp := fb.AddBlock()
				contEdge := n.succs[0]
				contBlk := nodes[contEdge.to].fbBlock

				nodeOutMem[nid] = curMem
				nodeOutVal[nid] = valEnv
				nodeVisited[nid] = true

				spec := goir.If(isSusp, bResusp, contBlk)
				if nodeVisited[contEdge.to] {
					inc, err := buildBackEdgePhis(contEdge.to, contEdge.origPredIdx, curMem, valEnv)
					if err != nil {
						return err
					}
					if len(inc) > 0 {
						spec = spec.WithEdgePhis(1, inc...)
					}
				} else {
					nodeWiredPreds[contEdge.to] = append(nodeWiredPreds[contEdge.to], resumeEdge{to: nid, origPredIdx: contEdge.origPredIdx})
				}
				fb.SetBlock(blk, spec)

				// Populate bResusp:
				if err := emitResumeResuspend(fb, bResusp, curMem, suspSlot, framePtr, childField, stateField, newChildVal, n.endSiteIdx, plan, h, slotTIDs, func(origV ssa.ValueID) (ssa.ValueID, error) {
					return lookupVal(valEnv, origV)
				}); err != nil {
					return err
				}
				continue
			}

			nodeOutMem[nid] = curMem
			nodeOutVal[nid] = valEnv
			nodeVisited[nid] = true

			switch ob.Kind() {
			case goir.BlockRet:
				if err := emitResumeReturn(fb, blk, curMem, pRetOut, fn, ob, h, func(origV ssa.ValueID) (ssa.ValueID, error) {
					return lookupVal(valEnv, origV)
				}); err != nil {
					return err
				}
			case goir.BlockExit:
				payload, err := lookupVal(valEnv, ob.Control(0))
				if err != nil {
					return err
				}
				fb.SetBlock(blk, goir.Exit(payload))
			case goir.BlockUnreachable:
				fb.SetBlock(blk, goir.Unreachable())
			default:
				// Plain, If, Switch targeting other rnSegs.
				var spec goir.BlockSpec
				switch ob.Kind() {
				case goir.BlockPlain:
					spec = goir.Plain(nodes[n.succs[0].to].fbBlock)
				case goir.BlockIf:
					cond, err := lookupVal(valEnv, ob.Control(0))
					if err != nil {
						return err
					}
					spec = goir.If(cond, nodes[n.succs[0].to].fbBlock, nodes[n.succs[1].to].fbBlock)
				case goir.BlockSwitch:
					tag, err := lookupVal(valEnv, ob.Control(0))
					if err != nil {
						return err
					}
					cases := make([]goir.SwitchCase, ob.NumSwitchCases())
					for ci := range cases {
						cases[ci] = goir.SwitchCase{
							Value:  ob.SwitchCase(ci),
							Target: nodes[n.succs[1+ci].to].fbBlock,
						}
					}
					spec = goir.Switch(tag, nodes[n.succs[0].to].fbBlock, cases...)
				default:
					return fmt.Errorf("coro: unsupported block kind %s in %s$resume", ob.Kind(), fn.Sym())
				}
				for edgeIdx, edge := range n.succs {
					if nodeVisited[edge.to] {
						inc, err := buildBackEdgePhis(edge.to, edge.origPredIdx, curMem, valEnv)
						if err != nil {
							return err
						}
						if len(inc) > 0 {
							spec = spec.WithEdgePhis(edgeIdx, inc...)
						}
					} else {
						nodeWiredPreds[edge.to] = append(nodeWiredPreds[edge.to], resumeEdge{to: nid, origPredIdx: edge.origPredIdx})
					}
				}
				fb.SetBlock(blk, spec)
			}
		}
	}

	work.AddFunc(fb)
	return nil
}

// emitResumeResuspend handles a subsequent suspend site inside pkg.F$resume:
//  1. Stores frame.Child = newChild FIRST (frame is already rooted via g.rootFrame).
//  2. Clears tls.suspFrame = nil SECOND (zero GC root gap, preserving tls.suspFrame==nil on return).
//  3. Stores frame.State = site.StateID.
//  4. Spills ONLY site.LiveAcross values directly into frame.
//  5. Zeroes all site.DeadPtrSlot pointer slots.
//  6. Emits OpCoroSuspend and returns CoroSuspended (1) without writing *retOut or freeing frame.
func emitResumeResuspend(
	fb *goir.FuncBuilder,
	bResusp ssa.BlockID,
	curMem ssa.ValueID,
	suspSlot ssa.ValueID,
	framePtr ssa.ValueID,
	childField ssa.ValueID,
	stateField ssa.ValueID,
	newChildVal ssa.ValueID,
	si int,
	plan *funcPlan,
	h *coroHelpers,
	slotTIDs []goir.TypeID,
	mapVal func(ssa.ValueID) (ssa.ValueID, error),
) error {
	b := fb.Block(bResusp)
	site := &plan.layout.Sites[si]
	m := curMem

	// 1. Link frame.Child = newChild FIRST.
	_, mChild := b.AddMemOp(goir.OpStore, m, 0, 0, 0, nil, childField, newChildVal)
	m = mChild.ID()

	// 2. Clear tls.suspFrame = nil SECOND.
	nilUptr := fb.AddConstNil(bResusp, h.uptrTID)
	_, mClear := b.AddMemOp(goir.OpStore, m, 0, 0, 0, nil, suspSlot, nilUptr)
	m = mClear.ID()

	// 3. Store updated frame.State = site.StateID.
	stateConst := fb.AddConstInt(bResusp, h.i32TID, int64(site.StateID))
	_, mState := b.AddMemOp(goir.OpStore, m, 0, 0, 0, nil, stateField, stateConst)
	m = mState.ID()

	// 4 & 5. Spill live values and zero dead pointer slots before re-suspending.
	var err error
	m, err = emitSpillAndZeroDead(h, fb, bResusp, m, framePtr, site, plan, slotTIDs, mapVal)
	if err != nil {
		return err
	}

	// 6. Emit OpCoroSuspend marker and return 1 (CoroSuspended).
	frameRaw := b.AddOp(goir.OpConvert, h.uptrTID, ssa.NoValue, 0, 0, h.uptrTID, framePtr).ID()
	_, _ = b.AddMemOp(goir.OpCoroSuspend, m, int64(site.StateID), 0, 0, nil, frameRaw)

	cSusp := fb.AddConstInt(bResusp, h.i32TID, int64(CoroSuspended))
	fb.SetBlock(bResusp, goir.Ret(cSusp))
	return nil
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
