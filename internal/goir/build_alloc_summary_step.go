package goir

import (
	"github.com/xgo-dev/llgo/internal/rtcontract"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// funcHeapPromoteAllocClass classifies whether f contains an oversized
// aggregate temporary or a stack OpAlloc that may or must be promoted to
// OpHeapAlloc by later escape analysis or stack-budget caps.
//   - mayPromote: conservative whitelist; safe for startup RuntimeInit UsesAlloc.
//   - mustPromote: unconditional escape (oversized alloc, loop-carried alloc,
//     return/exit of local address, or store of local address into non-local
//     memory); safe for LocalAlloc and LocalSafepoint without false positives
//     on cross-package no-escape calls.
func funcHeapPromoteAllocClass(p *Package, f Func, knownCallee map[string]LocalEscape, noUnsafeCallee map[string]uint64) (mayPromote, mustPromote bool) {
	nVals := f.NumValues()
	if nVals == 0 {
		return false, false
	}

	var (
		stackBytes int64
		allocMask  []bool
		hasAllocs  bool
	)
	for bi := range f.NumBlocks() {
		blk := f.BlockAt(bi)
		for vi := range blk.NumValues() {
			vid := blk.ValueID(vi)
			v := f.Value(vid)
			if valueHasOversizedTemp(p, v) {
				return true, true
			}
			if v.Op() != OpAlloc {
				continue
			}
			objT := summaryAllocElemType(p, v)
			if !objT.Valid() {
				return true, true
			}
			sz := objT.Size()
			if sz < 0 || sz > summaryMaxStackObjBytes || stackBytes > summaryMaxFuncStackBytes-sz {
				return true, true
			}
			stackBytes += sz
			if sz == 0 {
				continue
			}
			if allocMask == nil {
				allocMask = make([]bool, nVals)
			}
			allocMask[vid] = true
			hasAllocs = true
		}
	}
	if !hasAllocs {
		return false, false
	}

	loops := f.Loops()
	var blockLoops [][]*ssa.Loop
	var loopHeaderSet []bool
	if len(loops) > 0 {
		blockLoops = make([][]*ssa.Loop, f.NumBlocks())
		loopHeaderSet = make([]bool, f.NumBlocks())
		for _, L := range loops {
			if int(L.Header) < len(loopHeaderSet) {
				loopHeaderSet[L.Header] = true
			}
			for _, bid := range L.Blocks {
				if int(bid) < len(blockLoops) {
					blockLoops[bid] = append(blockLoops[bid], L)
				}
			}
		}
	}

	st := allocSummaryState{
		p:                    p,
		f:                    f,
		knownCallee:          knownCallee,
		nVals:                nVals,
		loops:                loops,
		loopHeaderSet:        loopHeaderSet,
		isLocalPtr:           make([]bool, nVals),
		mayBeNonLocal:        make([]bool, nVals),
		rootOf:               make([]ssa.ValueID, nVals),
		rootLoops:            make([][]*ssa.Loop, nVals),
		slotHoldsLocal:       make([]bool, nVals),
		slotHoldsNonLocal:    make([]bool, nVals),
		slotHoldsLoopVal:     make([]bool, nVals),
		slotEscapedToMutCall: make([]bool, nVals),
		slotPointsToAll:      make([]bool, nVals),
	}

	for bi := range f.NumBlocks() {
		blk := f.BlockAt(bi)
		bid := blk.id
		for vi := range blk.NumValues() {
			vid := blk.ValueID(vi)
			v := f.Value(vid)
			if allocMask[vid] {
				if !v.Type().IsTuple() {
					st.isLocalPtr[vid] = true
					st.rootOf[vid] = vid
					if len(blockLoops) > 0 && len(blockLoops[bid]) > 0 {
						st.rootLoops[vid] = blockLoops[bid]
						st.anyLoopLocalAlloc = true
					}
				}
				continue
			}
			if v.Op() == OpSelectN && v.AuxInt() == 0 && v.NumArgs() > 0 && allocMask[v.ArgID(0)] {
				st.isLocalPtr[vid] = true
				st.rootOf[vid] = vid
				if len(blockLoops) > 0 {
					ab := f.ValueBlock(v.ArgID(0))
					if len(blockLoops[ab]) > 0 {
						st.rootLoops[vid] = blockLoops[ab]
						st.anyLoopLocalAlloc = true
					}
				}
				continue
			}
			if !v.IsMemory() && (v.Type().HasAnyPointer() || v.Type().IsTuple()) && isSeedNonLocalOrigin(v) {
				st.mayBeNonLocal[vid] = true
			}
		}
	}

	for {
		changed := false
		for bi := range f.NumBlocks() {
			blk := f.BlockAt(bi)
			bid := blk.id
			for vi := range blk.NumValues() {
				vid := blk.ValueID(vi)
				v := f.Value(vid)
				op := v.Op()
				hasLocalArg := false
				hasNonLocalArg := false
				for k := range v.NumArgs() {
					ak := v.ArgID(k)
					if st.isLocalPtr[ak] {
						hasLocalArg = true
					}
					if st.mayBeNonLocal[ak] {
						hasNonLocalArg = true
					}
				}
				if !hasLocalArg && !hasNonLocalArg {
					continue
				}

				switch op {
				case OpNilCheck, OpCmpEQ, OpCmpNE, OpCmpLT, OpCmpLE, OpCmpGT, OpCmpGE,
					OpSliceLen, OpSliceCap, OpStringLen, OpIfaceType, OpMemZero, OpKeepAlive:
				case OpLoad:
					if !v.Type().HasAnyPointer() && !v.Type().IsTuple() {
						continue
					}
					ptr := v.ArgID(0)
					if st.isLocalPtr[ptr] {
						nl := st.mayBeNonLocal[ptr] || st.slotMayHoldNonLocal(st.rootOf[ptr])
						if st.slotMayHoldLocal(st.rootOf[ptr]) {
							if st.markLocal(vid, allocMultiRoot, nl) {
								changed = true
							}
						} else if nl && st.markNonLocal(vid) {
							changed = true
						}
					} else if st.mayBeNonLocal[ptr] && st.markNonLocal(vid) {
						changed = true
					}
				case OpStore:
					if v.NumArgs() >= 2 {
						dst := v.ArgID(0)
						val := v.ArgID(1)
						if st.isLocalPtr[val] {
							if !st.isLocalPtr[dst] || st.mayBeNonLocal[dst] {
								return true, true
							}
							if st.loopEscapesToStoreDst(val, dst) {
								return true, true
							}
							_, valInLoop := st.valEnclosingLoops(val)
							if st.markSlotHolds(st.rootOf[dst], valInLoop) {
								changed = true
							}
							if st.addSlotEdge(st.rootOf[dst], st.rootOf[val]) {
								changed = true
							}
						}
						if st.isLocalPtr[dst] && st.mayBeNonLocal[val] {
							if st.markSlotHoldsNonLocal(st.rootOf[dst]) {
								changed = true
							}
						}
					}
				case OpMemCopy, OpSliceCopy:
					if v.NumArgs() >= 2 {
						dst := v.ArgID(0)
						src := v.ArgID(1)
						if st.isLocalPtr[src] && st.slotMayHoldLocal(st.rootOf[src]) {
							if !st.isLocalPtr[dst] || st.mayBeNonLocal[dst] {
								return true, true
							}
							srcRoot := st.rootOf[src]
							srcLoop := st.allSlotsMayHoldLoopVal || (srcRoot != ssa.NoValue && srcRoot != allocMultiRoot && st.slotHoldsLoopVal[srcRoot])
							if srcLoop || st.loopEscapesToStoreDst(src, dst) {
								return true, true
							}
							if st.markSlotHolds(st.rootOf[dst], srcLoop) {
								changed = true
							}
							if st.copySlotEdges(st.rootOf[dst], srcRoot) {
								changed = true
							}
						}
						if st.isLocalPtr[dst] && (!st.isLocalPtr[src] || st.mayBeNonLocal[src] || st.slotMayHoldNonLocal(st.rootOf[src])) {
							if st.markSlotHoldsNonLocal(st.rootOf[dst]) {
								changed = true
							}
						}
					}
				case OpFieldAddr, OpIndexAddr, OpPtrAdd, OpSlicePtr, OpStringPtr, OpSliceSub, OpSliceMake:
					minArgs := 1
					if op == OpSliceMake {
						minArgs = 2
					}
					if v.NumArgs() < minArgs {
						if hasLocalArg {
							mayPromote = true
						}
						continue
					}
					a0 := v.ArgID(0)
					if st.isLocalPtr[a0] {
						for k := 1; k < v.NumArgs(); k++ {
							if st.isLocalPtr[v.ArgID(k)] {
								mayPromote = true
							}
						}
						if st.markLocal(vid, st.rootOf[a0], st.mayBeNonLocal[a0]) {
							changed = true
						}
					} else {
						if hasLocalArg {
							mayPromote = true
						}
						if st.mayBeNonLocal[a0] && st.markNonLocal(vid) {
							changed = true
						}
					}
				case OpConvert:
					if v.Type().Kind() == TypeUintptr {
						if hasLocalArg {
							if st.users == nil {
								st.users = BuildValueUsers(f)
							}
							if !IsPureAddressCompareUintptr(f, vid, st.users) && !IsNoEscapeCallOnlyUintptr(p, f, vid, st.users) {
								if _, ok := IsPointerArithUintptr(f, vid, st.users); !ok {
									mayPromote = true
								}
							}
						}
					} else if v.Type().HasAnyPointer() && v.NumArgs() > 0 {
						a0 := v.ArgID(0)
						if st.isLocalPtr[a0] {
							if st.markLocal(vid, st.rootOf[a0], st.mayBeNonLocal[a0]) {
								changed = true
							}
						} else if st.mayBeNonLocal[a0] && st.markNonLocal(vid) {
							changed = true
						}
					} else if hasLocalArg {
						mayPromote = true
					}
				case OpPhi:
					if !v.IsMemory() {
						r := ssa.NoValue
						hasLoc := false
						nonLocal := false
						for k := range v.NumArgs() {
							a := v.ArgID(k)
							if a == vid {
								continue
							}
							if st.isLocalPtr[a] {
								if st.loopEscapesToHeader(a, bid) {
									return true, true
								}
								hasLoc = true
								r = mergeAllocRoot(r, st.rootOf[a])
							}
							if st.mayBeNonLocal[a] {
								nonLocal = true
							}
						}
						if hasLoc {
							if st.markLocal(vid, r, nonLocal) {
								changed = true
							}
						} else if nonLocal && st.markNonLocal(vid) {
							changed = true
						}
					}
				case OpMakeTuple:
					r := ssa.NoValue
					hasLoc := false
					nonLocal := false
					for k := range v.NumArgs() {
						a := v.ArgID(k)
						if st.isLocalPtr[a] {
							hasLoc = true
							r = mergeAllocRoot(r, st.rootOf[a])
						}
						if st.mayBeNonLocal[a] {
							nonLocal = true
						}
					}
					if hasLoc {
						if st.markLocal(vid, r, nonLocal) {
							changed = true
						}
					} else if nonLocal && st.markNonLocal(vid) {
						changed = true
					}
				case OpSelectN:
					if v.IsMemory() {
						continue
					}
					src := v.Arg(0)
					switch src.Op() {
					case OpMakeTuple:
						idx := int(v.AuxInt())
						if idx >= 0 && idx < src.NumArgs() {
							a := src.ArgID(idx)
							if st.isLocalPtr[a] {
								if st.markLocal(vid, st.rootOf[a], st.mayBeNonLocal[a]) {
									changed = true
								}
							} else if st.mayBeNonLocal[a] && st.markNonLocal(vid) {
								changed = true
							}
						}
					case OpCall:
						if v.Type().HasAnyPointer() {
							if st.markNonLocal(vid) {
								changed = true
							}
							if !hasLocalArg {
								continue
							}
							ce, ok := knownCallee[src.SymName()]
							if !ok {
								mayPromote = true
								continue
							}
							slot := int(v.AuxInt())
							var mask uint64
							if slot >= 0 && slot < len(ce.RetSlotParamMasks) {
								mask = ce.RetSlotParamMasks[slot]
							} else if len(ce.RetSlotParamMasks) == 0 {
								mask = ce.RetAliasParamMask
							}
							r := ssa.NoValue
							hit := false
							for k := range src.NumArgs() {
								if k >= 64 || mask&(1<<k) == 0 {
									continue
								}
								a := src.ArgID(k)
								if st.isLocalPtr[a] {
									hit = true
									r = mergeAllocRoot(r, st.rootOf[a])
								}
							}
							if hit && st.markLocal(vid, r, true) {
								changed = true
							}
						}
					default:
						if v.Type().HasAnyPointer() {
							if st.isLocalPtr[src.ID()] {
								if st.markLocal(vid, st.rootOf[src.ID()], st.mayBeNonLocal[src.ID()]) {
									changed = true
								}
							} else if st.mayBeNonLocal[src.ID()] && st.markNonLocal(vid) {
								changed = true
							}
						}
					}
				case OpCall:
					if !hasLocalArg {
						continue
					}
					sym := v.SymName()
					if sym == "internal/abi.NoEscape" || isReadOnlyNoEscapeDecl(sym) {
						continue
					}
					// Non-read-only calls receiving a local address may mutate
					// both that slot and any local slot transitively reachable
					// through pointer edges stored inside it. We only skip
					// tainting sibling pointer fields when BOTH the argument is
					// strictly a scalar field/element pointer (e.g. &s.n of *int)
					// AND the callee is proven not to perform unsafe.Pointer /
					// pointer-arithmetic conversions on that parameter.
					calleeNoUnsafe := noUnsafeCallee[sym]
					for k := range v.NumArgs() {
						a := v.ArgID(k)
						if !st.isLocalPtr[a] {
							continue
						}
						scalarSafe := !argCanMutatePointers(p, f.Value(a)) && k < 64 && calleeNoUnsafe&(1<<k) != 0
						if !scalarSafe && st.markSlotMutatedByCall(st.rootOf[a]) {
							changed = true
						}
					}
					if callee := p.Func(sym); callee.Valid() && callee.Policy()&PolicyNoEscape != 0 {
						continue
					}
					if c, ok := rtcontract.LookupRuntimeContract(sym); ok && c.NoEscape {
						continue
					}
					ce, ok := knownCallee[sym]
					if !ok {
						mayPromote = true
						continue
					}
					retRoot := ssa.NoValue
					retAliases := false
					for k := range v.NumArgs() {
						a := v.ArgID(k)
						if !st.isLocalPtr[a] {
							continue
						}
						if k >= 64 || ce.NoEscapeParamMask&(1<<k) == 0 {
							mayPromote = true
							continue
						}
						if ce.RetAliasParamMask&(1<<k) != 0 {
							retAliases = true
							retRoot = mergeAllocRoot(retRoot, st.rootOf[a])
						}
					}
					if retAliases && st.markLocal(vid, retRoot, true) {
						changed = true
					}
				case OpIntrinsic:
					name := v.SymName()
					if (name == "unsafe.String" || name == "unsafe.Slice") && v.NumArgs() > 0 {
						a0 := v.ArgID(0)
						if st.isLocalPtr[a0] {
							if st.markLocal(vid, st.rootOf[a0], st.mayBeNonLocal[a0]) {
								changed = true
							}
							continue
						}
						if st.mayBeNonLocal[a0] && st.markNonLocal(vid) {
							changed = true
						}
						continue
					}
					if !hasLocalArg {
						continue
					}
					if isPureReadOnlyIntrinsic(name) || v.HasFlag(FlagNoEscape) {
						continue
					}
					for k := range v.NumArgs() {
						if st.isLocalPtr[v.ArgID(k)] && st.markSlotMutatedByCall(st.rootOf[v.ArgID(k)]) {
							changed = true
						}
					}
					mayPromote = true
				case OpForeignCall:
					if !hasLocalArg {
						continue
					}
					for k := range v.NumArgs() {
						if st.isLocalPtr[v.ArgID(k)] && st.markSlotMutatedByCall(st.rootOf[v.ArgID(k)]) {
							changed = true
						}
					}
					if v.HasFlag(FlagNoEscape) {
						continue
					}
					mayPromote = true
				default:
					if hasLocalArg {
						for k := range v.NumArgs() {
							if st.isLocalPtr[v.ArgID(k)] && st.markSlotMutatedByCall(st.rootOf[v.ArgID(k)]) {
								changed = true
							}
						}
						mayPromote = true
					}
				}
			}

			if blk.Kind() == BlockRet || blk.Kind() == BlockExit {
				for r := range blk.NumControls() {
					if ctrl := blk.Control(r); int(ctrl) < nVals && st.isLocalPtr[ctrl] {
						return true, true
					}
				}
			}
		}
		if !changed {
			break
		}
	}
	return mayPromote, false
}

func anySlotTrue(s []bool) bool {
	for _, b := range s {
		if b {
			return true
		}
	}
	return false
}

func isSeedNonLocalOrigin(v Value) bool {
	switch v.Op() {
	case OpInitMem, OpConstNil, OpConstZero, OpConstInt, OpConstFloat, OpConstString, OpUndef,
		OpStore, OpMemCopy, OpMemZero, OpSliceCopy,
		OpNilCheck, OpBoundsCheck, OpSliceBoundsCheck,
		OpPhi, OpMakeTuple,
		OpFieldAddr, OpIndexAddr, OpPtrAdd, OpSlicePtr, OpStringPtr, OpSliceSub, OpSliceMake,
		OpLoad:
		return false
	case OpSelectN:
		if v.NumArgs() == 0 {
			return false
		}
		switch v.Arg(0).Op() {
		case OpCall, OpCallIndirect, OpForeignCall, OpIfaceCall,
			OpMapLookup, OpMapIterNext, OpChanRecv, OpChanSelect,
			OpTypeAssert, OpAtomic, OpRecover:
			return true
		default:
			return false
		}
	case OpConvert:
		return v.Type().HasAnyPointer() && (v.NumArgs() == 0 || !v.Arg(0).Type().HasAnyPointer())
	case OpIntrinsic:
		name := v.SymName()
		return name != "unsafe.String" && name != "unsafe.Slice"
	default:
		return true
	}
}
