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
	lookupSite func(ssa.ValueID) (goir.Func, bool, bool, []ssa.ValueID, *closureEnvPlan, bool),
) error {
	rpo := callerDT.RPO()
	dropClo, bypassCloMem := collectDeadInlinedClosures(caller, rpo, lookupSite)

	rw := goir.NewCFGRewriter(pkg, caller, rpo)
	fb := rw.Builder()

	for _, oldBid := range rw.RPO() {
		ob := caller.Block(oldBid)
		curBlk := rw.BeginBlock(oldBid).BlockID()

		for vi := range ob.NumValues() {
			oldID := ob.ValueID(vi)
			v := caller.Value(oldID)
			if v.Op() == goir.OpPhi {
				continue
			}
			if dropClo[oldID] {
				continue
			}
			if memSrc, ok := bypassCloMem[oldID]; ok {
				rw.MapValue(oldID, rw.Lookup(memSrc))
				continue
			}

			if elem, ok := rw.ResolveSelectN(v); ok {
				rw.MapValue(oldID, elem)
				continue
			}

			if v.Op() == goir.OpCall || v.Op() == goir.OpCallIndirect {
				if callee, crossPkg, runtimeHelper, capIDs, envPlan, doInline := lookupSite(oldID); doInline {
					argStart := 0
					if v.Op() == goir.OpCallIndirect {
						argStart = 1
					}
					callMem := rw.Lookup(v.MemoryArg())
					callArgs := make([]ssa.ValueID, v.NumArgs()-argStart)
					for ai := argStart; ai < v.NumArgs(); ai++ {
						callArgs[ai-argStart] = rw.Lookup(v.ArgID(ai))
					}
					var captureArgs []ssa.ValueID
					if len(capIDs) > 0 {
						captureArgs = make([]ssa.ValueID, len(capIDs))
						for ci, cid := range capIDs {
							captureArgs[ci] = rw.Lookup(cid)
						}
					}
					nextBlk, outRes, outMem, err := spliceCallee(pkg, typeIdx, fb, curBlk, callMem, callArgs, captureArgs, envPlan, v, callee, crossPkg, runtimeHelper)
					if err != nil {
						return err
					}
					curBlk = nextBlk
					if v.IsMemory() {
						rw.MapValue(oldID, outMem)
					} else {
						rw.MapTuple(oldID, append(outRes, outMem))
					}
					continue
				}
			}

			newID, elems, err := cloneInst(rw, pkg, typeIdx, nil, curBlk, caller, v, false, false, nil)
			if err != nil {
				return err
			}
			if elems != nil {
				rw.MapTuple(oldID, elems)
			} else {
				rw.MapValue(oldID, newID)
			}
		}

		rw.WireTerminator(oldBid, curBlk)
	}

	rw.Finish(pkg, nil, "")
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
	captureArgs []ssa.ValueID,
	envPlan *closureEnvPlan,
	callVal goir.Value,
	callee goir.Func,
	crossPkg bool,
	runtimeHelper bool,
) (contBlk ssa.BlockID, results []ssa.ValueID, outMem ssa.ValueID, err error) {
	dbg := newInlineDebugCtx(pkg, fb, callee, callVal, crossPkg)
	var typeMemo map[goir.TypeID]goir.TypeID
	if crossPkg {
		typeMemo = make(map[goir.TypeID]goir.TypeID, 16)
	}
	mapType := func(t goir.Type) (goir.TypeID, error) {
		if runtimeHelper {
			return mapRuntimeType(typeIdx, t, typeMemo)
		}
		return typeIdx.MapType(t, crossPkg, typeMemo)
	}
	sig := callee.Sig()
	nRes := sig.NumResults()
	resTypes := make([]goir.TypeID, nRes)
	for ri := range nRes {
		rt, terr := mapType(sig.Result(ri))
		if terr != nil {
			return 0, nil, ssa.NoValue, terr
		}
		resTypes[ri] = rt
	}

	cloneCalleeBlockVals := func(rw *goir.CFGRewriter, cb goir.Block, dstBlk ssa.BlockID, curMem ssa.ValueID) (ssa.ValueID, error) {
		for vi := range cb.NumValues() {
			cid := cb.ValueID(vi)
			cv := callee.Value(cid)
			if cv.Op() == goir.OpPhi {
				continue
			}
			if envPlan != nil {
				if envPlan.skipVals[cid] {
					continue
				}
				if capIdx, ok := envPlan.loadCap[cid]; ok {
					rw.MapValue(cid, captureArgs[capIdx])
					continue
				}
			}
			switch cv.Op() {
			case goir.OpInitMem:
				rw.MapValue(cid, callMem)
				continue
			case goir.OpParam:
				rw.MapValue(cid, callArgs[int(cv.AuxInt())])
				continue
			case goir.OpSelectN:
				if mapped, ok := rw.ResolveSelectN(cv); ok {
					rw.MapValue(cid, mapped)
					if cv.IsMemory() {
						curMem = mapped
					}
					continue
				}
			}
			newID, elems, cerr := cloneInst(rw, pkg, typeIdx, typeMemo, dstBlk, callee, cv, crossPkg, runtimeHelper, dbg)
			if cerr != nil {
				return ssa.NoValue, cerr
			}
			if elems != nil {
				rw.MapTuple(cid, elems)
				curMem = elems[len(elems)-1]
			} else {
				rw.MapValue(cid, newID)
				if cv.IsMemory() {
					curMem = newID
				}
			}
		}
		return curMem, nil
	}

	// Fast path: single-block BlockRet callee expands directly into entryBlk.
	if callee.NumBlocks() == 1 && callee.Block(0).Kind() == goir.BlockRet {
		cb := callee.Block(0)
		rw := goir.NewCFGRewriterWithBlocks(fb, callee, []ssa.BlockID{0}, []ssa.BlockID{entryBlk})
		curMem, cerr := cloneCalleeBlockVals(rw, cb, entryBlk, callMem)
		if cerr != nil {
			return 0, nil, ssa.NoValue, cerr
		}
		if nRes > 0 {
			results = make([]ssa.ValueID, nRes)
			for ri := range nRes {
				results[ri] = rw.Lookup(cb.Control(ri))
			}
		}
		return entryBlk, results, curMem, nil
	}

	// General multi-block CFG splicing.
	cdt := callee.DomTree()
	cdt.ComputeFrontiers(callee)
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
				if cv.IsMemory() && !isMemDef[cbid] {
					isMemDef[cbid] = true
					memDefBlocks = append(memDefBlocks, cbid)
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
			for _, df := range cdt.Frontier(b) {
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

	rw := goir.NewCFGRewriterInto(fb, callee, crpo, entryBlk)
	needMergeBlk := len(retExits) > 1
	var mergeBlk ssa.BlockID
	if needMergeBlk {
		mergeBlk = fb.AddBlock()
	}

	cSynthMemPhiID := make([]ssa.ValueID, nCBlocks)
	cOutMem := make([]ssa.ValueID, nCBlocks)
	phiOpts := goir.PhiEmitOpts{MapType: mapType}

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
		nb := rw.Block(cbid)

		var curMem ssa.ValueID
		if cbid == 0 {
			curMem = callMem
		}

		_, memPhi, perr := rw.EmitPhisWith(cbid, phiOpts)
		if perr != nil {
			return 0, nil, ssa.NoValue, perr
		}
		if memPhi != ssa.NoValue {
			curMem = memPhi
		}

		// Emit synthetic memory Phi if IDF required one and callee didn't have one.
		if synthMemPhi[cbid] {
			preds := rw.WiredPreds(cbid)
			memArgs := make([]ssa.ValueID, len(preds))
			for k, wp := range preds {
				memArgs[k] = cOutMem[wp.SrcOldBlk]
			}
			mPhi := fb.AddPhi(nb, pkg.MemType(), memArgs...)
			cSynthMemPhiID[cbid] = mPhi
			curMem = mPhi
		} else if curMem == ssa.NoValue {
			curMem = cOutMem[cdt.IDom(cbid)]
		}

		curMem, cerr := cloneCalleeBlockVals(rw, cb, nb, curMem)
		if cerr != nil {
			return 0, nil, ssa.NoValue, cerr
		}
		cOutMem[cbid] = curMem

		if cb.Kind() == goir.BlockRet {
			if needMergeBlk {
				retExitMems = append(retExitMems, curMem)
				for ri := range nRes {
					retExitVals[ri] = append(retExitVals[ri], rw.Lookup(cb.Control(ri)))
				}
				fb.SetBlock(nb, goir.Plain(mergeBlk))
			} else {
				singleRetBlk = nb
				singleRetMem = curMem
				if nRes > 0 {
					singleRetVals = make([]ssa.ValueID, nRes)
					for ri := range nRes {
						singleRetVals[ri] = rw.Lookup(cb.Control(ri))
					}
				}
			}
			continue
		}

		rw.WireTerminatorWith(cbid, nb, goir.TermWireOpts{
			SkipTermLoc: true,
			ExtraEdgePhis: func(tgtC ssa.BlockID, dst []goir.PhiIncoming) []goir.PhiIncoming {
				if mPhi := cSynthMemPhiID[tgtC]; mPhi != ssa.NoValue {
					dst = append(dst, goir.PhiIncoming{Phi: mPhi, Value: curMem})
				}
				return dst
			},
		})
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
