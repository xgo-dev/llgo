package countred

import (
	"math"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

type clonedPhi struct {
	origID ssa.ValueID
	newID  ssa.ValueID
}

type countRedState struct {
	plan       *countRedPlan
	stripInit  ssa.BlockID
	addSpanBlk ssa.BlockID
	satJoin    ssa.BlockID
	useSatBlk  ssa.BlockID
	stripJoin  ssa.BlockID
	innerHdr   ssa.BlockID
	stripDone  ssa.BlockID
	limitVal   ssa.ValueID
	innerPhis  []clonedPhi                 // Non-counting header phis mirrored to innerHdr
	innerAcc   map[ssa.ValueID]ssa.ValueID // orig target phiID -> inner uint8 phiID
	outerToIn  map[ssa.ValueID]ssa.ValueID
}

func maxIntForType(signed bool, bits int) int64 {
	if signed {
		if bits >= 64 {
			return math.MaxInt64
		}
		return (int64(1) << (bits - 1)) - 1
	}
	if bits >= 64 {
		return -1
	}
	return int64((uint64(1) << bits) - 1)
}

func copyValMeta(dst, src goir.Value) {
	if fl := src.Flags(); fl != 0 {
		dst.SetFlags(fl)
	}
	if loc := src.Loc(); loc.IsValid() {
		dst.SetLoc(loc)
	}
	if site := src.InlSite(); site != 0 {
		dst.SetInlSite(site)
	}
	if sc := src.Scope(); sc != 0 {
		dst.SetScope(sc)
	}
}

func rewriteCountRedFunc(
	work *goir.Package,
	fn goir.Func,
	dt *ssa.DomTree,
	rpo []ssa.BlockID,
	plans map[ssa.BlockID]*countRedPlan,
	ct countTypes,
) {
	nOld := fn.NumBlocks()
	fb := fn.CloneInto(work)
	fb.ResetCFG()
	fb.SetLoc(fn.Loc())
	fn.CopyInlSites(fb)
	fn.CopyScopes(fb)

	headBlk := make([]ssa.BlockID, nOld)
	for i := range nOld {
		headBlk[i] = ssa.NoBlock
	}

	bodyOwner := make(map[ssa.BlockID]*countRedState)
	states := make(map[ssa.BlockID]*countRedState, len(plans))

	for _, ob := range rpo {
		hb := fb.AddBlock()
		headBlk[ob] = hb
		if pl := plans[ob]; pl != nil {
			st := &countRedState{
				plan:       pl,
				stripInit:  fb.AddBlock(),
				addSpanBlk: fb.AddBlock(),
				satJoin:    fb.AddBlock(),
				useSatBlk:  fb.AddBlock(),
				stripJoin:  fb.AddBlock(),
				innerHdr:   fb.AddBlock(),
				stripDone:  fb.AddBlock(),
				innerAcc:   make(map[ssa.ValueID]ssa.ValueID, len(pl.targets)),
				outerToIn:  make(map[ssa.ValueID]ssa.ValueID),
			}
			states[ob] = st
			for b := range pl.inLoop {
				if b != ob {
					bodyOwner[b] = st
				}
			}
		}
	}

	rw := goir.NewCFGRewriterWithBlocks(fb, fn, rpo, headBlk)
	visited := make([]bool, nOld)

	for _, ob := range rpo {
		origBlk := fn.Block(ob)
		hb := headBlk[ob]
		owner := bodyOwner[ob]

		blockLookup := rw.Lookup
		if owner != nil {
			blockLookup = func(oldID ssa.ValueID) ssa.ValueID {
				if mapped, ok := owner.outerToIn[oldID]; ok {
					return mapped
				}
				return rw.Lookup(oldID)
			}
		}

		// 1. Entry params/InitMem or block Phis.
		if ob == 0 {
			curMem := fb.InitMem()
			for vi := range origBlk.NumValues() {
				v := origBlk.Value(vi)
				switch v.Op() {
				case goir.OpInitMem:
					rw.MapValue(v.ID(), curMem)
				case goir.OpParam:
					pid := fb.Param(int(v.AuxInt()))
					copyValMeta(fb.Value(pid), v)
					rw.MapValue(v.ID(), pid)
				}
			}
		} else if owner != nil {
			// Inside a strip-mined loop body: emit Phis with uint8 type for narrowed
			// counting-reduction values and original types for all other Phis.
			wp := rw.WiredPreds(ob)
			for vi := range origBlk.NumValues() {
				v := origBlk.Value(vi)
				if v.Op() != goir.OpPhi {
					break
				}
				tid := v.TypeID()
				if owner.plan.redOwner[v.ID()] != nil {
					tid = ct.u8TID
				}
				args := make([]ssa.ValueID, len(wp))
				for k, edge := range wp {
					args[k] = blockLookup(v.ArgID(edge.PredIdx))
				}
				np := fb.AddPhi(hb, tid, args...)
				copyValMeta(fb.Value(np), v)
				rw.MapValue(v.ID(), np)
			}
		} else {
			_, _, _ = rw.EmitPhisWith(ob, goir.PhiEmitOpts{
				CopyLoc: true,
				ResolveArg: func(_ goir.Value, arg ssa.ValueID, _ ssa.BlockID) ssa.ValueID {
					return blockLookup(arg)
				},
			})
		}

		// 2. Strip-mined loop header: emit H_outer, saturating strip limit, H_inner.
		if st := states[ob]; st != nil {
			visited[ob] = true
			emitCountRedHeader(rw, fn, st, hb, ct, visited)
			continue
		}

		// 3. Clone non-Phi/non-Param/non-InitMem body instructions.
		for vi := range origBlk.NumValues() {
			v := origBlk.Value(vi)
			switch v.Op() {
			case goir.OpInitMem, goir.OpParam, goir.OpPhi:
				continue
			}
			if owner != nil {
				if tgt := owner.plan.redOwner[v.ID()]; tgt != nil {
					emitNarrowRedInst(rw, hb, v, tgt, ct, blockLookup)
					continue
				}
			}
			nid := rw.CloneValueWith(hb, v, blockLookup, blockLookup)
			copyValMeta(fb.Value(nid), v)
		}

		visited[ob] = true

		// 4. Latch of a strip-mined loop: branch to innerHdr vs stripDone -> H_outer.
		if owner != nil && ob == owner.plan.latch {
			emitCountRedLatch(rw, fn, owner, origBlk, hb, headBlk[owner.plan.header], ct, blockLookup)
			continue
		}

		rw.WireTerminatorWith(ob, hb, goir.TermWireOpts{
			Lookup: blockLookup,
		})
	}

	rw.Finish(work, nil, "")
}

func emitCountRedHeader(
	rw *goir.CFGRewriter,
	fn goir.Func,
	st *countRedState,
	hb ssa.BlockID,
	ct countTypes,
	visited []bool,
) {
	fb := rw.Builder()
	pl := st.plan
	origBlk := fn.Block(pl.header)

	// Emit original pure header instructions on H_outer.
	for vi := range origBlk.NumValues() {
		v := origBlk.Value(vi)
		if v.Op() == goir.OpPhi {
			continue
		}
		nid := rw.CloneValueWith(hb, v, rw.Lookup, nil)
		copyValMeta(fb.Value(nid), v)
	}
	condID := rw.Lookup(origBlk.Control(0))
	exitNew := rw.Block(pl.exitSucc)

	var exitSpec goir.BlockSpec
	exitEdgeIdx := 1
	if origBlk.Succ(0) == pl.exitSucc {
		exitSpec = goir.If(condID, exitNew, st.stripInit)
		exitEdgeIdx = 0
	} else {
		exitSpec = goir.If(condID, st.stripInit, exitNew)
		exitEdgeIdx = 1
	}
	se := origBlk.SuccEdge(exitEdgeIdx)
	if !visited[se.Block()] {
		rw.RecordPredEdge(se.Block(), pl.header, se.Index())
	} else {
		if phis := rw.AppendEdgePhis(se.Block(), se.Index(), rw.Lookup, nil); len(phis) > 0 {
			exitSpec = exitSpec.WithEdgePhis(exitEdgeIdx, phis...)
		}
	}
	fb.SetBlock(hb, exitSpec)
	fb.SetBlockLoc(hb, origBlk.TermLoc(), origBlk.TermInlSite())

	// Overflow-proof inclusive strip limit on [stripInit -> ... -> stripJoin]:
	//   nLast = (bound - 1) if cmpOp == OpCmpLT else bound
	//   sat   = (ivOuter <= maxT - (chunk-1)) ? ivOuter + (chunk-1) : maxT
	//   limit = (sat < nLast) ? sat : nLast
	ivTID := fn.Value(pl.ivPhi).TypeID()
	ivOuter := rw.Lookup(pl.ivPhi)
	boundNew := rw.Lookup(pl.boundVal)

	initB := fb.Block(st.stripInit)
	nLast := boundNew
	if pl.cmpOp == goir.OpCmpLT {
		cOne := fb.AddConstInt(st.stripInit, ivTID, 1)
		nLast = initB.AddOp(goir.OpSub, ivTID, ssa.NoValue, 0, 0, 0, boundNew, cOne).ID()
	}
	stepSpan := countChunkSize - 1
	maxVal := maxIntForType(pl.signed, pl.bits)
	maxSafeVal := maxVal - stepSpan
	cMaxVal := fb.AddConstInt(st.stripInit, ivTID, maxVal)
	cMaxSafe := fb.AddConstInt(st.stripInit, ivTID, maxSafeVal)
	canAdd := initB.AddOp(goir.OpCmpLE, ct.boolTID, ssa.NoValue, 0, 0, 0, ivOuter, cMaxSafe).ID()
	fb.SetBlock(st.stripInit, goir.If(canAdd, st.addSpanBlk, st.satJoin))

	addB := fb.Block(st.addSpanBlk)
	cSpan := fb.AddConstInt(st.addSpanBlk, ivTID, stepSpan)
	cand := addB.AddOp(goir.OpAdd, ivTID, ssa.NoValue, 0, 0, 0, ivOuter, cSpan).ID()
	fb.SetBlock(st.addSpanBlk, goir.Plain(st.satJoin))

	sat := fb.AddPhi(st.satJoin, ivTID, cMaxVal, cand)
	satB := fb.Block(st.satJoin)
	useSat := satB.AddOp(goir.OpCmpLT, ct.boolTID, ssa.NoValue, 0, 0, 0, sat, nLast).ID()
	fb.SetBlock(st.satJoin, goir.If(useSat, st.useSatBlk, st.stripJoin))
	fb.SetBlock(st.useSatBlk, goir.Plain(st.stripJoin))

	st.limitVal = fb.AddPhi(st.stripJoin, ivTID, nLast, sat)
	zeroU8 := fb.AddConstInt(st.stripJoin, ct.u8TID, 0)
	fb.SetBlock(st.stripJoin, goir.Plain(st.innerHdr))

	// H_inner: mirror non-counting Phis (including memory Phi) from H_outer,
	// and create fresh uint8(0) local accumulator Phis for each counting target.
	oldPhis, newPhis := rw.EmittedPhis(pl.header)
	for i, origID := range oldPhis {
		if pl.redOwner[origID] != nil {
			inAcc := fb.AddPhi(st.innerHdr, ct.u8TID, zeroU8)
			st.innerAcc[origID] = inAcc
			st.outerToIn[origID] = inAcc
			continue
		}
		inPhi := fb.AddPhi(st.innerHdr, fn.Value(origID).TypeID(), newPhis[i])
		copyValMeta(fb.Value(inPhi), fn.Value(origID))
		st.innerPhis = append(st.innerPhis, clonedPhi{origID: origID, newID: inPhi})
		st.outerToIn[origID] = inPhi
	}
	fb.SetBlock(st.innerHdr, goir.Plain(rw.Block(pl.bodySucc)))

	bodyEdgeIdx := 0
	if origBlk.Succ(1) == pl.bodySucc {
		bodyEdgeIdx = 1
	}
	rw.RecordPredEdge(pl.bodySucc, pl.header, origBlk.SuccEdge(bodyEdgeIdx).Index())
}

func emitNarrowRedInst(
	rw *goir.CFGRewriter,
	dstBlk ssa.BlockID,
	v goir.Value,
	tgt *countRedTarget,
	ct countTypes,
	lookup func(ssa.ValueID) ssa.ValueID,
) {
	fb := rw.Builder()
	b := fb.Block(dstBlk)
	var nid ssa.ValueID
	switch {
	case tgt.addConst1[v.ID()]:
		accArg := v.ArgID(0)
		if accArg != tgt.phiID {
			accArg = v.ArgID(1)
		}
		cOne := fb.AddConstInt(dstBlk, ct.u8TID, 1)
		nid = b.AddOp(goir.OpAdd, ct.u8TID, ssa.NoValue, 0, 0, 0, lookup(accArg), cOne).ID()
	case tgt.deltaBool[v.ID()]:
		nid = b.AddOp(goir.OpConvert, ct.u8TID, ssa.NoValue, 0, 0, 0, lookup(v.ArgID(0))).ID()
	case v.Op() == goir.OpAdd:
		nid = b.AddOp(goir.OpAdd, ct.u8TID, ssa.NoValue, 0, 0, 0, lookup(v.ArgID(0)), lookup(v.ArgID(1))).ID()
	default:
		nid = rw.CloneValueWith(dstBlk, v, lookup, lookup)
	}
	copyValMeta(fb.Value(nid), v)
	rw.MapValue(v.ID(), nid)
}

func emitCountRedLatch(
	rw *goir.CFGRewriter,
	fn goir.Func,
	st *countRedState,
	origBlk goir.Block,
	latchBlk ssa.BlockID,
	outerHdr ssa.BlockID,
	ct countTypes,
	lookup func(ssa.ValueID) ssa.ValueID,
) {
	fb := rw.Builder()
	pl := st.plan
	se := origBlk.SuccEdge(0)
	origPredIdx := se.Index()

	ivInner := st.outerToIn[pl.ivPhi]
	cont := fb.Block(latchBlk).AddOp(goir.OpCmpLT, ct.boolTID, ssa.NoValue, 0, 0, 0, ivInner, st.limitVal)

	innerPhis := make([]goir.PhiIncoming, 0, len(st.innerPhis)+len(pl.targets))
	for _, dp := range st.innerPhis {
		origPhi := fn.Value(dp.origID)
		innerPhis = append(innerPhis, goir.PhiIncoming{
			Phi:   dp.newID,
			Value: lookup(origPhi.ArgID(origPredIdx)),
		})
	}
	for _, tgt := range pl.targets {
		innerPhis = append(innerPhis, goir.PhiIncoming{
			Phi:   st.innerAcc[tgt.phiID],
			Value: lookup(tgt.backVal),
		})
	}

	spec := goir.If(cont.ID(), st.innerHdr, st.stripDone).WithEdgePhis(0, innerPhis...)
	fb.SetBlock(latchBlk, spec)
	fb.SetBlockLoc(latchBlk, origBlk.TermLoc(), origBlk.TermInlSite())

	// stripDone: zero-extend each uint8 chunk counter, add into H_outer's 64-bit
	// accumulator, and branch back to H_outer with updated header Phi values.
	doneB := fb.Block(st.stripDone)
	accUpdates := make(map[ssa.ValueID]ssa.ValueID, len(pl.targets))
	for _, tgt := range pl.targets {
		u8Final := lookup(tgt.backVal)
		ext := doneB.AddOp(goir.OpConvert, tgt.origTID, ssa.NoValue, 0, 0, 0, u8Final)
		outerAcc := rw.Lookup(tgt.phiID)
		upd := doneB.AddOp(goir.OpAdd, tgt.origTID, ssa.NoValue, 0, 0, 0, outerAcc, ext.ID())
		accUpdates[tgt.phiID] = upd.ID()
	}

	oldPhis, newPhis := rw.EmittedPhis(pl.header)
	outerPhis := make([]goir.PhiIncoming, 0, len(oldPhis))
	for i, origID := range oldPhis {
		var val ssa.ValueID
		if upd, ok := accUpdates[origID]; ok {
			val = upd
		} else {
			origPhi := fn.Value(origID)
			val = lookup(origPhi.ArgID(origPredIdx))
		}
		outerPhis = append(outerPhis, goir.PhiIncoming{
			Phi:   newPhis[i],
			Value: val,
		})
	}
	fb.SetBlock(st.stripDone, goir.Plain(outerHdr).WithEdgePhis(0, outerPhis...))
}
