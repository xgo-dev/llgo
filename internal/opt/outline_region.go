package opt

import (
	"cmp"
	"slices"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func computePlainStackAllocValues(fn goir.Func, rpo []ssa.BlockID) []bool {
	plain := make([]bool, fn.NumValues())
	for _, bid := range rpo {
		b := fn.Block(bid)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			vid := v.ID()
			switch v.Op() {
			case goir.OpAlloc:
				if !v.HasFlag(goir.FlagDStack | goir.FlagCrossSuspend | goir.FlagDStackSlot) {
					plain[vid] = true
				}
			case goir.OpSelectN:
				if !v.IsMemory() && v.NumArgs() == 1 && plain[v.ArgID(0)] {
					plain[vid] = true
				}
			case goir.OpFieldAddr, goir.OpIndexAddr, goir.OpPtrAdd, goir.OpSliceSub, goir.OpSlicePtr, goir.OpConvert:
				if v.NumArgs() >= 1 && plain[v.ArgID(0)] &&
					(v.Type().Kind() == goir.TypePointer || v.Type().Kind() == goir.TypeUnsafePtr || v.Type().Kind() == goir.TypeSlice) {
					plain[vid] = true
				}
			}
		}
	}
	return plain
}

func (a *outlineAnalysis) nextBlkEpoch() uint32 {
	a.blkEpoch++
	if a.blkEpoch == 0 {
		clear(a.blkMark)
		a.blkEpoch = 1
	}
	return a.blkEpoch
}

func (a *outlineAnalysis) nextValEpoch() uint32 {
	a.valEpoch++
	if a.valEpoch == 0 {
		clear(a.valMark)
		clear(a.rematMark)
		clear(a.liveOutMark)
		a.valEpoch = 1
	}
	return a.valEpoch
}

func (a *outlineAnalysis) collectDomSubtree(root ssa.BlockID, dst []ssa.BlockID) []ssa.BlockID {
	dst = append(dst, root)
	for i := 0; i < len(dst); i++ {
		for _, ch := range a.dt.Children(dst[i]) {
			dst = append(dst, ch)
		}
	}
	slices.SortFunc(dst, func(x, y ssa.BlockID) int {
		return cmp.Compare(a.rpoPos[x], a.rpoPos[y])
	})
	return dst
}

func (a *outlineAnalysis) checkSingleNormalExit(blocks []ssa.BlockID) (ssa.BlockID, bool) {
	ep := a.nextBlkEpoch()
	for _, b := range blocks {
		a.blkMark[b] = ep
	}
	exit := ssa.NoBlock
	for _, bid := range blocks {
		b := a.fn.Block(bid)
		for si := range b.NumSuccs() {
			s := b.Succ(si)
			if a.blkMark[s] == ep {
				continue
			}
			if exit == ssa.NoBlock {
				exit = s
			} else if exit != s {
				return ssa.NoBlock, false
			}
		}
	}
	return exit, true
}

func (a *outlineAnalysis) collectHammock(entry, exit ssa.BlockID, dst []ssa.BlockID) ([]ssa.BlockID, bool) {
	ep := a.nextBlkEpoch()
	a.blkMark[entry] = ep
	dst = append(dst, entry)
	for i := 0; i < len(dst); i++ {
		bid := dst[i]
		b := a.fn.Block(bid)
		for si := range b.NumSuccs() {
			s := b.Succ(si)
			if s == exit || a.blkMark[s] == ep {
				continue
			}
			if !a.inRPO[s] || !a.dt.Dominates(entry, s) || a.hasForbidden[s] {
				return nil, false
			}
			a.blkMark[s] = ep
			dst = append(dst, s)
		}
	}
	// Verify every non-entry block has all reachable predecessors inside dst.
	for _, bid := range dst[1:] {
		b := a.fn.Block(bid)
		for pi := range b.NumPreds() {
			p := b.Pred(pi)
			if a.inRPO[p] && a.blkMark[p] != ep {
				return nil, false
			}
		}
	}
	slices.SortFunc(dst, func(x, y ssa.BlockID) int {
		return cmp.Compare(a.rpoPos[x], a.rpoPos[y])
	})
	return dst, true
}

func (a *outlineAnalysis) inRegionVal(entry ssa.BlockID, ep uint32, vid ssa.ValueID) bool {
	if vid == ssa.NoValue {
		return false
	}
	bid := a.fn.ValueBlock(vid)
	if a.blkMark[bid] != ep {
		return false
	}
	if bid == entry && a.fn.Value(vid).Op() == goir.OpPhi {
		return false
	}
	return true
}

func (a *outlineAnalysis) lookupMaySuspend(sym string) bool {
	if a.specFacts != nil {
		if ff, ok := a.specFacts[sym]; ok {
			return ff.MaySuspend()
		}
	}
	if df, ok := a.pkg.DerivedFuncFacts(sym); ok {
		return df.MaySuspend
	}
	if a.facts == nil {
		return true
	}
	if a.facts.IsPrunedInitHelperCall(a.pkg.PkgPath(), sym) {
		return false
	}
	return a.facts.Func(sym).MaySuspend()
}

func (a *outlineAnalysis) evalCandidate(entry, exit ssa.BlockID, blocks []ssa.BlockID) *outlineRegion {
	if len(blocks) == 0 || blocks[0] != entry {
		return nil
	}
	ep := a.nextBlkEpoch()
	for _, b := range blocks {
		a.blkMark[b] = ep
	}

	// Verify entry has no incoming back-edge from inside R.
	eb := a.fn.Block(entry)
	for pi := range eb.NumPreds() {
		p := eb.Pred(pi)
		if a.inRPO[p] && a.blkMark[p] == ep {
			return nil
		}
	}

	// Verify memory-SSA theorem at exit and classify exit Phis into
	// modified/varied exitPhis vs unchanged passthrough passExitPhis.
	var exitPhis []goir.Value
	var passExitPhis []outlinePassPhi
	if exit != ssa.NoBlock {
		xb := a.fn.Block(exit)
		predsFromR := 0
		for pi := range xb.NumPreds() {
			p := xb.Pred(pi)
			if a.inRPO[p] && a.blkMark[p] == ep {
				predsFromR++
			}
		}
		if predsFromR == 0 {
			return nil
		}
		if !a.hasMemPhi[exit] {
			if predsFromR != a.predsInRPO[exit] {
				return nil
			}
			mExit := a.origInMem[exit]
			if !a.inRegionVal(entry, ep, mExit) {
				return nil
			}
		}
		for vi := range xb.NumValues() {
			v := xb.Value(vi)
			if v.Op() != goir.OpPhi {
				break
			}
			if v.IsMemory() {
				continue
			}
			sameVal := ssa.NoValue
			allSame := true
			first := true
			for pi := range v.NumArgs() {
				p := xb.Pred(pi)
				if !a.inRPO[p] || a.blkMark[p] != ep {
					continue
				}
				arg := v.ArgID(pi)
				if first {
					sameVal = arg
					first = false
				} else if arg != sameVal {
					allSame = false
					break
				}
			}
			if allSame && sameVal != ssa.NoValue && !a.inRegionVal(entry, ep, sameVal) {
				passExitPhis = append(passExitPhis, outlinePassPhi{phiID: v.ID(), extValID: sameVal})
				continue
			}
			exitPhis = append(exitPhis, v)
		}
	}

	vep := a.nextValEpoch()
	var liveIn []ssa.ValueID
	var rematVals []ssa.ValueID
	var directLiveOut []ssa.ValueID

	recordInput := func(arg ssa.ValueID) bool {
		if arg == ssa.NoValue || a.inRegionVal(entry, ep, arg) {
			return true
		}
		av := a.fn.Value(arg)
		if av.IsMemory() {
			return true
		}
		at := av.Type()
		if !at.Valid() || at.IsTuple() || at.Kind() == goir.TypeVoid {
			return false
		}
		if isOutlineRematOp(av.Op()) {
			if a.rematMark[arg] != vep {
				a.rematMark[arg] = vep
				rematVals = append(rematVals, arg)
			}
			return true
		}
		if a.valMark[arg] != vep {
			a.valMark[arg] = vep
			liveIn = append(liveIn, arg)
		}
		return true
	}

	numVals := 0
	hasRet := false
	maySusp := false
	for _, bid := range blocks {
		b := a.fn.Block(bid)
		if b.Kind() == goir.BlockRet {
			hasRet = true
		}
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if bid == entry && v.Op() == goir.OpPhi {
				continue
			}
			numVals++
			if !maySusp && ipa.ValueMaySuspend(a.pkg, a.fn, v, a.facts, a.lookupMaySuspend, false) {
				maySusp = true
			}
			for ai := range v.NumArgs() {
				if !recordInput(v.ArgID(ai)) {
					return nil
				}
			}
			if v.IsMemory() {
				continue
			}
			vid := v.ID()
			usedOutside := false
			for _, cb := range a.ctrlBlocks[vid] {
				if a.blkMark[cb] != ep {
					usedOutside = true
					break
				}
			}
			if !usedOutside {
				for _, uid := range a.useIdx.Users[vid] {
					if a.inRegionVal(entry, ep, uid) {
						continue
					}
					uv := a.fn.Value(uid)
					if uv.BlockID() == exit && uv.Op() == goir.OpPhi {
						xb := a.fn.Block(exit)
						for pi := range uv.NumArgs() {
							if uv.ArgID(pi) == vid && a.blkMark[xb.Pred(pi)] != ep {
								usedOutside = true
								break
							}
						}
						if usedOutside {
							break
						}
						continue
					}
					usedOutside = true
					break
				}
			}
			if usedOutside && a.liveOutMark[vid] != vep {
				if exit == ssa.NoBlock || !a.dt.Dominates(bid, exit) {
					return nil
				}
				vt := v.Type()
				if !vt.Valid() || vt.IsTuple() || vt.Kind() == goir.TypeVoid {
					return nil
				}
				a.liveOutMark[vid] = vep
				directLiveOut = append(directLiveOut, vid)
			}
		}
		for ci := range b.NumControls() {
			if !recordInput(b.Control(ci)) {
				return nil
			}
		}
	}

	if numVals < a.cfg.minRegionVals {
		return nil
	}
	if hasRet && a.hasDefer {
		return nil
	}

	// Include non-region operands of exitPhis along incoming edges from R.
	if exit != ssa.NoBlock && len(exitPhis) > 0 {
		xb := a.fn.Block(exit)
		for _, xp := range exitPhis {
			for pi := range xp.NumArgs() {
				p := xb.Pred(pi)
				if a.inRPO[p] && a.blkMark[p] == ep {
					if !recordInput(xp.ArgID(pi)) {
						return nil
					}
				}
			}
		}
	}

	// Never pass a plain (non-dstack, non-cross-suspend) local OpAlloc pointer into
	// a suspending outlined helper, which would force Stage 5 coro heap promotion.
	if maySusp {
		for _, lid := range liveIn {
			if a.plainAllocs[lid] {
				return nil
			}
		}
	}

	packArgs := false
	if len(liveIn) > outlinePackParamThresh {
		if !maySusp && len(liveIn) <= outlineMaxPackParams {
			packArgs = true
		} else if len(liveIn) > outlineMaxDirectParams {
			return nil
		}
	}

	// Compute helper result types and enforce result count / byte-size caps.
	var resTypes []goir.TypeID
	var resBytes int64
	if exit == ssa.NoBlock {
		if hasRet {
			sig := a.fn.Sig()
			resTypes = make([]goir.TypeID, sig.NumResults())
			for ri := range sig.NumResults() {
				resTypes[ri] = sig.ResultID(ri)
			}
			resBytes = a.parentResBytes
		}
	} else {
		if hasRet {
			if a.boolTID == 0 {
				a.boolTID = a.pkg.AddBasicType(goir.TypeBool)
			}
			resTypes = append(resTypes, a.boolTID)
			resBytes++
			sig := a.fn.Sig()
			for ri := range sig.NumResults() {
				resTypes = append(resTypes, sig.ResultID(ri))
			}
			resBytes += a.parentResBytes
		}
		for _, v := range directLiveOut {
			vt := a.fn.Value(v).Type()
			resTypes = append(resTypes, vt.ID())
			resBytes += vt.Size()
		}
		for _, xp := range exitPhis {
			xt := xp.Type()
			resTypes = append(resTypes, xt.ID())
			resBytes += xt.Size()
		}
	}
	if len(resTypes) > outlineMaxResults || resBytes > outlineMaxResultBytes {
		return nil
	}

	slices.Sort(liveIn)
	slices.Sort(rematVals)
	slices.Sort(directLiveOut)

	return &outlineRegion{
		entry:         entry,
		exit:          exit,
		blocks:        blocks,
		numVals:       numVals,
		hasRet:        hasRet,
		maySuspend:    maySusp,
		packArgs:      packArgs,
		liveIn:        liveIn,
		rematVals:     rematVals,
		directLiveOut: directLiveOut,
		exitPhis:      exitPhis,
		passExitPhis:  passExitPhis,
		resTypes:      resTypes,
	}
}
