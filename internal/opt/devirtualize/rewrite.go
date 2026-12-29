package devirtualize

import (
	"fmt"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func anyMonoNeedsRebuild(pkg *goir.Package, fn goir.Func, monoSites map[uint32]monoRewrite) bool {
	for key, mw := range monoSites {
		if mw.derefRecv || !isDirectIfaceReceiver(mw.recvType) {
			return true
		}
		v := fn.Value(ssa.ValueID(key))
		if v.NumArgs() == 0 || !isProvenNonNilIface(v.Arg(0)) {
			return true
		}
	}
	return false
}

func emitUnboxReceiver(
	blk goir.Block,
	ifc goir.Value,
	curMem goir.Value,
	recvType goir.Type,
	crossPkg bool,
	forceDeref bool,
	tIdx *goir.TypeMapper,
	src goir.Value,
) (goir.Value, goir.Value) {
	recvTID := mapReceiverTypeID(tIdx, recvType, crossPkg)
	if !forceDeref && isDirectIfaceReceiver(recvType) {
		return blk.AddOp(goir.OpIfaceData, recvTID, ssa.NoValue, 0, 0, 0, ifc.ID()), curMem
	}
	ptrRecvTID := tIdx.FindOrAddPointerType(recvTID)
	dataPtr := blk.AddOp(goir.OpIfaceData, ptrRecvTID, ssa.NoValue, 0, 0, 0, ifc.ID())
	nilRes, nextMem := blk.AddMemOp(goir.OpNilCheck, curMem.ID(), 0, 0, 0, nil, dataPtr.ID())
	stampCallLoc(nilRes, nextMem, src)
	loaded, nextMem := blk.AddMemOp(goir.OpLoad, nextMem.ID(), 0, 0, 0, []goir.TypeID{recvTID}, dataPtr.ID())
	stampCallLoc(loaded, nextMem, src)
	return loaded[0], nextMem
}

func applyInPlaceRewrites(
	pkg *goir.Package,
	fn goir.Func,
	monoSites map[uint32]monoRewrite,
	specTargets map[uint32]specCallRewrite,
	tIdx *goir.TypeMapper,
	opts Options,
) error {
	fb := fn.CloneInto(pkg)
	noMem := fb.Value(fb.InitMem()).MemoryArg()

	for bi := range fb.NumBlocks() {
		b := fb.BlockAt(bi)
		// Snapshot original value count; InsertBefore grows the block.
		nOrig := b.NumValues()
		valIDs := makeSlice(noMem, nOrig)
		for vi := range nOrig {
			valIDs[vi] = b.ValueID(vi)
		}
		for _, vid := range valIDs {
			v := fb.Value(vid)
			key := uint32(vid)
			if mw, ok := monoSites[key]; ok {
				symID := pkg.InternSymbol(mw.targetSym)
				recvTID := mapReceiverTypeID(tIdx, mw.recvType, mw.crossPkg)
				ifc := v.Arg(0)
				recv := v.InsertBefore(goir.OpIfaceData, recvTID, 0, 0, 0, ifc.ID())
				v.Rewrite(goir.OpCall, symID, false)
				v.SetArg(0, recv.ID())
				if opts.Debug > 0 && opts.DiagWriter != nil {
					kind := "monomorphic"
					if mw.isFactory {
						kind = "factory"
					}
					fmt.Fprintf(opts.DiagWriter, "%s: devirtualized %s call -> %s\n", fn.Sym(), kind, mw.targetSym)
				}
				continue
			}
			if sw, ok := specTargets[key]; ok {
				symID := pkg.InternSymbol(sw.specSym)
				remArgs := makeSlice(noMem, 0)
				for ai := range v.NumArgs() {
					if _, bound := sw.staticParams[ai]; bound {
						continue
					}
					remArgs = append(remArgs, v.ArgID(ai))
				}
				v.Rewrite(goir.OpCall, symID, true, remArgs...)
			}
		}
	}

	pkg.ReplaceFunc(fb)
	return nil
}

// rebuildWithDevirtRewrites rebuilds fn in RPO order, lowering bimorphic
// OpIfaceCall diamonds, monomorphic/factory OpIfaceCall nil-checks and
// value-receiver unboxings, and higher-order call rewrites in one pass.
func rebuildWithDevirtRewrites(
	pkg *goir.Package,
	fn goir.Func,
	monoSites map[uint32]monoRewrite,
	biSites map[uint32]biRewrite,
	deadTypeAsserts map[uint32]deadTypeAssertRewrite,
	pruned prunedCFGPlan,
	specTargets map[uint32]specCallRewrite,
	tIdx *goir.TypeMapper,
	opts Options,
) error {
	uptrT := tIdx.FindOrAddBasicType(goir.TypeUnsafePtr)
	boolT := tIdx.FindOrAddBasicType(goir.TypeBool)

	rpo := pruned.rpo
	if len(rpo) == 0 {
		rpo = fn.DomTree().RPO()
	}
	nOldBlocks := fn.NumBlocks()

	fb := fn.CloneInto(pkg)
	fb.ResetCFG()
	fn.CopyInlSites(fb)

	// Allocate entry block (b0) and one starting block per reachable original block.
	oldToEntry := make([]goir.Block, nOldBlocks)
	inRPO := make([]bool, nOldBlocks)
	for _, oldBid := range rpo {
		oldToEntry[int(oldBid)] = fb.NewBlock()
		inRPO[int(oldBid)] = true
	}

	noMem := fb.Value(fb.InitMem()).MemoryArg()
	valMap := make(map[uint32]goir.Value, fn.NumValues())
	tupleMap := make(map[uint32][]goir.Value)

	// Track which original predecessor index corresponds to each wired edge into oldTarget.
	type wiredEdge struct {
		oldPredIdx int
	}
	wiredPreds := make([][]wiredEdge, nOldBlocks)
	emittedPhis := make([][]goir.Value, nOldBlocks)
	oldPhis := make([][]goir.Value, nOldBlocks)

	findOldPredIdx := func(oldSrcBi, oldSuccSlot, oldTgtBi int) int {
		tb := fn.BlockAt(oldTgtBi)
		for pi := range tb.NumPreds() {
			pe := tb.PredEdge(pi)
			if int(pe.Block()) == oldSrcBi && pe.Index() == oldSuccSlot {
				return pi
			}
		}
		return -1
	}

	// wireTerminator connects curExit to original block oldBi's successors,
	// supplying PhiIncoming entries for any target block whose Phis were already emitted.
	wireTerminator := func(oldBi int, curExit goir.Block) {
		ob := fn.BlockAt(oldBi)
		if ob.Kind() == goir.BlockIf && len(pruned.constCond) > 0 && ob.NumControls() == 1 && ob.NumSuccs() == 2 {
			if truth, known := pruned.constCond[uint32(ob.Control(0))]; known {
				chosenSlot := 1
				if truth {
					chosenSlot = 0
				}
				tgtOld := int(ob.Succ(chosenSlot))
				oldPredIdx := findOldPredIdx(oldBi, chosenSlot, tgtOld)
				spec := goir.Plain(oldToEntry[tgtOld].BlockID())
				wiredPreds[tgtOld] = append(wiredPreds[tgtOld], wiredEdge{oldPredIdx: oldPredIdx})
				if len(emittedPhis[tgtOld]) > 0 {
					var incomings []goir.PhiIncoming
					for pi, newPhi := range emittedPhis[tgtOld] {
						oldPhi := oldPhis[tgtOld][pi]
						argVal := valMap[uint32(oldPhi.ArgID(oldPredIdx))]
						incomings = append(incomings, goir.PhiIncoming{
							Phi:   newPhi.ID(),
							Value: argVal.ID(),
						})
					}
					spec = spec.WithEdgePhis(0, incomings...)
				}
				curExit.Set(spec)
				curExit.SetTermLoc(ob.TermLoc())
				curExit.SetTermInlSite(ob.TermInlSite())
				return
			}
		}
		nSuccs := ob.NumSuccs()
		targets := makeSlice(curExit.BlockID(), nSuccs)
		for si := range nSuccs {
			targets[si] = oldToEntry[int(ob.Succ(si))].BlockID()
		}
		controls := makeSlice(noMem, ob.NumControls())
		for ci := range ob.NumControls() {
			controls[ci] = valMap[uint32(ob.Control(ci))].ID()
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
			tgtOld := int(ob.Succ(si))
			oldPredIdx := findOldPredIdx(oldBi, si, tgtOld)
			wiredPreds[tgtOld] = append(wiredPreds[tgtOld], wiredEdge{oldPredIdx: oldPredIdx})
			if len(emittedPhis[tgtOld]) > 0 {
				var incomings []goir.PhiIncoming
				for pi, newPhi := range emittedPhis[tgtOld] {
					oldPhi := oldPhis[tgtOld][pi]
					argVal := valMap[uint32(oldPhi.ArgID(oldPredIdx))]
					incomings = append(incomings, goir.PhiIncoming{
						Phi:   newPhi.ID(),
						Value: argVal.ID(),
					})
				}
				spec = spec.WithEdgePhis(si, incomings...)
			}
		}
		curExit.Set(spec)
		curExit.SetTermLoc(ob.TermLoc())
		curExit.SetTermInlSite(ob.TermInlSite())
	}

	for _, oldBid := range rpo {
		oldBi := int(oldBid)
		ob := fn.BlockAt(oldBi)
		curBlk := oldToEntry[oldBi]

		// 1. Emit OpPhi nodes for oldBi using all already-wired forward predecessor edges.
		for vi := range ob.NumValues() {
			v := ob.Value(vi)
			if v.Op() != goir.OpPhi {
				break
			}
			preds := wiredPreds[oldBi]
			phiArgs := makeSlice(noMem, len(preds))
			for k, wp := range preds {
				phiArgs[k] = valMap[uint32(v.ArgID(wp.oldPredIdx))].ID()
			}
			newPhi := curBlk.AddPhi(v.TypeID(), phiArgs...)
			newPhi.SetFlags(v.Flags())
			valMap[uint32(v.ID())] = newPhi
			emittedPhis[oldBi] = append(emittedPhis[oldBi], newPhi)
			oldPhis[oldBi] = append(oldPhis[oldBi], v)
		}

		// 2. Emit non-Phi instructions, splitting curBlk at bimorphic OpIfaceCall sites.
		for vi := range ob.NumValues() {
			v := ob.Value(vi)
			if v.Op() == goir.OpPhi {
				continue
			}
			key := uint32(v.ID())

			// Handle OpSelectN referencing a split/expanded tuple.
			if v.Op() == goir.OpSelectN {
				if elems, ok := tupleMap[uint32(v.ArgID(0))]; ok {
					// Leave elided dead SelectN[0] (invalid zero goir.Value) unmapped
					// rather than storing a zero handle whose ID() == 0 (OpInitMem).
					if elem := elems[int(v.AuxInt())]; elem.Valid() {
						valMap[key] = elem
					}
					continue
				}
			}

			// Handle bimorphic OpIfaceCall -> guarded type-dispatch diamond.
			if bw, ok := biSites[key]; ok {
				ifc := valMap[uint32(v.ArgID(0))]
				curMem := valMap[uint32(v.MemoryArg())]
				methodArgs := makeSlice(noMem, v.NumArgs()-1)
				for ai := 1; ai < v.NumArgs(); ai++ {
					methodArgs[ai-1] = valMap[uint32(v.ArgID(ai))].ID()
				}
				var resTypes []goir.TypeID
				if v.Type().IsTuple() {
					nRes := v.Type().NumTupleElems() - 1
					resTypes = make([]goir.TypeID, nRes)
					for ri := range nRes {
						resTypes[ri] = v.Type().TupleElemID(ri)
					}
				}

				sym1 := bw.targets[0]
				sym2 := bw.targets[1]
				typeSym1 := pkg.InternSymbol(typeDescSym(sym1))
				typeSym2 := pkg.InternSymbol(typeDescSym(sym2))

				dynType := curBlk.AddOp(goir.OpIfaceType, uptrT, noMem, 0, 0, 0, ifc.ID())
				want1 := curBlk.AddOp(goir.OpGlobalAddr, uptrT, noMem, 0, typeSym1, 0)
				cmp1 := curBlk.AddOp(goir.OpCmpEQ, boolT, noMem, 0, 0, 0, dynType.ID(), want1.ID())

				bFast1 := fb.NewBlock()
				bCheck2 := fb.NewBlock()
				bFast2 := fb.NewBlock()
				bFallback := fb.NewBlock()
				bMerge := fb.NewBlock()

				curBlk.Set(goir.If(cmp1.ID(), bFast1.BlockID(), bCheck2.BlockID()))

				// Fast path 1: direct OpCall sym1 (unboxing value receivers via *T + OpLoad)
				recv1, callMem1 := emitUnboxReceiver(bFast1, ifc, curMem, bw.recvTypes[0], bw.crossPkgs[0], false, tIdx, v)
				callArgs1 := makeSlice(noMem, 1+len(methodArgs))
				callArgs1[0] = recv1.ID()
				copy(callArgs1[1:], methodArgs)
				res1, mem1 := bFast1.AddCall(callMem1.ID(), pkg.InternSymbol(sym1), resTypes, callArgs1...)
				stampCallLoc(res1, mem1, v)
				bFast1.Set(goir.Plain(bMerge.BlockID()))

				// Guard 2: compare dynamic type against sym2
				want2 := bCheck2.AddOp(goir.OpGlobalAddr, uptrT, noMem, 0, typeSym2, 0)
				cmp2 := bCheck2.AddOp(goir.OpCmpEQ, boolT, noMem, 0, 0, 0, dynType.ID(), want2.ID())
				bCheck2.Set(goir.If(cmp2.ID(), bFast2.BlockID(), bFallback.BlockID()))

				// Fast path 2: direct OpCall sym2 (unboxing value receivers via *T + OpLoad)
				recv2, callMem2 := emitUnboxReceiver(bFast2, ifc, curMem, bw.recvTypes[1], bw.crossPkgs[1], false, tIdx, v)
				callArgs2 := makeSlice(noMem, 1+len(methodArgs))
				callArgs2[0] = recv2.ID()
				copy(callArgs2[1:], methodArgs)
				res2, mem2 := bFast2.AddCall(callMem2.ID(), pkg.InternSymbol(sym2), resTypes, callArgs2...)
				stampCallLoc(res2, mem2, v)
				bFast2.Set(goir.Plain(bMerge.BlockID()))

				// Fallback path: original OpIfaceCall (tagged FlagGuardedWPD when enabled)
				fbArgs := makeSlice(noMem, 1+len(methodArgs))
				fbArgs[0] = ifc.ID()
				copy(fbArgs[1:], methodArgs)
				resFB, memFB := bFallback.AddMemOp(goir.OpIfaceCall, curMem.ID(), 0, v.AuxSym(), 0, resTypes, fbArgs...)
				stampCallLoc(resFB, memFB, v)
				if opts.GuardedWPD {
					if len(resTypes) == 0 {
						memFB.AddFlags(goir.FlagGuardedWPD)
					} else {
						resFB[0].Arg(0).AddFlags(goir.FlagGuardedWPD)
					}
				}
				bFallback.Set(goir.Plain(bMerge.BlockID()))

				// Merge block: Phi for post-call memory and each result value.
				mergedMem := bMerge.AddPhi(pkg.MemType(), mem1.ID(), mem2.ID(), memFB.ID())
				if len(resTypes) == 0 {
					valMap[key] = mergedMem
				} else {
					elems := make([]goir.Value, len(resTypes)+1)
					for ri, rt := range resTypes {
						elems[ri] = bMerge.AddPhi(rt, res1[ri].ID(), res2[ri].ID(), resFB[ri].ID())
					}
					elems[len(resTypes)] = mergedMem
					tupleMap[key] = elems
				}
				if opts.Debug > 0 && opts.DiagWriter != nil {
					fmt.Fprintf(opts.DiagWriter, "%s: devirtualized bimorphic call %s -> (%s, %s)\n",
						fn.Sym(), v.SymName(), sym1, sym2)
				}
				curBlk = bMerge
				continue
			}

			// Handle monomorphic / factory OpIfaceCall -> nil-interface guard + unbox + direct OpCall.
			if mw, ok := monoSites[key]; ok {
				ifc := valMap[uint32(v.ArgID(0))]
				curMem := valMap[uint32(v.MemoryArg())]
				if !isProvenNonNilIface(v.Arg(0)) {
					itype := curBlk.AddOp(goir.OpIfaceType, uptrT, noMem, 0, 0, 0, ifc.ID())
					nilRes, nextMem := curBlk.AddMemOp(goir.OpNilCheck, curMem.ID(), 0, 0, 0, nil, itype.ID())
					stampCallLoc(nilRes, nextMem, v)
					curMem = nextMem
				}
				recv, callMem := emitUnboxReceiver(curBlk, ifc, curMem, mw.recvType, mw.crossPkg, mw.derefRecv, tIdx, v)
				callArgs := makeSlice(noMem, v.NumArgs())
				callArgs[0] = recv.ID()
				for ai := 1; ai < v.NumArgs(); ai++ {
					callArgs[ai] = valMap[uint32(v.ArgID(ai))].ID()
				}
				var resTypes []goir.TypeID
				if v.Type().IsTuple() {
					nRes := v.Type().NumTupleElems() - 1
					resTypes = make([]goir.TypeID, nRes)
					for ri := range nRes {
						resTypes[ri] = v.Type().TupleElemID(ri)
					}
				}
				res, nextMem := curBlk.AddCall(callMem.ID(), pkg.InternSymbol(mw.targetSym), resTypes, callArgs...)
				stampCallLoc(res, nextMem, v)
				if len(resTypes) == 0 {
					valMap[key] = nextMem
				} else {
					tupleMap[key] = append(res, nextMem)
				}
				if opts.Debug > 0 && opts.DiagWriter != nil {
					kind := "monomorphic"
					if mw.isFactory {
						kind = "factory"
					}
					fmt.Fprintf(opts.DiagWriter, "%s: devirtualized %s call -> %s\n", fn.Sym(), kind, mw.targetSym)
				}
				continue
			}

			// Handle closed-world unboxed comma-ok OpTypeAssert -> (zero, false, mem).
			if dta, ok := deadTypeAsserts[key]; ok {
				curMem := valMap[uint32(v.MemoryArg())]
				var zeroVal goir.Value
				if pruned.select0Used[key] {
					zeroVal = curBlk.AddOp(goir.OpConstZero, dta.targetTID, noMem, 0, 0, 0)
					zeroVal.SetLoc(v.Loc())
					zeroVal.SetInlSite(v.InlSite())
				}
				constFalse := curBlk.AddConstInt(dta.boolTID, 0)
				constFalse.SetLoc(v.Loc())
				constFalse.SetInlSite(v.InlSite())
				tupleMap[key] = []goir.Value{zeroVal, constFalse, curMem}
				if opts.Debug > 0 && opts.DiagWriter != nil {
					fmt.Fprintf(opts.DiagWriter, "%s: folded unboxed type assert %s -> (zero, false)\n",
						fn.Sym(), goir.CanonicalTypeKey(pkg.Type(dta.targetTID)))
				}
				continue
			}

			// Handle specialized higher-order OpCall.
			if sw, ok := specTargets[key]; ok {
				curMem := valMap[uint32(v.MemoryArg())]
				remArgs := makeSlice(noMem, 0)
				for ai := range v.NumArgs() {
					if _, bound := sw.staticParams[ai]; bound {
						continue
					}
					remArgs = append(remArgs, valMap[uint32(v.ArgID(ai))].ID())
				}
				var resTypes []goir.TypeID
				if v.Type().IsTuple() {
					nRes := v.Type().NumTupleElems() - 1
					resTypes = make([]goir.TypeID, nRes)
					for ri := range nRes {
						resTypes[ri] = v.Type().TupleElemID(ri)
					}
				}
				res, nextMem := curBlk.AddCall(curMem.ID(), pkg.InternSymbol(sw.specSym), resTypes, remArgs...)
				stampCallLoc(res, nextMem, v)
				if len(resTypes) == 0 {
					valMap[key] = nextMem
				} else {
					tupleMap[key] = append(res, nextMem)
				}
				continue
			}

			// Default: clone instruction verbatim into curBlk.
			nv := cloneSamePkgValue(fb, curBlk, v, valMap)
			valMap[key] = nv
		}

		wireTerminator(oldBi, curBlk)
	}

	remapVal := func(id ssa.ValueID) ssa.ValueID {
		return remapRebuiltValue(fn, id, valMap, inRPO, deadTypeAsserts, pruned.select0Used)
	}
	fn.RemapResultSlots(fb, remapVal)
	fn.RemapVars(fb, remapVal)
	pkg.ReplaceFunc(fb)
	return nil
}

// remapRebuiltValue translates an original ValueID when remapping result slots
// and debug variables onto the rebuilt function. Returning ssa.NoValue is
// permitted ONLY for values intentionally omitted during rebuild:
//  1. Values defined in blocks pruned or unreachable (not in inRPO);
//  2. Unused SelectN[0] extractions from folded dead OpTypeAssert sites whose
//     zero value was elided because !select0Used[srcKey].
//
// Any missing mapping for a live instruction panics loudly instead of silently
// dropping debug/result-slot metadata.
func remapRebuiltValue(
	fn goir.Func,
	id ssa.ValueID,
	valMap map[uint32]goir.Value,
	inRPO []bool,
	deadTypeAsserts map[uint32]deadTypeAssertRewrite,
	select0Used map[uint32]bool,
) ssa.ValueID {
	if id == ssa.NoValue {
		return ssa.NoValue
	}
	if nv, ok := valMap[uint32(id)]; ok {
		if !nv.Valid() {
			panic(fmt.Sprintf("devirtualize: invalid remapped value for v%d in %s", id, fn.Sym()))
		}
		return nv.ID()
	}
	if oldVal := fn.Value(id); oldVal.Valid() {
		bid := int(oldVal.BlockID())
		if bid >= 0 && bid < len(inRPO) && !inRPO[bid] {
			return ssa.NoValue
		}
		if oldVal.Op() == goir.OpSelectN && oldVal.AuxInt() == 0 && oldVal.NumArgs() == 1 {
			srcKey := uint32(oldVal.ArgID(0))
			if _, dead := deadTypeAsserts[srcKey]; dead && !select0Used[srcKey] {
				return ssa.NoValue
			}
		}
	}
	panic(fmt.Sprintf("devirtualize: missing value remap for live value v%d in %s", id, fn.Sym()))
}

func cloneSamePkgValue(
	fb *goir.FuncBuilder,
	blk goir.Block,
	v goir.Value,
	valMap map[uint32]goir.Value,
) goir.Value {
	switch v.Op() {
	case goir.OpInitMem:
		return fb.Value(fb.InitMem())
	case goir.OpParam:
		return fb.Value(fb.Param(int(v.AuxInt())))
	case goir.OpConstInt:
		nv := blk.AddConstInt(v.TypeID(), v.AuxInt())
		nv.SetFlags(v.Flags())
		return nv
	case goir.OpConstNil:
		nv := blk.AddConstNil(v.TypeID())
		nv.SetFlags(v.Flags())
		return nv
	case goir.OpConstString:
		nv := blk.AddConstString(v.TypeID(), v.SymName())
		nv.SetFlags(v.Flags())
		return nv
	case goir.OpUndef:
		nv := blk.AddUndef(v.TypeID())
		nv.SetFlags(v.Flags())
		return nv
	}

	memID := fb.Value(fb.InitMem()).MemoryArg()
	if !v.IsPure() {
		memID = valMap[uint32(v.MemoryArg())].ID()
	}
	args := makeSlice(v.ID(), v.NumArgs())
	for ai := range v.NumArgs() {
		args[ai] = valMap[uint32(v.ArgID(ai))].ID()
	}
	auxSym := goir.SymID(0)
	if v.Op().UsesAuxSym() {
		auxSym = v.AuxSym()
	}
	auxType := goir.TypeID(0)
	if v.Op().UsesAuxType() {
		auxType = v.AuxType()
	}
	nv := blk.AddOp(v.Op(), v.TypeID(), memID, v.AuxInt(), auxSym, auxType, args...)
	nv.SetFlags(v.Flags())
	nv.SetLoc(v.Loc())
	nv.SetInlSite(v.InlSite())
	return nv
}

func stampCallLoc(res []goir.Value, nextMem, src goir.Value) {
	loc := src.Loc()
	site := src.InlSite()
	if len(res) == 0 {
		nextMem.SetLoc(loc)
		nextMem.SetInlSite(site)
		return
	}
	op := res[0].Arg(0)
	op.SetLoc(loc)
	op.SetInlSite(site)
	for _, r := range res {
		r.SetLoc(loc)
		r.SetInlSite(site)
	}
	nextMem.SetLoc(loc)
	nextMem.SetInlSite(site)
}

func makeSlice[T any](_ T, n int) []T {
	return make([]T, n)
}
