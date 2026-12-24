package coro

import (
	"fmt"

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
		slotRes, mSlot := b.AddMemOp(goir.OpAlloc, m, 0, 0, stTID, []goir.TypeID{stPtrTID})
		m = mSlot.ID()
		e.siteRetSlotPtr[si] = slotRes[0].ID()
		retSlotArg = b.AddOp(goir.OpConvert, h.uptrTID, ssa.NoValue, 0, 0, h.uptrTID, slotRes[0].ID()).ID()
	}

	// Drive child.ResumeFn(tls, child, retSlotArg) -> int32.
	// child.Resume stores a raw code pointer (@pkg.F$resume), not a Go *funcval,
	// so FlagDirectCall instructs Stage 6 to invoke it directly without closure context setup.
	statusRes, mInv := b.AddMemOp(goir.OpCallIndirect, m, 0, 0, 0, []goir.TypeID{h.i32TID},
		childResumeFn.ID(), e.pTLS, childVal, retSlotArg)
	statusRes[0].Arg(0).AddFlags(goir.FlagDirectCall)
	m = mInv.ID()
	cDone := e.fb.AddConstInt(blk, h.i32TID, int64(CoroDone))
	isResusp := b.AddOp(goir.OpCmpNE, h.boolTID, ssa.NoValue, 0, 0, 0, statusRes[0].ID(), cDone).ID()

	e.absGoIR[e.ssa.memOut[n.id]] = m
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
	nid := n.id
	blk := n.fbBlock
	b := e.fb.Block(blk)
	si := n.siteIdx
	s := &e.plan.sites[si]
	site := &e.plan.layout.Sites[si]
	h := e.h
	m := e.absGoIR[e.ssa.memOut[e.g.resumeEntryIDs[si]]]
	childVal := e.siteChildVal[si]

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
				e.bindLocal(nid, s.resultProjs[0], rRes[0].ID())
			}
		} else {
			for ri, rTID := range s.resultTypes {
				rfPtr := b.AddOp(goir.OpFieldAddr, h.ptrTo(rTID), ssa.NoValue, int64(ri), 0, 0, e.siteRetSlotPtr[si])
				rRes, mRead := b.AddMemOp(goir.OpLoad, m, 0, 0, 0, []goir.TypeID{rTID}, rfPtr.ID())
				m = mRead.ID()
				if s.resultProjs[ri] != ssa.NoValue {
					e.bindLocal(nid, s.resultProjs[ri], rRes[0].ID())
				}
			}
		}
	}

	// 4. Reload ONLY values live across this suspend site from frame.
	for _, origV := range site.LiveAcross {
		slotIdx := e.plan.valToSlot[origV]
		loaded, mLoad := emitLoadSlot(h, e.fb, blk, m, e.framePtr, slotIdx, e.slotTIDs[slotIdx], e.fn.Value(origV).TypeID())
		m = mLoad
		e.bindLocal(nid, origV, loaded)
	}

	// 5. Rematerialize conditionally-pruned pure offsets/projections in topological order.
	for _, rv := range s.rematValues {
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
		}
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
func (e *resumeEmitter) emitResumeResuspend(bResusp ssa.BlockID, curMem, newChildVal ssa.ValueID, si, nid int, segTuples map[ssa.ValueID]ssa.ValueID) error {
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

	// 3. Store updated frame.State = site.StateID.
	stateConst := e.fb.AddConstInt(bResusp, h.i32TID, int64(site.StateID))
	_, mState := b.AddMemOp(goir.OpStore, m, 0, 0, 0, nil, e.stateField, stateConst)
	m = mState.ID()

	// 4 & 5. Spill live values and zero dead pointer slots before re-suspending.
	var err error
	m, err = emitSpillAndZeroDead(h, e.fb, bResusp, m, e.framePtr, site, e.plan, e.slotTIDs, func(origV ssa.ValueID) (ssa.ValueID, error) {
		return e.lookupAt(nid, segTuples, origV)
	})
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
	h := e.h
	if nRes == 0 {
		cDone := e.fb.AddConstInt(blk, h.i32TID, int64(CoroDone))
		e.fb.SetBlock(blk, goir.Ret(cDone))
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

	nilPtr := e.fb.AddConstNil(blk, h.uptrTID)
	hasRetOut := e.fb.Block(blk).AddOp(goir.OpCmpNE, h.boolTID, ssa.NoValue, 0, 0, 0, e.pRetOut, nilPtr).ID()

	bStore := e.fb.AddBlock()
	bDone := e.fb.AddBlock()
	e.fb.SetBlock(blk, goir.If(hasRetOut, bStore, bDone))

	bs := e.fb.Block(bStore)
	mStore := curMem
	if nRes == 1 {
		rPtrTID := h.ptrTo(sig.ResultID(0))
		typedOut := bs.AddOp(goir.OpConvert, rPtrTID, ssa.NoValue, 0, 0, rPtrTID, e.pRetOut)
		_, mNext := bs.AddMemOp(goir.OpStore, mStore, 0, 0, 0, nil, typedOut.ID(), rets[0])
		mStore = mNext.ID()
	} else {
		resTypes := make([]goir.TypeID, nRes)
		for i := range nRes {
			resTypes[i] = sig.ResultID(i)
		}
		stTID := h.multiRetStructType(resTypes)
		stPtrTID := h.ptrTo(stTID)
		typedOut := bs.AddOp(goir.OpConvert, stPtrTID, ssa.NoValue, 0, 0, stPtrTID, e.pRetOut)
		for i := range nRes {
			fPtr := bs.AddOp(goir.OpFieldAddr, h.ptrTo(resTypes[i]), ssa.NoValue, int64(i), 0, 0, typedOut.ID())
			_, mNext := bs.AddMemOp(goir.OpStore, mStore, 0, 0, 0, nil, fPtr.ID(), rets[i])
			mStore = mNext.ID()
		}
	}
	e.fb.SetBlock(bStore, goir.Plain(bDone))

	// bDone performs no memory operations, so no dead memory OpPhi is emitted.
	cDone := e.fb.AddConstInt(bDone, h.i32TID, int64(CoroDone))
	e.fb.SetBlock(bDone, goir.Ret(cDone))
	return nil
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
	uncondRemat       map[ssa.ValueID]bool
	lastDeferRunPos   []int
	hasNonDStackAlloc bool
	sites             []siteInfo
	sitesByBlock      map[ssa.BlockID][]int
}

// scanFuncSuspendInfo merges defer-push collection, suspend-site discovery,
// unconditional-remat classification, per-block last OpDeferRun tracking, and
// native-stack OpAlloc detection into one RPO pass over reachable instructions.
func scanFuncSuspendInfo(
	pkg *goir.Package,
	fn goir.Func,
	rpo []ssa.BlockID,
	facts *ipa.ProgramFacts,
) funcSuspendScan {
	pkgPath := ""
	if pkg != nil {
		pkgPath = pkg.PkgPath()
	}
	type siteCand struct {
		block      ssa.BlockID
		pos        int
		vid        ssa.ValueID
		isDeferRun bool
	}

	lastDeferRunPos := make([]int, fn.NumBlocks())
	for i := range lastDeferRunPos {
		lastDeferRunPos[i] = -1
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
				sym := v.SymName()
				maySusp := true
				if sym != "" {
					maySusp = lookupFuncMaySuspend(pkg, facts, sym)
				}
				if maySusp {
					hasSuspDefer = true
				}
				var handle ssa.ValueID
				if v.Type().IsTuple() {
					for j := pos + 1; j < b.NumValues(); j++ {
						pv := fn.Value(b.ValueID(j))
						if pv.Op() == goir.OpSelectN && pv.ArgID(0) == vid && !pv.IsMemory() {
							handle = pv.ID()
							break
						}
					}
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
				hasDeferRun = true
				lastDeferRunPos[bid] = pos
				cands = append(cands, siteCand{block: bid, pos: pos, vid: vid, isDeferRun: true})
			default:
				if isNonDeferSuspendOp(pkg, pkgPath, fn, v, facts) {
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
		lastDeferRunPos:   lastDeferRunPos,
		hasNonDStackAlloc: hasNonDStackAlloc,
		sites:             sites,
		sitesByBlock:      sitesByBlock,
	}
}

func isNonDeferSuspendOp(pkg *goir.Package, pkgPath string, fn goir.Func, v goir.Value, facts *ipa.ProgramFacts) bool {
	switch v.Op() {
	case goir.OpCall:
		sym := v.SymName()
		if sym == SymRuntimeTLSPtr || sym == SymRuntimeCoroFreeFrame {
			return false
		}
		return lookupFuncMaySuspend(pkg, facts, sym)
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
	default:
		return false
	}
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

func computePostSuspendDeferFlags(
	sites []siteInfo,
	postSuspendBlocks map[ssa.BlockID]bool,
	lastDeferRunPos []int,
) (postSuspendHasDeferRun bool, anyPostSuspendDeferRun bool) {
	for bid := range postSuspendBlocks {
		if lastDeferRunPos[bid] >= 0 {
			postSuspendHasDeferRun = true
			break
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
	return postSuspendHasDeferRun, anyPostSuspendDeferRun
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
