package goir

import (
	"github.com/xgo-dev/llgo/internal/rtcontract"
	"github.com/xgo-dev/llgo/internal/ssa"
)

const (
	summaryMaxStackObjBytes  int64 = 64 << 10
	summaryMaxFuncStackBytes int64 = 128 << 10
)

func summaryAllocElemType(p *Package, v Value) Type {
	if aux := v.AuxType(); aux != 0 && p.validTypeID(aux) {
		return p.Type(aux)
	}
	t := v.Type()
	if t.IsTuple() && t.NumTupleElems() > 0 {
		t = t.TupleElem(0)
	}
	if t.Valid() && t.Kind() == TypePointer {
		return t.Elem()
	}
	return Type{}
}

func valueHasOversizedTemp(p *Package, v Value) bool {
	if aux := v.AuxType(); aux != 0 && p.validTypeID(aux) {
		if t := p.Type(aux); t.Valid() && t.Size() > summaryMaxStackObjBytes {
			return true
		}
	}
	t := v.Type()
	if !t.Valid() || v.IsMemory() {
		return false
	}
	if t.IsTuple() {
		var total int64
		for i := range t.NumTupleElems() {
			et := t.TupleElem(i)
			if !et.Valid() || et.Kind() == TypeMem || et.Kind() == TypeVoid {
				continue
			}
			sz := et.Size()
			if sz > summaryMaxStackObjBytes {
				return true
			}
			if sz > 0 {
				total += sz
			}
		}
		if total > summaryMaxStackObjBytes {
			switch v.Op() {
			case OpCall, OpCallIndirect, OpIfaceCall, OpForeignCall:
				return true
			}
		}
		return false
	}
	return t.Size() > summaryMaxStackObjBytes
}

// funcHeapPromoteAllocClass classifies whether f contains an oversized
// aggregate temporary or a stack OpAlloc that may or must be promoted to
// OpHeapAlloc by later escape analysis or stack-budget caps.
//   - mayPromote: conservative whitelist; safe for startup RuntimeInit UsesAlloc.
//   - mustPromote: unconditional escape (oversized alloc, loop-carried alloc,
//     return/exit of local address, or store of local address into non-local
//     memory); safe for LocalAlloc and LocalSafepoint without false positives
//     on cross-package no-escape calls.
func funcHeapPromoteAllocClass(p *Package, f Func, knownCallee map[string]LocalEscape) (mayPromote, mustPromote bool) {
	nVals := f.NumValues()
	if nVals == 0 {
		return false, false
	}

	const multiRoot ssa.ValueID = ^ssa.ValueID(0)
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

	isLocalPtr := make([]bool, nVals)
	mayBeNonLocal := make([]bool, nVals)
	rootOf := make([]ssa.ValueID, nVals)
	rootLoops := make([][]*ssa.Loop, nVals)
	slotHoldsLocal := make([]bool, nVals)
	slotHoldsLoopVal := make([]bool, nVals)
	allSlotsMayHoldLocal := false
	allSlotsMayHoldLoopVal := false
	anyLoopLocalAlloc := false

	isNonLocalInput := func(a ssa.ValueID) bool {
		if a == ssa.NoValue || int(a) >= nVals {
			return false
		}
		if isLocalPtr[a] {
			return mayBeNonLocal[a]
		}
		return f.Value(a).Op() != OpConstNil
	}

	mergeRoot := func(cur, add ssa.ValueID) ssa.ValueID {
		if add == ssa.NoValue {
			return cur
		}
		if cur == ssa.NoValue || cur == add {
			return add
		}
		return multiRoot
	}
	slotMayHoldLocal := func(root ssa.ValueID) bool {
		if allSlotsMayHoldLocal {
			return true
		}
		if root == multiRoot {
			return allSlotsMayHoldLocal || anySlotTrue(slotHoldsLocal)
		}
		if root == ssa.NoValue {
			return false
		}
		return slotHoldsLocal[root]
	}
	valEnclosingLoops := func(vid ssa.ValueID) ([]*ssa.Loop, bool) {
		r := rootOf[vid]
		if r == multiRoot {
			return nil, anyLoopLocalAlloc
		}
		if r == ssa.NoValue {
			return nil, false
		}
		return rootLoops[r], len(rootLoops[r]) > 0
	}
	loopEscapesToHeader := func(arg ssa.ValueID, hdr ssa.BlockID) bool {
		if len(loops) == 0 || !loopHeaderSet[hdr] {
			return false
		}
		ls, hasLoop := valEnclosingLoops(arg)
		if !hasLoop {
			return false
		}
		if ls == nil {
			// Ambiguous multiRoot when at least one local alloc lives in a loop.
			return true
		}
		for _, L := range ls {
			if L.Header == hdr {
				return true
			}
		}
		return false
	}
	loopEscapesToStoreDst := func(val, dst ssa.ValueID) bool {
		if len(loops) == 0 {
			return false
		}
		ls, hasLoop := valEnclosingLoops(val)
		if !hasLoop {
			return false
		}
		dstRoot := rootOf[dst]
		if ls == nil || dstRoot == multiRoot || dstRoot == ssa.NoValue {
			return true
		}
		dstBlk := f.ValueBlock(dstRoot)
		for _, L := range ls {
			if !L.Contains(dstBlk) {
				return true
			}
		}
		return false
	}

	for bi := range f.NumBlocks() {
		blk := f.BlockAt(bi)
		bid := blk.id
		for vi := range blk.NumValues() {
			vid := blk.ValueID(vi)
			v := f.Value(vid)
			if allocMask[vid] && !v.Type().IsTuple() {
				isLocalPtr[vid] = true
				rootOf[vid] = vid
				if len(blockLoops) > 0 && len(blockLoops[bid]) > 0 {
					rootLoops[vid] = blockLoops[bid]
					anyLoopLocalAlloc = true
				}
			} else if v.Op() == OpSelectN && v.AuxInt() == 0 && v.NumArgs() > 0 && allocMask[v.ArgID(0)] {
				isLocalPtr[vid] = true
				rootOf[vid] = vid
				if len(blockLoops) > 0 {
					ab := f.ValueBlock(v.ArgID(0))
					if len(blockLoops[ab]) > 0 {
						rootLoops[vid] = blockLoops[ab]
						anyLoopLocalAlloc = true
					}
				}
			}
		}
	}

	var users [][]ssa.ValueID
	markLocal := func(vid, root ssa.ValueID, nonLocal bool) bool {
		changed := false
		if !isLocalPtr[vid] {
			isLocalPtr[vid] = true
			changed = true
		}
		nr := mergeRoot(rootOf[vid], root)
		if nr != rootOf[vid] {
			rootOf[vid] = nr
			changed = true
		}
		if nonLocal && !mayBeNonLocal[vid] {
			mayBeNonLocal[vid] = true
			changed = true
		}
		return changed
	}
	markSlotHolds := func(root ssa.ValueID, fromLoop bool) bool {
		changed := false
		if root == multiRoot || root == ssa.NoValue {
			if !allSlotsMayHoldLocal {
				allSlotsMayHoldLocal = true
				changed = true
			}
			if fromLoop && !allSlotsMayHoldLoopVal {
				allSlotsMayHoldLoopVal = true
				changed = true
			}
			return changed
		}
		if !slotHoldsLocal[root] {
			slotHoldsLocal[root] = true
			changed = true
		}
		if fromLoop && !slotHoldsLoopVal[root] {
			slotHoldsLoopVal[root] = true
			changed = true
		}
		return changed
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
				for k := range v.NumArgs() {
					if isLocalPtr[v.ArgID(k)] {
						hasLocalArg = true
						break
					}
				}
				if !hasLocalArg {
					continue
				}

				switch op {
				case OpNilCheck, OpCmpEQ, OpCmpNE, OpCmpLT, OpCmpLE, OpCmpGT, OpCmpGE,
					OpSliceLen, OpSliceCap, OpStringLen, OpIfaceType, OpMemZero, OpKeepAlive:
				case OpLoad:
					ptr := v.ArgID(0)
					if isLocalPtr[ptr] && v.Type().HasPointers() && slotMayHoldLocal(rootOf[ptr]) {
						if markLocal(vid, multiRoot, true) {
							changed = true
						}
					}
				case OpStore:
					if v.NumArgs() >= 2 && isLocalPtr[v.ArgID(1)] {
						dst := v.ArgID(0)
						val := v.ArgID(1)
						if !isLocalPtr[dst] || mayBeNonLocal[dst] {
							return true, true
						}
						if loopEscapesToStoreDst(val, dst) {
							return true, true
						}
						_, valInLoop := valEnclosingLoops(val)
						if markSlotHolds(rootOf[dst], valInLoop) {
							changed = true
						}
					}
				case OpMemCopy, OpSliceCopy:
					if v.NumArgs() >= 2 && isLocalPtr[v.ArgID(1)] && slotMayHoldLocal(rootOf[v.ArgID(1)]) {
						dst := v.ArgID(0)
						src := v.ArgID(1)
						if !isLocalPtr[dst] || mayBeNonLocal[dst] {
							return true, true
						}
						srcRoot := rootOf[src]
						srcLoop := allSlotsMayHoldLoopVal || (srcRoot != ssa.NoValue && srcRoot != multiRoot && slotHoldsLoopVal[srcRoot])
						if srcLoop || loopEscapesToStoreDst(src, dst) {
							return true, true
						}
						if markSlotHolds(rootOf[dst], srcLoop) {
							changed = true
						}
					}
				case OpFieldAddr, OpIndexAddr, OpPtrAdd, OpSlicePtr, OpStringPtr, OpSliceSub:
					if v.NumArgs() == 0 || !isLocalPtr[v.ArgID(0)] {
						mayPromote = true
						continue
					}
					for k := 1; k < v.NumArgs(); k++ {
						if isLocalPtr[v.ArgID(k)] {
							mayPromote = true
						}
					}
					if markLocal(vid, rootOf[v.ArgID(0)], mayBeNonLocal[v.ArgID(0)]) {
						changed = true
					}
				case OpSliceMake:
					if v.NumArgs() < 2 || !isLocalPtr[v.ArgID(0)] {
						mayPromote = true
						continue
					}
					for k := 1; k < v.NumArgs(); k++ {
						if isLocalPtr[v.ArgID(k)] {
							mayPromote = true
						}
					}
					if markLocal(vid, rootOf[v.ArgID(0)], mayBeNonLocal[v.ArgID(0)]) {
						changed = true
					}
				case OpConvert:
					if v.Type().Kind() == TypeUintptr {
						if users == nil {
							users = BuildValueUsers(f)
						}
						if !IsPureAddressCompareUintptr(f, vid, users) && !IsNoEscapeCallOnlyUintptr(p, f, vid, users) {
							mayPromote = true
						}
					} else if v.Type().HasPointers() {
						if markLocal(vid, rootOf[v.ArgID(0)], mayBeNonLocal[v.ArgID(0)]) {
							changed = true
						}
					} else {
						mayPromote = true
					}
				case OpPhi:
					if !v.IsMemory() {
						r := ssa.NoValue
						nonLocal := false
						for k := range v.NumArgs() {
							a := v.ArgID(k)
							if a == vid {
								continue
							}
							if isLocalPtr[a] {
								if loopEscapesToHeader(a, bid) {
									return true, true
								}
								r = mergeRoot(r, rootOf[a])
								if mayBeNonLocal[a] {
									nonLocal = true
								}
							} else if isNonLocalInput(a) {
								nonLocal = true
							}
						}
						if markLocal(vid, r, nonLocal) {
							changed = true
						}
					}
				case OpMakeTuple:
					r := ssa.NoValue
					nonLocal := false
					for k := range v.NumArgs() {
						a := v.ArgID(k)
						if isLocalPtr[a] {
							r = mergeRoot(r, rootOf[a])
							if mayBeNonLocal[a] {
								nonLocal = true
							}
						}
					}
					if markLocal(vid, r, nonLocal) {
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
						if idx >= 0 && idx < src.NumArgs() && isLocalPtr[src.ArgID(idx)] {
							if markLocal(vid, rootOf[src.ArgID(idx)], mayBeNonLocal[src.ArgID(idx)]) {
								changed = true
							}
						}
					case OpCall:
						if v.Type().HasPointers() {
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
							nonLocal := false
							for k := range src.NumArgs() {
								if k >= 64 || mask&(1<<k) == 0 {
									continue
								}
								a := src.ArgID(k)
								if isLocalPtr[a] {
									hit = true
									r = mergeRoot(r, rootOf[a])
									if mayBeNonLocal[a] {
										nonLocal = true
									}
								} else if isNonLocalInput(a) {
									nonLocal = true
								}
							}
							if hit && markLocal(vid, r, nonLocal) {
								changed = true
							}
						}
					default:
						if v.Type().HasPointers() {
							if markLocal(vid, rootOf[src.ID()], mayBeNonLocal[src.ID()]) {
								changed = true
							}
						}
					}
				case OpCall:
					sym := v.SymName()
					if sym == "internal/abi.NoEscape" {
						continue
					}
					if callee := p.Func(sym); callee.Valid() && callee.Policy()&PolicyNoEscape != 0 {
						continue
					}
					if isReadOnlyNoEscapeDecl(sym) {
						continue
					}
					if c, ok := rtcontract.LookupRuntimeContract(sym); ok && c.Escape == rtcontract.EscapeNoEscape {
						continue
					}
					ce, ok := knownCallee[sym]
					if !ok {
						mayPromote = true
						continue
					}
					retRoot := ssa.NoValue
					retAliases := false
					retNonLocal := false
					for k := range v.NumArgs() {
						a := v.ArgID(k)
						if !isLocalPtr[a] {
							if k < 64 && ce.RetAliasParamMask&(1<<k) != 0 && isNonLocalInput(a) {
								retNonLocal = true
							}
							continue
						}
						if k >= 64 || ce.NoEscapeParamMask&(1<<k) == 0 {
							mayPromote = true
							continue
						}
						if ce.RetAliasParamMask&(1<<k) != 0 {
							retAliases = true
							retRoot = mergeRoot(retRoot, rootOf[a])
							if mayBeNonLocal[a] {
								retNonLocal = true
							}
						}
					}
					if retAliases && markLocal(vid, retRoot, retNonLocal) {
						changed = true
					}
				case OpIntrinsic:
					name := v.SymName()
					if isPureReadOnlyIntrinsic(name) || v.HasFlag(FlagNoEscape) {
						continue
					}
					if (name == "unsafe.String" || name == "unsafe.Slice") && v.NumArgs() > 0 && isLocalPtr[v.ArgID(0)] {
						if markLocal(vid, rootOf[v.ArgID(0)], mayBeNonLocal[v.ArgID(0)]) {
							changed = true
						}
						continue
					}
					mayPromote = true
				case OpForeignCall:
					if v.HasFlag(FlagNoEscape) {
						continue
					}
					mayPromote = true
				default:
					mayPromote = true
				}
			}

			if blk.Kind() == BlockRet || blk.Kind() == BlockExit {
				for r := range blk.NumControls() {
					if ctrl := blk.Control(r); int(ctrl) < nVals && isLocalPtr[ctrl] {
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
