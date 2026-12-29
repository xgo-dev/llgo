package prove

import (
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// threadShortCircuitBoolPhis jump-threads Go short-circuit `&&`/`||` merge
// blocks before dominator-tree prove analysis.
//
// GoIR lowers `if A || B { ... }` and `if A && B { ... }` as:
//
//	P: Plain -> M           (passes ConstInt(0/1) to condPhi)
//	Q: Plain -> M           (passes dynamic bool cmp to condPhi)
//	M: condPhi = Phi(cmp, const); [memPhi = Phi(mQ, mP)]; If condPhi -> S0, S1
//
// Because P -> M -> F (the branch opposite to const) is statically present in
// the CFG even though dynamically impossible, Q does not dominate F, blocking
// prove from carrying branch facts and pure-load values across `&&`/`||`
// chains. Redirecting P directly to T (the constant-selected successor) makes
// Q dominate M and F cleanly in SSA without duplicating code.
func threadShortCircuitBoolPhis(pkg *goir.Package, fn goir.Func) (goir.Func, bool) {
	changedAny := false
	for range 8 {
		next, changed := threadShortCircuitBoolPhisOnce(pkg, fn)
		if !changed {
			break
		}
		fn = next
		changedAny = true
	}
	return fn, changedAny
}

type threadPlan struct {
	mergeBlk  ssa.BlockID
	pBlk      ssa.BlockID // Plain pred passing constant bool to condPhi
	qBlk      ssa.BlockID // Remaining pred passing dynamic bool to condPhi
	pPredIdx  int         // Pred index of pBlk in mergeBlk
	qPredIdx  int         // Pred index of qBlk in mergeBlk
	condPhi   ssa.ValueID
	tBlk      ssa.BlockID // Constant-selected successor of mergeBlk
	fBlk      ssa.BlockID // Opposite successor of mergeBlk
	needTPhis []ssa.ValueID
}

func threadShortCircuitBoolPhisOnce(pkg *goir.Package, fn goir.Func) (goir.Func, bool) {
	dt := fn.DomTree()
	rpo := dt.RPO()
	if len(rpo) < 3 {
		return fn, false
	}
	reachable := make([]bool, fn.NumBlocks())
	for _, b := range rpo {
		reachable[b] = true
	}

	// Count value uses to verify condPhi is only used by mergeBlk's terminator
	// and check where any other Phis in mergeBlk are used.
	type useSite struct {
		blk   ssa.BlockID
		valID ssa.ValueID // NoValue if terminator control
		argIx int
	}
	uses := make(map[ssa.ValueID][]useSite)
	for _, bid := range rpo {
		b := fn.Block(bid)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if !v.IsPure() && v.MemoryArg() != ssa.NoValue {
				uses[v.MemoryArg()] = append(uses[v.MemoryArg()], useSite{blk: bid, valID: v.ID(), argIx: -1})
			}
			for ai := range v.NumArgs() {
				aid := v.ArgID(ai)
				if aid != ssa.NoValue {
					uses[aid] = append(uses[aid], useSite{blk: bid, valID: v.ID(), argIx: ai})
				}
			}
		}
		for ci := range b.NumControls() {
			cid := b.Control(ci)
			if cid != ssa.NoValue {
				uses[cid] = append(uses[cid], useSite{blk: bid, valID: ssa.NoValue, argIx: ci})
			}
		}
	}

	// Find one clean, non-overlapping threadable 2-pred short-circuit merge block.
	var plan threadPlan
	found := false
	for _, mid := range rpo {
		if mid == fn.EntryBlock() {
			continue
		}
		mb := fn.Block(mid)
		if mb.Kind() != goir.BlockIf || mb.NumSuccs() != 2 || mb.Succ(0) == mb.Succ(1) {
			continue
		}
		if mb.NumPreds() != 2 {
			continue
		}
		pred0, pred1 := mb.Pred(0), mb.Pred(1)
		if !reachable[pred0] || !reachable[pred1] || pred0 == pred1 || pred0 == mid || pred1 == mid {
			continue
		}
		// Never thread across a loop header back-edge.
		if dt.Dominates(mid, pred0) || dt.Dominates(mid, pred1) {
			continue
		}
		// Merge block must contain only OpPhi instructions.
		onlyPhis := true
		for vi := range mb.NumValues() {
			if mb.Value(vi).Op() != goir.OpPhi {
				onlyPhis = false
				break
			}
		}
		if !onlyPhis {
			continue
		}
		condID := mb.Control(0)
		cond := fn.Value(condID)
		if !cond.Valid() || cond.Op() != goir.OpPhi || cond.BlockID() != mid || cond.NumArgs() != 2 {
			continue
		}
		// condPhi must be used solely as mergeBlk's If control.
		if cu := uses[condID]; len(cu) != 1 || cu[0].blk != mid || cu[0].valID != ssa.NoValue {
			continue
		}

		// Pick a predecessor whose incoming condPhi arg is ConstInt and whose
		// terminator is Plain -> mergeBlk (and whose sibling pred is dynamic).
		candP := -1
		var constBool int64
		for idx := range 2 {
			pred := mb.Pred(idx)
			pb := fn.Block(pred)
			if pb.Kind() != goir.BlockPlain || pb.NumSuccs() != 1 || pb.Succ(0) != mid {
				continue
			}
			arg := fn.Value(cond.ArgID(idx))
			if arg.Valid() && arg.Op() == goir.OpConstInt {
				otherArg := fn.Value(cond.ArgID(1 - idx))
				if otherArg.Valid() && otherArg.Op() != goir.OpConstInt {
					candP = idx
					constBool = arg.AuxInt()
					break
				}
			}
		}
		if candP < 0 {
			continue
		}
		candQ := 1 - candP
		pBlk := mb.Pred(candP)
		qBlk := mb.Pred(candQ)
		tBlk, fBlk := mb.Succ(0), mb.Succ(1)
		if constBool == 0 {
			tBlk, fBlk = fBlk, tBlk
		}
		if tBlk == mid || fBlk == mid || tBlk == pBlk || dt.Dominates(tBlk, mid) || dt.Dominates(tBlk, pBlk) {
			continue
		}

		// Verify every other OpPhi in mergeBlk can be safely eliminated or
		// preserved without invalidating SSA dominance:
		//   - valQ == valP: already dominates both qBlk and pBlk;
		//   - valQ != valP: every use must be one of:
		//       (a) in dom(fBlk) when fBlk is uniquely entered from mergeBlk
		//           (replaced by valQ, since qBlk dominates fBlk after threading),
		//       (b) an OpPhi in tBlk on the mergeBlk -> tBlk edge (pBlk -> tBlk
		//           passes valP), OR
		//       (c) when tBlk is uniquely entered from mergeBlk (tOnlyFromMerge),
		//           inside dom(tBlk) or an OpPhi in a successor of tBlk on the
		//           tBlk -> succ edge (synthesizing tPhi = Phi(valQ, valP) in tBlk).
		fOnlyFromMerge := hasSingleReachablePred(fn, dt, fBlk, mid)
		tOnlyFromMerge := hasSingleReachablePred(fn, dt, tBlk, mid)
		tBlkObj := fn.Block(tBlk)
		mergePredIdxInT := -1
		for pi := range tBlkObj.NumPreds() {
			if tBlkObj.Pred(pi) == mid {
				mergePredIdxInT = pi
				break
			}
		}
		var needTPhis []ssa.ValueID
		phisOK := true
		for vi := range mb.NumValues() {
			pv := mb.Value(vi)
			if pv.ID() == condID {
				continue
			}
			valQ, valP := pv.ArgID(candQ), pv.ArgID(candP)
			if valQ == valP {
				continue
			}
			needsTPhi := false
			for _, u := range uses[pv.ID()] {
				if fOnlyFromMerge && dt.Dominates(fBlk, u.blk) {
					continue
				}
				if u.blk == tBlk && u.valID != ssa.NoValue && fn.Value(u.valID).Op() == goir.OpPhi && u.argIx == mergePredIdxInT {
					continue
				}
				if tOnlyFromMerge {
					if dt.Dominates(tBlk, u.blk) {
						needsTPhi = true
						continue
					}
					if u.valID != ssa.NoValue && fn.Value(u.valID).Op() == goir.OpPhi && u.argIx >= 0 {
						ub := fn.Block(u.blk)
						if u.argIx < ub.NumPreds() && dt.Dominates(tBlk, ub.Pred(u.argIx)) {
							needsTPhi = true
							continue
						}
					}
				}
				phisOK = false
				break
			}
			if !phisOK {
				break
			}
			if needsTPhi {
				needTPhis = append(needTPhis, pv.ID())
			}
		}
		if !phisOK {
			continue
		}

		plan = threadPlan{
			mergeBlk:  mid,
			pBlk:      pBlk,
			qBlk:      qBlk,
			pPredIdx:  candP,
			qPredIdx:  candQ,
			condPhi:   condID,
			tBlk:      tBlk,
			fBlk:      fBlk,
			needTPhis: needTPhis,
		}
		found = true
		break
	}
	if !found {
		return fn, false
	}

	// Build replacement maps for mergeBlk's collapsed Phis (now single-pred from qBlk).
	mb := fn.Block(plan.mergeBlk)
	phiValQ := make(map[ssa.ValueID]ssa.ValueID, mb.NumValues())
	phiValP := make(map[ssa.ValueID]ssa.ValueID, mb.NumValues())
	for vi := range mb.NumValues() {
		pv := mb.Value(vi)
		phiValQ[pv.ID()] = pv.ArgID(plan.qPredIdx)
		phiValP[pv.ID()] = pv.ArgID(plan.pPredIdx)
	}

	// Rebuild fn in RPO with pBlk redirected from mergeBlk -> tBlk and mergeBlk's
	// Phis collapsed to their qBlk incoming values.
	fb := fn.CloneInto(pkg)
	fb.ResetCFG()
	fn.CopyInlSites(fb)

	oldToNew := make([]ssa.BlockID, fn.NumBlocks())
	for _, oldBid := range rpo {
		oldToNew[oldBid] = fb.AddBlock()
	}

	valMap := make(map[ssa.ValueID]ssa.ValueID, fn.NumValues())
	type edgeSource struct {
		oldPredIdx int  // >= 0: normal edge from orig pred index
		fromPToT   bool // true: synthesized pBlk -> tBlk threaded edge
	}
	wiredPreds := make([][]edgeSource, fn.NumBlocks())
	emittedPhis := make([][]ssa.ValueID, fn.NumBlocks())
	oldPhis := make([][]ssa.ValueID, fn.NumBlocks())

	// Precompute the pred index of mergeBlk inside tBlk so pBlk -> tBlk can
	// mirror tBlk's existing OpPhi arguments along mergeBlk -> tBlk.
	tBlk := fn.Block(plan.tBlk)
	mergePredInT := -1
	for pi := range tBlk.NumPreds() {
		if tBlk.Pred(pi) == plan.mergeBlk {
			mergePredInT = pi
			break
		}
	}

	findOldPredIdx := func(oldSrc ssa.BlockID, oldSuccSlot int, oldTgt ssa.BlockID) int {
		tb := fn.Block(oldTgt)
		for pi := range tb.NumPreds() {
			pe := tb.PredEdge(pi)
			if pe.Block() == oldSrc && pe.Index() == oldSuccSlot {
				return pi
			}
		}
		return -1
	}

	synthTPhi := make(map[ssa.ValueID]ssa.ValueID, len(plan.needTPhis))
	var synthTPhiNew []ssa.ValueID
	var synthTPhiOrig []ssa.ValueID

	lookupValAt := func(useBlk ssa.BlockID, oldID ssa.ValueID) ssa.ValueID {
		if oldID == ssa.NoValue {
			return ssa.NoValue
		}
		if tp, ok := synthTPhi[oldID]; ok && dt.Dominates(plan.tBlk, useBlk) {
			return tp
		}
		if qv, ok := phiValQ[oldID]; ok {
			return valMap[qv]
		}
		return valMap[oldID]
	}

	lookupVal := func(oldID ssa.ValueID) ssa.ValueID {
		return lookupValAt(ssa.NoBlock, oldID)
	}

	lookupForPToT := func(tPhiArg ssa.ValueID) ssa.ValueID {
		if pv, ok := phiValP[tPhiArg]; ok {
			return valMap[pv]
		}
		return lookupVal(tPhiArg)
	}

	for _, oldBid := range rpo {
		ob := fn.Block(oldBid)
		nb := oldToNew[oldBid]

		if oldBid == plan.mergeBlk {
			// All Phis in mergeBlk collapse to their qBlk incoming values.
			for vi := range ob.NumValues() {
				pv := ob.Value(vi)
				valMap[pv.ID()] = lookupVal(phiValQ[pv.ID()])
			}
		} else {
			if oldBid == plan.tBlk && len(plan.needTPhis) > 0 {
				preds := wiredPreds[oldBid]
				for _, origMPhi := range plan.needTPhis {
					phiArgs := make([]ssa.ValueID, len(preds))
					for k, es := range preds {
						if es.fromPToT {
							phiArgs[k] = valMap[phiValP[origMPhi]]
						} else {
							phiArgs[k] = valMap[phiValQ[origMPhi]]
						}
					}
					mv := fn.Value(origMPhi)
					tp := fb.AddPhi(nb, mv.TypeID(), phiArgs...)
					fb.Value(tp).SetFlags(mv.Flags())
					synthTPhi[origMPhi] = tp
					synthTPhiNew = append(synthTPhiNew, tp)
					synthTPhiOrig = append(synthTPhiOrig, origMPhi)
				}
			}
			for vi := range ob.NumValues() {
				oldID := ob.ValueID(vi)
				v := fn.Value(oldID)
				if v.Op() != goir.OpPhi {
					break
				}
				preds := wiredPreds[oldBid]
				phiArgs := make([]ssa.ValueID, len(preds))
				for k, es := range preds {
					if es.fromPToT {
						phiArgs[k] = lookupForPToT(v.ArgID(mergePredInT))
					} else {
						predBlk := ob.Pred(es.oldPredIdx)
						phiArgs[k] = lookupValAt(predBlk, v.ArgID(es.oldPredIdx))
					}
				}
				newPhi := fb.AddPhi(nb, v.TypeID(), phiArgs...)
				fb.Value(newPhi).SetFlags(v.Flags())
				valMap[oldID] = newPhi
				emittedPhis[oldBid] = append(emittedPhis[oldBid], newPhi)
				oldPhis[oldBid] = append(oldPhis[oldBid], oldID)
			}

			for vi := range ob.NumValues() {
				oldID := ob.ValueID(vi)
				v := fn.Value(oldID)
				if v.Op() == goir.OpPhi {
					continue
				}
				switch v.Op() {
				case goir.OpInitMem:
					valMap[oldID] = fb.InitMem()
				case goir.OpParam:
					valMap[oldID] = fb.Param(int(v.AuxInt()))
				case goir.OpConstInt:
					id := fb.AddConstInt(nb, v.TypeID(), v.AuxInt())
					fb.Value(id).SetFlags(v.Flags())
					valMap[oldID] = id
				case goir.OpConstNil:
					id := fb.AddConstNil(nb, v.TypeID())
					fb.Value(id).SetFlags(v.Flags())
					valMap[oldID] = id
				case goir.OpConstString:
					id := fb.AddConstString(nb, v.TypeID(), v.SymName())
					fb.Value(id).SetFlags(v.Flags())
					valMap[oldID] = id
				case goir.OpUndef:
					id := fb.AddUndef(nb, v.TypeID())
					fb.Value(id).SetFlags(v.Flags())
					valMap[oldID] = id
				default:
					args := make([]ssa.ValueID, v.NumArgs())
					for ai := range v.NumArgs() {
						args[ai] = lookupValAt(oldBid, v.ArgID(ai))
					}
					memArg := ssa.NoValue
					if !v.IsPure() {
						memArg = lookupValAt(oldBid, v.MemoryArg())
					}
					auxSym := goir.SymID(0)
					if v.Op().UsesAuxSym() {
						auxSym = v.AuxSym()
					}
					auxType := goir.TypeID(0)
					if v.Op().UsesAuxType() {
						auxType = v.AuxType()
					}
					nv := fb.Block(nb).AddOp(v.Op(), v.TypeID(), memArg, v.AuxInt(), auxSym, auxType, args...)
					nv.SetFlags(v.Flags())
					if loc := v.Loc(); loc.IsValid() {
						nv.SetLoc(loc)
					}
					if site := v.InlSite(); site != 0 {
						nv.SetInlSite(site)
					}
					valMap[oldID] = nv.ID()
				}
			}
		}

		// Emit terminator (redirecting pBlk directly to tBlk).
		var spec goir.BlockSpec
		if oldBid == plan.pBlk {
			spec = goir.Plain(oldToNew[plan.tBlk])
		} else {
			switch ob.Kind() {
			case goir.BlockPlain:
				spec = goir.Plain(oldToNew[ob.Succ(0)])
			case goir.BlockIf:
				spec = goir.If(lookupValAt(oldBid, ob.Control(0)), oldToNew[ob.Succ(0)], oldToNew[ob.Succ(1)])
			case goir.BlockSwitch:
				cases := make([]goir.SwitchCase, ob.NumSwitchCases())
				for ci := range ob.NumSwitchCases() {
					cases[ci] = goir.SwitchCase{Value: ob.SwitchCase(ci), Target: oldToNew[ob.Succ(1+ci)]}
				}
				spec = goir.Switch(lookupValAt(oldBid, ob.Control(0)), oldToNew[ob.Succ(0)], cases...)
			case goir.BlockRet:
				rets := make([]ssa.ValueID, ob.NumControls())
				for ci := range ob.NumControls() {
					rets[ci] = lookupValAt(oldBid, ob.Control(ci))
				}
				spec = goir.Ret(rets...)
			case goir.BlockExit:
				spec = goir.Exit(lookupValAt(oldBid, ob.Control(0)))
			case goir.BlockUnreachable:
				spec = goir.Unreachable()
			}
		}

		wireSucc := func(succSlot int, oldSucc ssa.BlockID, fromPToT bool) {
			hasSynth := oldSucc == plan.tBlk && len(synthTPhiNew) > 0
			if len(emittedPhis[oldSucc]) > 0 || hasSynth {
				incomings := make([]goir.PhiIncoming, 0, len(emittedPhis[oldSucc])+len(synthTPhiNew))
				if hasSynth {
					for k, newPhi := range synthTPhiNew {
						origMPhi := synthTPhiOrig[k]
						vID := valMap[phiValQ[origMPhi]]
						if fromPToT {
							vID = valMap[phiValP[origMPhi]]
						}
						incomings = append(incomings, goir.PhiIncoming{Phi: newPhi, Value: vID})
					}
				}
				for k, newPhi := range emittedPhis[oldSucc] {
					op := fn.Value(oldPhis[oldSucc][k])
					var vID ssa.ValueID
					if fromPToT {
						vID = lookupForPToT(op.ArgID(mergePredInT))
					} else {
						pi := findOldPredIdx(oldBid, succSlot, oldSucc)
						vID = lookupValAt(oldBid, op.ArgID(pi))
					}
					incomings = append(incomings, goir.PhiIncoming{Phi: newPhi, Value: vID})
				}
				spec = spec.WithEdgePhis(succSlot, incomings...)
			} else if fromPToT {
				wiredPreds[oldSucc] = append(wiredPreds[oldSucc], edgeSource{fromPToT: true})
			} else {
				pi := findOldPredIdx(oldBid, succSlot, oldSucc)
				wiredPreds[oldSucc] = append(wiredPreds[oldSucc], edgeSource{oldPredIdx: pi})
			}
		}

		if oldBid == plan.pBlk {
			wireSucc(0, plan.tBlk, true)
		} else {
			for si := range ob.NumSuccs() {
				wireSucc(si, ob.Succ(si), false)
			}
		}
		fb.SetBlock(nb, spec)
		if loc := ob.TermLoc(); loc.IsValid() {
			fb.SetBlockLoc(nb, loc, ob.TermInlSite())
		}
	}

	fn.RemapResultSlots(fb, lookupVal)
	fn.RemapVars(fb, lookupVal)
	pkg.ReplaceFunc(fb)
	return pkg.Func(fn.Sym()), true
}
