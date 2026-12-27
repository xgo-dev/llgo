package coro

import (
	"fmt"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func planFrameSafePureCSE(
	fn goir.Func,
	rpo []ssa.BlockID,
	scan funcSuspendScan,
) (map[ssa.ValueID]ssa.ValueID, int) {
	type cseKey struct {
		op      goir.Op
		typeID  goir.TypeID
		auxInt  int64
		auxSym  goir.SymID
		auxType goir.TypeID
		flags   goir.ValueFlags
		nArgs   uint8
		a0      ssa.ValueID
		a1      ssa.ValueID
	}
	const relFlagsMask = goir.FlagInBounds | goir.FlagNonNil

	repl := make(map[ssa.ValueID]ssa.ValueID)
	resolve := func(id ssa.ValueID) ssa.ValueID {
		for {
			next, ok := repl[id]
			if !ok {
				return id
			}
			id = next
		}
	}

	avail := make(map[cseKey]ssa.ValueID, 32)
	for _, bid := range rpo {
		clear(avail)
		b := fn.Block(bid)
		blockSites := scan.sitesByBlock[bid]
		siteCur := 0
		for pos := range b.NumValues() {
			for siteCur < len(blockSites) && scan.sites[blockSites[siteCur]].callPos < pos {
				siteCur++
			}
			if siteCur < len(blockSites) && scan.sites[blockSites[siteCur]].callPos == pos {
				// Never extend any CSE value across a suspend site.
				clear(avail)
				continue
			}

			vid := b.ValueID(pos)
			v := fn.Value(vid)
			if !isStrictlyNoSafepointOp(v) {
				// Never extend pointer-bearing values across GC safepoints
				// (which would inflate ShadowFrame root spills in Stage 6).
				for k, dv := range avail {
					if fn.Value(dv).Type().HasPointers() {
						delete(avail, k)
					}
				}
				continue
			}
			if !isPureNonTrappingOp(v) || v.NumArgs() > 2 {
				continue
			}
			if isUncondRematOp(v.Op()) && v.Op() != goir.OpGlobalAddr && v.Op() != goir.OpFuncAddr {
				continue
			}
			key := cseKey{
				op:      v.Op(),
				typeID:  v.TypeID(),
				auxInt:  v.AuxInt(),
				auxSym:  v.AuxSym(),
				auxType: v.AuxType(),
				flags:   v.Flags() & relFlagsMask,
				nArgs:   uint8(v.NumArgs()),
			}
			if v.NumArgs() >= 1 {
				key.a0 = resolve(v.ArgID(0))
			}
			if v.NumArgs() >= 2 {
				key.a1 = resolve(v.ArgID(1))
			}
			if v.NumArgs() == 2 && (isPureIntKind(v.Type().Kind()) || v.Type().Kind() == goir.TypeBool) {
				switch v.Op() {
				case goir.OpAdd, goir.OpMul, goir.OpAnd, goir.OpOr, goir.OpXor, goir.OpCmpEQ, goir.OpCmpNE:
					if key.a0 > key.a1 {
						key.a0, key.a1 = key.a1, key.a0
					}
				}
			}

			if domVal, ok := avail[key]; ok {
				repl[vid] = domVal
				continue
			}
			avail[key] = vid
		}
	}

	return repl, len(repl)
}

func rebuildCompressedFunc(
	work *goir.Package,
	fn goir.Func,
	rpo []ssa.BlockID,
	reachable []bool,
	ap *allocPromoPlan,
	repl []ssa.ValueID,
	live []bool,
) (goir.Func, error) {
	nBlocks := fn.NumBlocks()
	nVals := fn.NumValues()
	memTID := work.MemType()

	reachPreds := make([][]predEdgeRef, nBlocks)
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
	}

	fb := fn.CloneInto(work)
	fb.ResetCFG()
	fn.CopyInlSites(fb)

	blkMap := make([]ssa.BlockID, nBlocks)
	for i := range blkMap {
		blkMap[i] = ssa.NoBlock
	}
	for _, bid := range rpo {
		blkMap[bid] = fb.AddBlock()
	}

	valMap := make([]ssa.ValueID, nVals)
	visited := make([]bool, nBlocks)
	exitMem := make([]ssa.ValueID, nBlocks)
	memPhiOf := make([]ssa.ValueID, nBlocks)
	dataPhisOf := make([][]dataPhiBinding, nBlocks)
	wiredPreds := make([][]predEdgeRef, nBlocks)

	resolve := func(id ssa.ValueID) ssa.ValueID {
		for int(id) < nVals && repl[id] != ssa.NoValue {
			id = repl[id]
		}
		return id
	}
	zeroInB0 := make(map[goir.TypeID]ssa.ValueID)
	lookupVal := func(old ssa.ValueID) (ssa.ValueID, error) {
		r := resolve(old)
		if ap != nil {
			if zt := ap.loadZeroTy[r]; zt != 0 {
				if zv, ok := zeroInB0[zt]; ok {
					return zv, nil
				}
				zv := emitTypedZero(work, fb, 0, zt)
				zeroInB0[zt] = zv
				return zv, nil
			}
		}
		if int(r) < len(valMap) && valMap[r] != ssa.NoValue {
			return valMap[r], nil
		}
		return ssa.NoValue, fmt.Errorf("coro: compress %s missing SSA binding for %s (resolved %s)", fn.Sym(), old, r)
	}

	for _, origB := range rpo {
		ob := fn.Block(origB)
		curBlk := blkMap[origB]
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
		} else if len(reachPreds[origB]) == 1 {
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
				} else if live[vid] {
					mv, err := lookupVal(v.ArgID(p.origPredIdx))
					if err != nil {
						return goir.Func{}, err
					}
					valMap[vid] = mv
				}
			}
		} else {
			wp := wiredPreds[origB]
			memArgs := make([]ssa.ValueID, len(wp))
			for i, ref := range wp {
				memArgs[i] = exitMem[ref.origPred]
			}
			mPhi := fb.AddPhi(curBlk, memTID, memArgs...)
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
				if !live[vid] {
					continue
				}
				args := make([]ssa.ValueID, len(wp))
				for i, ref := range wp {
					mv, err := lookupVal(v.ArgID(ref.origPredIdx))
					if err != nil {
						return goir.Func{}, err
					}
					args[i] = mv
				}
				newPhi := fb.AddPhi(curBlk, v.TypeID(), args...)
				valMap[vid] = newPhi
				dataPhisOf[origB] = append(dataPhisOf[origB], dataPhiBinding{
					origPhi: vid,
					newPhi:  newPhi,
				})
			}
		}

		for pos := range ob.NumValues() {
			vid := ob.ValueID(pos)
			v := fn.Value(vid)
			if v.Op() == goir.OpInitMem || v.Op() == goir.OpParam || v.Op() == goir.OpPhi {
				continue
			}
			if ap != nil && ap.elimOp[vid] {
				if v.IsMemory() {
					valMap[vid] = curMem
				}
				continue
			}
			if v.Op() == goir.OpSelectN && v.NumArgs() == 1 && ap != nil && ap.elimOp[v.ArgID(0)] && fn.Value(v.ArgID(0)).Op() == goir.OpAlloc {
				if v.IsMemory() {
					valMap[vid] = curMem
				}
				continue
			}
			if !live[vid] {
				continue
			}

			newID, nextMem, err := cloneInstruction(work, fb, curBlk, v, curMem, false, func(old ssa.ValueID) (ssa.ValueID, error) {
				return lookupVal(old)
			})
			if err != nil {
				return goir.Func{}, err
			}
			valMap[vid] = newID
			curMem = nextMem
		}

		visited[origB] = true
		exitMem[origB] = curMem

		spec, err := translateTerminator(ob, blkMap, func(old ssa.ValueID) (ssa.ValueID, error) {
			return lookupVal(old)
		})
		if err != nil {
			return goir.Func{}, err
		}
		for edgeIdx := range ob.NumSuccs() {
			se := ob.SuccEdge(edgeIdx)
			tgt := se.Block()
			origPredIdx := se.Index()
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
					mv, err := lookupVal(origPhiVal.ArgID(origPredIdx))
					if err != nil {
						return goir.Func{}, err
					}
					incomings = append(incomings, goir.PhiIncoming{
						Phi:   bp.newPhi,
						Value: mv,
					})
				}
				if len(incomings) > 0 {
					spec = spec.WithEdgePhis(edgeIdx, incomings...)
				}
			} else {
				wiredPreds[tgt] = append(wiredPreds[tgt], predEdgeRef{
					origPred:    origB,
					origPredIdx: origPredIdx,
				})
			}
		}
		fb.SetBlock(curBlk, spec)
		fb.SetBlockLoc(curBlk, ob.TermLoc(), ob.TermInlSite())
	}

	remap := func(id ssa.ValueID) ssa.ValueID {
		r := resolve(id)
		if int(r) < len(valMap) {
			return valMap[r]
		}
		return ssa.NoValue
	}
	fn.RemapResultSlots(fb, remap)
	fn.RemapVars(fb, remap)
	work.ReplaceFunc(fb)
	return work.Func(fn.Sym()), nil
}
