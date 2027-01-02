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
//
// All pairwise-disjoint profitable merge blocks in a function are threaded in
// a single CFG rebuild; outer rounds (capped at 4) only re-run for chained
// `a && b && c` / `a || b || c` cascades.
func threadShortCircuitBoolPhis(pkg *goir.Package, fn goir.Func, dt *ssa.DomTree) (goir.Func, *ssa.DomTree, bool) {
	changedAny := false
	for range 4 {
		next, changed := threadShortCircuitBoolPhisPass(pkg, fn, dt)
		if !changed {
			break
		}
		fn = next
		dt = fn.DomTree()
		changedAny = true
	}
	return fn, dt, changedAny
}

type threadPlan struct {
	mergeBlk     ssa.BlockID
	pBlk         ssa.BlockID // Plain pred passing constant bool to condPhi
	qBlk         ssa.BlockID // Remaining pred passing dynamic bool to condPhi
	pPredIdx     int         // Pred index of pBlk in mergeBlk
	qPredIdx     int         // Pred index of qBlk in mergeBlk
	condPhi      ssa.ValueID
	tBlk         ssa.BlockID // Constant-selected successor of mergeBlk
	fBlk         ssa.BlockID // Opposite successor of mergeBlk
	mergePredInT int         // Pred index of mergeBlk inside tBlk
	needTPhis    []ssa.ValueID
}

// domSubtreeHasProveTarget reports whether root or its dominator subtree
// contains at least one check or unflagged index op that prove can simplify
// using newly dominating facts from Q (or feeds a downstream short-circuit
// bool Phi in a chained `&&`/`||` guard).
func domSubtreeHasProveTarget(fn goir.Func, dt *ssa.DomTree, root ssa.BlockID) bool {
	var stackBuf [32]ssa.BlockID
	stack := append(stackBuf[:0], root)
	visited := 0
	for len(stack) > 0 {
		bid := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		visited++
		if visited > 64 {
			return true
		}
		b := fn.Block(bid)
		for vi := range b.NumValues() {
			v := fn.Value(b.ValueID(vi))
			switch v.Op() {
			case goir.OpNilCheck, goir.OpBoundsCheck, goir.OpSliceBoundsCheck:
				return true
			case goir.OpIndexAddr, goir.OpStringIndex:
				if !v.HasFlag(goir.FlagInBounds) {
					return true
				}
			}
		}
		if b.Kind() == goir.BlockIf {
			if c := fn.Value(b.Control(0)); c.Valid() && c.Op() == goir.OpPhi && c.BlockID() == bid {
				return true
			}
		} else if b.Kind() == goir.BlockPlain && b.NumSuccs() == 1 {
			sb := fn.Block(b.Succ(0))
			if sb.Kind() == goir.BlockIf {
				if c := fn.Value(sb.Control(0)); c.Valid() && c.Op() == goir.OpPhi && c.BlockID() == b.Succ(0) {
					return true
				}
			}
		}
		stack = append(stack, dt.Children(bid)...)
	}
	return false
}

func threadShortCircuitBoolPhisPass(pkg *goir.Package, fn goir.Func, dt *ssa.DomTree) (goir.Func, bool) {
	rpo := dt.RPO()
	if len(rpo) < 3 {
		return fn, false
	}
	entry := fn.EntryBlock()

	// Zero-allocation structural and profitability pre-scan: identify candidate
	// 2-pred short-circuit merge blocks before scanning value uses.
	type threadCand struct {
		mergeBlk ssa.BlockID
		pBlk     ssa.BlockID
		qBlk     ssa.BlockID
		pPredIdx int
		qPredIdx int
		condPhi  ssa.ValueID
		tBlk     ssa.BlockID
		fBlk     ssa.BlockID
	}
	var cands []threadCand
	for _, mid := range rpo {
		if mid == entry {
			continue
		}
		mb := fn.Block(mid)
		if mb.Kind() != goir.BlockIf || mb.NumSuccs() != 2 || mb.Succ(0) == mb.Succ(1) || mb.NumPreds() != 2 {
			continue
		}
		pred0, pred1 := mb.Pred(0), mb.Pred(1)
		if pred0 == pred1 || pred0 == mid || pred1 == mid || !dt.Dominates(entry, pred0) || !dt.Dominates(entry, pred1) {
			continue
		}
		// Never thread across a loop header back-edge.
		if dt.Dominates(mid, pred0) || dt.Dominates(mid, pred1) {
			continue
		}
		condID := mb.Control(0)
		cond := fn.Value(condID)
		if !cond.Valid() || cond.Op() != goir.OpPhi || cond.BlockID() != mid || cond.NumArgs() != 2 {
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
		// Threading only extends Q's dominance into F when M dominates F and
		// dom(F) contains a prove-relevant check/memory op or chained bool Phi.
		if !dt.Dominates(mid, fBlk) || !domSubtreeHasProveTarget(fn, dt, fBlk) {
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
		cands = append(cands, threadCand{
			mergeBlk: mid,
			pBlk:     pBlk,
			qBlk:     qBlk,
			pPredIdx: candP,
			qPredIdx: candQ,
			condPhi:  condID,
			tBlk:     tBlk,
			fBlk:     fBlk,
		})
	}
	if len(cands) == 0 {
		return fn, false
	}

	// Collect uses ONLY for the tracked Phi ValueIDs belonging to candidate
	// merge blocks, guarded by [minTracked, maxTracked] range check so the vast
	// majority of operands skip map lookup completely with zero allocations.
	type useSite struct {
		blk   ssa.BlockID
		valID ssa.ValueID // NoValue if terminator control
		argIx int
	}
	uses := make(map[ssa.ValueID][]useSite, len(cands)*2)
	var minTracked, maxTracked ssa.ValueID
	firstTracked := true
	track := func(id ssa.ValueID) {
		if _, exists := uses[id]; exists {
			return
		}
		uses[id] = nil
		if firstTracked {
			minTracked, maxTracked = id, id
			firstTracked = false
		} else {
			if id < minTracked {
				minTracked = id
			}
			if id > maxTracked {
				maxTracked = id
			}
		}
	}
	for _, c := range cands {
		track(c.condPhi)
		mb := fn.Block(c.mergeBlk)
		for vi := range mb.NumValues() {
			pv := mb.Value(vi)
			if pv.ID() == c.condPhi {
				continue
			}
			if pv.ArgID(c.qPredIdx) != pv.ArgID(c.pPredIdx) {
				track(pv.ID())
			}
		}
	}
	recordUse := func(id ssa.ValueID, site useSite) {
		if id == ssa.NoValue || id < minTracked || id > maxTracked {
			return
		}
		if list, ok := uses[id]; ok {
			uses[id] = append(list, site)
		}
	}
	for _, bid := range rpo {
		b := fn.Block(bid)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if !v.IsPure() {
				if mem := v.MemoryArg(); mem != ssa.NoValue {
					recordUse(mem, useSite{blk: bid, valID: v.ID(), argIx: -1})
				}
			}
			for ai := range v.NumArgs() {
				if aid := v.ArgID(ai); aid != ssa.NoValue {
					recordUse(aid, useSite{blk: bid, valID: v.ID(), argIx: ai})
				}
			}
		}
		for ci := range b.NumControls() {
			if cid := b.Control(ci); cid != ssa.NoValue {
				recordUse(cid, useSite{blk: bid, valID: ssa.NoValue, argIx: ci})
			}
		}
	}

	// Greedily select a maximal pairwise-disjoint set of valid plans so all
	// independent short-circuit merge blocks in fn rebuild in a single pass.
	var plans []threadPlan
	touched := make([]bool, fn.NumBlocks())
	var synthTBlks []ssa.BlockID
	for _, c := range cands {
		mid, pBlk, qBlk := c.mergeBlk, c.pBlk, c.qBlk
		candP, candQ, condID := c.pPredIdx, c.qPredIdx, c.condPhi
		tBlk, fBlk := c.tBlk, c.fBlk
		if touched[mid] || touched[pBlk] || touched[qBlk] || touched[tBlk] || touched[fBlk] {
			continue
		}
		// Defer candidates whose merge/pred blocks lie under an already-selected
		// synthesized tPhi block to the next round so synthTPhi replacements
		// never chain across sibling plans within the same rebuild.
		nestedUnderSynth := false
		for _, stb := range synthTBlks {
			if dt.Dominates(stb, mid) || dt.Dominates(stb, pBlk) || dt.Dominates(stb, qBlk) {
				nestedUnderSynth = true
				break
			}
		}
		if nestedUnderSynth {
			continue
		}
		// condPhi must be used solely as mergeBlk's If control.
		if cu := uses[condID]; len(cu) != 1 || cu[0].blk != mid || cu[0].valID != ssa.NoValue {
			continue
		}
		mb := fn.Block(mid)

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
		// If this plan synthesizes tPhis in tBlk, ensure no previously selected
		// plan lies inside dom(tBlk).
		if len(needTPhis) > 0 {
			conflict := false
			for _, prev := range plans {
				if dt.Dominates(tBlk, prev.mergeBlk) || dt.Dominates(tBlk, prev.pBlk) || dt.Dominates(tBlk, prev.qBlk) {
					conflict = true
					break
				}
			}
			if conflict {
				continue
			}
			synthTBlks = append(synthTBlks, tBlk)
		}

		touched[mid] = true
		touched[pBlk] = true
		touched[qBlk] = true
		touched[tBlk] = true
		touched[fBlk] = true
		plans = append(plans, threadPlan{
			mergeBlk:     mid,
			pBlk:         pBlk,
			qBlk:         qBlk,
			pPredIdx:     candP,
			qPredIdx:     candQ,
			condPhi:      condID,
			tBlk:         tBlk,
			fBlk:         fBlk,
			mergePredInT: mergePredIdxInT,
			needTPhis:    needTPhis,
		})
	}
	if len(plans) == 0 {
		return fn, false
	}

	// Build flat block -> plan index tables (1-based; 0 means none) and
	// per-merge-Phi incoming arg tables for all selected plans.
	nBlks := fn.NumBlocks()
	mergePlanOf := make([]int, nBlks)
	pPlanOf := make([]int, nBlks)
	tPlanOf := make([]int, nBlks)
	phiValP := make(map[ssa.ValueID]ssa.ValueID, len(plans)*2)
	for i := range plans {
		pl := &plans[i]
		mergePlanOf[pl.mergeBlk] = i + 1
		pPlanOf[pl.pBlk] = i + 1
		tPlanOf[pl.tBlk] = i + 1
		mb := fn.Block(pl.mergeBlk)
		for vi := range mb.NumValues() {
			pv := mb.Value(vi)
			phiValP[pv.ID()] = pv.ArgID(pl.pPredIdx)
		}
	}

	// Rebuild fn once in RPO with all selected pBlk -> tBlk redirections and
	// mergeBlk Phi collapses.
	fb := fn.CloneInto(pkg)
	fb.ResetCFG()
	fn.CopyInlSites(fb)
	fn.CopyScopes(fb)

	oldToNew := make([]ssa.BlockID, nBlks)
	for _, oldBid := range rpo {
		oldToNew[oldBid] = fb.AddBlock()
	}

	valMap := make([]ssa.ValueID, fn.NumValues())
	type edgeSource struct {
		oldPredIdx int  // >= 0: normal edge from orig pred index
		fromPToT   bool // true: synthesized pBlk -> tBlk threaded edge
		planIdx    int  // index into plans when fromPToT is true
	}
	wiredPreds := make([][]edgeSource, nBlks)
	emittedPhis := make([][]ssa.ValueID, nBlks)
	oldPhis := make([][]ssa.ValueID, nBlks)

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

	var synthTPhi map[ssa.ValueID]ssa.ValueID
	var synthTPhiBlk map[ssa.ValueID]ssa.BlockID
	synthTPhiNew := make([][]ssa.ValueID, len(plans))
	synthTPhiOrig := make([][]ssa.ValueID, len(plans))

	lookupValAt := func(useBlk ssa.BlockID, oldID ssa.ValueID) ssa.ValueID {
		if oldID == ssa.NoValue {
			return ssa.NoValue
		}
		if len(synthTPhi) > 0 {
			if tp, ok := synthTPhi[oldID]; ok && dt.Dominates(synthTPhiBlk[oldID], useBlk) {
				return tp
			}
		}
		return valMap[oldID]
	}

	lookupVal := func(oldID ssa.ValueID) ssa.ValueID {
		if oldID == ssa.NoValue {
			return ssa.NoValue
		}
		return valMap[oldID]
	}

	lookupForPToT := func(planIdx int, tPhiArg ssa.ValueID) ssa.ValueID {
		pl := &plans[planIdx]
		if tPhiArg != ssa.NoValue && fn.Value(tPhiArg).BlockID() == pl.mergeBlk {
			if pv, ok := phiValP[tPhiArg]; ok {
				return lookupValAt(pl.pBlk, pv)
			}
		}
		return lookupValAt(pl.pBlk, tPhiArg)
	}

	var argsBuf []ssa.ValueID
	var phiArgsBuf []ssa.ValueID
	var casesBuf []goir.SwitchCase
	var retsBuf []ssa.ValueID
	var incomingsBuf []goir.PhiIncoming

	for _, oldBid := range rpo {
		ob := fn.Block(oldBid)
		nb := oldToNew[oldBid]

		if mp := mergePlanOf[oldBid]; mp != 0 {
			pl := &plans[mp-1]
			// All Phis in mergeBlk collapse to their qBlk incoming values.
			for vi := range ob.NumValues() {
				pv := ob.Value(vi)
				valMap[pv.ID()] = lookupValAt(pl.qBlk, pv.ArgID(pl.qPredIdx))
			}
		} else {
			if tpIdx := tPlanOf[oldBid]; tpIdx != 0 {
				pi := tpIdx - 1
				pl := &plans[pi]
				if len(pl.needTPhis) > 0 {
					if synthTPhi == nil {
						synthTPhi = make(map[ssa.ValueID]ssa.ValueID, len(pl.needTPhis))
						synthTPhiBlk = make(map[ssa.ValueID]ssa.BlockID, len(pl.needTPhis))
					}
					preds := wiredPreds[oldBid]
					for _, origMPhi := range pl.needTPhis {
						phiArgsBuf = phiArgsBuf[:0]
						for _, es := range preds {
							if es.fromPToT {
								phiArgsBuf = append(phiArgsBuf, lookupValAt(pl.pBlk, phiValP[origMPhi]))
							} else {
								phiArgsBuf = append(phiArgsBuf, valMap[origMPhi])
							}
						}
						mv := fn.Value(origMPhi)
						tp := fb.AddPhi(nb, mv.TypeID(), phiArgsBuf...)
						fb.Value(tp).SetFlags(mv.Flags())
						synthTPhi[origMPhi] = tp
						synthTPhiBlk[origMPhi] = oldBid
						synthTPhiNew[pi] = append(synthTPhiNew[pi], tp)
						synthTPhiOrig[pi] = append(synthTPhiOrig[pi], origMPhi)
					}
				}
			}
			for vi := range ob.NumValues() {
				oldID := ob.ValueID(vi)
				v := fn.Value(oldID)
				if v.Op() != goir.OpPhi {
					break
				}
				preds := wiredPreds[oldBid]
				phiArgsBuf = phiArgsBuf[:0]
				for _, es := range preds {
					if es.fromPToT {
						phiArgsBuf = append(phiArgsBuf, lookupForPToT(es.planIdx, v.ArgID(plans[es.planIdx].mergePredInT)))
					} else {
						predBlk := ob.Pred(es.oldPredIdx)
						phiArgsBuf = append(phiArgsBuf, lookupValAt(predBlk, v.ArgID(es.oldPredIdx)))
					}
				}
				newPhi := fb.AddPhi(nb, v.TypeID(), phiArgsBuf...)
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
					argsBuf = argsBuf[:0]
					for ai := range v.NumArgs() {
						argsBuf = append(argsBuf, lookupValAt(oldBid, v.ArgID(ai)))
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
					nv := fb.Block(nb).AddOp(v.Op(), v.TypeID(), memArg, v.AuxInt(), auxSym, auxType, argsBuf...)
					nv.SetFlags(v.Flags())
					if loc := v.Loc(); loc.IsValid() {
						nv.SetLoc(loc)
					}
					if site := v.InlSite(); site != 0 {
						nv.SetInlSite(site)
					}
					if sc := v.Scope(); sc != 0 {
						nv.SetScope(sc)
					}
					valMap[oldID] = nv.ID()
				}
			}
		}

		// Emit terminator (redirecting each selected pBlk directly to its tBlk).
		var spec goir.BlockSpec
		pp := pPlanOf[oldBid]
		if pp != 0 {
			spec = goir.Plain(oldToNew[plans[pp-1].tBlk])
		} else {
			switch ob.Kind() {
			case goir.BlockPlain:
				spec = goir.Plain(oldToNew[ob.Succ(0)])
			case goir.BlockIf:
				spec = goir.If(lookupValAt(oldBid, ob.Control(0)), oldToNew[ob.Succ(0)], oldToNew[ob.Succ(1)])
			case goir.BlockSwitch:
				casesBuf = casesBuf[:0]
				for ci := range ob.NumSwitchCases() {
					casesBuf = append(casesBuf, goir.SwitchCase{Value: ob.SwitchCase(ci), Target: oldToNew[ob.Succ(1+ci)]})
				}
				spec = goir.Switch(lookupValAt(oldBid, ob.Control(0)), oldToNew[ob.Succ(0)], casesBuf...)
			case goir.BlockRet:
				retsBuf = retsBuf[:0]
				for ci := range ob.NumControls() {
					retsBuf = append(retsBuf, lookupValAt(oldBid, ob.Control(ci)))
				}
				spec = goir.Ret(retsBuf...)
			case goir.BlockExit:
				spec = goir.Exit(lookupValAt(oldBid, ob.Control(0)))
			case goir.BlockUnreachable:
				spec = goir.Unreachable()
			}
		}

		wireSucc := func(succSlot int, oldSucc ssa.BlockID, fromPToT bool, planIdx int) {
			tpIdx := tPlanOf[oldSucc]
			hasSynth := tpIdx != 0 && len(synthTPhiNew[tpIdx-1]) > 0
			if len(emittedPhis[oldSucc]) > 0 || hasSynth {
				incomingsBuf = incomingsBuf[:0]
				if hasSynth {
					ti := tpIdx - 1
					for k, newPhi := range synthTPhiNew[ti] {
						origMPhi := synthTPhiOrig[ti][k]
						vID := valMap[origMPhi]
						if fromPToT {
							vID = lookupValAt(plans[planIdx].pBlk, phiValP[origMPhi])
						}
						incomingsBuf = append(incomingsBuf, goir.PhiIncoming{Phi: newPhi, Value: vID})
					}
				}
				for k, newPhi := range emittedPhis[oldSucc] {
					op := fn.Value(oldPhis[oldSucc][k])
					var vID ssa.ValueID
					if fromPToT {
						vID = lookupForPToT(planIdx, op.ArgID(plans[planIdx].mergePredInT))
					} else {
						pi := findOldPredIdx(oldBid, succSlot, oldSucc)
						vID = lookupValAt(oldBid, op.ArgID(pi))
					}
					incomingsBuf = append(incomingsBuf, goir.PhiIncoming{Phi: newPhi, Value: vID})
				}
				spec = spec.WithEdgePhis(succSlot, incomingsBuf...)
			} else if fromPToT {
				wiredPreds[oldSucc] = append(wiredPreds[oldSucc], edgeSource{fromPToT: true, planIdx: planIdx})
			} else {
				pi := findOldPredIdx(oldBid, succSlot, oldSucc)
				wiredPreds[oldSucc] = append(wiredPreds[oldSucc], edgeSource{oldPredIdx: pi})
			}
		}

		if pp != 0 {
			wireSucc(0, plans[pp-1].tBlk, true, pp-1)
		} else {
			for si := range ob.NumSuccs() {
				wireSucc(si, ob.Succ(si), false, -1)
			}
		}
		fb.SetBlock(nb, spec)
		if loc := ob.TermLoc(); loc.IsValid() {
			fb.SetBlockLoc(nb, loc, ob.TermInlSite())
		}
		if sc := ob.TermScope(); sc != 0 {
			fb.Block(nb).SetTermScope(sc)
		}
	}

	fn.RemapResultSlots(fb, lookupVal)
	lookupBlk := func(b ssa.BlockID) ssa.BlockID {
		if int(b) < 0 || int(b) >= len(oldToNew) {
			return ssa.NoBlock
		}
		return oldToNew[b]
	}
	fn.RemapVarsWith(fb, lookupVal, goir.RemapVarUpdateSimple(lookupVal, lookupBlk))
	pkg.ReplaceFunc(fb)
	return pkg.Func(fn.Sym()), true
}
