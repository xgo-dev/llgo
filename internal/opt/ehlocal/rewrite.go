package ehlocal

import (
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

type handlerEdge struct {
	payload ssa.ValueID
	mem     ssa.ValueID
}

type rewriteState struct {
	pkg             *goir.Package
	fn              goir.Func
	plan            *funcPlan
	rw              *goir.CFGRewriter
	fb              *goir.FuncBuilder
	memTID          goir.TypeID
	boolTID         goir.TypeID
	anyTID          goir.TypeID
	anyPtrTID       goir.TypeID
	symDisarm       goir.SymID
	symPanicNil     goir.SymID
	bHandler        ssa.BlockID
	handlerEdges    []handlerEdge
	recCapMapped    []ssa.ValueID
	recDirectMapped []ssa.ValueID
	recPushVal      goir.Value
}

func rewriteFunc(pkg *goir.Package, fn goir.Func, plan *funcPlan) error {
	truncReach := computeTruncatedReachable(fn, plan.siteByBlk)
	newRPO := make([]ssa.BlockID, 0, len(plan.rpo))
	for _, bid := range plan.rpo {
		if truncReach[bid] {
			newRPO = append(newRPO, bid)
		}
	}

	rw := goir.NewCFGRewriter(pkg, fn, newRPO)
	rw.EnableLiveMem()
	fb := rw.Builder()

	st := &rewriteState{
		pkg:         pkg,
		fn:          fn,
		plan:        plan,
		rw:          rw,
		fb:          fb,
		memTID:      pkg.MemType(),
		boolTID:     findOrAddBoolType(pkg),
		anyTID:      plan.recAnyTID,
		symDisarm:   pkg.InternSymbol(SymDisarmDefer),
		symPanicNil: pkg.InternSymbol(SymPanicNilError),
		recPushVal:  fn.Value(plan.pushes[plan.recIdx].pushID),
	}
	if len(plan.sites) > 0 {
		st.bHandler = fb.AddBlock()
		if plan.singleRecoverID == ssa.NoValue {
			st.anyPtrTID = findOrAddPtrType(pkg, st.anyTID)
		}
	}

	rec := &plan.pushes[plan.recIdx]
	for _, oldBid := range newRPO {
		ob := fn.Block(oldBid)
		curBlk := rw.BeginBlock(oldBid).BlockID()
		site := plan.siteByBlk[oldBid]
		truncated := false

		for vi := range ob.NumValues() {
			oldID := ob.ValueID(vi)
			v := fn.Value(oldID)
			if v.Op() == goir.OpPhi {
				continue
			}

			// Drop dead closure allocation when eliding d_rec.
			if plan.dropRecClo {
				if oldID == rec.cloID || oldID == rec.cloValID {
					continue
				}
				if oldID == rec.cloMemID {
					rw.BypassMem(oldID, fn.Value(rec.cloID).MemoryArg())
					continue
				}
			}

			// Elide d_rec's OpDeferPush when proven no external unwinding remains.
			if plan.elideRecDefer && oldID == rec.pushID {
				st.captureRecArgs(rec)
				rw.BypassMem(oldID, v.MemoryArg())
				continue
			}

			// Handle OpDeferRun on normal return.
			if v.Op() == goir.OpDeferRun {
				if plan.elideDeferRun {
					rw.BypassMem(oldID, v.MemoryArg())
					continue
				}
				if plan.elideRecDefer {
					curBlk = st.spliceNilRecoverDefer(curBlk, rw.ResolveMem(v.MemoryArg()), v)
					rw.MapMem(oldID, rw.CurMem())
					continue
				}
			}

			// Intercept devirtualized panic site (direct OpPanic or always-panicking helper).
			if site != nil && vi == site.pos {
				curMem := rw.ResolveMem(v.MemoryArg())
				if site.kind == siteDirectPanic {
					origPay := fn.Value(site.payloadID)
					st.emitLocalPanicTransition(curBlk, curMem, origPay, rw.Lookup(site.payloadID), site.innerChain)
				} else {
					st.splicePanicHelper(curBlk, curMem, v, site.helper, site.innerChain)
				}
				truncated = true
				break
			}

			rw.CloneValue(curBlk, v)
			if oldID == rec.pushID {
				st.captureRecArgs(rec)
			}
		}

		if !truncated {
			rw.WireTerminator(oldBid, curBlk)
		}
	}

	if len(plan.sites) > 0 {
		st.emitSharedRecoverHandler()
	}

	rw.Finish(pkg, func(id ssa.ValueID) bool {
		if plan.dropRecClo && (id == rec.cloID || id == rec.cloValID || id == rec.cloMemID) {
			return true
		}
		return false
	}, "ehlocal")
	return nil
}

func (st *rewriteState) captureRecArgs(rec *deferInfo) {
	if len(rec.capArgs) > 0 {
		st.recCapMapped = make([]ssa.ValueID, len(rec.capArgs))
		for i, cid := range rec.capArgs {
			st.recCapMapped[i] = st.rw.Lookup(cid)
		}
	}
	if len(rec.directArgs) > 0 {
		st.recDirectMapped = make([]ssa.ValueID, len(rec.directArgs))
		for i, aid := range rec.directArgs {
			st.recDirectMapped[i] = st.rw.Lookup(aid)
		}
	}
}

func (st *rewriteState) emitLocalPanicTransition(
	blk ssa.BlockID,
	mem ssa.ValueID,
	origPayload goir.Value,
	mappedPayload ssa.ValueID,
	innerChain []int,
) {
	// 1. Exact Go 1.21+ panic(nil) -> *runtime.PanicNilError normalization.
	normPayload := mappedPayload
	if !isStaticallyNonNilIface(origPayload) {
		if origPayload.Op() == goir.OpConstNil || origPayload.Op() == goir.OpConstZero {
			res, nextMem := st.fb.AddCall(blk, mem, st.symPanicNil, []goir.TypeID{st.anyTID})
			normPayload = res[0]
			mem = nextMem
		} else {
			nilAny := st.fb.AddConstNil(blk, st.anyTID)
			isNil := st.fb.Block(blk).AddOp(goir.OpCmpEQ, st.boolTID, ssa.NoValue, 0, 0, 0, mappedPayload, nilAny)
			isNil.AddFlags(goir.FlagUnlikely)
			bNil := st.fb.AddBlock()
			bJoin := st.fb.AddBlock()
			st.fb.SetBlock(blk, goir.If(isNil.ID(), bNil, bJoin))

			nilRes, mNil := st.fb.AddCall(bNil, mem, st.symPanicNil, []goir.TypeID{st.anyTID})
			st.fb.SetBlock(bNil, goir.Plain(bJoin))

			// Predecessor order of bJoin: blk (edge 0 = non-nil), bNil (edge 1 = nil).
			normPayload = st.fb.AddPhi(bJoin, st.anyTID, mappedPayload, nilRes[0])
			mem = st.fb.AddPhi(bJoin, st.memTID, mem, mNil)
			blk = bJoin
		}
	}

	// 2. Execute statically-known non-panicking inner defers in strict LIFO order.
	for i := len(innerChain) - 1; i >= 0; i-- {
		d := &st.plan.pushes[innerChain[i]]
		if !st.plan.elideRecDefer {
			mem = st.fb.Block(blk).AddOp(goir.OpIntrinsic, st.memTID, mem, int64(1)<<d.bit, st.symDisarm, 0).ID()
		}
		if d.isClosure {
			capVals := mapArgIDs(st.rw, d.capArgs)
			dirVals := mapArgIDs(st.rw, d.directArgs)
			blk, mem = st.spliceDeferToCont(blk, mem, d, capVals, dirVals, st.fn.Value(d.pushID), nil, nil, nil)
		} else {
			args := mapArgIDs(st.rw, d.directArgs)
			_, nextMem := st.fb.AddCall(blk, mem, st.pkg.InternSymbol(d.sym), d.resTIDs, args...)
			mem = nextMem
		}
	}

	// 3. Disarm d_rec in defer_mask (when kept) before entering local handler so
	// repanics inside D never re-run D while still draining outer defers.
	if !st.plan.elideRecDefer {
		recBit := st.plan.pushes[st.plan.recIdx].bit
		mem = st.fb.Block(blk).AddOp(goir.OpIntrinsic, st.memTID, mem, int64(1)<<recBit, st.symDisarm, 0).ID()
	}

	// 4. Jump to shared local recover handler.
	st.handlerEdges = append(st.handlerEdges, handlerEdge{payload: normPayload, mem: mem})
	st.fb.SetBlock(blk, goir.Plain(st.bHandler))
}

func (st *rewriteState) splicePanicHelper(
	entryBlk ssa.BlockID,
	entryMem ssa.ValueID,
	callVal goir.Value,
	helper goir.Func,
	innerChain []int,
) {
	callArgs := make([]ssa.ValueID, callVal.NumArgs())
	for i := range callVal.NumArgs() {
		callArgs[i] = st.rw.Lookup(callVal.ArgID(i))
	}
	dbg := newInlDebugCtx(st.fb, helper, callVal)

	hdt := helper.DomTree()
	hdt.ComputeFrontiers(helper)
	hrpo := hdt.RPO()
	synthMemPhi := computeSynthMemPhis(helper, hdt, hrpo)

	srw := goir.NewCFGRewriterInto(st.fb, helper, hrpo, entryBlk)
	hSynthMem := make([]ssa.ValueID, helper.NumBlocks())
	hOutMem := make([]ssa.ValueID, helper.NumBlocks())

	for _, hbid := range hrpo {
		hb := helper.Block(hbid)
		nb := srw.Block(hbid)

		var curMem ssa.ValueID
		if hbid == 0 {
			curMem = entryMem
		}
		_, memPhi := srw.EmitPhis(hbid)
		if memPhi != ssa.NoValue {
			curMem = memPhi
		}
		if synthMemPhi[hbid] {
			preds := srw.WiredPreds(hbid)
			mArgs := make([]ssa.ValueID, len(preds))
			for k, wp := range preds {
				mArgs[k] = hOutMem[wp.SrcOldBlk]
			}
			mPhi := st.fb.AddPhi(nb, st.memTID, mArgs...)
			hSynthMem[hbid] = mPhi
			curMem = mPhi
		} else if curMem == ssa.NoValue {
			curMem = hOutMem[hdt.IDom(hbid)]
		}

		isPanicExit := hb.Kind() == goir.BlockExit
		tailPos := -1
		var tailPayID ssa.ValueID
		if isPanicExit {
			tailPos, _, tailPayID, _ = findTailOpPanic(helper, hb)
		}

		for vi := range hb.NumValues() {
			cid := hb.ValueID(vi)
			cv := helper.Value(cid)
			if cv.Op() == goir.OpPhi {
				continue
			}
			if isPanicExit && vi == tailPos {
				origPay := helper.Value(tailPayID)
				st.emitLocalPanicTransition(nb, curMem, origPay, srw.Lookup(tailPayID), innerChain)
				break
			}
			if cv.Op() == goir.OpInitMem {
				srw.MapValue(cid, entryMem)
				continue
			}
			if cv.Op() == goir.OpParam {
				srw.MapValue(cid, callArgs[int(cv.AuxInt())])
				continue
			}
			if mapped, ok := srw.ResolveSelectN(cv); ok {
				srw.MapValue(cid, mapped)
				if cv.IsMemory() {
					curMem = mapped
				}
				continue
			}
			curMem = cloneLocalCalleeInst(srw, st.pkg, st.fb, nb, cv, curMem, dbg)
		}
		hOutMem[hbid] = curMem
		if isPanicExit {
			continue
		}
		srw.WireTerminatorWith(hbid, nb, goir.TermWireOpts{
			SkipTermLoc: true,
			ExtraEdgePhis: func(tgt ssa.BlockID, dst []goir.PhiIncoming) []goir.PhiIncoming {
				if mPhi := hSynthMem[tgt]; mPhi != ssa.NoValue {
					dst = append(dst, goir.PhiIncoming{Phi: mPhi, Value: curMem})
				}
				return dst
			},
		})
		stampBlkDebug(st.fb, nb, hb, dbg)
	}
}

func (st *rewriteState) emitSharedRecoverHandler() {
	bH := st.bHandler
	var recVal, initMem ssa.ValueID
	if len(st.handlerEdges) == 1 {
		recVal = st.handlerEdges[0].payload
		initMem = st.handlerEdges[0].mem
	} else {
		pArgs := make([]ssa.ValueID, len(st.handlerEdges))
		mArgs := make([]ssa.ValueID, len(st.handlerEdges))
		for i, e := range st.handlerEdges {
			pArgs[i] = e.payload
			mArgs[i] = e.mem
		}
		recVal = st.fb.AddPhi(bH, st.anyTID, pArgs...)
		initMem = st.fb.AddPhi(bH, st.memTID, mArgs...)
	}

	var recSlot ssa.ValueID
	if st.plan.singleRecoverID == ssa.NoValue {
		// Multiple or looped OpRecover in D: store into a local slot and clear to
		// nil upon first recover() so subsequent recover() calls return nil.
		allocRes, mAlloc := st.fb.Block(bH).AddMemOp(goir.OpAlloc, initMem, 0, 0, st.anyTID, []goir.TypeID{st.anyPtrTID})
		recSlot = allocRes[0].ID()
		_, mStore := st.fb.Block(bH).AddMemOp(goir.OpStore, mAlloc.ID(), 0, 0, 0, nil, recSlot, recVal)
		initMem = mStore.ID()
	}

	rec := &st.plan.pushes[st.plan.recIdx]
	d := rec.callee
	dbg := newInlDebugCtx(st.fb, d, st.recPushVal)

	st.spliceDeferBody(bH, initMem, rec, dbg, func(nb ssa.BlockID, cv goir.Value, curMem ssa.ValueID) (ssa.ValueID, ssa.ValueID) {
		if st.plan.singleRecoverID != ssa.NoValue {
			return recVal, curMem
		}
		ldRes, mLd := st.fb.Block(nb).AddMemOp(goir.OpLoad, curMem, 0, 0, 0, []goir.TypeID{st.anyTID}, recSlot)
		nilAny := st.fb.AddConstNil(nb, st.anyTID)
		_, mClr := st.fb.Block(nb).AddMemOp(goir.OpStore, mLd.ID(), 0, 0, 0, nil, recSlot, nilAny)
		return ldRes[0].ID(), mClr.ID()
	}, func(nb ssa.BlockID, curMem ssa.ValueID) {
		st.emitRecoveredReturn(nb, curMem)
	})
}

func (st *rewriteState) emitRecoveredReturn(blk ssa.BlockID, curMem ssa.ValueID) {
	if st.plan.hasOuterDefers && !st.plan.elideRecDefer {
		_, mRun := st.fb.Block(blk).AddMemOp(goir.OpDeferRun, curMem, 0, 0, 0, nil)
		curMem = mRun.ID()
	}
	sig := st.fn.Sig()
	nRes := sig.NumResults()
	retVals := make([]ssa.ValueID, nRes)
	for ri := range nRes {
		rtID := sig.ResultID(ri)
		var slotID ssa.ValueID
		if ri < st.fn.NumResultSlots() {
			slotID = st.fn.ResultSlot(ri)
		}
		if slotID != ssa.NoValue {
			ldRes, mLd := st.fb.Block(blk).AddMemOp(goir.OpLoad, curMem, 0, 0, 0, []goir.TypeID{rtID}, st.rw.Lookup(slotID))
			retVals[ri] = ldRes[0].ID()
			curMem = mLd.ID()
		} else {
			retVals[ri] = emitTypedZero(st.pkg, st.fb, blk, rtID)
		}
	}
	st.fb.SetBlock(blk, goir.Ret(retVals...))
}

func mapArgIDs(rw *goir.CFGRewriter, ids []ssa.ValueID) []ssa.ValueID {
	if len(ids) == 0 {
		return nil
	}
	out := make([]ssa.ValueID, len(ids))
	for i, id := range ids {
		out[i] = rw.Lookup(id)
	}
	return out
}

func (st *rewriteState) spliceNilRecoverDefer(entryBlk ssa.BlockID, entryMem ssa.ValueID, runVal goir.Value) ssa.BlockID {
	rec := &st.plan.pushes[st.plan.recIdx]
	liveNil, constBoolNil := evalRecoverBranchState(rec.callee, true)
	bCont, outMem := st.spliceDeferToCont(entryBlk, entryMem, rec, st.recCapMapped, st.recDirectMapped, runVal, liveNil, constBoolNil,
		func(nb ssa.BlockID, _ goir.Value, curMem ssa.ValueID) (ssa.ValueID, ssa.ValueID) {
			return st.fb.AddConstNil(nb, st.anyTID), curMem
		})
	if outMem != ssa.NoValue {
		st.rw.SetCurMem(outMem)
	}
	return bCont
}

func (st *rewriteState) spliceDeferToCont(
	entryBlk ssa.BlockID,
	entryMem ssa.ValueID,
	di *deferInfo,
	capVals, directVals []ssa.ValueID,
	callVal goir.Value,
	liveMask []bool,
	constBool []int8,
	emitRecover func(nb ssa.BlockID, cv goir.Value, curMem ssa.ValueID) (ssa.ValueID, ssa.ValueID),
) (ssa.BlockID, ssa.ValueID) {
	dbg := newInlDebugCtx(st.fb, di.callee, callVal)
	bCont := st.fb.AddBlock()
	var exitMems []ssa.ValueID
	st.spliceDeferBodyFiltered(entryBlk, entryMem, di, capVals, directVals, dbg, liveMask, constBool, emitRecover,
		func(nb ssa.BlockID, curMem ssa.ValueID) {
			exitMems = append(exitMems, curMem)
			st.fb.SetBlock(nb, goir.Plain(bCont))
		})
	if len(exitMems) == 0 {
		st.fb.SetBlock(bCont, goir.Unreachable())
		return bCont, ssa.NoValue
	}
	outMem := exitMems[0]
	if len(exitMems) > 1 {
		allSame := true
		for i := 1; i < len(exitMems); i++ {
			if exitMems[i] != exitMems[0] {
				allSame = false
				break
			}
		}
		if !allSame {
			outMem = st.fb.AddPhi(bCont, st.memTID, exitMems...)
		}
	}
	return bCont, outMem
}

func (st *rewriteState) spliceDeferBody(
	entryBlk ssa.BlockID,
	entryMem ssa.ValueID,
	rec *deferInfo,
	dbg *inlDebugCtx,
	emitRecover func(nb ssa.BlockID, cv goir.Value, curMem ssa.ValueID) (ssa.ValueID, ssa.ValueID),
	emitRet func(nb ssa.BlockID, curMem ssa.ValueID),
) {
	st.spliceDeferBodyFiltered(entryBlk, entryMem, rec, st.recCapMapped, st.recDirectMapped, dbg, nil, nil, emitRecover, emitRet)
}

func (st *rewriteState) spliceDeferBodyFiltered(
	entryBlk ssa.BlockID,
	entryMem ssa.ValueID,
	rec *deferInfo,
	capVals, directVals []ssa.ValueID,
	dbg *inlDebugCtx,
	liveMask []bool,
	constBool []int8,
	emitRecover func(nb ssa.BlockID, cv goir.Value, curMem ssa.ValueID) (ssa.ValueID, ssa.ValueID),
	emitRet func(nb ssa.BlockID, curMem ssa.ValueID),
) {
	d := rec.callee
	cdt := d.DomTree()
	cdt.ComputeFrontiers(d)
	allRPO := cdt.RPO()
	crpo := allRPO
	if liveMask != nil {
		crpo = make([]ssa.BlockID, 0, len(allRPO))
		for _, cbid := range allRPO {
			if liveMask[cbid] {
				crpo = append(crpo, cbid)
			}
		}
	}
	synthMemPhi := computeSynthMemPhis(d, cdt, crpo)

	srw := goir.NewCFGRewriterInto(st.fb, d, crpo, entryBlk)
	cSynthMem := make([]ssa.ValueID, d.NumBlocks())
	cOutMem := make([]ssa.ValueID, d.NumBlocks())

	for _, cbid := range crpo {
		cb := d.Block(cbid)
		nb := srw.Block(cbid)

		var curMem ssa.ValueID
		if cbid == 0 {
			curMem = entryMem
		}
		_, memPhi := srw.EmitPhis(cbid)
		if memPhi != ssa.NoValue {
			curMem = memPhi
		}
		if synthMemPhi[cbid] {
			preds := srw.WiredPreds(cbid)
			mArgs := make([]ssa.ValueID, len(preds))
			for k, wp := range preds {
				mArgs[k] = cOutMem[wp.SrcOldBlk]
			}
			mPhi := st.fb.AddPhi(nb, st.memTID, mArgs...)
			cSynthMem[cbid] = mPhi
			curMem = mPhi
		} else if curMem == ssa.NoValue {
			curMem = cOutMem[cdt.IDom(cbid)]
		}

		for vi := range cb.NumValues() {
			cid := cb.ValueID(vi)
			cv := d.Value(cid)
			if cv.Op() == goir.OpPhi {
				continue
			}
			if rec.envPlan != nil {
				if rec.envPlan.skipVals[cid] {
					continue
				}
				if capIdx, ok := rec.envPlan.loadCap[cid]; ok {
					srw.MapValue(cid, capVals[capIdx])
					continue
				}
			}
			switch cv.Op() {
			case goir.OpInitMem:
				srw.MapValue(cid, entryMem)
				continue
			case goir.OpParam:
				srw.MapValue(cid, directVals[int(cv.AuxInt())])
				continue
			case goir.OpRecover:
				rVal, rMem := emitRecover(nb, cv, curMem)
				srw.MapTuple(cid, []ssa.ValueID{rVal, rMem})
				curMem = rMem
				continue
			case goir.OpSelectN:
				if mapped, ok := srw.ResolveSelectN(cv); ok {
					srw.MapValue(cid, mapped)
					if cv.IsMemory() {
						curMem = mapped
					}
					continue
				}
			}
			curMem = cloneLocalCalleeInst(srw, st.pkg, st.fb, nb, cv, curMem, dbg)
		}
		cOutMem[cbid] = curMem

		if cb.Kind() == goir.BlockRet {
			emitRet(nb, curMem)
			continue
		}
		if constBool != nil && cb.Kind() == goir.BlockIf && cb.NumControls() == 1 && cb.NumSuccs() == 2 {
			if cbVal := constBool[cb.Control(0)]; cbVal != 0 {
				chosen := 1
				if cbVal == 2 {
					chosen = 0
				}
				se := cb.SuccEdge(chosen)
				tgtOld := se.Block()
				srw.RecordPredEdge(tgtOld, cbid, se.Index())
				spec := goir.Plain(srw.Block(tgtOld))
				inc := srw.AppendEdgePhis(tgtOld, se.Index(), nil, nil)
				if mPhi := cSynthMem[tgtOld]; mPhi != ssa.NoValue {
					inc = append(inc, goir.PhiIncoming{Phi: mPhi, Value: curMem})
				}
				if len(inc) > 0 {
					spec = spec.WithEdgePhis(0, inc...)
				}
				st.fb.SetBlock(nb, spec)
				stampBlkDebug(st.fb, nb, cb, dbg)
				continue
			}
		}
		srw.WireTerminatorWith(cbid, nb, goir.TermWireOpts{
			SkipTermLoc: true,
			ExtraEdgePhis: func(tgt ssa.BlockID, dst []goir.PhiIncoming) []goir.PhiIncoming {
				if mPhi := cSynthMem[tgt]; mPhi != ssa.NoValue {
					dst = append(dst, goir.PhiIncoming{Phi: mPhi, Value: curMem})
				}
				return dst
			},
		})
		stampBlkDebug(st.fb, nb, cb, dbg)
	}
}

func cloneLocalCalleeInst(
	srw *goir.CFGRewriter,
	_ *goir.Package,
	fb *goir.FuncBuilder,
	blk ssa.BlockID,
	v goir.Value,
	curMem ssa.ValueID,
	dbg *inlDebugCtx,
) ssa.ValueID {
	newID := srw.CloneValueWith(blk, v, nil, func(ssa.ValueID) ssa.ValueID {
		return curMem
	})
	stampValDebug(fb, newID, v, dbg)
	if v.IsMemory() {
		return newID
	}
	return curMem
}

func computeSynthMemPhis(callee goir.Func, cdt *ssa.DomTree, crpo []ssa.BlockID) []bool {
	n := callee.NumBlocks()
	hasMemPhi := make([]bool, n)
	isMemDef := make([]bool, n)
	var work []ssa.BlockID
	for _, cbid := range crpo {
		cb := callee.Block(cbid)
		for vi := range cb.NumValues() {
			cv := callee.Value(cb.ValueID(vi))
			if cv.Op() == goir.OpInitMem {
				continue
			}
			if cv.Op() == goir.OpPhi {
				if cv.IsMemory() {
					hasMemPhi[cbid] = true
				}
			} else if cv.IsMemory() && !isMemDef[cbid] {
				isMemDef[cbid] = true
				work = append(work, cbid)
			}
		}
	}
	synth := make([]bool, n)
	inWork := make([]bool, n)
	for _, b := range work {
		inWork[b] = true
	}
	for head := 0; head < len(work); head++ {
		b := work[head]
		for _, df := range cdt.Frontier(b) {
			if !hasMemPhi[df] && !synth[df] {
				synth[df] = true
				if !inWork[df] {
					inWork[df] = true
					work = append(work, df)
				}
			}
		}
	}
	return synth
}

type inlDebugCtx struct {
	rootSite int32
}

func newInlDebugCtx(fb *goir.FuncBuilder, callee goir.Func, callVal goir.Value) *inlDebugCtx {
	parent := callVal.InlSite() - 1
	var callScope int32
	if parent < 0 {
		callScope = callVal.Scope()
	}
	root := fb.AddInlSite(goir.InlSite{
		CalleeSym: callee.Sym(),
		CalleeLoc: callee.Loc(),
		CallLoc:   callVal.Loc(),
		Parent:    parent,
		CallScope: callScope,
	})
	for i := range callee.NumInlSites() {
		ns := callee.InlSite(i)
		np := root - 1
		if ns.Parent >= 0 {
			np = root + ns.Parent
		}
		fb.AddInlSite(goir.InlSite{
			CalleeSym: ns.CalleeSym,
			CalleeLoc: ns.CalleeLoc,
			CallLoc:   ns.CallLoc,
			Parent:    np,
		})
	}
	return &inlDebugCtx{rootSite: root}
}

func (c *inlDebugCtx) mapSite(site int32) int32 {
	if c == nil {
		return site
	}
	if site <= 0 {
		return c.rootSite
	}
	return c.rootSite + site
}

func stampValDebug(fb *goir.FuncBuilder, id ssa.ValueID, src goir.Value, dbg *inlDebugCtx) {
	if loc := src.Loc(); loc.FileIdx != 0 || loc.Line != 0 || loc.Col != 0 {
		fb.Value(id).SetLoc(loc)
	}
	if site := dbg.mapSite(src.InlSite()); site != 0 {
		fb.Value(id).SetInlSite(site)
		fb.Value(id).SetScope(0)
	}
}

func stampBlkDebug(fb *goir.FuncBuilder, blk ssa.BlockID, ob goir.Block, dbg *inlDebugCtx) {
	loc := ob.TermLoc()
	site := dbg.mapSite(ob.TermInlSite())
	if loc.FileIdx != 0 || loc.Line != 0 || loc.Col != 0 || site != 0 {
		fb.SetBlockLoc(blk, loc, site)
	}
}

func findOrAddBoolType(pkg *goir.Package) goir.TypeID {
	for id := goir.TypeID(0); int(id) < pkg.NumTypes(); id++ {
		t := pkg.Type(id)
		if t.Name() == "" && t.Kind() == goir.TypeBool {
			return id
		}
	}
	return pkg.AddBasicType(goir.TypeBool)
}

func findOrAddPtrType(pkg *goir.Package, elem goir.TypeID) goir.TypeID {
	for id := goir.TypeID(0); int(id) < pkg.NumTypes(); id++ {
		t := pkg.Type(id)
		if t.Name() == "" && t.Kind() == goir.TypePointer && t.Elem().ID() == elem {
			return id
		}
	}
	return pkg.AddPointerType(elem)
}

func emitTypedZero(pkg *goir.Package, fb *goir.FuncBuilder, blk ssa.BlockID, tid goir.TypeID) ssa.ValueID {
	switch pkg.Type(tid).Kind() {
	case goir.TypeUnsafePtr, goir.TypePointer, goir.TypeSlice,
		goir.TypeMap, goir.TypeChan, goir.TypeInterface, goir.TypeFunc:
		return fb.AddConstNil(blk, tid)
	default:
		return fb.Block(blk).AddOp(goir.OpConstZero, tid, ssa.NoValue, 0, 0, 0).ID()
	}
}
