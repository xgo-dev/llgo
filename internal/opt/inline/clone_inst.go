package inline

import (
	"fmt"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func cloneInst(
	pkg *goir.Package,
	typeIdx *goir.TypeMapper,
	typeMemo map[goir.TypeID]goir.TypeID,
	fb *goir.FuncBuilder,
	blk ssa.BlockID,
	srcFn goir.Func,
	v goir.Value,
	valMap map[ssa.ValueID]ssa.ValueID,
	crossPkg bool,
	runtimeHelper bool,
	dbg *inlineDebugCtx,
) (ssa.ValueID, []ssa.ValueID, error) {
	mapType := func(t goir.Type) (goir.TypeID, error) {
		if runtimeHelper {
			return mapRuntimeType(typeIdx, t, typeMemo)
		}
		return typeIdx.MapType(t, crossPkg, typeMemo)
	}
	switch v.Op() {
	case goir.OpInitMem:
		return fb.InitMem(), nil, nil
	case goir.OpParam:
		return fb.Param(int(v.AuxInt())), nil, nil
	case goir.OpConstInt:
		tid, err := mapType(v.Type())
		if err != nil {
			return ssa.NoValue, nil, err
		}
		id := fb.AddConstInt(blk, tid, v.AuxInt())
		fb.Value(id).SetFlags(v.Flags())
		return id, nil, nil
	case goir.OpConstNil:
		tid, err := mapType(v.Type())
		if err != nil {
			return ssa.NoValue, nil, err
		}
		id := fb.AddConstNil(blk, tid)
		fb.Value(id).SetFlags(v.Flags())
		return id, nil, nil
	case goir.OpConstString:
		tid, err := mapType(v.Type())
		if err != nil {
			return ssa.NoValue, nil, err
		}
		id := fb.AddConstString(blk, tid, v.SymName())
		fb.Value(id).SetFlags(v.Flags())
		return id, nil, nil
	case goir.OpUndef:
		tid, err := mapType(v.Type())
		if err != nil {
			return ssa.NoValue, nil, err
		}
		id := fb.AddUndef(blk, tid)
		fb.Value(id).SetFlags(v.Flags())
		return id, nil, nil
	}

	args := make([]ssa.ValueID, v.NumArgs())
	for ai := range v.NumArgs() {
		args[ai] = valMap[v.ArgID(ai)]
	}
	if runtimeHelper {
		if id, handled, err := tryCloneErasedRuntimeInst(typeIdx, typeMemo, fb, blk, v, args, valMap, dbg); handled {
			return id, nil, err
		}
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
				return ssa.NoValue, nil, fmt.Errorf("inline: cannot resolve auxType %d for %s", v.AuxType(), v.Op())
			}
			tid, err := mapType(t)
			if err != nil {
				return ssa.NoValue, nil, err
			}
			auxType = tid
		} else {
			auxType = v.AuxType()
		}
	}

	if v.Op() == goir.OpCall {
		var resTypes []goir.TypeID
		if v.Type().IsTuple() {
			nRes := v.Type().NumTupleElems() - 1
			resTypes = make([]goir.TypeID, nRes)
			for ri := range nRes {
				tid, err := mapType(v.Type().TupleElem(ri))
				if err != nil {
					return ssa.NoValue, nil, err
				}
				resTypes[ri] = tid
			}
		}
		res, nextMem := fb.AddCall(blk, valMap[v.MemoryArg()], auxSym, resTypes, args...)
		if len(resTypes) == 0 {
			fb.Value(nextMem).SetFlags(v.Flags())
			stampDebug(fb, nextMem, v, dbg)
			return nextMem, nil, nil
		}
		callOp := fb.Value(res[0]).Arg(0)
		callOp.SetFlags(v.Flags())
		stampDebug(fb, callOp.ID(), v, dbg)
		elems := append(res, nextMem)
		for _, eid := range elems {
			stampDebug(fb, eid, v, dbg)
		}
		return ssa.NoValue, elems, nil
	}

	if goir.IsTupleWithTrailingMem(v.Type()) {
		nRes := v.Type().NumTupleElems() - 1
		resTypes := make([]goir.TypeID, nRes)
		for ri := range nRes {
			tid, err := mapType(v.Type().TupleElem(ri))
			if err != nil {
				return ssa.NoValue, nil, err
			}
			resTypes[ri] = tid
		}
		res, nextMem := fb.Block(blk).AddMemOp(v.Op(), valMap[v.MemoryArg()], v.AuxInt(), auxSym, auxType, resTypes, args...)
		tupleOp := res[0].Arg(0)
		tupleOp.SetFlags(v.Flags())
		stampDebug(fb, tupleOp.ID(), v, dbg)
		elems := make([]ssa.ValueID, len(res)+1)
		for i, rv := range res {
			elems[i] = rv.ID()
			stampDebug(fb, rv.ID(), v, dbg)
		}
		elems[len(res)] = nextMem.ID()
		stampDebug(fb, nextMem.ID(), v, dbg)
		return ssa.NoValue, elems, nil
	}

	tid, err := mapType(v.Type())
	if err != nil {
		return ssa.NoValue, nil, err
	}
	memArg := ssa.NoValue
	if !v.IsPure() {
		memArg = valMap[v.MemoryArg()]
	}
	nv := fb.Block(blk).AddOp(v.Op(), tid, memArg, v.AuxInt(), auxSym, auxType, args...)
	flags := v.Flags()
	if runtimeHelper && srcFn.IsNoSplit() {
		switch v.Op() {
		case goir.OpNilCheck:
			flags |= goir.FlagNonNil
		case goir.OpBoundsCheck, goir.OpSliceBoundsCheck:
			flags |= goir.FlagInBounds
		}
	}
	nv.SetFlags(flags)
	stampDebug(fb, nv.ID(), v, dbg)
	return nv.ID(), nil, nil
}
