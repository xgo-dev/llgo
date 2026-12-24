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
		return isStringToBytes(v) || isBytesToString(v)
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

func isBytesToString(v goir.Value) bool {
	if v.Op() != goir.OpConvert || v.NumArgs() < 1 {
		return false
	}
	st := v.Arg(0).Type()
	if st.Kind() != goir.TypeSlice || st.Elem().Kind() != goir.TypeUint8 {
		return false
	}
	rt := resultDataType(v)
	return rt.Valid() && rt.Kind() == goir.TypeString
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
	facts *ipa.ProgramFacts,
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
			newFlags |= goir.FlagNoScan
			if isStringToBytes(v) {
				// string -> []byte conversion: zero-copy when both non-escaping AND read-only.
				if !esc && !mut {
					newFlags |= goir.FlagDStack
					diagf(opts, "%s: %s string-to-bytes does not escape (zero-copy read-only)\n", fn.Sym(), allocID)
				} else {
					newFlags &^= goir.FlagDStack
					diagf(opts, "%s: %s string-to-bytes requires heap copy (esc=%v mut=%v)\n", fn.Sym(), allocID, esc, mut)
				}
			} else if isBytesToString(v) {
				// []byte -> string conversion: zero-copy when non-escaping AND source slice
				// cannot be mutated before all uses of the temporary string complete.
				if !esc && canZeroCopyBytesToString(pkg, fn, facts, opts.SpecFacts, allocID, mutated) {
					newFlags |= goir.FlagDStack
					diagf(opts, "%s: %s bytes-to-string does not escape (zero-copy tmp)\n", fn.Sym(), allocID)
				} else {
					newFlags &^= goir.FlagDStack
				}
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

// canZeroCopyBytesToString reports whether a non-escaping []byte -> string
// OpConvert at convID can safely alias the source slice backing bytes without
// copying. Safe iff every use of the resulting string occurs within the same
// basic block after convID with no intervening memory-modifying op, and any
// call user has a known read-only escape summary on all arguments (or the
// source slice is never mutated anywhere in fn).
func canZeroCopyBytesToString(
	pkg *goir.Package,
	fn goir.Func,
	facts *ipa.ProgramFacts,
	specFacts map[string]ipa.FuncFacts,
	convID ssa.ValueID,
	mutated []bool,
) bool {
	cv := fn.Value(convID)
	if cv.NumArgs() < 1 {
		return false
	}
	srcSlice := cv.ArgID(0)
	convBlk := cv.BlockID()
	blk := fn.Block(convBlk)

	// Find the string value ID (either convID directly or its OpSelectN(0) if tuple)
	// and its position inside convBlk.
	strID := convID
	convPos := -1
	for vi := range blk.NumValues() {
		vid := blk.ValueID(vi)
		if vid == convID {
			convPos = vi
			if cv.Type().IsTuple() {
				for j := vi + 1; j < blk.NumValues(); j++ {
					sv := fn.Value(blk.ValueID(j))
					if sv.Op() == goir.OpSelectN && sv.ArgID(0) == convID && !sv.IsMemory() {
						strID = sv.ID()
						break
					}
				}
			}
			break
		}
	}
	if convPos < 0 {
		return false
	}

	// Scan all reachable blocks to ensure strID has NO use outside convBlk and
	// collect the furthest use position inside convBlk.
	lastUsePos := -1
	for bi := range fn.NumBlocks() {
		b := fn.BlockAt(bi)
		for ci := range b.NumControls() {
			if b.Control(ci) == strID {
				return false
			}
		}
		for vi := range b.NumValues() {
			v := b.Value(vi)
			usesStr := false
			for ai := range v.NumArgs() {
				if v.ArgID(ai) == strID {
					usesStr = true
					break
				}
			}
			if !usesStr {
				continue
			}
			if ssa.BlockID(bi) != convBlk || vi <= convPos {
				return false
			}
			switch v.Op() {
			case goir.OpCmpEQ, goir.OpCmpNE, goir.OpCmpLT, goir.OpCmpLE, goir.OpCmpGT, goir.OpCmpGE,
				goir.OpMapLookup, goir.OpStringLen, goir.OpStringIndex:
				// Pure read-only string consumers.
			case goir.OpCall:
				// Safe if callee is known to neither escape nor mutate any arg
				// (e.g. strconv.ParseFloat(string(b), 64)), preventing mutation of srcSlice.
				es := lookupFuncFacts(pkg, facts, specFacts, v.SymName()).Escape()
				if !es.Known() {
					return false
				}
				for ai := range v.NumArgs() {
					if v.ArgID(ai) == strID && es.ParamEscapes(ai) {
						return false
					}
					if !es.ParamReadOnly(ai) {
						return false
					}
				}
			default:
				return false
			}
			if vi > lastUsePos {
				lastUsePos = vi
			}
		}
	}
	if lastUsePos < 0 {
		return false
	}
	if !mutated[srcSlice] {
		return true
	}
	// Ensure no instruction strictly between convPos and lastUsePos can mutate memory.
	for vi := convPos + 1; vi < lastUsePos; vi++ {
		iv := blk.Value(vi)
		if iv.ID() == strID {
			continue
		}
		switch iv.Op() {
		case goir.OpStore, goir.OpMemCopy, goir.OpMemZero, goir.OpSliceCopy, goir.OpSliceAppend,
			goir.OpMapAssign, goir.OpMapDelete, goir.OpMapClear,
			goir.OpChanSend, goir.OpChanRecv, goir.OpChanSelect, goir.OpChanClose,
			goir.OpAtomic, goir.OpGoSpawn, goir.OpDeferPush, goir.OpDeferRun,
			goir.OpCall, goir.OpCallIndirect, goir.OpIfaceCall, goir.OpForeignCall, goir.OpPyCall,
			goir.OpIntrinsic, goir.OpLLVMIntrinsic:
			return false
		}
	}
	return true
}
