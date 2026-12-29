package devirtualize

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

var errSpecTypeUnmapped = errors.New("devirtualize: unmapped specialization type")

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

	mapType := func(t goir.Type) (goir.TypeID, error) {
		tid, mapped := mapTypeForSpec(tIdx, t, crossPkg)
		if !mapped {
			return 0, errSpecTypeUnmapped
		}
		return tid, nil
	}

	rw := goir.NewCFGRewriterInto(fb, callee, nil, ssa.NoBlock)
	phiOpts := goir.PhiEmitOpts{MapType: mapType}
	cloneOpts := goir.ValueCloneOpts{
		DstPkg:   pkg,
		CrossPkg: crossPkg,
		MapType:  mapType,
	}
	termOpts := goir.TermWireOpts{SkipTermLoc: true}

	emitSpecCall := func(nb goir.Block, v goir.Value, targetSym string, callArgs []ssa.ValueID) bool {
		var resTypes []goir.TypeID
		if v.Type().IsTuple() {
			nRes := v.Type().NumTupleElems() - 1
			resTypes = make([]goir.TypeID, nRes)
			for ri := range nRes {
				rt, mapped := mapTypeForSpec(tIdx, v.Type().TupleElem(ri), crossPkg)
				if !mapped {
					return false
				}
				resTypes[ri] = rt
			}
		}
		res, nextMem := nb.AddCall(rw.Lookup(v.MemoryArg()), pkg.InternSymbol(targetSym), resTypes, callArgs...)
		if len(resTypes) == 0 {
			rw.MapValue(v.ID(), nextMem.ID())
			return true
		}
		elems := make([]ssa.ValueID, len(res)+1)
		for i, rv := range res {
			elems[i] = rv.ID()
		}
		elems[len(res)] = nextMem.ID()
		rw.MapTuple(v.ID(), elems)
		return true
	}

	for _, oldBid := range rw.RPO() {
		ob := callee.Block(oldBid)
		nb := rw.BlockHandle(oldBid)

		if _, _, err := rw.EmitPhisWith(oldBid, phiOpts); err != nil {
			return "", nil, false, false
		}

		for vi := range ob.NumValues() {
			v := ob.Value(vi)
			if v.Op() == goir.OpPhi {
				continue
			}
			vid := v.ID()
			switch v.Op() {
			case goir.OpInitMem:
				rw.MapValue(vid, fb.InitMem())
				continue
			case goir.OpParam:
				origIdx := int(v.AuxInt())
				if cbSym, bound := staticParams[origIdx]; bound {
					tid, mapped := mapTypeForSpec(tIdx, v.Type(), crossPkg)
					if !mapped {
						return "", nil, false, false
					}
					rw.MapValue(vid, nb.AddOp(goir.OpFuncAddr, tid, ssa.NoValue, 0, pkg.InternSymbol(cbSym), 0).ID())
				} else {
					rw.MapValue(vid, fb.Param(paramRemap[origIdx]))
				}
				continue
			case goir.OpSelectN:
				if elem, ok := rw.ResolveSelectN(v); ok {
					rw.MapValue(vid, elem)
					continue
				}
			case goir.OpCallIndirect:
				// If invoking a bound static callback parameter, devirtualize directly to OpCall.
				if v.NumArgs() > 0 && v.Arg(0).Op() == goir.OpParam {
					if cbSym, bound := staticParams[int(v.Arg(0).AuxInt())]; bound {
						callArgs := make([]ssa.ValueID, v.NumArgs()-1)
						for ai := 1; ai < v.NumArgs(); ai++ {
							callArgs[ai-1] = rw.Lookup(v.ArgID(ai))
						}
						if !emitSpecCall(nb, v, cbSym, callArgs) {
							return "", nil, false, false
						}
						continue
					}
				}
			case goir.OpCall:
				// Rewrite self-recursive calls forwarding the same bound static params
				// to recurse into specSym (dropping bound params).
				if v.SymName() == callee.Sym() && selfCallPreservesParams(v, staticParams) {
					remArgs := make([]ssa.ValueID, 0, v.NumArgs())
					for ai := range v.NumArgs() {
						if _, bound := staticParams[ai]; bound {
							continue
						}
						remArgs = append(remArgs, rw.Lookup(v.ArgID(ai)))
					}
					if !emitSpecCall(nb, v, specSym, remArgs) {
						return "", nil, false, false
					}
					continue
				}
			}

			newID, elems, err := rw.CloneValueMapped(nb.BlockID(), v, cloneOpts)
			if err != nil {
				return "", nil, false, false
			}
			if elems != nil {
				rw.MapTuple(vid, elems)
			} else {
				rw.MapValue(vid, newID)
			}
		}

		rw.WireTerminatorWith(oldBid, nb.BlockID(), termOpts)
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
