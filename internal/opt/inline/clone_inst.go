package inline

import (
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func cloneInst(
	rw *goir.CFGRewriter,
	pkg *goir.Package,
	typeIdx *goir.TypeMapper,
	typeMemo map[goir.TypeID]goir.TypeID,
	blk ssa.BlockID,
	srcFn goir.Func,
	v goir.Value,
	crossPkg bool,
	runtimeHelper bool,
	dbg *inlineDebugCtx,
) (ssa.ValueID, []ssa.ValueID, error) {
	fb := rw.Builder()
	if runtimeHelper {
		args := make([]ssa.ValueID, v.NumArgs())
		for ai := range v.NumArgs() {
			args[ai] = rw.Lookup(v.ArgID(ai))
		}
		if id, handled, err := tryCloneErasedRuntimeInst(typeIdx, typeMemo, fb, blk, v, args, rw.Lookup, dbg); handled {
			return id, nil, err
		}
	}

	var mapType func(goir.Type) (goir.TypeID, error)
	if runtimeHelper {
		mapType = func(t goir.Type) (goir.TypeID, error) {
			return mapRuntimeType(typeIdx, t, typeMemo)
		}
	} else if crossPkg {
		mapType = func(t goir.Type) (goir.TypeID, error) {
			return typeIdx.MapType(t, true, typeMemo)
		}
	}

	return rw.CloneValueMapped(blk, v, goir.ValueCloneOpts{
		DstPkg:    pkg,
		CrossPkg:  crossPkg,
		MapType:   mapType,
		EmitCalls: true,
		OnCloned: func(oldV goir.Value, newID ssa.ValueID, tupleElems []ssa.ValueID) {
			if len(tupleElems) > 0 {
				stampDebug(fb, newID, oldV, dbg)
				for _, eid := range tupleElems {
					stampDebug(fb, eid, oldV, dbg)
				}
				return
			}
			if runtimeHelper && srcFn.IsNoSplit() {
				switch oldV.Op() {
				case goir.OpNilCheck:
					fb.Value(newID).AddFlags(goir.FlagNonNil)
				case goir.OpBoundsCheck, goir.OpSliceBoundsCheck:
					fb.Value(newID).AddFlags(goir.FlagInBounds)
				}
			}
			stampDebug(fb, newID, oldV, dbg)
		},
	})
}
