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
	if recvType.Valid() && recvType.Size() == 0 && !forceDeref {
		// A zero-sized value receiver has no data to load and is passed by
		// the value-receiver method ABI as an empty struct; avoid the
		// interface data-word load and nil check on this hot path.
		return blk.AddOp(goir.OpConstZero, recvTID, ssa.NoValue, 0, 0, 0), curMem
	}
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

	for bi := range fb.NumBlocks() {
		b := fb.BlockAt(bi)
		// Snapshot original value count; InsertBefore grows the block.
		nOrig := b.NumValues()
		valIDs := make([]ssa.ValueID, nOrig)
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
				remArgs := make([]ssa.ValueID, 0, v.NumArgs())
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

	rw := goir.NewCFGRewriter(pkg, fn, pruned.rpo)
	fb := rw.Builder()

	callResultTypes := func(v goir.Value) []goir.TypeID {
		if !v.Type().IsTuple() {
			return nil
		}
		nRes := v.Type().NumTupleElems() - 1
		resTypes := make([]goir.TypeID, nRes)
		for ri := range nRes {
			resTypes[ri] = v.Type().TupleElemID(ri)
		}
		return resTypes
	}

	recordCallResult := func(oldID ssa.ValueID, res []goir.Value, nextMem goir.Value) {
		if len(res) == 0 {
			rw.MapValue(oldID, nextMem.ID())
			return
		}
		elems := make([]ssa.ValueID, len(res)+1)
		for i, rv := range res {
			elems[i] = rv.ID()
		}
		elems[len(res)] = nextMem.ID()
		rw.MapTuple(oldID, elems)
	}

	for _, oldBid := range rw.RPO() {
		ob := fn.Block(oldBid)
		curBlk := rw.BeginBlock(oldBid)

		for vi := range ob.NumValues() {
			v := ob.Value(vi)
			if v.Op() == goir.OpPhi {
				continue
			}
			vid := v.ID()
			key := uint32(vid)

			if elem, ok := rw.ResolveSelectN(v); ok {
				if elem != ssa.NoValue {
					rw.MapValue(vid, elem)
				}
				continue
			}

			// Handle bimorphic OpIfaceCall -> guarded type-dispatch diamond.
			if bw, ok := biSites[key]; ok {
				ifc := rw.LookupValue(v.ArgID(0))
				curMem := rw.LookupValue(v.MemoryArg())
				methodArgs := make([]ssa.ValueID, v.NumArgs()-1)
				for ai := 1; ai < v.NumArgs(); ai++ {
					methodArgs[ai-1] = rw.Lookup(v.ArgID(ai))
				}
				resTypes := callResultTypes(v)

				sym1 := bw.targets[0]
				sym2 := bw.targets[1]
				typeSym1 := pkg.InternSymbol(typeDescSym(sym1))
				typeSym2 := pkg.InternSymbol(typeDescSym(sym2))

				dynType := curBlk.AddOp(goir.OpIfaceType, uptrT, ssa.NoValue, 0, 0, 0, ifc.ID())
				want1 := curBlk.AddOp(goir.OpGlobalAddr, uptrT, ssa.NoValue, 0, typeSym1, 0)
				cmp1 := curBlk.AddOp(goir.OpCmpEQ, boolT, ssa.NoValue, 0, 0, 0, dynType.ID(), want1.ID())

				bFast1 := fb.NewBlock()
				bCheck2 := fb.NewBlock()
				bFast2 := fb.NewBlock()
				bFallback := fb.NewBlock()
				bMerge := fb.NewBlock()

				curBlk.Set(goir.If(cmp1.ID(), bFast1.BlockID(), bCheck2.BlockID()))

				// Fast path 1: direct OpCall sym1 (unboxing value receivers via *T + OpLoad)
				recv1, callMem1 := emitUnboxReceiver(bFast1, ifc, curMem, bw.recvTypes[0], bw.crossPkgs[0], false, tIdx, v)
				callArgs1 := make([]ssa.ValueID, 1+len(methodArgs))
				callArgs1[0] = recv1.ID()
				copy(callArgs1[1:], methodArgs)
				res1, mem1 := bFast1.AddCall(callMem1.ID(), pkg.InternSymbol(sym1), resTypes, callArgs1...)
				stampCallLoc(res1, mem1, v)
				bFast1.Set(goir.Plain(bMerge.BlockID()))

				// Guard 2: compare dynamic type against sym2
				want2 := bCheck2.AddOp(goir.OpGlobalAddr, uptrT, ssa.NoValue, 0, typeSym2, 0)
				cmp2 := bCheck2.AddOp(goir.OpCmpEQ, boolT, ssa.NoValue, 0, 0, 0, dynType.ID(), want2.ID())
				bCheck2.Set(goir.If(cmp2.ID(), bFast2.BlockID(), bFallback.BlockID()))

				// Fast path 2: direct OpCall sym2 (unboxing value receivers via *T + OpLoad)
				recv2, callMem2 := emitUnboxReceiver(bFast2, ifc, curMem, bw.recvTypes[1], bw.crossPkgs[1], false, tIdx, v)
				callArgs2 := make([]ssa.ValueID, 1+len(methodArgs))
				callArgs2[0] = recv2.ID()
				copy(callArgs2[1:], methodArgs)
				res2, mem2 := bFast2.AddCall(callMem2.ID(), pkg.InternSymbol(sym2), resTypes, callArgs2...)
				stampCallLoc(res2, mem2, v)
				bFast2.Set(goir.Plain(bMerge.BlockID()))

				// Fallback path: original OpIfaceCall (tagged FlagGuardedWPD when enabled)
				fbArgs := make([]ssa.ValueID, 1+len(methodArgs))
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
					rw.MapValue(vid, mergedMem.ID())
				} else {
					elems := make([]ssa.ValueID, len(resTypes)+1)
					for ri, rt := range resTypes {
						elems[ri] = bMerge.AddPhi(rt, res1[ri].ID(), res2[ri].ID(), resFB[ri].ID()).ID()
					}
					elems[len(resTypes)] = mergedMem.ID()
					rw.MapTuple(vid, elems)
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
				ifc := rw.LookupValue(v.ArgID(0))
				curMem := rw.LookupValue(v.MemoryArg())
				if !isProvenNonNilIface(v.Arg(0)) {
					itype := curBlk.AddOp(goir.OpIfaceType, uptrT, ssa.NoValue, 0, 0, 0, ifc.ID())
					nilRes, nextMem := curBlk.AddMemOp(goir.OpNilCheck, curMem.ID(), 0, 0, 0, nil, itype.ID())
					stampCallLoc(nilRes, nextMem, v)
					curMem = nextMem
				}
				recv, callMem := emitUnboxReceiver(curBlk, ifc, curMem, mw.recvType, mw.crossPkg, mw.derefRecv, tIdx, v)
				callArgs := make([]ssa.ValueID, v.NumArgs())
				callArgs[0] = recv.ID()
				for ai := 1; ai < v.NumArgs(); ai++ {
					callArgs[ai] = rw.Lookup(v.ArgID(ai))
				}
				resTypes := callResultTypes(v)
				res, nextMem := curBlk.AddCall(callMem.ID(), pkg.InternSymbol(mw.targetSym), resTypes, callArgs...)
				stampCallLoc(res, nextMem, v)
				recordCallResult(vid, res, nextMem)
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
				curMemID := rw.Lookup(v.MemoryArg())
				zeroID := ssa.NoValue
				if pruned.select0Used[key] {
					zeroVal := curBlk.AddOp(goir.OpConstZero, dta.targetTID, ssa.NoValue, 0, 0, 0)
					zeroVal.SetLoc(v.Loc())
					zeroVal.SetInlSite(v.InlSite())
					zeroID = zeroVal.ID()
				}
				constFalse := curBlk.AddConstInt(dta.boolTID, 0)
				constFalse.SetLoc(v.Loc())
				constFalse.SetInlSite(v.InlSite())
				rw.MapTuple(vid, []ssa.ValueID{zeroID, constFalse.ID(), curMemID})
				if opts.Debug > 0 && opts.DiagWriter != nil {
					fmt.Fprintf(opts.DiagWriter, "%s: folded unboxed type assert %s -> (zero, false)\n",
						fn.Sym(), goir.CanonicalTypeKey(pkg.Type(dta.targetTID)))
				}
				continue
			}

			// Handle specialized higher-order OpCall.
			if sw, ok := specTargets[key]; ok {
				curMemID := rw.Lookup(v.MemoryArg())
				remArgs := make([]ssa.ValueID, 0, v.NumArgs())
				for ai := range v.NumArgs() {
					if _, bound := sw.staticParams[ai]; bound {
						continue
					}
					remArgs = append(remArgs, rw.Lookup(v.ArgID(ai)))
				}
				resTypes := callResultTypes(v)
				res, nextMem := curBlk.AddCall(curMemID, pkg.InternSymbol(sw.specSym), resTypes, remArgs...)
				stampCallLoc(res, nextMem, v)
				recordCallResult(vid, res, nextMem)
				continue
			}

			rw.CloneValue(curBlk.BlockID(), v)
		}

		if ob.Kind() == goir.BlockIf && len(pruned.constCond) > 0 && ob.NumControls() == 1 && ob.NumSuccs() == 2 {
			if truth, known := pruned.constCond[uint32(ob.Control(0))]; known {
				chosenSlot := 1
				if truth {
					chosenSlot = 0
				}
				rw.WireFoldedEdge(oldBid, curBlk.BlockID(), chosenSlot)
				continue
			}
		}
		rw.WireTerminator(oldBid, curBlk.BlockID())
	}

	rw.Finish(pkg, func(id ssa.ValueID) bool {
		return isElidedDeadTypeAssert(fn, id, deadTypeAsserts, pruned.select0Used)
	}, "devirtualize")
	return nil
}

func isElidedDeadTypeAssert(
	fn goir.Func,
	id ssa.ValueID,
	deadTypeAsserts map[uint32]deadTypeAssertRewrite,
	select0Used map[uint32]bool,
) bool {
	oldVal := fn.Value(id)
	if !oldVal.Valid() || oldVal.Op() != goir.OpSelectN || oldVal.AuxInt() != 0 || oldVal.NumArgs() != 1 {
		return false
	}
	srcKey := uint32(oldVal.ArgID(0))
	_, dead := deadTypeAsserts[srcKey]
	return dead && !select0Used[srcKey]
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
