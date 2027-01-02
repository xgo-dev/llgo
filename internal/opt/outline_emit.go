package opt

import (
	"fmt"
	"slices"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func applyOutlineRegions(
	work *goir.Package,
	fn goir.Func,
	regions []*outlineRegion,
	facts *ipa.ProgramFacts,
	opts Options,
) error {
	rpo := fn.DomTree().RPO()
	origInMem := goir.ComputeBlockInMem(fn, rpo)

	// 1. Allocate deterministic unique helper symbols and emit each outlined helper.
	nextIdx := 0
	for _, r := range regions {
		sym := fmt.Sprintf("%s$outline#%d", fn.Sym(), nextIdx)
		for work.Func(sym).Valid() {
			nextIdx++
			sym = fmt.Sprintf("%s$outline#%d", fn.Sym(), nextIdx)
		}
		nextIdx++
		r.helperSym = sym
		r.entryLoc = firstRegionLoc(fn, r)
		if err := emitOutlinedHelper(work, fn, r, origInMem, facts, opts); err != nil {
			return err
		}
	}

	// 2. Rewrite parent function in one linear RPO pass replacing all selected regions.
	rewriteParentWithOutlines(work, fn, rpo, origInMem, regions)
	return nil
}

func firstRegionLoc(fn goir.Func, r *outlineRegion) goir.SrcLoc {
	eb := fn.Block(r.entry)
	for vi := range eb.NumValues() {
		v := eb.Value(vi)
		if v.Op() == goir.OpPhi {
			continue
		}
		if loc := v.Loc(); loc.IsValid() {
			return loc
		}
	}
	if loc := eb.TermLoc(); loc.IsValid() {
		return loc
	}
	return fn.Loc()
}

func emitOutlinedHelper(
	work *goir.Package,
	fn goir.Func,
	r *outlineRegion,
	origInMem []ssa.ValueID,
	facts *ipa.ProgramFacts,
	opts Options,
) error {
	var paramTypes []goir.TypeID
	if r.packArgs {
		fields := make([]goir.FieldDesc, len(r.liveIn))
		for i, lid := range r.liveIn {
			fields[i] = goir.FieldDesc{
				Name:   fmt.Sprintf("a%d", i),
				TypeID: fn.Value(lid).TypeID(),
			}
		}
		r.argsStructTID = work.AddStructType("", fields)
		r.argsPtrTID = work.AddPointerType(r.argsStructTID)
		paramTypes = []goir.TypeID{r.argsPtrTID}
	} else {
		paramTypes = make([]goir.TypeID, len(r.liveIn))
		for i, lid := range r.liveIn {
			paramTypes[i] = fn.Value(lid).TypeID()
		}
	}

	sigID := work.AddFuncType(paramTypes, r.resTypes, directive.CallConvGo, false)
	hfb := work.NewFuncBuilder(r.helperSym, sigID)
	const inheritPolicy = goir.PolicyNoRace | goir.PolicyNoLoopPreempt | goir.PolicySkipCrossInl | goir.PolicyLinkOnce
	hfb.SetPolicy((fn.Policy() & inheritPolicy) | goir.PolicyNoInline)
	hfb.SetLoc(r.entryLoc)
	fn.CopyInlSites(hfb)
	fn.CopyScopes(hfb)

	nBlocks := fn.NumBlocks()
	oldToH := make([]ssa.BlockID, nBlocks)
	for i := range oldToH {
		oldToH[i] = ssa.NoBlock
	}
	for _, bid := range r.blocks {
		oldToH[bid] = hfb.AddBlock()
	}
	hExit := ssa.NoBlock
	if r.exit != ssa.NoBlock {
		hExit = hfb.AddBlock()
	}

	hEntry := oldToH[r.entry]
	hValMap := make([]ssa.ValueID, fn.NumValues())
	hMem := hfb.InitMem()

	// Clone rematerializable constants / global / func addresses into helper entry.
	for _, rv := range r.rematVals {
		hValMap[rv] = cloneOutlineRematVal(hfb, hEntry, fn.Value(rv))
	}

	// Bind LiveIn parameters (direct params or unpacked from *argsStruct).
	if r.packArgs {
		argsPtr := hfb.Param(0)
		for i, lid := range r.liveIn {
			ft := fn.Value(lid).TypeID()
			ptrTID := work.AddPointerType(ft)
			fptr := hfb.Block(hEntry).AddOp(goir.OpFieldAddr, ptrTID, ssa.NoValue, int64(i), 0, 0, argsPtr)
			res, mNext := hfb.Block(hEntry).AddMemOp(goir.OpLoad, hMem, 0, 0, 0, []goir.TypeID{ft}, fptr.ID())
			hMem = mNext.ID()
			hValMap[lid] = res[0].ID()
		}
	} else {
		for i, lid := range r.liveIn {
			hValMap[lid] = hfb.Param(i)
		}
	}

	// Map parent entry memory token onto helper's post-unpack entry memory.
	eb := fn.Block(r.entry)
	entryMemMapped := false
	for vi := range eb.NumValues() {
		v := eb.Value(vi)
		if v.Op() != goir.OpPhi {
			break
		}
		if v.IsMemory() {
			hValMap[v.ID()] = hMem
			entryMemMapped = true
			break
		}
	}
	if !entryMemMapped && origInMem[r.entry] != ssa.NoValue {
		hValMap[origInMem[r.entry]] = hMem
	}

	wiredPreds := make([][]goir.WiredPredEdge, nBlocks)
	emittedPhis := make([][]ssa.ValueID, nBlocks)
	oldPhis := make([][]ssa.ValueID, nBlocks)
	type exitEdge struct {
		origExitPredIdx int
	}
	var exitEdges []exitEdge

	var boolTID goir.TypeID
	if r.exit != ssa.NoBlock && r.hasRet {
		boolTID = r.resTypes[0]
	}

	var argsBuf []ssa.ValueID
	var targetsBuf []ssa.BlockID
	var controlsBuf []ssa.ValueID
	var casesBuf []int64
	var phiArgsBuf []ssa.ValueID
	var incBuf []goir.PhiIncoming

	for _, oldBid := range r.blocks {
		ob := fn.Block(oldBid)
		dstBlk := oldToH[oldBid]

		if oldBid != r.entry {
			preds := wiredPreds[oldBid]
			for vi := range ob.NumValues() {
				v := ob.Value(vi)
				if v.Op() != goir.OpPhi {
					break
				}
				phiArgsBuf = phiArgsBuf[:0]
				for _, wp := range preds {
					phiArgsBuf = append(phiArgsBuf, hValMap[v.ArgID(wp.PredIdx)])
				}
				newPhi := hfb.AddPhi(dstBlk, v.TypeID(), phiArgsBuf...)
				if fl := v.Flags(); fl != 0 {
					hfb.Value(newPhi).SetFlags(fl)
				}
				if loc := v.Loc(); loc.IsValid() {
					hfb.Value(newPhi).SetLoc(loc)
				}
				if site := v.InlSite(); site != 0 {
					hfb.Value(newPhi).SetInlSite(site)
				}
				if sc := v.Scope(); sc != 0 {
					hfb.Value(newPhi).SetScope(sc)
				}
				hValMap[v.ID()] = newPhi
				emittedPhis[oldBid] = append(emittedPhis[oldBid], newPhi)
				oldPhis[oldBid] = append(oldPhis[oldBid], v.ID())
			}
		}

		for vi := range ob.NumValues() {
			v := ob.Value(vi)
			if v.Op() == goir.OpPhi {
				continue
			}
			memID := ssa.NoValue
			if !v.IsPure() {
				memID = hValMap[v.MemoryArg()]
			}
			argsBuf = argsBuf[:0]
			for ai := range v.NumArgs() {
				argsBuf = append(argsBuf, hValMap[v.ArgID(ai)])
			}
			auxSym := goir.SymID(0)
			if v.Op().UsesAuxSym() {
				auxSym = v.AuxSym()
			}
			auxType := goir.TypeID(0)
			if v.Op().UsesAuxType() {
				auxType = v.AuxType()
			}
			nv := hfb.Block(dstBlk).AddOp(v.Op(), v.TypeID(), memID, v.AuxInt(), auxSym, auxType, argsBuf...)
			if fl := v.Flags(); fl != 0 {
				nv.SetFlags(fl)
			}
			nv.SetLoc(v.Loc())
			nv.SetInlSite(v.InlSite())
			if sc := v.Scope(); sc != 0 {
				nv.SetScope(sc)
			}
			hValMap[v.ID()] = nv.ID()
		}

		switch ob.Kind() {
		case goir.BlockRet:
			controlsBuf = controlsBuf[:0]
			if r.exit != ssa.NoBlock {
				controlsBuf = append(controlsBuf, hfb.AddConstInt(dstBlk, boolTID, 1))
			}
			for ci := range ob.NumControls() {
				controlsBuf = append(controlsBuf, hValMap[ob.Control(ci)])
			}
			if r.exit != ssa.NoBlock {
				for _, v := range r.directLiveOut {
					controlsBuf = append(controlsBuf, hfb.AddUndef(dstBlk, fn.Value(v).TypeID()))
				}
				for _, xp := range r.exitPhis {
					controlsBuf = append(controlsBuf, hfb.AddUndef(dstBlk, xp.TypeID()))
				}
			}
			hfb.SetBlock(dstBlk, goir.Ret(controlsBuf...))
			hfb.SetBlockLoc(dstBlk, ob.TermLoc(), ob.TermInlSite())

		case goir.BlockExit:
			hfb.SetBlock(dstBlk, goir.Exit(hValMap[ob.Control(0)]))
			hfb.SetBlockLoc(dstBlk, ob.TermLoc(), ob.TermInlSite())

		case goir.BlockUnreachable:
			hfb.SetBlock(dstBlk, goir.Unreachable())
			hfb.SetBlockLoc(dstBlk, ob.TermLoc(), ob.TermInlSite())

		default:
			nSuccs := ob.NumSuccs()
			targetsBuf = targetsBuf[:0]
			controlsBuf = controlsBuf[:0]
			for ci := range ob.NumControls() {
				controlsBuf = append(controlsBuf, hValMap[ob.Control(ci)])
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
				Cases:    cases,
			}
			for si := range nSuccs {
				se := ob.SuccEdge(si)
				tgtOld := se.Block()
				if tgtOld == r.exit {
					targetsBuf = append(targetsBuf, hExit)
					exitEdges = append(exitEdges, exitEdge{origExitPredIdx: se.Index()})
					continue
				}
				targetsBuf = append(targetsBuf, oldToH[tgtOld])
				oldPredIdx := se.Index()
				wiredPreds[tgtOld] = append(wiredPreds[tgtOld], goir.WiredPredEdge{
					PredIdx:   oldPredIdx,
					SrcOldBlk: oldBid,
				})
				if emitted := emittedPhis[tgtOld]; len(emitted) > 0 {
					incBuf = incBuf[:0]
					for pi, newPhi := range emitted {
						oldPhi := fn.Value(oldPhis[tgtOld][pi])
						incBuf = append(incBuf, goir.PhiIncoming{
							Phi:   newPhi,
							Value: hValMap[oldPhi.ArgID(oldPredIdx)],
						})
					}
					if spec.NewEdgePhis == nil {
						spec.NewEdgePhis = make(map[int][]goir.PhiIncoming, nSuccs)
					}
					spec.NewEdgePhis[si] = slices.Clone(incBuf)
				}
			}
			spec.Targets = targetsBuf
			hfb.SetBlock(dstBlk, spec)
			hfb.SetBlockLoc(dstBlk, ob.TermLoc(), ob.TermInlSite())
		}
	}

	if r.exit != ssa.NoBlock {
		controlsBuf = controlsBuf[:0]
		if r.hasRet {
			controlsBuf = append(controlsBuf, hfb.AddConstInt(hExit, boolTID, 0))
			sig := fn.Sig()
			for ri := range sig.NumResults() {
				controlsBuf = append(controlsBuf, hfb.AddUndef(hExit, sig.ResultID(ri)))
			}
		}
		for _, v := range r.directLiveOut {
			controlsBuf = append(controlsBuf, hValMap[v])
		}
		for _, xp := range r.exitPhis {
			phiArgsBuf = phiArgsBuf[:0]
			for _, ee := range exitEdges {
				phiArgsBuf = append(phiArgsBuf, hValMap[xp.ArgID(ee.origExitPredIdx)])
			}
			if len(phiArgsBuf) == 1 {
				controlsBuf = append(controlsBuf, phiArgsBuf[0])
			} else {
				p := hfb.AddPhi(hExit, xp.TypeID(), phiArgsBuf...)
				controlsBuf = append(controlsBuf, p)
			}
		}
		hfb.SetBlock(hExit, goir.Ret(controlsBuf...))
	}

	helperFn := work.AddFunc(hfb)
	derived := computeOutlineDerivedFacts(work, helperFn, facts, opts.SpecFacts)
	work.SetDerivedFuncFacts(r.helperSym, derived)
	if opts.SpecFacts != nil {
		opts.SpecFacts[r.helperSym] = ipa.FuncFactsFromDerived(derived)
	}
	return nil
}

func cloneOutlineRematVal(fb *goir.FuncBuilder, blk ssa.BlockID, v goir.Value) ssa.ValueID {
	var id ssa.ValueID
	switch v.Op() {
	case goir.OpConstInt:
		id = fb.AddConstInt(blk, v.TypeID(), v.AuxInt())
	case goir.OpConstNil:
		id = fb.AddConstNil(blk, v.TypeID())
	case goir.OpConstString:
		id = fb.AddConstString(blk, v.TypeID(), v.SymName())
	case goir.OpUndef:
		id = fb.AddUndef(blk, v.TypeID())
	default:
		auxSym := goir.SymID(0)
		if v.Op().UsesAuxSym() {
			auxSym = v.AuxSym()
		}
		auxType := goir.TypeID(0)
		if v.Op().UsesAuxType() {
			auxType = v.AuxType()
		}
		id = fb.Block(blk).AddOp(v.Op(), v.TypeID(), ssa.NoValue, v.AuxInt(), auxSym, auxType).ID()
	}
	if fl := v.Flags(); fl != 0 {
		fb.Value(id).SetFlags(fl)
	}
	return id
}

func computeOutlineDerivedFacts(
	pkg *goir.Package,
	fn goir.Func,
	facts *ipa.ProgramFacts,
	specFacts map[string]ipa.FuncFacts,
) goir.DerivedFuncFacts {
	lookupMaySusp := func(sym string) bool {
		if specFacts != nil {
			if ff, ok := specFacts[sym]; ok {
				return ff.MaySuspend()
			}
		}
		if df, ok := pkg.DerivedFuncFacts(sym); ok {
			return df.MaySuspend
		}
		if facts == nil {
			return true
		}
		if facts.IsPrunedInitHelperCall(pkg.PkgPath(), sym) {
			return false
		}
		return facts.Func(sym).MaySuspend()
	}
	lookupMaySP := func(sym string) bool {
		if specFacts != nil {
			if ff, ok := specFacts[sym]; ok {
				return ff.MaySafepoint()
			}
		}
		if df, ok := pkg.DerivedFuncFacts(sym); ok {
			return df.MaySafepoint
		}
		if facts == nil {
			return true
		}
		if facts.IsPrunedInitHelperCall(pkg.PkgPath(), sym) {
			return false
		}
		ff := facts.Func(sym)
		return !ff.Reachable() || ff.MaySafepoint()
	}

	knownCallee := make(map[string]goir.LocalEscape)
	maySusp := false
	maySP := false
	hasCallOrPanic := false

	for bi := range fn.NumBlocks() {
		b := fn.BlockAt(bi)
		if b.Kind() == goir.BlockExit {
			hasCallOrPanic = true
		}
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if !maySusp && ipa.ValueMaySuspend(pkg, fn, v, facts, lookupMaySusp, false) {
				maySusp = true
			}
			if !maySP && goir.IsLocalSafepointValue(v) {
				maySP = true
			}
			if !hasCallOrPanic && goir.IsLocalPanicValue(v) {
				hasCallOrPanic = true
			}
			switch v.Op() {
			case goir.OpCall:
				hasCallOrPanic = true
				sym := v.SymName()
				if !maySP && sym != "internal/abi.NoEscape" && sym != "runtime.tlsPtr" && lookupMaySP(sym) {
					maySP = true
				}
				if _, seen := knownCallee[sym]; !seen && sym != "" {
					if specFacts != nil {
						if ff, ok := specFacts[sym]; ok && ff.Escape().Known() {
							knownCallee[sym] = ff.Escape().ToLocalEscape()
							continue
						}
					}
					if df, ok := pkg.DerivedFuncFacts(sym); ok && df.HasEscape {
						knownCallee[sym] = df.Escape
						continue
					}
					if facts != nil {
						if ff := facts.Func(sym); ff.Reachable() && ff.Escape().Known() {
							knownCallee[sym] = ff.Escape().ToLocalEscape()
						}
					}
				}
			case goir.OpIfaceCall, goir.OpCallIndirect, goir.OpForeignCall:
				hasCallOrPanic = true
				maySP = true
			}
		}
	}

	le := goir.AnalyzeLocalEscape(pkg, fn, knownCallee)
	return goir.DerivedFuncFacts{
		MaySuspend:   maySusp,
		MaySafepoint: maySP,
		IsPureLeaf:   !maySusp && !maySP && !hasCallOrPanic,
		HasEscape:    true,
		Escape:       le,
	}
}
