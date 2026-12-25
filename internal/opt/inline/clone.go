package inline

import (
	"fmt"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func inlineCallerCFG(
	pkg *goir.Package,
	typeIdx *goir.TypeMapper,
	caller goir.Func,
	callerDT *ssa.DomTree,
	lookupSite func(ssa.ValueID) (goir.Func, bool, bool),
) error {
	rpo := callerDT.RPO()
	nOldBlocks := caller.NumBlocks()

	fb := caller.CloneInto(pkg)
	fb.ResetCFG()
	caller.CopyInlSites(fb)

	oldToEntry := make([]ssa.BlockID, nOldBlocks)
	for _, oldBid := range rpo {
		oldToEntry[oldBid] = fb.AddBlock()
	}

	valMap := make(map[ssa.ValueID]ssa.ValueID, caller.NumValues()*2)
	tupleMap := make(map[ssa.ValueID][]ssa.ValueID)

	type wiredEdge struct{ oldPredIdx int }
	wiredPreds := make([][]wiredEdge, nOldBlocks)
	emittedPhis := make([][]ssa.ValueID, nOldBlocks)
	oldPhis := make([][]ssa.ValueID, nOldBlocks)

	findOldPredIdx := func(oldSrc ssa.BlockID, oldSuccSlot int, oldTgt ssa.BlockID) int {
		tb := caller.Block(oldTgt)
		for pi := range tb.NumPreds() {
			pe := tb.PredEdge(pi)
			if pe.Block() == oldSrc && pe.Index() == oldSuccSlot {
				return pi
			}
		}
		return -1
	}

	for _, oldBid := range rpo {
		ob := caller.Block(oldBid)
		curBlk := oldToEntry[oldBid]

		// 1. Emit OpPhi nodes for oldBid using already-wired forward edges.
		for vi := range ob.NumValues() {
			oldID := ob.ValueID(vi)
			v := caller.Value(oldID)
			if v.Op() != goir.OpPhi {
				break
			}
			preds := wiredPreds[oldBid]
			phiArgs := make([]ssa.ValueID, len(preds))
			for k, wp := range preds {
				phiArgs[k] = valMap[v.ArgID(wp.oldPredIdx)]
			}
			newPhi := fb.AddPhi(curBlk, v.TypeID(), phiArgs...)
			fb.Value(newPhi).SetFlags(v.Flags())
			valMap[oldID] = newPhi
			emittedPhis[oldBid] = append(emittedPhis[oldBid], newPhi)
			oldPhis[oldBid] = append(oldPhis[oldBid], oldID)
		}

		// 2. Emit non-Phi instructions, splicing multi-block callees at chosen OpCall sites.
		for vi := range ob.NumValues() {
			oldID := ob.ValueID(vi)
			v := caller.Value(oldID)
			if v.Op() == goir.OpPhi {
				continue
			}

			if v.Op() == goir.OpSelectN {
				if elems, ok := tupleMap[v.ArgID(0)]; ok {
					valMap[oldID] = elems[int(v.AuxInt())]
					continue
				}
			}

			if v.Op() == goir.OpCall {
				if callee, crossPkg, doInline := lookupSite(oldID); doInline {
					callMem := valMap[v.MemoryArg()]
					callArgs := make([]ssa.ValueID, v.NumArgs())
					for ai := range v.NumArgs() {
						callArgs[ai] = valMap[v.ArgID(ai)]
					}
					nextBlk, outRes, outMem, err := spliceCallee(pkg, typeIdx, fb, curBlk, callMem, callArgs, v, callee, crossPkg)
					if err != nil {
						return err
					}
					curBlk = nextBlk
					if v.IsMemory() {
						valMap[oldID] = outMem
					} else {
						tupleMap[oldID] = append(outRes, outMem)
					}
					continue
				}
			}

			newID, elems, err := cloneInst(pkg, typeIdx, nil, fb, curBlk, caller, v, valMap, false, nil)
			if err != nil {
				return err
			}
			if elems != nil {
				tupleMap[oldID] = elems
			} else {
				valMap[oldID] = newID
			}
		}

		// 3. Wire block terminator from curBlk (which may be a post-inline merge block).
		nSuccs := ob.NumSuccs()
		targets := make([]ssa.BlockID, nSuccs)
		for si := range nSuccs {
			targets[si] = oldToEntry[ob.Succ(si)]
		}
		controls := make([]ssa.ValueID, ob.NumControls())
		for ci := range ob.NumControls() {
			controls[ci] = valMap[ob.Control(ci)]
		}
		var cases []int64
		if ob.NumSwitchCases() > 0 {
			cases = make([]int64, ob.NumSwitchCases())
			for ci := range ob.NumSwitchCases() {
				cases[ci] = ob.SwitchCase(ci)
			}
		}
		spec := goir.BlockSpec{
			Kind:     ob.Kind(),
			Controls: controls,
			Targets:  targets,
			Cases:    cases,
		}
		for si := range nSuccs {
			tgtOld := ob.Succ(si)
			oldPredIdx := findOldPredIdx(oldBid, si, tgtOld)
			wiredPreds[tgtOld] = append(wiredPreds[tgtOld], wiredEdge{oldPredIdx: oldPredIdx})
			if len(emittedPhis[tgtOld]) > 0 {
				incomings := make([]goir.PhiIncoming, len(emittedPhis[tgtOld]))
				for pi, newPhi := range emittedPhis[tgtOld] {
					oldPhi := caller.Value(oldPhis[tgtOld][pi])
					incomings[pi] = goir.PhiIncoming{
						Phi:   newPhi,
						Value: valMap[oldPhi.ArgID(oldPredIdx)],
					}
				}
				spec = spec.WithEdgePhis(si, incomings...)
			}
		}
		fb.SetBlock(curBlk, spec)
		stampBlockDebug(fb, curBlk, ob, nil)
	}

	caller.RemapResultSlots(fb, func(id ssa.ValueID) ssa.ValueID { return valMap[id] })
	caller.RemapVars(fb, func(id ssa.ValueID) ssa.ValueID { return valMap[id] })
	pkg.ReplaceFunc(fb)
	return nil
}

// spliceCallee expands callee (single-block or multi-block CFG) starting inside
// entryBlk with incoming caller memory callMem and arguments callArgs.
// Returns the continuation block where caller instructions resume, the return
// result ValueIDs, and the outgoing post-call TypeMem token.
func spliceCallee(
	pkg *goir.Package,
	typeIdx *goir.TypeMapper,
	fb *goir.FuncBuilder,
	entryBlk ssa.BlockID,
	callMem ssa.ValueID,
	callArgs []ssa.ValueID,
	callVal goir.Value,
	callee goir.Func,
	crossPkg bool,
) (contBlk ssa.BlockID, results []ssa.ValueID, outMem ssa.ValueID, err error) {
	dbg := newInlineDebugCtx(pkg, fb, callee, callVal, crossPkg)
	var typeMemo map[goir.TypeID]goir.TypeID
	if crossPkg {
		typeMemo = make(map[goir.TypeID]goir.TypeID, 16)
	}
	sig := callee.Sig()
	nRes := sig.NumResults()
	resTypes := make([]goir.TypeID, nRes)
	for ri := range nRes {
		rt, terr := typeIdx.MapType(sig.Result(ri), crossPkg, typeMemo)
		if terr != nil {
			return 0, nil, ssa.NoValue, terr
		}
		resTypes[ri] = rt
	}

	// Fast path: single-block BlockRet callee expands directly into entryBlk.
	if callee.NumBlocks() == 1 && callee.Block(0).Kind() == goir.BlockRet {
		cb := callee.Block(0)
		cMap := make(map[ssa.ValueID]ssa.ValueID, callee.NumValues())
		cTuples := make(map[ssa.ValueID][]ssa.ValueID)
		curMem := callMem

		for ci := range cb.NumValues() {
			cid := cb.ValueID(ci)
			cv := callee.Value(cid)
			switch cv.Op() {
			case goir.OpInitMem:
				cMap[cid] = callMem
				continue
			case goir.OpParam:
				cMap[cid] = callArgs[int(cv.AuxInt())]
				continue
			case goir.OpSelectN:
				if elems, ok := cTuples[cv.ArgID(0)]; ok {
					mapped := elems[int(cv.AuxInt())]
					cMap[cid] = mapped
					if cv.IsMemory() {
						curMem = mapped
					}
					continue
				}
			}
			newID, elems, cerr := cloneInst(pkg, typeIdx, typeMemo, fb, entryBlk, callee, cv, cMap, crossPkg, dbg)
			if cerr != nil {
				return 0, nil, ssa.NoValue, cerr
			}
			if elems != nil {
				cTuples[cid] = elems
				curMem = elems[len(elems)-1]
			} else {
				cMap[cid] = newID
				if cv.IsMemory() {
					curMem = newID
				}
			}
		}

		if nRes > 0 {
			results = make([]ssa.ValueID, nRes)
			for ri := range nRes {
				results[ri] = cMap[cb.Control(ri)]
			}
		}
		return entryBlk, results, curMem, nil
	}

	// General multi-block CFG splicing.
	cdt := callee.DomTree()
	frontiers := computeCalleeFrontiers(callee, cdt)
	crpo := cdt.RPO()
	nCBlocks := callee.NumBlocks()

	// Identify memory-modifying blocks in callee and compute iterated dominance
	// frontiers so every join block with differing incoming memory states gets
	// a valid TypeMem Phi even if callee itself had no memory op after the join.
	hasExistingMemPhi := make([]bool, nCBlocks)
	memDefBlocks := make([]ssa.BlockID, 0)
	isMemDef := make([]bool, nCBlocks)
	for _, cbid := range crpo {
		cb := callee.Block(cbid)
		for vi := range cb.NumValues() {
			cv := callee.Value(cb.ValueID(vi))
			switch cv.Op() {
			case goir.OpInitMem:
				continue
			case goir.OpPhi:
				if cv.IsMemory() {
					hasExistingMemPhi[cbid] = true
				}
			default:
				if cv.IsMemory() {
					if !isMemDef[cbid] {
						isMemDef[cbid] = true
						memDefBlocks = append(memDefBlocks, cbid)
					}
				}
			}
		}
	}

	synthMemPhi := make([]bool, nCBlocks)
	if len(memDefBlocks) > 0 {
		inWork := make([]bool, nCBlocks)
		work := make([]ssa.BlockID, 0, len(memDefBlocks))
		for _, b := range memDefBlocks {
			inWork[b] = true
			work = append(work, b)
		}
		for head := 0; head < len(work); head++ {
			b := work[head]
			for _, df := range frontiers[b] {
				if !hasExistingMemPhi[df] && !synthMemPhi[df] {
					synthMemPhi[df] = true
					if !inWork[df] {
						inWork[df] = true
						work = append(work, df)
					}
				}
			}
		}
	}

	// Count reachable BlockRet exits in callee.
	var retExits []ssa.BlockID
	for _, cbid := range crpo {
		if callee.Block(cbid).Kind() == goir.BlockRet {
			retExits = append(retExits, cbid)
		}
	}
	if len(retExits) == 0 {
		return 0, nil, ssa.NoValue, fmt.Errorf("inline: callee %s has no reachable BlockRet", callee.Sym())
	}

	// Map callee blocks into caller's FuncBuilder: callee entry b0 maps to entryBlk.
	cBlkMap := make([]ssa.BlockID, nCBlocks)
	for _, cbid := range crpo {
		if cbid == 0 {
			cBlkMap[cbid] = entryBlk
		} else {
			cBlkMap[cbid] = fb.AddBlock()
		}
	}

	needMergeBlk := len(retExits) > 1
	var mergeBlk ssa.BlockID
	if needMergeBlk {
		mergeBlk = fb.AddBlock()
	}

	cMap := make(map[ssa.ValueID]ssa.ValueID, callee.NumValues())
	cTuples := make(map[ssa.ValueID][]ssa.ValueID)

	type cWiredEdge struct {
		oldPredIdx int
		srcCBlk    ssa.BlockID
	}
	cWiredPreds := make([][]cWiredEdge, nCBlocks)
	cEmittedPhis := make([][]ssa.ValueID, nCBlocks)
	cOldPhis := make([][]ssa.ValueID, nCBlocks)
	cSynthMemPhiID := make([]ssa.ValueID, nCBlocks)
	cOutMem := make([]ssa.ValueID, nCBlocks)

	findCalleeOldPredIdx := func(src, tgt ssa.BlockID, succSlot int) int {
		tb := callee.Block(tgt)
		for pi := range tb.NumPreds() {
			pe := tb.PredEdge(pi)
			if pe.Block() == src && pe.Index() == succSlot {
				return pi
			}
		}
		return -1
	}

	var retExitMems []ssa.ValueID
	var retExitVals [][]ssa.ValueID
	if needMergeBlk && nRes > 0 {
		retExitVals = make([][]ssa.ValueID, nRes)
	}
	var singleRetBlk ssa.BlockID
	var singleRetMem ssa.ValueID
	var singleRetVals []ssa.ValueID

	for _, cbid := range crpo {
		cb := callee.Block(cbid)
		nb := cBlkMap[cbid]

		// Determine live incoming memory token for this callee block.
		var curMem ssa.ValueID
		if cbid == 0 {
			curMem = callMem
		}

		// 1. Emit original callee OpPhi nodes for cbid.
		for vi := range cb.NumValues() {
			cid := cb.ValueID(vi)
			cv := callee.Value(cid)
			if cv.Op() != goir.OpPhi {
				break
			}
			tid, terr := typeIdx.MapType(cv.Type(), crossPkg, typeMemo)
			if terr != nil {
				return 0, nil, ssa.NoValue, terr
			}
			preds := cWiredPreds[cbid]
			phiArgs := make([]ssa.ValueID, len(preds))
			for k, wp := range preds {
				phiArgs[k] = cMap[cv.ArgID(wp.oldPredIdx)]
			}
			newPhi := fb.AddPhi(nb, tid, phiArgs...)
			fb.Value(newPhi).SetFlags(cv.Flags())
			cMap[cid] = newPhi
			cEmittedPhis[cbid] = append(cEmittedPhis[cbid], newPhi)
			cOldPhis[cbid] = append(cOldPhis[cbid], cid)
			if cv.IsMemory() {
				curMem = newPhi
			}
		}

		// Emit synthetic memory Phi if IDF required one and callee didn't have one.
		if synthMemPhi[cbid] {
			preds := cWiredPreds[cbid]
			memArgs := make([]ssa.ValueID, len(preds))
			for k, wp := range preds {
				memArgs[k] = cOutMem[wp.srcCBlk]
			}
			mPhi := fb.AddPhi(nb, pkg.MemType(), memArgs...)
			cSynthMemPhiID[cbid] = mPhi
			curMem = mPhi
		} else if curMem == ssa.NoValue {
			curMem = cOutMem[cdt.IDom(cbid)]
		}

		// 2. Emit non-Phi instructions in cb.
		for vi := range cb.NumValues() {
			cid := cb.ValueID(vi)
			cv := callee.Value(cid)
			if cv.Op() == goir.OpPhi {
				continue
			}
			switch cv.Op() {
			case goir.OpInitMem:
				cMap[cid] = callMem
				continue
			case goir.OpParam:
				cMap[cid] = callArgs[int(cv.AuxInt())]
				continue
			case goir.OpSelectN:
				if elems, ok := cTuples[cv.ArgID(0)]; ok {
					mapped := elems[int(cv.AuxInt())]
					cMap[cid] = mapped
					if cv.IsMemory() {
						curMem = mapped
					}
					continue
				}
			}
			newID, elems, cerr := cloneInst(pkg, typeIdx, typeMemo, fb, nb, callee, cv, cMap, crossPkg, dbg)
			if cerr != nil {
				return 0, nil, ssa.NoValue, cerr
			}
			if elems != nil {
				cTuples[cid] = elems
				curMem = elems[len(elems)-1]
			} else {
				cMap[cid] = newID
				if cv.IsMemory() {
					curMem = newID
				}
			}
		}

		cOutMem[cbid] = curMem

		// 3. Handle block terminator.
		if cb.Kind() == goir.BlockRet {
			if needMergeBlk {
				retExitMems = append(retExitMems, curMem)
				for ri := range nRes {
					retExitVals[ri] = append(retExitVals[ri], cMap[cb.Control(ri)])
				}
				fb.SetBlock(nb, goir.Plain(mergeBlk))
			} else {
				singleRetBlk = nb
				singleRetMem = curMem
				if nRes > 0 {
					singleRetVals = make([]ssa.ValueID, nRes)
					for ri := range nRes {
						singleRetVals[ri] = cMap[cb.Control(ri)]
					}
				}
			}
			continue
		}

		nSuccs := cb.NumSuccs()
		targets := make([]ssa.BlockID, nSuccs)
		for si := range nSuccs {
			targets[si] = cBlkMap[cb.Succ(si)]
		}
		controls := make([]ssa.ValueID, cb.NumControls())
		for ci := range cb.NumControls() {
			controls[ci] = cMap[cb.Control(ci)]
		}
		var cases []int64
		if cb.NumSwitchCases() > 0 {
			cases = make([]int64, cb.NumSwitchCases())
			for ci := range cb.NumSwitchCases() {
				cases[ci] = cb.SwitchCase(ci)
			}
		}
		spec := goir.BlockSpec{
			Kind:     cb.Kind(),
			Controls: controls,
			Targets:  targets,
			Cases:    cases,
		}
		for si := range nSuccs {
			tgtC := cb.Succ(si)
			oldPredIdx := findCalleeOldPredIdx(cbid, tgtC, si)
			cWiredPreds[tgtC] = append(cWiredPreds[tgtC], cWiredEdge{oldPredIdx: oldPredIdx, srcCBlk: cbid})
			var incomings []goir.PhiIncoming
			for pi, newPhi := range cEmittedPhis[tgtC] {
				oldPhi := callee.Value(cOldPhis[tgtC][pi])
				incomings = append(incomings, goir.PhiIncoming{
					Phi:   newPhi,
					Value: cMap[oldPhi.ArgID(oldPredIdx)],
				})
			}
			if mPhi := cSynthMemPhiID[tgtC]; mPhi != ssa.NoValue {
				incomings = append(incomings, goir.PhiIncoming{
					Phi:   mPhi,
					Value: curMem,
				})
			}
			if len(incomings) > 0 {
				spec = spec.WithEdgePhis(si, incomings...)
			}
		}
		fb.SetBlock(nb, spec)
		stampBlockDebug(fb, nb, cb, dbg)
	}

	if !needMergeBlk {
		return singleRetBlk, singleRetVals, singleRetMem, nil
	}

	// Merge multiple BlockRet exits into mergeBlk with OpPhi for memory and results.
	allSameMem := true
	for i := 1; i < len(retExitMems); i++ {
		if retExitMems[i] != retExitMems[0] {
			allSameMem = false
			break
		}
	}
	if allSameMem {
		outMem = retExitMems[0]
	} else {
		outMem = fb.AddPhi(mergeBlk, pkg.MemType(), retExitMems...)
	}

	if nRes > 0 {
		results = make([]ssa.ValueID, nRes)
		for ri := range nRes {
			results[ri] = fb.AddPhi(mergeBlk, resTypes[ri], retExitVals[ri]...)
		}
	}
	return mergeBlk, results, outMem, nil
}

func cloneInst(
	pkg *goir.Package,
	typeIdx *goir.TypeMapper,
	typeMemo map[goir.TypeID]goir.TypeID,
	fb *goir.FuncBuilder,
	blk ssa.BlockID,
	srcFn goir.Func,
	v goir.Value,
	valMap map[ssa.ValueID]ssa.ValueID,
	crossPkg bool,
	dbg *inlineDebugCtx,
) (ssa.ValueID, []ssa.ValueID, error) {
	switch v.Op() {
	case goir.OpInitMem:
		return fb.InitMem(), nil, nil
	case goir.OpParam:
		return fb.Param(int(v.AuxInt())), nil, nil
	case goir.OpConstInt:
		tid, err := typeIdx.MapType(v.Type(), crossPkg, typeMemo)
		if err != nil {
			return ssa.NoValue, nil, err
		}
		id := fb.AddConstInt(blk, tid, v.AuxInt())
		fb.Value(id).SetFlags(v.Flags())
		return id, nil, nil
	case goir.OpConstNil:
		tid, err := typeIdx.MapType(v.Type(), crossPkg, typeMemo)
		if err != nil {
			return ssa.NoValue, nil, err
		}
		id := fb.AddConstNil(blk, tid)
		fb.Value(id).SetFlags(v.Flags())
		return id, nil, nil
	case goir.OpConstString:
		tid, err := typeIdx.MapType(v.Type(), crossPkg, typeMemo)
		if err != nil {
			return ssa.NoValue, nil, err
		}
		id := fb.AddConstString(blk, tid, v.SymName())
		fb.Value(id).SetFlags(v.Flags())
		return id, nil, nil
	case goir.OpUndef:
		tid, err := typeIdx.MapType(v.Type(), crossPkg, typeMemo)
		if err != nil {
			return ssa.NoValue, nil, err
		}
		id := fb.AddUndef(blk, tid)
		fb.Value(id).SetFlags(v.Flags())
		return id, nil, nil
	}

	args := make([]ssa.ValueID, v.NumArgs())
	for ai := range v.NumArgs() {
		args[ai] = valMap[v.ArgID(ai)]
	}
	auxSym := goir.SymID(0)
	if v.Op().UsesAuxSym() {
		if crossPkg {
			auxSym = pkg.InternSymbol(v.SymName())
		} else {
			auxSym = v.AuxSym()
		}
	}
	auxType := goir.TypeID(0)
	if v.Op().UsesAuxType() && v.AuxType() != 0 {
		if crossPkg {
			t, ok := v.AuxTypeHandle()
			if !ok {
				return ssa.NoValue, nil, fmt.Errorf("inline: cannot resolve auxType %d for %s", v.AuxType(), v.Op())
			}
			tid, err := typeIdx.MapType(t, true, typeMemo)
			if err != nil {
				return ssa.NoValue, nil, err
			}
			auxType = tid
		} else {
			auxType = v.AuxType()
		}
	}

	if v.Op() == goir.OpCall {
		var resTypes []goir.TypeID
		if v.Type().IsTuple() {
			nRes := v.Type().NumTupleElems() - 1
			resTypes = make([]goir.TypeID, nRes)
			for ri := range nRes {
				tid, err := typeIdx.MapType(v.Type().TupleElem(ri), crossPkg, typeMemo)
				if err != nil {
					return ssa.NoValue, nil, err
				}
				resTypes[ri] = tid
			}
		}
		res, nextMem := fb.AddCall(blk, valMap[v.MemoryArg()], auxSym, resTypes, args...)
		if len(resTypes) == 0 {
			fb.Value(nextMem).SetFlags(v.Flags())
			stampDebug(fb, nextMem, v, dbg)
			return nextMem, nil, nil
		}
		callOp := fb.Value(res[0]).Arg(0)
		callOp.SetFlags(v.Flags())
		stampDebug(fb, callOp.ID(), v, dbg)
		elems := append(res, nextMem)
		for _, eid := range elems {
			stampDebug(fb, eid, v, dbg)
		}
		return ssa.NoValue, elems, nil
	}

	if goir.IsTupleWithTrailingMem(v.Type()) {
		nRes := v.Type().NumTupleElems() - 1
		resTypes := make([]goir.TypeID, nRes)
		for ri := range nRes {
			tid, err := typeIdx.MapType(v.Type().TupleElem(ri), crossPkg, typeMemo)
			if err != nil {
				return ssa.NoValue, nil, err
			}
			resTypes[ri] = tid
		}
		res, nextMem := fb.Block(blk).AddMemOp(v.Op(), valMap[v.MemoryArg()], v.AuxInt(), auxSym, auxType, resTypes, args...)
		tupleOp := res[0].Arg(0)
		tupleOp.SetFlags(v.Flags())
		stampDebug(fb, tupleOp.ID(), v, dbg)
		elems := make([]ssa.ValueID, len(res)+1)
		for i, rv := range res {
			elems[i] = rv.ID()
			stampDebug(fb, rv.ID(), v, dbg)
		}
		elems[len(res)] = nextMem.ID()
		stampDebug(fb, nextMem.ID(), v, dbg)
		return ssa.NoValue, elems, nil
	}

	tid, err := typeIdx.MapType(v.Type(), crossPkg, typeMemo)
	if err != nil {
		return ssa.NoValue, nil, err
	}
	memArg := ssa.NoValue
	if !v.IsPure() {
		memArg = valMap[v.MemoryArg()]
	}
	nv := fb.Block(blk).AddOp(v.Op(), tid, memArg, v.AuxInt(), auxSym, auxType, args...)
	nv.SetFlags(v.Flags())
	stampDebug(fb, nv.ID(), v, dbg)
	return nv.ID(), nil, nil
}

// computeCalleeFrontiers computes dominance frontiers for callee without
// mutating cdt so a cached shared DomTree remains safe for concurrent readers.
func computeCalleeFrontiers(callee goir.Func, cdt *ssa.DomTree) [][]ssa.BlockID {
	n := callee.NumBlocks()
	rpo := cdt.RPO()
	reachable := make([]bool, n)
	for _, b := range rpo {
		reachable[b] = true
	}
	df := make([][]ssa.BlockID, n)
	hasEdge := make([]map[ssa.BlockID]bool, n)
	for _, b := range rpo {
		cb := callee.Block(b)
		if cb.NumPreds() < 2 {
			continue
		}
		idomB := cdt.IDom(b)
		for i := range cb.NumPreds() {
			p := cb.Pred(i)
			if uint64(p) >= uint64(n) || !reachable[p] {
				continue
			}
			runner := p
			for runner != ssa.NoBlock && runner != idomB {
				if hasEdge[runner] == nil {
					hasEdge[runner] = make(map[ssa.BlockID]bool)
				}
				if !hasEdge[runner][b] {
					hasEdge[runner][b] = true
					df[runner] = append(df[runner], b)
				}
				parent := cdt.IDom(runner)
				if runner == parent {
					break
				}
				runner = parent
			}
		}
	}
	return df
}
