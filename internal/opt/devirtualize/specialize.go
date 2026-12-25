package devirtualize

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/internal/goir"
)

// ensureSpecializedClone builds (or reuses) a caller-local non-suspending
// specialized variant of callee inside pkg with staticParams bound directly to
// their static function symbols. Never mutates callee's owning package.
func ensureSpecializedClone(
	pkg *goir.Package,
	callee goir.Func,
	staticParams map[int]string,
	crossPkg bool,
	tIdx *goir.TypeMapper,
) (specSym string, paramRemap map[int]int, created bool, ok bool) {
	specSym = specializedSymName(pkg.PkgPath(), callee.Sym(), staticParams)
	origSig := callee.Sig()
	paramRemap = make(map[int]int, origSig.NumParams())
	var newParamTypes []goir.TypeID
	for pi := range origSig.NumParams() {
		if _, bound := staticParams[pi]; bound {
			continue
		}
		tid, mapped := mapTypeForSpec(tIdx, origSig.Param(pi), crossPkg)
		if !mapped {
			return "", nil, false, false
		}
		paramRemap[pi] = len(newParamTypes)
		newParamTypes = append(newParamTypes, tid)
	}
	if origSig.IsVariadic() {
		lastIdx := origSig.NumParams() - 1
		if _, boundLast := staticParams[lastIdx]; boundLast {
			return "", nil, false, false
		}
		if !origSig.IsNativeFunc() &&
			(len(newParamTypes) == 0 || pkg.Type(newParamTypes[len(newParamTypes)-1]).Kind() != goir.TypeSlice) {
			return "", nil, false, false
		}
	}
	if existing := pkg.Func(specSym); existing.Valid() {
		return specSym, paramRemap, false, true
	}

	var newResultTypes []goir.TypeID
	for ri := range origSig.NumResults() {
		tid, mapped := mapTypeForSpec(tIdx, origSig.Result(ri), crossPkg)
		if !mapped {
			return "", nil, false, false
		}
		newResultTypes = append(newResultTypes, tid)
	}
	specSig := pkg.AddFuncType(newParamTypes, newResultTypes, origSig.CallConv(), origSig.IsVariadic())

	fb := pkg.NewFuncBuilder(specSym, specSig)
	fb.SetPolicy(callee.Policy() &^ goir.PolicyExported)
	fb.SetTargetFeatures(callee.TargetFeatures())

	rpo := callee.DomTree().RPO()
	nOldBlocks := callee.NumBlocks()
	oldToNew := make([]goir.Block, nOldBlocks)
	for _, oldBid := range rpo {
		oldToNew[int(oldBid)] = fb.NewBlock()
	}

	noMem := fb.Value(fb.InitMem()).MemoryArg()
	valMap := make(map[uint32]goir.Value, callee.NumValues())
	tupleMap := make(map[uint32][]goir.Value)

	type wiredEdge struct{ oldPredIdx int }
	wiredPreds := make([][]wiredEdge, nOldBlocks)
	emittedPhis := make([][]goir.Value, nOldBlocks)
	oldPhis := make([][]goir.Value, nOldBlocks)

	findOldPredIdx := func(oldSrcBi, oldSuccSlot, oldTgtBi int) int {
		tb := callee.BlockAt(oldTgtBi)
		for pi := range tb.NumPreds() {
			pe := tb.PredEdge(pi)
			if int(pe.Block()) == oldSrcBi && pe.Index() == oldSuccSlot {
				return pi
			}
		}
		return -1
	}

	for _, oldBid := range rpo {
		oldBi := int(oldBid)
		ob := callee.BlockAt(oldBi)
		nb := oldToNew[oldBi]

		for vi := range ob.NumValues() {
			v := ob.Value(vi)
			if v.Op() != goir.OpPhi {
				break
			}
			tid, mapped := mapTypeForSpec(tIdx, v.Type(), crossPkg)
			if !mapped {
				return "", nil, false, false
			}
			preds := wiredPreds[oldBi]
			phiArgs := makeSlice(noMem, len(preds))
			for k, wp := range preds {
				phiArgs[k] = valMap[uint32(v.ArgID(wp.oldPredIdx))].ID()
			}
			newPhi := nb.AddPhi(tid, phiArgs...)
			newPhi.SetFlags(v.Flags())
			valMap[uint32(v.ID())] = newPhi
			emittedPhis[oldBi] = append(emittedPhis[oldBi], newPhi)
			oldPhis[oldBi] = append(oldPhis[oldBi], v)
		}

		for vi := range ob.NumValues() {
			v := ob.Value(vi)
			if v.Op() == goir.OpPhi {
				continue
			}
			vkey := uint32(v.ID())
			switch v.Op() {
			case goir.OpInitMem:
				valMap[vkey] = fb.Value(fb.InitMem())
			case goir.OpParam:
				origIdx := int(v.AuxInt())
				if cbSym, bound := staticParams[origIdx]; bound {
					tid, mapped := mapTypeForSpec(tIdx, v.Type(), crossPkg)
					if !mapped {
						return "", nil, false, false
					}
					valMap[vkey] = nb.AddOp(goir.OpFuncAddr, tid, noMem, 0, pkg.InternSymbol(cbSym), 0)
				} else {
					valMap[vkey] = fb.Value(fb.Param(paramRemap[origIdx]))
				}
			case goir.OpSelectN:
				if elems, ok := tupleMap[uint32(v.ArgID(0))]; ok {
					valMap[vkey] = elems[int(v.AuxInt())]
					continue
				}
				tid, mapped := mapTypeForSpec(tIdx, v.Type(), crossPkg)
				if !mapped {
					return "", nil, false, false
				}
				nv := nb.AddOp(goir.OpSelectN, tid, noMem, v.AuxInt(), 0, 0, valMap[uint32(v.ArgID(0))].ID())
				nv.SetFlags(v.Flags())
				valMap[vkey] = nv
			case goir.OpCallIndirect:
				// If invoking a bound static callback parameter, devirtualize directly to OpCall!
				if v.NumArgs() > 0 && v.Arg(0).Op() == goir.OpParam {
					if cbSym, bound := staticParams[int(v.Arg(0).AuxInt())]; bound {
						curMem := valMap[uint32(v.MemoryArg())]
						callArgs := makeSlice(noMem, v.NumArgs()-1)
						for ai := 1; ai < v.NumArgs(); ai++ {
							callArgs[ai-1] = valMap[uint32(v.ArgID(ai))].ID()
						}
						var resTypes []goir.TypeID
						if v.Type().IsTuple() {
							nRes := v.Type().NumTupleElems() - 1
							resTypes = make([]goir.TypeID, nRes)
							for ri := range nRes {
								rt, mapped := mapTypeForSpec(tIdx, v.Type().TupleElem(ri), crossPkg)
								if !mapped {
									return "", nil, false, false
								}
								resTypes[ri] = rt
							}
						}
						res, nextMem := nb.AddCall(curMem.ID(), pkg.InternSymbol(cbSym), resTypes, callArgs...)
						if len(resTypes) == 0 {
							valMap[vkey] = nextMem
						} else {
							tupleMap[vkey] = append(res, nextMem)
						}
						continue
					}
				}
				nv, elems, cloned := cloneValueGeneral(pkg, fb, nb, v, valMap, crossPkg, tIdx)
				if !cloned {
					return "", nil, false, false
				}
				if elems != nil {
					tupleMap[vkey] = elems
				} else {
					valMap[vkey] = nv
				}
			case goir.OpCall:
				// Rewrite self-recursive calls forwarding the same bound static params
				// to recurse into specSym (dropping bound params).
				if v.SymName() == callee.Sym() && selfCallPreservesParams(v, staticParams) {
					curMem := valMap[uint32(v.MemoryArg())]
					remArgs := makeSlice(noMem, 0)
					for ai := range v.NumArgs() {
						if _, bound := staticParams[ai]; bound {
							continue
						}
						remArgs = append(remArgs, valMap[uint32(v.ArgID(ai))].ID())
					}
					var resTypes []goir.TypeID
					if v.Type().IsTuple() {
						nRes := v.Type().NumTupleElems() - 1
						resTypes = make([]goir.TypeID, nRes)
						for ri := range nRes {
							rt, mapped := mapTypeForSpec(tIdx, v.Type().TupleElem(ri), crossPkg)
							if !mapped {
								return "", nil, false, false
							}
							resTypes[ri] = rt
						}
					}
					res, nextMem := nb.AddCall(curMem.ID(), pkg.InternSymbol(specSym), resTypes, remArgs...)
					if len(resTypes) == 0 {
						valMap[vkey] = nextMem
					} else {
						tupleMap[vkey] = append(res, nextMem)
					}
					continue
				}
				nv, elems, cloned := cloneValueGeneral(pkg, fb, nb, v, valMap, crossPkg, tIdx)
				if !cloned {
					return "", nil, false, false
				}
				if elems != nil {
					tupleMap[vkey] = elems
				} else {
					valMap[vkey] = nv
				}
			default:
				nv, elems, cloned := cloneValueGeneral(pkg, fb, nb, v, valMap, crossPkg, tIdx)
				if !cloned {
					return "", nil, false, false
				}
				if elems != nil {
					tupleMap[vkey] = elems
				} else {
					valMap[vkey] = nv
				}
			}
		}

		// Wire block terminator.
		nSuccs := ob.NumSuccs()
		targets := makeSlice(nb.BlockID(), nSuccs)
		for si := range nSuccs {
			targets[si] = oldToNew[int(ob.Succ(si))].BlockID()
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
					incomings = append(incomings, goir.PhiIncoming{
						Phi:   newPhi.ID(),
						Value: valMap[uint32(oldPhi.ArgID(oldPredIdx))].ID(),
					})
				}
				spec = spec.WithEdgePhis(si, incomings...)
			}
		}
		nb.Set(spec)
	}

	pkg.AddFunc(fb)
	return specSym, paramRemap, true, true
}

func specializedSymName(callerPkgPath, calleeSym string, staticParams map[int]string) string {
	keys := make([]int, 0, len(staticParams))
	for k := range staticParams {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, cmp.Compare)
	var sb strings.Builder
	sb.WriteString(callerPkgPath)
	sb.WriteString(".$spec.")
	sb.WriteString(calleeSym)
	for _, k := range keys {
		fmt.Fprintf(&sb, "$p%d=%s", k, staticParams[k])
	}
	return sb.String()
}

func cloneValueGeneral(
	pkg *goir.Package,
	fb *goir.FuncBuilder,
	blk goir.Block,
	v goir.Value,
	valMap map[uint32]goir.Value,
	crossPkg bool,
	tIdx *goir.TypeMapper,
) (goir.Value, []goir.Value, bool) {
	switch v.Op() {
	case goir.OpConstInt:
		tid, ok := mapTypeForSpec(tIdx, v.Type(), crossPkg)
		if !ok {
			return goir.Value{}, nil, false
		}
		nv := blk.AddConstInt(tid, v.AuxInt())
		nv.SetFlags(v.Flags())
		return nv, nil, true
	case goir.OpConstNil:
		tid, ok := mapTypeForSpec(tIdx, v.Type(), crossPkg)
		if !ok {
			return goir.Value{}, nil, false
		}
		nv := blk.AddConstNil(tid)
		nv.SetFlags(v.Flags())
		return nv, nil, true
	case goir.OpConstString:
		tid, ok := mapTypeForSpec(tIdx, v.Type(), crossPkg)
		if !ok {
			return goir.Value{}, nil, false
		}
		nv := blk.AddConstString(tid, v.SymName())
		nv.SetFlags(v.Flags())
		return nv, nil, true
	case goir.OpUndef:
		tid, ok := mapTypeForSpec(tIdx, v.Type(), crossPkg)
		if !ok {
			return goir.Value{}, nil, false
		}
		nv := blk.AddUndef(tid)
		nv.SetFlags(v.Flags())
		return nv, nil, true
	}

	args := makeSlice(v.ID(), v.NumArgs())
	for ai := range v.NumArgs() {
		args[ai] = valMap[uint32(v.ArgID(ai))].ID()
	}
	auxSym := goir.SymID(0)
	if v.Op().UsesAuxSym() {
		if crossPkg {
			auxSym = pkg.InternSymbol(v.SymName())
		} else {
			auxSym = v.AuxSym()
		}
	}
	auxType := goir.TypeID(0)
	if v.Op().UsesAuxType() && v.AuxType() != 0 {
		if crossPkg {
			t, ok := v.AuxTypeHandle()
			if !ok {
				return goir.Value{}, nil, false
			}
			tid, ok := mapTypeForSpec(tIdx, t, true)
			if !ok {
				return goir.Value{}, nil, false
			}
			auxType = tid
		} else {
			auxType = v.AuxType()
		}
	}

	// Memory-returning tuple op -> emit via AddMemOp so tuple TypeID is interned in pkg.
	if v.Type().IsTuple() && v.Type().NumTupleElems() >= 2 && v.Type().TupleElem(v.Type().NumTupleElems()-1).IsMemory() {
		nRes := v.Type().NumTupleElems() - 1
		resTypes := make([]goir.TypeID, nRes)
		for ri := range nRes {
			rt, ok := mapTypeForSpec(tIdx, v.Type().TupleElem(ri), crossPkg)
			if !ok {
				return goir.Value{}, nil, false
			}
			resTypes[ri] = rt
		}
		curMem := valMap[uint32(v.MemoryArg())]
		res, nextMem := blk.AddMemOp(v.Op(), curMem.ID(), v.AuxInt(), auxSym, auxType, resTypes, args...)
		res[0].Arg(0).SetFlags(v.Flags())
		return goir.Value{}, append(res, nextMem), true
	}

	tid, ok := mapTypeForSpec(tIdx, v.Type(), crossPkg)
	if !ok {
		return goir.Value{}, nil, false
	}
	memArg := fb.Value(fb.InitMem()).MemoryArg()
	if !v.IsPure() {
		memArg = valMap[uint32(v.MemoryArg())].ID()
	}
	nv := blk.AddOp(v.Op(), tid, memArg, v.AuxInt(), auxSym, auxType, args...)
	nv.SetFlags(v.Flags())
	return nv, nil, true
}
