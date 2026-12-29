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
		goir.OpMakeIface:
		return true
	case goir.OpMakeClosure:
		return !goir.IsZeroAllocClosure(v)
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

func applyStaticDeferPushEscape(
	pkg *goir.Package,
	fn goir.Func,
	v goir.Value,
	facts *ipa.ProgramFacts,
	specFacts map[string]ipa.FuncFacts,
	escapes, mutated []bool,
	contentEscArgs *[]ssa.ValueID,
) bool {
	sym := v.SymName()
	argOffset := 0
	if sym == "" {
		if v.NumArgs() < 1 {
			return false
		}
		cSym, _, ok := resolveStaticFuncVal(fn, v.ArgID(0))
		if !ok {
			return false
		}
		sym = cSym
		argOffset = 1
	} else if v.NumArgs() >= 1 && v.Arg(0).Type().Kind() == goir.TypeFunc {
		if callee := pkg.Func(sym); callee.Valid() && callee.Sig().NumParams() == v.NumArgs()-1 {
			argOffset = 1
		}
	}
	callee := pkg.Func(sym)
	if callee.Valid() {
		if callee.HasUintptrEscapes() {
			return false
		}
		if callee.Sig().NumParams() != v.NumArgs()-argOffset {
			return false
		}
	}
	es := lookupFuncFacts(pkg, facts, specFacts, sym).Escape()
	if !es.Known() {
		return false
	}
	if argOffset == 1 {
		mutated[v.ArgID(0)] = true
	}
	for ai := argOffset; ai < v.NumArgs(); ai++ {
		paramIdx := ai - argOffset
		arg := v.ArgID(ai)
		if es.ParamEscapes(paramIdx) {
			escapes[arg] = true
		} else if es.ParamContentEscapes(paramIdx) && contentEscArgs != nil {
			*contentEscArgs = append(*contentEscArgs, arg)
		}
		if !es.ParamReadOnly(paramIdx) {
			mutated[arg] = true
		}
	}
	return true
}

// applyCallEscapeSummary applies an IPA EscapeSummary against a call site's
// arguments and OpSelectN return-slot projections, honoring exact per-slot
// aliasing when available and falling back conservatively when coarse.
func applyCallEscapeSummary(
	callVal goir.Value,
	es ipa.EscapeSummary,
	projs []slotProj,
	escapes, mutated []bool,
	contentEscArgs *[]ssa.ValueID,
	addFlow func(src, dst ssa.ValueID),
) {
	applyShiftedCallEscapeSummary(callVal, 0, es, projs, escapes, mutated, contentEscArgs, addFlow)
}

func applyShiftedCallEscapeSummary(
	callVal goir.Value,
	argOffset int,
	es ipa.EscapeSummary,
	projs []slotProj,
	escapes, mutated []bool,
	contentEscArgs *[]ssa.ValueID,
	addFlow func(src, dst ssa.ValueID),
) {
	for ai := argOffset; ai < callVal.NumArgs(); ai++ {
		paramIdx := ai - argOffset
		arg := callVal.ArgID(ai)
		if es.ParamEscapes(paramIdx) {
			escapes[arg] = true
		} else if es.ParamContentEscapes(paramIdx) && contentEscArgs != nil {
			*contentEscArgs = append(*contentEscArgs, arg)
		}
		if !es.ParamReadOnly(paramIdx) {
			mutated[arg] = true
		}
		if es.ParamAliasesReturn(paramIdx) {
			if !es.HasExactReturnSlots(paramIdx) {
				// Coarse fallback: param may flow into ANY return slot of this call.
				for _, p := range projs {
					addFlow(arg, p.vid)
				}
			} else {
				// Exact per-return-slot precision.
				for _, p := range projs {
					if es.ParamAliasesReturnSlot(paramIdx, p.slot) {
						addFlow(arg, p.vid)
					}
				}
			}
		}
	}
}

// assignAllocPlacement assigns final stack/dstack/heap placement, 64 KiB
// single-object and 128 KiB cumulative per-function caps, FlagNoScan,
// FlagDStack, FlagStackBuf, and FlagStackMap in deterministic RPO order.
func assignAllocPlacement(
	pkg *goir.Package,
	fn goir.Func,
	dt *ssa.DomTree,
	facts *ipa.ProgramFacts,
	allocSites []ssa.ValueID,
	escapes, crossSusp, mutated, noStackBuf []bool,
	opts Options,
) []valueEdit {
	var funcStackUsed int64
	var edits []valueEdit

	for _, allocID := range allocSites {
		v := fn.Value(allocID)
		esc := escapes[allocID]
		cs := crossSusp != nil && crossSusp[allocID]
		mut := mutated[allocID]
		origOp := v.Op()
		origFlags := v.Flags()
		newOp := origOp
		newFlags := origFlags &^ goir.FlagCrossSuspend

		switch origOp {
		case goir.OpAlloc, goir.OpHeapAlloc:
			objT := allocElemType(pkg, v)
			if !objT.Valid() {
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

			if !esc && !cs && objBytes >= 0 && objBytes <= MaxStackObjBytes && funcStackUsed <= MaxFuncStackBytes-objBytes {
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
				if !esc && cs && objBytes > 0 && objBytes <= MaxCrossSuspendDStackBytes && objT.Align() <= 16 {
					newFlags |= goir.FlagCrossSuspend
					diagf(opts, "%s: %s cross-suspend non-escaping (dstack %dB)\n", fn.Sym(), allocID, objBytes)
				} else {
					diagf(opts, "%s: %s escapes to heap (%dB)\n", fn.Sym(), allocID, objBytes)
				}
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
			if !esc && !cs && elemT.Valid() {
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
				if !esc && cs && canCrossSuspendDStackSlice(fn, v, elemT) {
					newFlags |= goir.FlagCrossSuspend
					diagf(opts, "%s: %s slice cross-suspend non-escaping (dstack)\n", fn.Sym(), allocID)
				} else {
					diagf(opts, "%s: %s slice escapes to heap\n", fn.Sym(), allocID)
				}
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
			if !esc && !cs && mapT.Valid() && mapT.Kind() == goir.TypeMap && isSmallMapHint(fn, v) {
				mapBytes := estimateStackMapBytes(pkg, mapT)
				if mapBytes <= MaxStackMapBytes && funcStackUsed <= MaxFuncStackBytes-mapBytes {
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
			if !esc && !cs && envBytes <= MaxStackObjBytes && funcStackUsed <= MaxFuncStackBytes-envBytes {
				funcStackUsed += envBytes
				newFlags |= goir.FlagDStack
			} else {
				newFlags &^= goir.FlagDStack
				if !esc && cs && envBytes > 0 && envBytes <= MaxCrossSuspendDStackBytes {
					newFlags |= goir.FlagCrossSuspend
				}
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
			if concT.Valid() && concT.Kind() != goir.TypeInterface && concT.Size() == 0 {
				newFlags &^= goir.FlagDStack
			} else if !esc && !cs && concT.Valid() && concT.Size() <= MaxStackObjBytes && funcStackUsed <= MaxFuncStackBytes-concT.Size() {
				funcStackUsed += concT.Size()
				newFlags |= goir.FlagDStack
			} else {
				newFlags &^= goir.FlagDStack
				if !esc && cs && concT.Valid() && concT.Kind() != goir.TypeInterface &&
					concT.Size() > 0 && concT.Size() <= MaxCrossSuspendDStackBytes && concT.Align() <= 16 &&
					!goir.IsStaticBoxedConcreteMakeIface(v) {
					newFlags |= goir.FlagCrossSuspend
				}
			}

		case goir.OpConvert:
			newFlags |= goir.FlagNoScan
			newFlags &^= goir.FlagDStack | goir.FlagStackBuf
			canStackBuf := !esc && (noStackBuf == nil || !noStackBuf[allocID])
			canCrossSuspBuf := !esc && noStackBuf != nil && noStackBuf[allocID] && canCrossSuspendDStackConvert(v)
			if isStringToBytes(v) {
				if !esc && !mut {
					newFlags |= goir.FlagDStack
					diagf(opts, "%s: %s string-to-bytes does not escape (zero-copy read-only)\n", fn.Sym(), allocID)
				} else if canStackBuf {
					bufBytes := goir.StackTmpBufBytes
					if src := v.Arg(0); src.Op() == goir.OpConstString {
						bufBytes = int64(len(src.SymName()))
					}
					if bufBytes <= goir.MaxStackConstStringBytes && funcStackUsed <= MaxFuncStackBytes-bufBytes {
						funcStackUsed += bufBytes
						newFlags |= goir.FlagStackBuf
						diagf(opts, "%s: %s string-to-bytes does not escape (stack tmpBuf %dB)\n", fn.Sym(), allocID, bufBytes)
					}
				} else if canCrossSuspBuf {
					newFlags |= goir.FlagCrossSuspend
					diagf(opts, "%s: %s string-to-bytes cross-suspend (dstack tmpBuf)\n", fn.Sym(), allocID)
				} else {
					diagf(opts, "%s: %s string-to-bytes requires heap copy (esc=%v mut=%v)\n", fn.Sym(), allocID, esc, mut)
				}
			} else if isBytesToString(v) {
				if !esc && canZeroCopyBytesToString(pkg, fn, dt, facts, opts.SpecFacts, allocID, escapes, mutated) {
					newFlags |= goir.FlagDStack
					diagf(opts, "%s: %s bytes-to-string does not escape (zero-copy tmp)\n", fn.Sym(), allocID)
				} else if canStackBuf && funcStackUsed <= MaxFuncStackBytes-goir.StackTmpBufBytes {
					funcStackUsed += goir.StackTmpBufBytes
					newFlags |= goir.FlagStackBuf
					diagf(opts, "%s: %s bytes-to-string does not escape (stack tmpBuf %dB)\n", fn.Sym(), allocID, goir.StackTmpBufBytes)
				} else if canCrossSuspBuf {
					newFlags |= goir.FlagCrossSuspend
					diagf(opts, "%s: %s bytes-to-string cross-suspend (dstack tmpBuf)\n", fn.Sym(), allocID)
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
	keyT, elemT := mapT.Key(), mapT.Elem()
	ks, es := keyT.Size(), elemT.Size()
	if ks > MaxStackMapDirectElemBytes || es > MaxStackMapDirectElemBytes {
		return MaxStackMapBytes + 1
	}
	ka, ea := max(keyT.Align(), 1), max(elemT.Align(), 1)
	alignUp := func(n, a int64) int64 { return (n + a - 1) &^ (a - 1) }
	elemOff := alignUp(ks, ea)
	slotAlign := max(ka, ea)
	rawSlotEnd := elemOff + es
	if es == 0 && elemOff > 0 {
		rawSlotEnd++
	}
	slotSize := alignUp(rawSlotEnd, slotAlign)
	keysOff := alignUp(8, slotAlign)
	groupAlign := max(int64(8), slotAlign)
	slotsTotal := MaxStackMapHint * slotSize
	rawGroupEnd := keysOff + slotsTotal
	if slotsTotal == 0 {
		rawGroupEnd++
	}
	groupSize := alignUp(rawGroupEnd, groupAlign)
	headerBytes := 16 + 4*pkg.WordSize()
	return alignUp(headerBytes, groupAlign) + groupSize
}

func diagf(opts Options, format string, args ...any) {
	if opts.Debug > 0 && opts.DiagWriter != nil {
		fmt.Fprintf(opts.DiagWriter, format, args...)
	}
}

// canZeroCopyBytesToString reports whether a non-escaping []byte -> string
// OpConvert at convID can safely alias the source slice backing bytes without
// copying. Safe iff every use of the resulting string is dominated by convBlk,
// is a pure read-only string consumer (comparisons, map lookup key, len, index,
// runtime.decoderune, or read-only non-escaping call), and no instruction on
// any CFG path strictly between convID and any use can mutate memory or suspend.
func canZeroCopyBytesToString(
	pkg *goir.Package,
	fn goir.Func,
	dt *ssa.DomTree,
	facts *ipa.ProgramFacts,
	specFacts map[string]ipa.FuncFacts,
	convID ssa.ValueID,
	escapes, mutated []bool,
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

	// Scan all blocks for uses of strID, verifying every use is a read-only
	// consumer dominated by convBlk.
	useLastPos := make(map[ssa.BlockID]int, 4)
	multiBlk := false
	for bi := range fn.NumBlocks() {
		bid := ssa.BlockID(bi)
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
			if bid == convBlk {
				if vi <= convPos {
					return false
				}
			} else {
				if dt == nil || !dt.Dominates(convBlk, bid) {
					return false
				}
				multiBlk = true
			}
			switch v.Op() {
			case goir.OpCmpEQ, goir.OpCmpNE, goir.OpCmpLT, goir.OpCmpLE, goir.OpCmpGT, goir.OpCmpGE,
				goir.OpStringLen, goir.OpStringIndex:
				// Pure read-only string consumers.
			case goir.OpMapLookup:
				if v.NumArgs() < 2 || v.ArgID(1) != strID || v.ArgID(0) == strID {
					return false
				}
			case goir.OpIntrinsic:
				if v.SymName() != "runtime.decoderune" {
					return false
				}
			case goir.OpCall:
				// Safe if callee is known to neither escape strID, mutate any arg,
				// nor suspend (preventing mutation of srcSlice during the call).
				ff := lookupFuncFacts(pkg, facts, specFacts, v.SymName())
				es := ff.Escape()
				if !es.Known() || ff.MaySuspend() {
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
			if prev, ok := useLastPos[bid]; !ok || vi > prev {
				useLastPos[bid] = vi
			}
		}
	}
	if len(useLastPos) == 0 {
		return false
	}

	unaliasedLocalUnmutated := !mutated[srcSlice] && !escapes[srcSlice] && isLocalSliceOrigin(fn, srcSlice)
	mayMutateBetween := func(iv goir.Value) bool {
		if iv.ID() == strID {
			return false
		}
		switch iv.Op() {
		case goir.OpStore, goir.OpMemCopy, goir.OpMemZero, goir.OpSliceCopy, goir.OpSliceAppend,
			goir.OpMapAssign, goir.OpMapDelete, goir.OpMapClear,
			goir.OpChanSend, goir.OpChanRecv, goir.OpChanSelect, goir.OpChanClose,
			goir.OpAtomic, goir.OpGoSpawn, goir.OpDeferPush, goir.OpDeferRun,
			goir.OpCallIndirect, goir.OpIfaceCall, goir.OpForeignCall,
			goir.OpLLVMIntrinsic:
			return true
		case goir.OpIntrinsic:
			name := iv.SymName()
			return name != "runtime.decoderune" && name != "complex" && name != "real" && name != "imag"
		case goir.OpCall:
			sym := iv.SymName()
			if sym == "internal/abi.NoEscape" {
				return false
			}
			if unaliasedLocalUnmutated {
				return false
			}
			// Any other intervening call can mutate an aliased or escaped
			// source slice (either through a pointer/slice arg or via a
			// package global, even if the callee is a non-suspending leaf).
			return true
		}
		return false
	}

	// Fast path: all uses live in convBlk.
	if !multiBlk {
		lastUsePos := useLastPos[convBlk]
		for vi := convPos + 1; vi < lastUsePos; vi++ {
			if mayMutateBetween(blk.Value(vi)) {
				return false
			}
		}
		return true
	}

	// Multi-block path (e.g. `switch string(b)` or `string(b) == "a" || string(b) == "b"`):
	// backward BFS from every use block back to convBlk to collect all blocks
	// lying on any path from convID to any use of strID.
	const maxBetweenBlocks = 64
	needFullScan := make(map[ssa.BlockID]bool, len(useLastPos)+4)
	queue := make([]ssa.BlockID, 0, len(useLastPos)+4)
	for ub := range useLastPos {
		if ub == convBlk {
			continue
		}
		b := fn.Block(ub)
		for pi := range b.NumPreds() {
			p := b.Pred(pi)
			if p == convBlk {
				continue
			}
			if !needFullScan[p] {
				if len(needFullScan) >= maxBetweenBlocks {
					return false
				}
				needFullScan[p] = true
				queue = append(queue, p)
			}
		}
	}
	for head := 0; head < len(queue); head++ {
		cur := queue[head]
		if !dt.Dominates(convBlk, cur) {
			return false
		}
		b := fn.Block(cur)
		for pi := range b.NumPreds() {
			p := b.Pred(pi)
			if p == convBlk {
				continue
			}
			if !needFullScan[p] {
				if len(needFullScan) >= maxBetweenBlocks {
					return false
				}
				needFullScan[p] = true
				queue = append(queue, p)
			}
		}
	}

	// Scan convBlk after convPos (through end of block because control flows to other use blocks).
	for vi := convPos + 1; vi < blk.NumValues(); vi++ {
		if mayMutateBetween(blk.Value(vi)) {
			return false
		}
	}
	// Scan every intermediate block in full.
	for ib := range needFullScan {
		b := fn.Block(ib)
		for vi := range b.NumValues() {
			if mayMutateBetween(b.Value(vi)) {
				return false
			}
		}
	}
	// Scan every non-intermediate use block up to its last use of strID.
	for ub, lastPos := range useLastPos {
		if ub == convBlk || needFullScan[ub] {
			continue
		}
		b := fn.Block(ub)
		for vi := range lastPos {
			if mayMutateBetween(b.Value(vi)) {
				return false
			}
		}
	}
	return true
}

func isLocalSliceOrigin(fn goir.Func, id ssa.ValueID) bool {
	v := fn.Value(id)
	if v.Op() == goir.OpSelectN && v.NumArgs() == 1 {
		v = v.Arg(0)
	}
	switch v.Op() {
	case goir.OpSliceMake:
		return v.NumArgs() < 2 || (v.Arg(0).Type().Kind() != goir.TypePointer && v.Arg(0).Type().Kind() != goir.TypeUnsafePtr)
	case goir.OpConvert:
		return isStringToBytes(v)
	}
	return false
}
