package coro

import (
	"fmt"
	"slices"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func (e *resumeEmitter) emitResumeEntry(n *resumeNode) {
	blk := n.fbBlock
	b := e.fb.Block(blk)
	si := n.siteIdx
	s := &e.plan.sites[si]
	m := e.mDispatch
	h := e.h

	// Load child pointer from frame.Child and resume PC from child.Resume.
	childRes, m1 := b.AddMemOp(goir.OpLoad, m, 0, 0, 0, []goir.TypeID{h.uptrTID}, e.childField)
	m = m1.ID()
	childVal := childRes[0].ID()
	e.siteChildVal[si] = childVal

	childHdr := b.AddOp(goir.OpConvert, h.hdrPtrTID, ssa.NoValue, 0, 0, h.hdrPtrTID, childVal)
	childResumePtr := b.AddOp(goir.OpFieldAddr, h.ptrTo(h.uintptrTID), ssa.NoValue, 1, 0, 0, childHdr.ID())
	childPCRes, m2 := b.AddMemOp(goir.OpLoad, m, 0, 0, 0, []goir.TypeID{h.uintptrTID}, childResumePtr.ID())
	m = m2.ID()
	childResumeFn := b.AddOp(goir.OpConvert, h.resumeSigTID, ssa.NoValue, 0, 0, h.resumeSigTID, childPCRes[0].ID())

	// Allocate lexical stack &retSlot iff the call returns used results;
	// otherwise pass nil (explicit discarded-result contract, Proposal 03, section 3.1).
	var retSlotArg ssa.ValueID
	if !s.resultsUsed || len(s.resultTypes) == 0 {
		retSlotArg = e.fb.AddConstNil(blk, h.uptrTID)
	} else if len(s.resultTypes) == 1 {
		rTID := s.resultTypes[0]
		rPtrTID := h.ptrTo(rTID)
		slotRes, mSlot := b.AddMemOp(goir.OpAlloc, m, 0, 0, rTID, []goir.TypeID{rPtrTID})
		m = mSlot.ID()
		e.siteRetSlotPtr[si] = slotRes[0].ID()
		retSlotArg = b.AddOp(goir.OpConvert, h.uptrTID, ssa.NoValue, 0, 0, h.uptrTID, slotRes[0].ID()).ID()
	} else {
		stTID := h.multiRetStructType(s.resultTypes)
		stPtrTID := h.ptrTo(stTID)
		e.siteRetStructTID[si] = stTID
		slotRes, mSlot := b.AddMemOp(goir.OpAlloc, m, 0, 0, stTID, []goir.TypeID{stPtrTID})
		m = mSlot.ID()
		e.siteRetSlotPtr[si] = slotRes[0].ID()
		retSlotArg = b.AddOp(goir.OpConvert, h.uptrTID, ssa.NoValue, 0, 0, h.uptrTID, slotRes[0].ID()).ID()
	}

	// Drive child.ResumeFn(tls, child, retSlotArg) -> int32.
	statusRes, mInv := b.AddMemOp(goir.OpCallIndirect, m, 0, 0, 0, []goir.TypeID{h.i32TID},
		childResumeFn.ID(), e.pTLS, childVal, retSlotArg)
	m = mInv.ID()
	cDone := e.fb.AddConstInt(blk, h.i32TID, int64(CoroDone))
	isResusp := b.AddOp(goir.OpCmpNE, h.boolTID, ssa.NoValue, 0, 0, 0, statusRes[0].ID(), cDone).ID()

	e.nodeOutMem[n.id] = m
	e.nodeVisited[n.id] = true
	e.fb.SetBlock(blk, goir.If(isResusp, e.g.nodes[e.g.childResuspIDs[si]].fbBlock, e.g.nodes[e.g.childDoneIDs[si]].fbBlock))
}

func (e *resumeEmitter) emitChildResuspend(n *resumeNode) {
	// Child re-suspended (status != 0): return CoroSuspended (1) immediately
	// WITHOUT reading retSlot, running defers, or freeing frame.
	cSusp := e.fb.AddConstInt(n.fbBlock, e.h.i32TID, int64(CoroSuspended))
	e.nodeVisited[n.id] = true
	e.fb.SetBlock(n.fbBlock, goir.Ret(cSusp))
}

func (e *resumeEmitter) emitChildDone(n *resumeNode) error {
	blk := n.fbBlock
	b := e.fb.Block(blk)
	si := n.siteIdx
	s := &e.plan.sites[si]
	site := &e.plan.layout.Sites[si]
	h := e.h
	m := e.nodeOutMem[e.g.resumeEntryIDs[si]]
	childVal := e.siteChildVal[si]
	valEnv := newValScope(nil, len(site.LiveAcross)+len(s.resultProjs)+len(s.rematValues))

	// Holder-Unlinks-Before-Free (Proposal 03, section 3.1):
	//   1. Unlink frame.Child = nil FIRST!
	//   2. Call runtime.coroFreeFrame(child) SECOND!
	nilChild := e.fb.AddConstNil(blk, h.uptrTID)
	_, mUnlink := b.AddMemOp(goir.OpStore, m, 0, 0, 0, nil, e.childField, nilChild)
	m = mUnlink.ID()
	_, mFree := b.AddCall(m, h.symCoroFreeFrame, nil, childVal)
	m = mFree.ID()

	// 3. Read retSlot (its sole valid read window, iff non-nil).
	if s.resultsUsed && e.siteRetSlotPtr[si] != ssa.NoValue {
		if len(s.resultTypes) == 1 {
			rRes, mRead := b.AddMemOp(goir.OpLoad, m, 0, 0, 0, []goir.TypeID{s.resultTypes[0]}, e.siteRetSlotPtr[si])
			m = mRead.ID()
			if s.resultProjs[0] != ssa.NoValue {
				valEnv.set(s.resultProjs[0], rRes[0].ID())
			}
		} else {
			for ri, rTID := range s.resultTypes {
				rfPtr := b.AddOp(goir.OpFieldAddr, h.ptrTo(rTID), ssa.NoValue, int64(ri), 0, 0, e.siteRetSlotPtr[si])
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
		slotIdx := e.plan.valToSlot[origV]
		loaded, mLoad := emitLoadSlot(h, e.fb, blk, m, e.framePtr, slotIdx, e.slotTIDs[slotIdx], e.fn.Value(origV).TypeID())
		m = mLoad
		valEnv.set(origV, loaded)
	}

	// 5. Rematerialize conditionally-pruned pure offsets/projections in topological order.
	for _, rv := range s.rematValues {
		newID, mNext, err := cloneInstruction(e.work, e.fb, blk, e.fn.Value(rv), m, false, func(old ssa.ValueID) (ssa.ValueID, error) {
			return e.lookupVal(valEnv, old)
		})
		if err != nil {
			return err
		}
		m = mNext
		valEnv.set(rv, newID)
	}

	e.nodeOutMem[n.id] = m
	e.nodeOutVal[n.id] = valEnv
	e.nodeVisited[n.id] = true

	tgt := n.succs[0]
	spec := goir.Plain(e.g.nodes[tgt.to].fbBlock)
	if e.nodeVisited[tgt.to] {
		inc, err := e.buildBackEdgePhis(tgt.to, tgt.origPredIdx, m, valEnv)
		if err != nil {
			return err
		}
		if len(inc) > 0 {
			spec = spec.WithEdgePhis(0, inc...)
		}
	} else {
		e.nodeWiredPreds[tgt.to] = append(e.nodeWiredPreds[tgt.to], resumeEdge{to: n.id, origPredIdx: tgt.origPredIdx})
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
	var curMem ssa.ValueID
	var valEnv *valScope

	if len(n.preds) == 1 {
		pe := n.preds[0]
		predID := pe.to
		curMem = e.nodeOutMem[predID]
		// Parent-linked overlay inherits predID's scope in O(1) without deep copy.
		valEnv = newValScope(e.nodeOutVal[predID], 0)
		// Original Phis of origB resolve directly along the single reachable incoming edge.
		if n.segIdx == 0 && len(e.lv.origPhisOf[nid]) > 0 {
			resolved := make([]ssa.ValueID, len(e.lv.origPhisOf[nid]))
			for i, pid := range e.lv.origPhisOf[nid] {
				origArg := e.fn.Value(pid).ArgID(pe.origPredIdx)
				v, err := e.lookupVal(e.nodeOutVal[predID], origArg)
				if err != nil {
					return err
				}
				resolved[i] = v
			}
			for i, pid := range e.lv.origPhisOf[nid] {
				valEnv.set(pid, resolved[i])
			}
		}
	} else {
		// Multi-pred segment: root scope populated with live-in Phis and original block Phis.
		valEnv = newValScope(nil, len(e.lv.origPhisOf[nid])+8)
		wp := e.nodeWiredPreds[nid]
		memArgs := make([]ssa.ValueID, len(wp))
		for i, pe := range wp {
			memArgs[i] = e.nodeOutMem[pe.to]
		}
		mPhi := e.fb.AddPhi(blk, h.memTID, memArgs...)
		e.nodeMemPhi[nid] = mPhi
		curMem = mPhi

		var liveInVals []ssa.ValueID
		for u := e.lv.segLiveIn[nid].Next(0); u >= 0; u = e.lv.segLiveIn[nid].Next(u + 1) {
			vid := ssa.ValueID(u)
			if e.lv.origPhiSet[nid][vid] {
				continue
			}
			liveInVals = append(liveInVals, vid)
		}
		slices.Sort(liveInVals)

		for _, origV := range liveInVals {
			args := make([]ssa.ValueID, len(wp))
			for i, pe := range wp {
				v, err := e.lookupVal(e.nodeOutVal[pe.to], origV)
				if err != nil {
					return err
				}
				args[i] = v
			}
			newPhi := e.fb.AddPhi(blk, e.fn.Value(origV).TypeID(), args...)
			valEnv.set(origV, newPhi)
			e.nodeDataPhis[nid] = append(e.nodeDataPhis[nid], livePhiEntry{
				origVal: origV,
				newPhi:  newPhi,
				isOrig:  false,
			})
		}

		for _, pid := range e.lv.origPhisOf[nid] {
			origPhiV := e.fn.Value(pid)
			args := make([]ssa.ValueID, len(wp))
			for i, pe := range wp {
				origArg := origPhiV.ArgID(pe.origPredIdx)
				v, err := e.lookupVal(e.nodeOutVal[pe.to], origArg)
				if err != nil {
					return err
				}
				args[i] = v
			}
			newPhi := e.fb.AddPhi(blk, origPhiV.TypeID(), args...)
			valEnv.set(pid, newPhi)
			e.nodeDataPhis[nid] = append(e.nodeDataPhis[nid], livePhiEntry{
				origVal: pid,
				newPhi:  newPhi,
				isOrig:  true,
			})
		}
	}

	// Emit segment instructions (promoting unsafe OpAlloc -> OpHeapAlloc).
	for pos := n.startPos; pos <= n.endPos && pos < ob.NumValues(); pos++ {
		vid := ob.ValueID(pos)
		v := e.fn.Value(vid)
		if v.Op() == goir.OpInitMem || v.Op() == goir.OpParam || v.Op() == goir.OpPhi {
			continue
		}
		newID, nextMem, err := cloneInstruction(e.work, e.fb, blk, v, curMem, e.plan.promotedAllocs[vid], func(old ssa.ValueID) (ssa.ValueID, error) {
			return e.lookupVal(valEnv, old)
		})
		if err != nil {
			return err
		}
		valEnv.set(vid, newID)
		curMem = nextMem
	}

	// Terminate rnSeg:
	if n.endSiteIdx >= 0 {
		newChildRes, mLoad := b.AddMemOp(goir.OpLoad, curMem, 0, 0, 0, []goir.TypeID{h.uptrTID}, e.suspSlot)
		curMem = mLoad.ID()
		newChildVal := newChildRes[0].ID()
		nilUptr := e.fb.AddConstNil(blk, h.uptrTID)
		isSusp := b.AddOp(goir.OpCmpNE, h.boolTID, ssa.NoValue, 0, 0, 0, newChildVal, nilUptr).ID()

		bResusp := e.fb.AddBlock()
		contEdge := n.succs[0]
		contBlk := e.g.nodes[contEdge.to].fbBlock

		e.nodeOutMem[nid] = curMem
		e.nodeOutVal[nid] = valEnv
		e.nodeVisited[nid] = true

		spec := goir.If(isSusp, bResusp, contBlk)
		if e.nodeVisited[contEdge.to] {
			inc, err := e.buildBackEdgePhis(contEdge.to, contEdge.origPredIdx, curMem, valEnv)
			if err != nil {
				return err
			}
			if len(inc) > 0 {
				spec = spec.WithEdgePhis(1, inc...)
			}
		} else {
			e.nodeWiredPreds[contEdge.to] = append(e.nodeWiredPreds[contEdge.to], resumeEdge{to: nid, origPredIdx: contEdge.origPredIdx})
		}
		e.fb.SetBlock(blk, spec)

		return emitResumeResuspend(e.fb, bResusp, curMem, e.suspSlot, e.framePtr, e.childField, e.stateField, newChildVal, n.endSiteIdx, e.plan, h, e.slotTIDs, func(origV ssa.ValueID) (ssa.ValueID, error) {
			return e.lookupVal(valEnv, origV)
		})
	}

	e.nodeOutMem[nid] = curMem
	e.nodeOutVal[nid] = valEnv
	e.nodeVisited[nid] = true

	switch ob.Kind() {
	case goir.BlockRet:
		return emitResumeReturn(e.fb, blk, curMem, e.pRetOut, e.fn, ob, h, func(origV ssa.ValueID) (ssa.ValueID, error) {
			return e.lookupVal(valEnv, origV)
		})
	case goir.BlockExit:
		payload, err := e.lookupVal(valEnv, ob.Control(0))
		if err != nil {
			return err
		}
		e.fb.SetBlock(blk, goir.Exit(payload))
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
			cond, err := e.lookupVal(valEnv, ob.Control(0))
			if err != nil {
				return err
			}
			spec = goir.If(cond, e.g.nodes[n.succs[0].to].fbBlock, e.g.nodes[n.succs[1].to].fbBlock)
		case goir.BlockSwitch:
			tag, err := e.lookupVal(valEnv, ob.Control(0))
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
		for edgeIdx, edge := range n.succs {
			if e.nodeVisited[edge.to] {
				inc, err := e.buildBackEdgePhis(edge.to, edge.origPredIdx, curMem, valEnv)
				if err != nil {
					return err
				}
				if len(inc) > 0 {
					spec = spec.WithEdgePhis(edgeIdx, inc...)
				}
			} else {
				e.nodeWiredPreds[edge.to] = append(e.nodeWiredPreds[edge.to], resumeEdge{to: nid, origPredIdx: edge.origPredIdx})
			}
		}
		e.fb.SetBlock(blk, spec)
		return nil
	}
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

type deferPushInfo struct {
	block      ssa.BlockID
	pos        int
	val        ssa.ValueID
	handleVal  ssa.ValueID // data handle produced by OpDeferPush, if any
	maySuspend bool
}

func collectDeferPushes(fn goir.Func, rpo []ssa.BlockID, facts *ipa.ProgramFacts) ([]deferPushInfo, bool) {
	var pushes []deferPushInfo
	anySusp := false
	for _, bid := range rpo {
		b := fn.Block(bid)
		for i := range b.NumValues() {
			vid := b.ValueID(i)
			v := fn.Value(vid)
			if v.Op() != goir.OpDeferPush {
				continue
			}
			sym := v.SymName()
			maySusp := true
			if sym != "" && facts != nil {
				maySusp = facts.Func(sym).MaySuspend()
			}
			if maySusp {
				anySusp = true
			}
			var handle ssa.ValueID
			if v.Type().IsTuple() {
				for j := i + 1; j < b.NumValues(); j++ {
					pv := fn.Value(b.ValueID(j))
					if pv.Op() == goir.OpSelectN && pv.ArgID(0) == vid && !pv.IsMemory() {
						handle = pv.ID()
						break
					}
				}
			} else if !v.IsMemory() {
				handle = vid
			}
			pushes = append(pushes, deferPushInfo{
				block:      bid,
				pos:        i,
				val:        vid,
				handleVal:  handle,
				maySuspend: maySusp,
			})
		}
	}
	return pushes, anySusp
}

func findSuspendSites(
	pkgPath string,
	fn goir.Func,
	rpo []ssa.BlockID,
	facts *ipa.ProgramFacts,
	deferPushes []deferPushInfo,
	hasSuspDefer bool,
) ([]siteInfo, map[ssa.BlockID][]int) {
	pushByHandle := make(map[ssa.ValueID]deferPushInfo, len(deferPushes))
	for _, dp := range deferPushes {
		if dp.handleVal != ssa.NoValue {
			pushByHandle[dp.handleVal] = dp
		}
	}

	var sites []siteInfo
	sitesByBlock := make(map[ssa.BlockID][]int)
	for _, bid := range rpo {
		b := fn.Block(bid)
		for pos := range b.NumValues() {
			vid := b.ValueID(pos)
			v := fn.Value(vid)
			if !isSuspendOp(pkgPath, fn, v, facts, pushByHandle, hasSuspDefer) {
				continue
			}

			// Collect result projections for this call/op.
			splitEnd := pos
			var resProjs []ssa.ValueID
			var resTypes []goir.TypeID

			if v.Type().IsTuple() {
				nElems := v.Type().NumTupleElems()
				nRes := nElems - 1
				resProjs = make([]ssa.ValueID, nRes)
				resTypes = make([]goir.TypeID, nRes)
				for ri := range nRes {
					resTypes[ri] = v.Type().TupleElemID(ri)
				}
				for j := pos + 1; j < b.NumValues(); j++ {
					pvid := b.ValueID(j)
					pv := fn.Value(pvid)
					if pv.Op() == goir.OpSelectN && pv.ArgID(0) == vid {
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
				resProjs = []ssa.ValueID{vid}
				resTypes = []goir.TypeID{v.TypeID()}
			}

			si := len(sites)
			sites = append(sites, siteInfo{
				block:       bid,
				callVal:     vid,
				callPos:     pos,
				splitEndPos: splitEnd,
				resultProjs: resProjs,
				resultTypes: resTypes,
			})
			sitesByBlock[bid] = append(sitesByBlock[bid], si)
		}
	}
	return sites, sitesByBlock
}

func isSuspendOp(
	pkgPath string,
	fn goir.Func,
	v goir.Value,
	facts *ipa.ProgramFacts,
	pushByHandle map[ssa.ValueID]deferPushInfo,
	hasSuspDefer bool,
) bool {
	switch v.Op() {
	case goir.OpCall:
		sym := v.SymName()
		if sym == SymRuntimeTLSPtr || sym == SymRuntimeCoroFreeFrame {
			return false
		}
		if facts == nil {
			return true
		}
		return facts.Func(sym).MaySuspend()
	case goir.OpIfaceCall:
		if facts == nil || facts.IsSharedStdPkg(pkgPath) {
			return true
		}
		sf := facts.IfaceSlotForPkg(pkgPath, v.SymName())
		if mono, ok := sf.MonomorphicTarget(); ok {
			return facts.Func(mono).MaySuspend()
		}
		if bi, ok := sf.BimorphicTargets(); ok {
			return facts.Func(bi[0]).MaySuspend() || facts.Func(bi[1]).MaySuspend()
		}
		return true
	case goir.OpCallIndirect:
		return true
	case goir.OpChanSend, goir.OpChanRecv, goir.OpChanSelect:
		return true
	case goir.OpPreemptCheck:
		return !fn.SuppressLoopPreempt()
	case goir.OpDeferRun:
		if v.NumArgs() > 0 {
			if dp, ok := pushByHandle[v.ArgID(0)]; ok {
				return dp.maySuspend
			}
		}
		return hasSuspDefer
	default:
		return false
	}
}

func computePostSuspendBlocks(fn goir.Func, sites []siteInfo, reachable []bool) map[ssa.BlockID]bool {
	post := make(map[ssa.BlockID]bool)
	var queue []ssa.BlockID
	for _, s := range sites {
		b := fn.Block(s.block)
		for i := range b.NumSuccs() {
			succ := b.Succ(i)
			if int(succ) < len(reachable) && reachable[succ] && !post[succ] {
				post[succ] = true
				queue = append(queue, succ)
			}
		}
	}
	for head := 0; head < len(queue); head++ {
		cur := queue[head]
		b := fn.Block(cur)
		for i := range b.NumSuccs() {
			succ := b.Succ(i)
			if int(succ) < len(reachable) && reachable[succ] && !post[succ] {
				post[succ] = true
				queue = append(queue, succ)
			}
		}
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
	// For suspend-site blocks not already counted via postSuspendBlocks (acyclic
	// blocks), count instructions strictly after the block's earliest suspend site.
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

// computeDeferRunInfo precomputes per-block last OpDeferRun positions and
// post-suspend OpDeferRun presence once in O(blocks + insts) so site liveness
// and alloca-promotion checks run in O(1).
func computeDeferRunInfo(
	fn goir.Func,
	rpo []ssa.BlockID,
	sites []siteInfo,
	postSuspendBlocks map[ssa.BlockID]bool,
) (lastDeferRunPos []int, postSuspendHasDeferRun bool, anyPostSuspendDeferRun bool) {
	lastDeferRunPos = make([]int, fn.NumBlocks())
	for i := range lastDeferRunPos {
		lastDeferRunPos[i] = -1
	}
	for _, bid := range rpo {
		b := fn.Block(bid)
		for pos := range b.NumValues() {
			if fn.Value(b.ValueID(pos)).Op() == goir.OpDeferRun {
				lastDeferRunPos[bid] = pos
			}
		}
		if postSuspendBlocks[bid] && lastDeferRunPos[bid] >= 0 {
			postSuspendHasDeferRun = true
		}
	}
	anyPostSuspendDeferRun = postSuspendHasDeferRun
	if !anyPostSuspendDeferRun {
		for _, s := range sites {
			if lastDeferRunPos[s.block] > s.splitEndPos {
				anyPostSuspendDeferRun = true
				break
			}
		}
	}
	return lastDeferRunPos, postSuspendHasDeferRun, anyPostSuspendDeferRun
}
