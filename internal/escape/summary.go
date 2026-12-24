package escape

import (
	"fmt"
	"math"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/ssa"
)

type valueEdit struct {
	vid       ssa.ValueID
	rewriteOp goir.Op
	newFlags  goir.ValueFlags
}

type slotProj struct {
	slot int
	vid  ssa.ValueID
}

func isAllocSite(v goir.Value) bool {
	switch v.Op() {
	case goir.OpAlloc, goir.OpHeapAlloc, goir.OpSliceMake, goir.OpMapMake,
		goir.OpMakeClosure, goir.OpMakeIface:
		return true
	case goir.OpConvert:
		return isStringToBytes(v)
	}
	return false
}

func resultDataType(v goir.Value) goir.Type {
	t := v.Type()
	if t.IsTuple() && t.NumTupleElems() >= 2 && t.TupleElem(t.NumTupleElems()-1).IsMemory() {
		return t.TupleElem(0)
	}
	return t
}

func isStringToBytes(v goir.Value) bool {
	if v.Op() != goir.OpConvert || v.NumArgs() < 1 {
		return false
	}
	if v.Arg(0).Type().Kind() != goir.TypeString {
		return false
	}
	rt := resultDataType(v)
	return rt.Valid() && rt.Kind() == goir.TypeSlice && rt.Elem().Kind() == goir.TypeUint8
}

// applyCallEscapeSummary applies an IPA EscapeSummary against a call site's
// arguments and OpSelectN return-slot projections, honoring exact per-slot
// aliasing when available and falling back conservatively when coarse.
func applyCallEscapeSummary(
	callVal goir.Value,
	es ipa.EscapeSummary,
	projs []slotProj,
	escapes, mutated []bool,
	addFlow func(src, dst ssa.ValueID),
) {
	for ai := range callVal.NumArgs() {
		arg := callVal.ArgID(ai)
		if es.ParamEscapes(ai) {
			escapes[arg] = true
		}
		if !es.ParamReadOnly(ai) {
			mutated[arg] = true
		}
		if es.ParamAliasesReturn(ai) {
			if !es.HasExactReturnSlots(ai) {
				// Coarse fallback: param may flow into ANY return slot of this call.
				for _, p := range projs {
					addFlow(arg, p.vid)
				}
			} else {
				// Exact per-return-slot precision.
				for _, p := range projs {
					if es.ParamAliasesReturnSlot(ai, p.slot) {
						addFlow(arg, p.vid)
					}
				}
			}
		}
	}
}

// assignAllocPlacement assigns final stack/dstack/heap placement, 64 KiB
// single-object and 128 KiB cumulative per-function caps, FlagNoScan,
// FlagDStack, and FlagStackMap in deterministic RPO order.
func assignAllocPlacement(
	pkg *goir.Package,
	fn goir.Func,
	allocSites []ssa.ValueID,
	escapes, mutated []bool,
	opts Options,
) []valueEdit {
	var funcStackUsed int64
	var edits []valueEdit

	for _, allocID := range allocSites {
		v := fn.Value(allocID)
		esc := escapes[allocID]
		mut := mutated[allocID]
		origOp := v.Op()
		origFlags := v.Flags()
		newOp := origOp
		newFlags := origFlags

		switch origOp {
		case goir.OpAlloc, goir.OpHeapAlloc:
			objT := allocElemType(pkg, v)
			if !objT.Valid() {
				// Unknown element type/size: conservatively keep on heap and assume pointers.
				newOp = goir.OpHeapAlloc
				newFlags &^= goir.FlagNoScan | goir.FlagDStack
				diagf(opts, "%s: %s escapes to heap (unknown element type)\n", fn.Sym(), allocID)
				break
			}
			objBytes := objT.Size()
			if !objT.HasPointers() {
				newFlags |= goir.FlagNoScan
			} else {
				newFlags &^= goir.FlagNoScan
			}

			if !esc && objBytes >= 0 && objBytes <= MaxStackObjBytes && funcStackUsed <= MaxFuncStackBytes-objBytes {
				newOp = goir.OpAlloc
				funcStackUsed += objBytes
				if objBytes >= DStackMinBytes {
					newFlags |= goir.FlagDStack
				} else {
					newFlags &^= goir.FlagDStack
				}
				diagf(opts, "%s: %s does not escape (stack %dB)\n", fn.Sym(), allocID, objBytes)
			} else {
				newOp = goir.OpHeapAlloc
				newFlags &^= goir.FlagDStack
				diagf(opts, "%s: %s escapes to heap (%dB)\n", fn.Sym(), allocID, objBytes)
			}

		case goir.OpSliceMake:
			sliceT := resultDataType(v)
			var elemT goir.Type
			if sliceT.Valid() && sliceT.Kind() == goir.TypeSlice {
				elemT = sliceT.Elem()
			} else if v.AuxType() != 0 {
				t := pkg.Type(v.AuxType())
				if t.Kind() == goir.TypeSlice {
					elemT = t.Elem()
				} else {
					elemT = t
				}
			}
			if elemT.Valid() && !elemT.HasPointers() {
				newFlags |= goir.FlagNoScan
			} else {
				newFlags &^= goir.FlagNoScan
			}

			promoted := false
			if !esc && elemT.Valid() {
				if capN, ok := sliceMakeConstCap(fn, v); ok {
					elemSize := elemT.Size()
					if capN == 0 || elemSize == 0 || capN <= MaxStackObjBytes/elemSize {
						backingBytes := capN * elemSize
						if backingBytes <= MaxStackObjBytes && funcStackUsed <= MaxFuncStackBytes-backingBytes {
							funcStackUsed += backingBytes
							newFlags |= goir.FlagDStack
							promoted = true
							diagf(opts, "%s: %s slice does not escape (stack/dstack %dB)\n", fn.Sym(), allocID, backingBytes)
						}
					}
				}
			}
			if !promoted {
				newFlags &^= goir.FlagDStack
				diagf(opts, "%s: %s slice escapes to heap\n", fn.Sym(), allocID)
			}

		case goir.OpMapMake:
			mapT := resultDataType(v)
			if (!mapT.Valid() || mapT.Kind() != goir.TypeMap) && v.AuxType() != 0 {
				mapT = pkg.Type(v.AuxType())
			}
			if mapT.Valid() && mapT.Kind() == goir.TypeMap && !mapT.Key().HasPointers() && !mapT.Elem().HasPointers() {
				newFlags |= goir.FlagNoScan
			} else {
				newFlags &^= goir.FlagNoScan
			}
			promoted := false
			if !esc && mapT.Valid() && mapT.Kind() == goir.TypeMap && isSmallMapHint(fn, v) {
				mapBytes := estimateStackMapBytes(pkg, mapT)
				if mapBytes <= MaxStackObjBytes && funcStackUsed <= MaxFuncStackBytes-mapBytes {
					funcStackUsed += mapBytes
					newFlags |= goir.FlagStackMap
					promoted = true
					diagf(opts, "%s: %s small map does not escape (stack map %dB)\n", fn.Sym(), allocID, mapBytes)
				}
			}
			if !promoted {
				newFlags &^= goir.FlagStackMap
			}

		case goir.OpMakeClosure:
			hasPtrs := false
			envBytes := pkg.WordSize()
			for ai := range v.NumArgs() {
				at := v.Arg(ai).Type()
				if at.HasPointers() {
					hasPtrs = true
				}
				if at.Size() > math.MaxInt64-envBytes {
					envBytes = math.MaxInt64
				} else {
					envBytes += at.Size()
				}
			}
			if !hasPtrs {
				newFlags |= goir.FlagNoScan
			} else {
				newFlags &^= goir.FlagNoScan
			}
			if !esc && envBytes <= MaxStackObjBytes && funcStackUsed <= MaxFuncStackBytes-envBytes {
				funcStackUsed += envBytes
				newFlags |= goir.FlagDStack
			} else {
				newFlags &^= goir.FlagDStack
			}

		case goir.OpMakeIface:
			var concT goir.Type
			if v.AuxType() != 0 {
				concT = pkg.Type(v.AuxType())
			} else if v.NumArgs() > 0 {
				concT = v.Arg(0).Type()
			}
			if concT.Valid() && !concT.HasPointers() {
				newFlags |= goir.FlagNoScan
			} else {
				newFlags &^= goir.FlagNoScan
			}
			if !esc && concT.Valid() && concT.Size() <= MaxStackObjBytes && funcStackUsed <= MaxFuncStackBytes-concT.Size() {
				funcStackUsed += concT.Size()
				newFlags |= goir.FlagDStack
			} else {
				newFlags &^= goir.FlagDStack
			}

		case goir.OpConvert:
			// string -> []byte conversion: zero-copy when both non-escaping AND read-only!
			newFlags |= goir.FlagNoScan
			if !esc && !mut {
				newFlags |= goir.FlagDStack
				diagf(opts, "%s: %s string-to-bytes does not escape (zero-copy read-only)\n", fn.Sym(), allocID)
			} else {
				newFlags &^= goir.FlagDStack
				diagf(opts, "%s: %s string-to-bytes requires heap copy (esc=%v mut=%v)\n", fn.Sym(), allocID, esc, mut)
			}
		}

		if newOp != origOp || newFlags != origFlags {
			edits = append(edits, valueEdit{
				vid:       allocID,
				rewriteOp: newOp,
				newFlags:  newFlags,
			})
		}
	}

	return edits
}

func allocElemType(pkg *goir.Package, v goir.Value) goir.Type {
	if v.AuxType() != 0 {
		return pkg.Type(v.AuxType())
	}
	rt := resultDataType(v)
	if rt.Valid() && rt.Kind() == goir.TypePointer {
		return rt.Elem()
	}
	return goir.Type{}
}

// sliceMakeConstCap extracts the constant backing-array capacity from an
// OpSliceMake instruction under both supported GoIR operand layouts:
//   - 1-arg allocating form: OpSliceMake(len)          -> cap = Arg(0)
//   - 2-arg allocating form: OpSliceMake(len, cap)     -> cap = Arg(1)
//     (or 2-arg header form OpSliceMake(ptr, len)      -> cap = Arg(1))
//   - 3-arg cmd/compile form: OpSliceMake(ptr, len, cap) -> cap = Arg(2)
func sliceMakeConstCap(fn goir.Func, v goir.Value) (int64, bool) {
	var lenArg, capArg goir.Value
	switch v.NumArgs() {
	case 1:
		capArg = v.Arg(0)
	case 2:
		if k := v.Arg(0).Type().Kind(); k != goir.TypePointer && k != goir.TypeUnsafePtr {
			lenArg = v.Arg(0)
		}
		capArg = v.Arg(1)
	case 3:
		lenArg = v.Arg(1)
		capArg = v.Arg(2)
	default:
		return 0, false
	}
	if capArg.Op() != goir.OpConstInt || capArg.AuxInt() < 0 {
		return 0, false
	}
	capN := capArg.AuxInt()
	if lenArg.Valid() && lenArg.Op() == goir.OpConstInt && lenArg.AuxInt() > capN {
		return 0, false
	}
	return capN, true
}

func isSmallMapHint(fn goir.Func, v goir.Value) bool {
	if v.NumArgs() == 0 {
		return true
	}
	hint := v.Arg(0)
	return hint.Op() == goir.OpConstInt && hint.AuxInt() >= 0 && hint.AuxInt() <= MaxStackMapHint
}

func estimateStackMapBytes(pkg *goir.Package, mapT goir.Type) int64 {
	ks := mapT.Key().Size()
	es := mapT.Elem().Size()
	if ks > MaxStackObjBytes/MaxStackMapHint || es > MaxStackObjBytes/MaxStackMapHint {
		return MaxStackObjBytes + 1
	}
	entryBytes := MaxStackMapHint * (ks + es)
	headerBytes := 16 + 4*pkg.WordSize()
	total := entryBytes + headerBytes
	if total < 64 {
		total = 64
	}
	return total
}

func diagf(opts Options, format string, args ...any) {
	if opts.Debug > 0 && opts.DiagWriter != nil {
		fmt.Fprintf(opts.DiagWriter, format, args...)
	}
}
