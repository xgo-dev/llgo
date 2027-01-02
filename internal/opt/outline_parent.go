package opt

import (
	"slices"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func rewriteParentWithOutlines(
	work *goir.Package,
	fn goir.Func,
	rpo []ssa.BlockID,
	origInMem []ssa.ValueID,
	regions []*outlineRegion,
) {
	nBlocks := fn.NumBlocks()
	regionByEntry := make([]*outlineRegion, nBlocks)
	inAnyRegion := make([]bool, nBlocks)
	hasMemPhi := make([]bool, nBlocks)
	for _, r := range regions {
		regionByEntry[r.entry] = r
		for _, b := range r.blocks {
			inAnyRegion[b] = true
		}
	}
	for _, bid := range rpo {
		b := fn.Block(bid)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op() != goir.OpPhi {
				break
			}
			if v.IsMemory() {
				hasMemPhi[bid] = true
				break
			}
		}
	}

	fb := fn.CloneInto(work)
	fb.ResetCFG()
	fn.CopyInlSites(fb)
	fn.CopyScopes(fb)

	oldToNew := make([]ssa.BlockID, nBlocks)
	for i := range oldToNew {
		oldToNew[i] = ssa.NoBlock
	}
	for _, bid := range rpo {
		if !inAnyRegion[bid] || regionByEntry[bid] != nil {
			oldToNew[bid] = fb.AddBlock()
		}
	}

	type parentPredEdge struct {
		isRegion bool
		predIdx  int
		region   *outlineRegion
	}
	predEdges := make([][]parentPredEdge, nBlocks)
	emittedPhis := make([][]ssa.ValueID, nBlocks)
	oldPhis := make([][]ssa.ValueID, nBlocks)
	valMap := make([]ssa.ValueID, fn.NumValues())

	var argsBuf []ssa.ValueID
	var targetsBuf []ssa.BlockID
	var controlsBuf []ssa.ValueID
	var casesBuf []int64
	var phiArgsBuf []ssa.ValueID
	var incBuf []goir.PhiIncoming

	for _, oldBid := range rpo {
		if inAnyRegion[oldBid] && regionByEntry[oldBid] == nil {
			continue
		}
		ob := fn.Block(oldBid)
		dstBlk := oldToNew[oldBid]

		// Emit leading OpPhi prefix for oldBid (runs for both normal blocks and region entries).
		preds := predEdges[oldBid]
		var entryMemPhiID ssa.ValueID
		for vi := range ob.NumValues() {
			v := ob.Value(vi)
			if v.Op() != goir.OpPhi {
				break
			}
			phiArgsBuf = phiArgsBuf[:0]
			for _, pe := range preds {
				if pe.isRegion {
					if v.IsMemory() {
						phiArgsBuf = append(phiArgsBuf, pe.region.callMemOut)
					} else {
						phiArgsBuf = append(phiArgsBuf, pe.region.callExitPhiVals[v.ID()])
					}
				} else {
					phiArgsBuf = append(phiArgsBuf, valMap[v.ArgID(pe.predIdx)])
				}
			}
			newPhi := fb.AddPhi(dstBlk, v.TypeID(), phiArgsBuf...)
			if fl := v.Flags(); fl != 0 {
				fb.Value(newPhi).SetFlags(fl)
			}
			if loc := v.Loc(); loc.IsValid() {
				fb.Value(newPhi).SetLoc(loc)
			}
			if site := v.InlSite(); site != 0 {
				fb.Value(newPhi).SetInlSite(site)
			}
			valMap[v.ID()] = newPhi
			emittedPhis[oldBid] = append(emittedPhis[oldBid], newPhi)
			oldPhis[oldBid] = append(oldPhis[oldBid], v.ID())
			if v.IsMemory() {
				entryMemPhiID = newPhi
			}
		}

		if r := regionByEntry[oldBid]; r != nil {
			curMem := entryMemPhiID
			if curMem == ssa.NoValue {
				curMem = valMap[origInMem[oldBid]]
			}

			argsBuf = argsBuf[:0]
			if r.packArgs {
				allocRes, mAlloc := fb.Block(dstBlk).AddMemOp(goir.OpAlloc, curMem, 0, 0, r.argsStructTID, []goir.TypeID{r.argsPtrTID})
				if !work.Type(r.argsStructTID).HasPointers() {
					allocTupleID := fb.Value(allocRes[0].ID()).ArgID(0)
					fb.Value(allocTupleID).AddFlags(goir.FlagNoScan)
				}
				curMem = mAlloc.ID()
				argsPtr := allocRes[0].ID()
				for i, lid := range r.liveIn {
					ft := fn.Value(lid).TypeID()
					ptrTID := work.AddPointerType(ft)
					fptr := fb.Block(dstBlk).AddOp(goir.OpFieldAddr, ptrTID, ssa.NoValue, int64(i), 0, 0, argsPtr)
					_, mSt := fb.Block(dstBlk).AddMemOp(goir.OpStore, curMem, 0, 0, 0, nil, fptr.ID(), valMap[lid])
					curMem = mSt.ID()
				}
				argsBuf = append(argsBuf, argsPtr)
			} else {
				for _, lid := range r.liveIn {
					argsBuf = append(argsBuf, valMap[lid])
				}
			}

			callRes, mCall := fb.Block(dstBlk).AddCall(curMem, work.InternSymbol(r.helperSym), r.resTypes, argsBuf...)
			if r.entryLoc.IsValid() {
				if len(callRes) > 0 {
					callTupleID := fb.Value(callRes[0].ID()).ArgID(0)
					fb.Value(callTupleID).SetLoc(r.entryLoc)
				} else {
					mCall.SetLoc(r.entryLoc)
				}
			}
			r.callMemOut = mCall.ID()

			if r.exit == ssa.NoBlock {
				if r.hasRet {
					controlsBuf = controlsBuf[:0]
					for _, cv := range callRes {
						controlsBuf = append(controlsBuf, cv.ID())
					}
					fb.SetBlock(dstBlk, goir.Ret(controlsBuf...))
				} else {
					fb.SetBlock(dstBlk, goir.Unreachable())
				}
				fb.SetBlockLoc(dstBlk, r.entryLoc, 0)
				continue
			}

			contBlk := dstBlk
			off := 0
			if r.hasRet {
				didRet := callRes[0].ID()
				nParentRes := fn.Sig().NumResults()
				bRet := fb.AddBlock()
				bCont := fb.AddBlock()
				fb.SetBlock(dstBlk, goir.If(didRet, bRet, bCont))
				fb.SetBlockLoc(dstBlk, r.entryLoc, 0)

				controlsBuf = controlsBuf[:0]
				for ri := range nParentRes {
					controlsBuf = append(controlsBuf, callRes[1+ri].ID())
				}
				fb.SetBlock(bRet, goir.Ret(controlsBuf...))
				fb.SetBlockLoc(bRet, r.entryLoc, 0)
				contBlk = bCont
				off = 1 + nParentRes
			}

			for i, v := range r.directLiveOut {
				valMap[v] = callRes[off+i].ID()
			}
			off += len(r.directLiveOut)
			if len(r.exitPhis)+len(r.passExitPhis) > 0 {
				r.callExitPhiVals = make(map[ssa.ValueID]ssa.ValueID, len(r.exitPhis)+len(r.passExitPhis))
				for i, xp := range r.exitPhis {
					r.callExitPhiVals[xp.ID()] = callRes[off+i].ID()
				}
				for _, pp := range r.passExitPhis {
					r.callExitPhiVals[pp.phiID] = valMap[pp.extValID]
				}
			}
			if !hasMemPhi[r.exit] {
				valMap[origInMem[r.exit]] = r.callMemOut
			}

			predEdges[r.exit] = append(predEdges[r.exit], parentPredEdge{isRegion: true, region: r})
			spec := goir.Plain(oldToNew[r.exit])
			if emitted := emittedPhis[r.exit]; len(emitted) > 0 {
				incBuf = incBuf[:0]
				for pi, newPhi := range emitted {
					oldPhi := fn.Value(oldPhis[r.exit][pi])
					val := r.callMemOut
					if !oldPhi.IsMemory() {
						val = r.callExitPhiVals[oldPhi.ID()]
					}
					incBuf = append(incBuf, goir.PhiIncoming{Phi: newPhi, Value: val})
				}
				spec.NewEdgePhis = map[int][]goir.PhiIncoming{0: slices.Clone(incBuf)}
			}
			fb.SetBlock(contBlk, spec)
			fb.SetBlockLoc(contBlk, r.entryLoc, 0)
			continue
		}

		// Normal non-outlined block: clone instructions and wire terminator.
		for vi := range ob.NumValues() {
			v := ob.Value(vi)
			if v.Op() == goir.OpPhi {
				continue
			}
			valMap[v.ID()] = cloneParentValue(fb, dstBlk, v, valMap)
		}

		nSuccs := ob.NumSuccs()
		targetsBuf = targetsBuf[:0]
		for si := range nSuccs {
			targetsBuf = append(targetsBuf, oldToNew[ob.Succ(si)])
		}
		controlsBuf = controlsBuf[:0]
		for ci := range ob.NumControls() {
			controlsBuf = append(controlsBuf, valMap[ob.Control(ci)])
		}
		var cases []int64
		if nc := ob.NumSwitchCases(); nc > 0 {
			casesBuf = casesBuf[:0]
			for ci := range nc {
				casesBuf = append(casesBuf, ob.SwitchCase(ci))
			}
			cases = casesBuf
		}
		spec := goir.BlockSpec{
			Kind:     ob.Kind(),
			Controls: controlsBuf,
			Targets:  targetsBuf,
			Cases:    cases,
		}
		for si := range nSuccs {
			se := ob.SuccEdge(si)
			tgtOld := se.Block()
			oldPredIdx := se.Index()
			predEdges[tgtOld] = append(predEdges[tgtOld], parentPredEdge{predIdx: oldPredIdx})
			if emitted := emittedPhis[tgtOld]; len(emitted) > 0 {
				incBuf = incBuf[:0]
				for pi, newPhi := range emitted {
					oldPhi := fn.Value(oldPhis[tgtOld][pi])
					incBuf = append(incBuf, goir.PhiIncoming{
						Phi:   newPhi,
						Value: valMap[oldPhi.ArgID(oldPredIdx)],
					})
				}
				if spec.NewEdgePhis == nil {
					spec.NewEdgePhis = make(map[int][]goir.PhiIncoming, nSuccs)
				}
				spec.NewEdgePhis[si] = slices.Clone(incBuf)
			}
		}
		fb.SetBlock(dstBlk, spec)
		fb.SetBlockLoc(dstBlk, ob.TermLoc(), ob.TermInlSite())
	}

	lookup := func(id ssa.ValueID) ssa.ValueID {
		if id == ssa.NoValue || int(id) >= len(valMap) {
			return ssa.NoValue
		}
		return valMap[id]
	}
	lookupBlk := func(b ssa.BlockID) ssa.BlockID {
		if int(b) < 0 || int(b) >= len(oldToNew) {
			return ssa.NoBlock
		}
		return oldToNew[b]
	}
	fn.RemapResultSlots(fb, lookup)
	fn.RemapVarsWith(fb, lookup, goir.RemapVarUpdateSimple(lookup, lookupBlk))
	work.ReplaceFunc(fb)
}

func cloneParentValue(fb *goir.FuncBuilder, dstBlk ssa.BlockID, v goir.Value, valMap []ssa.ValueID) ssa.ValueID {
	switch v.Op() {
	case goir.OpInitMem:
		return fb.InitMem()
	case goir.OpParam:
		return fb.Param(int(v.AuxInt()))
	case goir.OpConstInt:
		id := fb.AddConstInt(dstBlk, v.TypeID(), v.AuxInt())
		if fl := v.Flags(); fl != 0 {
			fb.Value(id).SetFlags(fl)
		}
		return id
	case goir.OpConstNil:
		id := fb.AddConstNil(dstBlk, v.TypeID())
		if fl := v.Flags(); fl != 0 {
			fb.Value(id).SetFlags(fl)
		}
		return id
	case goir.OpConstString:
		id := fb.AddConstString(dstBlk, v.TypeID(), v.SymName())
		if fl := v.Flags(); fl != 0 {
			fb.Value(id).SetFlags(fl)
		}
		return id
	case goir.OpUndef:
		id := fb.AddUndef(dstBlk, v.TypeID())
		if fl := v.Flags(); fl != 0 {
			fb.Value(id).SetFlags(fl)
		}
		return id
	}
	memID := ssa.NoValue
	if !v.IsPure() {
		memID = valMap[v.MemoryArg()]
	}
	args := make([]ssa.ValueID, v.NumArgs())
	for ai := range v.NumArgs() {
		args[ai] = valMap[v.ArgID(ai)]
	}
	auxSym := goir.SymID(0)
	if v.Op().UsesAuxSym() {
		auxSym = v.AuxSym()
	}
	auxType := goir.TypeID(0)
	if v.Op().UsesAuxType() {
		auxType = v.AuxType()
	}
	nv := fb.Block(dstBlk).AddOp(v.Op(), v.TypeID(), memID, v.AuxInt(), auxSym, auxType, args...)
	if fl := v.Flags(); fl != 0 {
		nv.SetFlags(fl)
	}
	nv.SetLoc(v.Loc())
	nv.SetInlSite(v.InlSite())
	if sc := v.Scope(); sc != 0 {
		nv.SetScope(sc)
	}
	return nv.ID()
}
