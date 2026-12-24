package coro

import (
	"fmt"
	"slices"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func lookupFuncMaySuspend(pkg *goir.Package, facts *ipa.ProgramFacts, sym string) bool {
	if pkg != nil {
		if df, ok := pkg.DerivedFuncFacts(sym); ok {
			return df.MaySuspend
		}
	}
	if facts == nil {
		return true
	}
	return facts.Func(sym).MaySuspend()
}

func lookupFuncEscape(pkg *goir.Package, facts *ipa.ProgramFacts, sym string) ipa.EscapeSummary {
	if pkg != nil {
		if df, ok := pkg.DerivedFuncFacts(sym); ok {
			return ipa.FuncFactsFromDerived(df).Escape()
		}
	}
	if facts == nil {
		return ipa.EscapeSummary{}
	}
	return facts.Func(sym).Escape()
}

type deferPushDesc struct {
	idx           int
	block         ssa.BlockID
	pos           int
	val           ssa.ValueID
	sym           goir.SymID
	symName       string
	argTypes      []goir.TypeID
	argZeroSized  []bool
	argStateVars  []int // index into defer SSA state variables (-1 if zero-sized)
	isClosureCall bool
	resTypes      []goir.TypeID
}

type dAbsVal uint32

type dAbsPhi struct {
	id         dAbsVal
	block      ssa.BlockID
	sv         int
	args       []dAbsVal // 1-to-1 with reachPreds[block]
	replacedBy dAbsVal
}

type deferSSAPlan struct {
	numVals    dAbsVal
	entryDef   [][]dAbsVal // [block][sv] -> absVal at entry of block
	exitDef    [][]dAbsVal // [block][sv] -> local exit absVal (0 if unmodified by block)
	phisByID   map[dAbsVal]*dAbsPhi
	activePhis [][]*dAbsPhi // [block] -> surviving non-trivial Phis sorted by sv
}

func (p *deferSSAPlan) deref(v dAbsVal) dAbsVal {
	if v == 0 {
		return 0
	}
	cur := v
	for phi := p.phisByID[cur]; phi != nil && phi.replacedBy != 0; phi = p.phisByID[cur] {
		cur = phi.replacedBy
	}
	for x := v; x != cur; {
		phi := p.phisByID[x]
		x, phi.replacedBy = phi.replacedBy, cur
	}
	return cur
}

// desugarCoroDefers lowers OpDeferPush and OpDeferRun inside a suspending
// function into explicit SSA bitmask/argument state plus LIFO drain control
// flow BEFORE stackless splitting. Because defer state becomes ordinary GoIR
// SSA values and deferred calls become explicit OpCall / OpCallIndirect sites:
//   - Pre-suspend defer bitmasks and live pointer/scalar args are spilled into
//     the coroutine frame with exact GC PtrBitmap tracking and dead-slot zeroing.
//   - Conditional `if cond { defer f(x) }` executes in pkg.F$resume iff cond held.
//   - Suspending defers split at their exact call site inside the LIFO drain so
//     resuming after an inner suspending defer executes all remaining outer defers.
func desugarCoroDefers(work *goir.Package, fn goir.Func, h *coroHelpers) (goir.Func, bool, error) {
	if !fn.Valid() || !fn.IsDefined() || !fn.HasFeature(goir.FeatHasDefer) {
		return fn, false, nil
	}
	dt := fn.DomTree()
	rpo := dt.RPO()
	if len(rpo) == 0 {
		return fn, false, nil
	}

	nBlocks := fn.NumBlocks()
	reachable := make([]bool, nBlocks)
	for _, bid := range rpo {
		reachable[bid] = true
	}

	// 1. Collect reachable OpDeferPush and OpDeferRun instructions in RPO order.
	var pushes []deferPushDesc
	pushByVal := make(map[ssa.ValueID]int)
	runVals := make(map[ssa.ValueID]bool)
	hasDeferRun := false
	for _, bid := range rpo {
		b := fn.Block(bid)
		for pos := range b.NumValues() {
			vid := b.ValueID(pos)
			v := fn.Value(vid)
			switch v.Op() {
			case goir.OpDeferPush:
				symName := v.SymName()
				var symID goir.SymID
				if symName != "" {
					symID = h.internSym(symName)
				}
				nArgs := v.NumArgs()
				argTypes := make([]goir.TypeID, nArgs)
				argZero := make([]bool, nArgs)
				for ai := range nArgs {
					at := v.Arg(ai).Type()
					argTypes[ai] = at.ID()
					argZero[ai] = !at.Valid() || at.Size() == 0
				}
				var resTypes []goir.TypeID
				isClosureCall := false
				if symName == "" {
					if nArgs >= 1 {
						if ft := work.Type(argTypes[0]); ft.Kind() == goir.TypeFunc {
							resTypes = make([]goir.TypeID, ft.NumResults())
							for ri := range resTypes {
								resTypes[ri] = ft.ResultID(ri)
							}
						}
					}
				} else if callee := work.Func(symName); callee.Valid() {
					sig := callee.Sig()
					resTypes = make([]goir.TypeID, sig.NumResults())
					for ri := range resTypes {
						resTypes[ri] = sig.ResultID(ri)
					}
					if nArgs >= 1 && work.Type(argTypes[0]).Kind() == goir.TypeFunc && sig.NumParams() == nArgs-1 {
						isClosureCall = true
					}
				}
				idx := len(pushes)
				pushes = append(pushes, deferPushDesc{
					idx:           idx,
					block:         bid,
					pos:           pos,
					val:           vid,
					sym:           symID,
					symName:       symName,
					argTypes:      argTypes,
					argZeroSized:  argZero,
					argStateVars:  make([]int, nArgs),
					isClosureCall: isClosureCall,
					resTypes:      resTypes,
				})
				pushByVal[vid] = idx
			case goir.OpDeferRun:
				hasDeferRun = true
				runVals[vid] = true
			}
		}
	}
	if len(pushes) == 0 || !hasDeferRun {
		return fn, false, nil
	}

	// 2. Build reachable pred/succ tables and forward reachability from push blocks.
	reachPreds := make([][]predEdgeRef, nBlocks)
	succAdj := make([][]ssa.BlockID, nBlocks)
	for _, bid := range rpo {
		b := fn.Block(bid)
		for pi := range b.NumPreds() {
			pe := b.PredEdge(pi)
			if reachable[pe.Block()] {
				reachPreds[bid] = append(reachPreds[bid], predEdgeRef{
					origPred:    pe.Block(),
					origPredIdx: pi,
				})
			}
		}
		for si := range b.NumSuccs() {
			s := b.Succ(si)
			if reachable[s] {
				succAdj[bid] = append(succAdj[bid], s)
			}
		}
	}

	reachFromSucc := make(map[ssa.BlockID][]bool, len(pushes))
	for _, d := range pushes {
		if _, ok := reachFromSucc[d.block]; ok {
			continue
		}
		seen := make([]bool, nBlocks)
		var q []ssa.BlockID
		for _, s := range succAdj[d.block] {
			if !seen[s] {
				seen[s] = true
				q = append(q, s)
			}
		}
		for head := 0; head < len(q); head++ {
			cur := q[head]
			for _, nxt := range succAdj[cur] {
				if !seen[nxt] {
					seen[nxt] = true
					q = append(q, nxt)
				}
			}
		}
		reachFromSucc[d.block] = seen
	}
	deferCanReach := func(d deferPushDesc, runBlk ssa.BlockID, runPos int) bool {
		if d.block == runBlk && d.pos < runPos {
			return true
		}
		return reachFromSucc[d.block][runBlk]
	}

	// 3. Index defer SSA state variables: [0..nMaskWords) uint64 masks, then non-zero args.
	u64TID := h.findOrAddBasic(goir.TypeUint64)
	nMaskWords := (len(pushes) + 63) / 64
	stateVarTypes := make([]goir.TypeID, nMaskWords)
	for w := range nMaskWords {
		stateVarTypes[w] = u64TID
	}
	for i := range pushes {
		for j, z := range pushes[i].argZeroSized {
			if z {
				pushes[i].argStateVars[j] = -1
			} else {
				pushes[i].argStateVars[j] = len(stateVarTypes)
				stateVarTypes = append(stateVarTypes, pushes[i].argTypes[j])
			}
		}
	}
	numVars := len(stateVarTypes)

	// 4. Plan minimal Braun SSA Phis for defer state variables across reachable blocks.
	ssaPlan := planDeferStateSSA(fn, rpo, reachPreds, pushes, pushByVal, numVars, deferCanReach)

	// 5. Rebuild fn in RPO order with OpDeferPush/OpDeferRun desugared.
	fb := fn.CloneInto(work)
	fb.ResetCFG()

	segEntry := make([]ssa.BlockID, nBlocks)
	for i := range segEntry {
		segEntry[i] = ssa.NoBlock
	}
	for _, bid := range rpo {
		segEntry[bid] = fb.AddBlock()
	}

	valMap := make([]ssa.ValueID, fn.NumValues())
	visited := make([]bool, nBlocks)
	exitMem := make([]ssa.ValueID, nBlocks)
	memPhiOf := make([]ssa.ValueID, nBlocks)
	dataPhisOf := make([][]dataPhiBinding, nBlocks)
	type wiredDeferPred struct {
		origPred      ssa.BlockID
		origPredIdx   int
		reachPredSlot int
	}
	wiredPreds := make([][]wiredDeferPred, nBlocks)
	absGoIR := make([]ssa.ValueID, ssaPlan.numVals+1)

	lookupStateAbs := func(av dAbsVal) (ssa.ValueID, error) {
		av = ssaPlan.deref(av)
		if av == 0 || absGoIR[av] == ssa.NoValue {
			return ssa.NoValue, fmt.Errorf("coro: %s missing defer SSA binding for abs %d", fn.Sym(), av)
		}
		return absGoIR[av], nil
	}

	findReachPredSlot := func(tgt, origPred ssa.BlockID, origPredIdx int) int {
		for k, rp := range reachPreds[tgt] {
			if rp.origPred == origPred && rp.origPredIdx == origPredIdx {
				return k
			}
		}
		return -1
	}

	curState := make([]ssa.ValueID, numVars)

	for _, origB := range rpo {
		ob := fn.Block(origB)
		curBlk := segEntry[origB]
		var curMem ssa.ValueID

		if origB == 0 {
			curMem = fb.InitMem()
			for pos := range ob.NumValues() {
				vid := ob.ValueID(pos)
				v := fn.Value(vid)
				switch v.Op() {
				case goir.OpInitMem:
					valMap[vid] = curMem
				case goir.OpParam:
					valMap[vid] = fb.Param(int(v.AuxInt()))
				}
			}
			cZero64 := fb.AddConstInt(curBlk, u64TID, 0)
			for w := range nMaskWords {
				curState[w] = cZero64
				absGoIR[ssaPlan.entryDef[0][w]] = cZero64
			}
			for sv := nMaskWords; sv < numVars; sv++ {
				z := emitTypedZero(work, fb, curBlk, stateVarTypes[sv])
				curState[sv] = z
				absGoIR[ssaPlan.entryDef[0][sv]] = z
			}
		} else {
			if len(reachPreds[origB]) == 1 {
				p := reachPreds[origB][0]
				curMem = exitMem[p.origPred]
				for pos := range ob.NumValues() {
					vid := ob.ValueID(pos)
					v := fn.Value(vid)
					if v.Op() != goir.OpPhi {
						break
					}
					if v.IsMemory() {
						valMap[vid] = curMem
					} else {
						valMap[vid] = valMap[v.ArgID(p.origPredIdx)]
					}
				}
			} else {
				wp := wiredPreds[origB]
				memArgs := make([]ssa.ValueID, len(wp))
				for i, ref := range wp {
					memArgs[i] = exitMem[ref.origPred]
				}
				mPhi := fb.AddPhi(curBlk, h.memTID, memArgs...)
				memPhiOf[origB] = mPhi
				curMem = mPhi

				for pos := range ob.NumValues() {
					vid := ob.ValueID(pos)
					v := fn.Value(vid)
					if v.Op() != goir.OpPhi {
						break
					}
					if v.IsMemory() {
						valMap[vid] = mPhi
						continue
					}
					args := make([]ssa.ValueID, len(wp))
					for i, ref := range wp {
						args[i] = valMap[v.ArgID(ref.origPredIdx)]
					}
					newPhi := fb.AddPhi(curBlk, v.TypeID(), args...)
					valMap[vid] = newPhi
					dataPhisOf[origB] = append(dataPhisOf[origB], dataPhiBinding{
						origPhi: vid,
						newPhi:  newPhi,
					})
				}
			}

			// Emit surviving non-trivial defer-state Phis at origB entry.
			wp := wiredPreds[origB]
			for _, phi := range ssaPlan.activePhis[origB] {
				args := make([]ssa.ValueID, len(wp))
				for i, ref := range wp {
					av, err := lookupStateAbs(phi.args[ref.reachPredSlot])
					if err != nil {
						return goir.Func{}, false, err
					}
					args[i] = av
				}
				newPhi := fb.AddPhi(curBlk, stateVarTypes[phi.sv], args...)
				absGoIR[phi.id] = newPhi
			}
			for sv := range numVars {
				if av := ssaPlan.entryDef[origB][sv]; av != 0 {
					v, err := lookupStateAbs(av)
					if err != nil {
						return goir.Func{}, false, err
					}
					curState[sv] = v
				} else {
					curState[sv] = ssa.NoValue
				}
			}
		}

		for pos := range ob.NumValues() {
			vid := ob.ValueID(pos)
			v := fn.Value(vid)
			if v.Op() == goir.OpInitMem || v.Op() == goir.OpParam || v.Op() == goir.OpPhi {
				continue
			}

			if v.Op() == goir.OpSelectN && v.NumArgs() == 1 {
				src := v.ArgID(0)
				if _, isPush := pushByVal[src]; isPush || runVals[src] {
					if v.IsMemory() {
						valMap[vid] = curMem
					} else {
						valMap[vid] = emitTypedZero(work, fb, curBlk, v.TypeID())
					}
					continue
				}
			}

			if v.Op() == goir.OpDeferPush {
				d := pushes[pushByVal[vid]]
				w := d.idx / 64
				bit := uint64(1) << (uint(d.idx) % 64)
				bitConst := fb.AddConstInt(curBlk, u64TID, int64(bit))
				curState[w] = fb.Block(curBlk).AddOp(goir.OpOr, u64TID, ssa.NoValue, 0, 0, 0, curState[w], bitConst).ID()
				for j, sv := range d.argStateVars {
					if sv < 0 {
						continue
					}
					argID := valMap[v.ArgID(j)]
					if argID == ssa.NoValue {
						return goir.Func{}, false, fmt.Errorf("coro: %s missing SSA binding for defer arg %s", fn.Sym(), v.ArgID(j))
					}
					curState[sv] = argID
				}
				if v.IsMemory() {
					valMap[vid] = curMem
				} else if !v.Type().IsTuple() {
					valMap[vid] = emitTypedZero(work, fb, curBlk, v.TypeID())
				}
				continue
			}

			if v.Op() == goir.OpDeferRun {
				for i := len(pushes) - 1; i >= 0; i-- {
					d := pushes[i]
					if !deferCanReach(d, origB, pos) {
						continue
					}
					w := d.idx / 64
					bit := uint64(1) << (uint(d.idx) % 64)
					maskIn := curState[w]
					memIn := curMem

					bitConst := fb.AddConstInt(curBlk, u64TID, int64(bit))
					zero64 := fb.AddConstInt(curBlk, u64TID, 0)
					masked := fb.Block(curBlk).AddOp(goir.OpAnd, u64TID, ssa.NoValue, 0, 0, 0, maskIn, bitConst).ID()
					active := fb.Block(curBlk).AddOp(goir.OpCmpNE, h.boolTID, ssa.NoValue, 0, 0, 0, masked, zero64).ID()

					bRun := fb.AddBlock()
					bNext := fb.AddBlock()
					// Edge 0 into bNext is curBlk (inactive skip); edge 1 is bRun (after call).
					fb.SetBlock(curBlk, goir.If(active, bRun, bNext))

					clearConst := fb.AddConstInt(bRun, u64TID, ^int64(bit))
					clearedMask := fb.Block(bRun).AddOp(goir.OpAnd, u64TID, ssa.NoValue, 0, 0, 0, maskIn, clearConst).ID()

					callArgs := make([]ssa.ValueID, len(d.argTypes))
					for j := range d.argTypes {
						if d.argZeroSized[j] {
							callArgs[j] = emitTypedZero(work, fb, bRun, d.argTypes[j])
						} else {
							callArgs[j] = curState[d.argStateVars[j]]
						}
					}

					var memAfterCall ssa.ValueID
					if d.symName == "" || d.isClosureCall {
						_, mAfter := fb.Block(bRun).AddMemOp(goir.OpCallIndirect, memIn, 0, 0, 0, d.resTypes, callArgs...)
						memAfterCall = mAfter.ID()
					} else {
						_, mAfter := fb.Block(bRun).AddCall(memIn, d.sym, d.resTypes, callArgs...)
						memAfterCall = mAfter.ID()
					}
					fb.SetBlock(bRun, goir.Plain(bNext))

					curState[w] = fb.AddPhi(bNext, u64TID, maskIn, clearedMask)
					curMem = fb.AddPhi(bNext, h.memTID, memIn, memAfterCall)
					curBlk = bNext
				}
				if v.IsMemory() {
					valMap[vid] = curMem
				} else if !v.Type().IsTuple() {
					valMap[vid] = emitTypedZero(work, fb, curBlk, v.TypeID())
				}
				continue
			}

			newID, nextMem, err := cloneInstruction(work, fb, curBlk, v, curMem, false, func(old ssa.ValueID) (ssa.ValueID, error) {
				if int(old) >= len(valMap) || valMap[old] == ssa.NoValue {
					return ssa.NoValue, fmt.Errorf("coro: %s missing SSA binding for %s", fn.Sym(), old)
				}
				return valMap[old], nil
			})
			if err != nil {
				return goir.Func{}, false, err
			}
			valMap[vid] = newID
			curMem = nextMem
		}

		visited[origB] = true
		exitMem[origB] = curMem
		for sv := range numVars {
			if av := ssaPlan.exitDef[origB][sv]; av != 0 {
				absGoIR[av] = curState[sv]
			}
		}

		spec, err := translateTerminator(ob, segEntry, func(old ssa.ValueID) (ssa.ValueID, error) {
			if int(old) >= len(valMap) || valMap[old] == ssa.NoValue {
				return ssa.NoValue, fmt.Errorf("coro: %s missing SSA binding for terminator control %s", fn.Sym(), old)
			}
			return valMap[old], nil
		})
		if err != nil {
			return goir.Func{}, false, err
		}
		for edgeIdx := range ob.NumSuccs() {
			se := ob.SuccEdge(edgeIdx)
			tgt := se.Block()
			origPredIdx := se.Index()
			rpSlot := findReachPredSlot(tgt, origB, origPredIdx)
			if visited[tgt] {
				var incomings []goir.PhiIncoming
				if memPhiOf[tgt] != ssa.NoValue {
					incomings = append(incomings, goir.PhiIncoming{
						Phi:   memPhiOf[tgt],
						Value: curMem,
					})
				}
				for _, bp := range dataPhisOf[tgt] {
					origPhiVal := fn.Value(bp.origPhi)
					incomings = append(incomings, goir.PhiIncoming{
						Phi:   bp.newPhi,
						Value: valMap[origPhiVal.ArgID(origPredIdx)],
					})
				}
				for _, phi := range ssaPlan.activePhis[tgt] {
					av, err := lookupStateAbs(phi.args[rpSlot])
					if err != nil {
						return goir.Func{}, false, err
					}
					incomings = append(incomings, goir.PhiIncoming{
						Phi:   absGoIR[phi.id],
						Value: av,
					})
				}
				if len(incomings) > 0 {
					spec = spec.WithEdgePhis(edgeIdx, incomings...)
				}
			} else {
				wiredPreds[tgt] = append(wiredPreds[tgt], wiredDeferPred{
					origPred:      origB,
					origPredIdx:   origPredIdx,
					reachPredSlot: rpSlot,
				})
			}
		}
		fb.SetBlock(curBlk, spec)
	}

	work.ReplaceFunc(fb)
	return work.Func(fn.Sym()), true, nil
}

func planDeferStateSSA(
	fn goir.Func,
	rpo []ssa.BlockID,
	reachPreds [][]predEdgeRef,
	pushes []deferPushDesc,
	pushByVal map[ssa.ValueID]int,
	numVars int,
	deferCanReach func(deferPushDesc, ssa.BlockID, int) bool,
) *deferSSAPlan {
	nBlocks := fn.NumBlocks()
	p := &deferSSAPlan{
		entryDef:   make([][]dAbsVal, nBlocks),
		exitDef:    make([][]dAbsVal, nBlocks),
		phisByID:   make(map[dAbsVal]*dAbsPhi),
		activePhis: make([][]*dAbsPhi, nBlocks),
	}
	for _, bid := range rpo {
		p.entryDef[bid] = make([]dAbsVal, numVars)
		p.exitDef[bid] = make([]dAbsVal, numVars)
	}

	var allPhis []*dAbsPhi
	newVal := func() dAbsVal {
		p.numVals++
		return p.numVals
	}

	// Seed entry zero definitions in b0.
	for sv := range numVars {
		p.entryDef[0][sv] = newVal()
	}

	// Mark every block's locally modified exit definitions and record state
	// variables read before any local write in that block.
	needEntry := make([][]bool, nBlocks)
	for _, bid := range rpo {
		needEntry[bid] = make([]bool, numVars)
		localWritten := make([]bool, numVars)
		b := fn.Block(bid)
		for pos := range b.NumValues() {
			vid := b.ValueID(pos)
			v := fn.Value(vid)
			switch v.Op() {
			case goir.OpDeferPush:
				d := pushes[pushByVal[vid]]
				w := d.idx / 64
				if !localWritten[w] {
					needEntry[bid][w] = true
				}
				localWritten[w] = true
				p.exitDef[bid][w] = newVal()
				for _, sv := range d.argStateVars {
					if sv >= 0 {
						localWritten[sv] = true
						p.exitDef[bid][sv] = newVal()
					}
				}
			case goir.OpDeferRun:
				for _, d := range pushes {
					if !deferCanReach(d, bid, pos) {
						continue
					}
					w := d.idx / 64
					if !localWritten[w] {
						needEntry[bid][w] = true
					}
					localWritten[w] = true
					p.exitDef[bid][w] = newVal()
					for _, sv := range d.argStateVars {
						if sv >= 0 && !localWritten[sv] {
							needEntry[bid][sv] = true
						}
					}
				}
			}
		}
	}

	var resolveIn func(sv int, bid ssa.BlockID) dAbsVal
	resolveOut := func(sv int, bid ssa.BlockID) dAbsVal {
		if v := p.exitDef[bid][sv]; v != 0 {
			return p.deref(v)
		}
		return resolveIn(sv, bid)
	}
	resolveIn = func(sv int, bid ssa.BlockID) dAbsVal {
		if v := p.entryDef[bid][sv]; v != 0 {
			return p.deref(v)
		}
		preds := reachPreds[bid]
		if len(preds) == 1 {
			v := resolveOut(sv, preds[0].origPred)
			p.entryDef[bid][sv] = v
			return v
		}
		phi := &dAbsPhi{
			id:    newVal(),
			block: bid,
			sv:    sv,
			args:  make([]dAbsVal, len(preds)),
		}
		p.phisByID[phi.id] = phi
		allPhis = append(allPhis, phi)
		p.entryDef[bid][sv] = phi.id
		for k, pr := range preds {
			phi.args[k] = resolveOut(sv, pr.origPred)
		}
		return p.deref(phi.id)
	}

	for _, bid := range rpo {
		for sv := range numVars {
			if needEntry[bid][sv] {
				resolveIn(sv, bid)
			}
		}
	}

	// Fixed-point trivial-Phi elimination.
	for changed := true; changed; {
		changed = false
		for _, phi := range allPhis {
			if phi.replacedBy != 0 {
				continue
			}
			var same dAbsVal
			trivial := true
			for _, arg := range phi.args {
				a := p.deref(arg)
				if a == phi.id || a == same {
					continue
				}
				if same != 0 {
					trivial = false
					break
				}
				same = a
			}
			if trivial && same != 0 {
				phi.replacedBy = same
				changed = true
			}
		}
	}

	for _, phi := range allPhis {
		if phi.replacedBy != 0 {
			continue
		}
		for k := range phi.args {
			phi.args[k] = p.deref(phi.args[k])
		}
		p.activePhis[phi.block] = append(p.activePhis[phi.block], phi)
	}
	for bid := range p.activePhis {
		if len(p.activePhis[bid]) > 1 {
			slices.SortFunc(p.activePhis[bid], func(a, b *dAbsPhi) int {
				return a.sv - b.sv
			})
		}
	}
	return p
}
