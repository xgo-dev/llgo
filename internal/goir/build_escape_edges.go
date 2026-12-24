package goir

import (
	"github.com/xgo-dev/llgo/internal/ssa"
)

// populateEscapeCallEdges computes exact base escape masks (excluding
// unresolved direct OpCalls) and records EscapeCallEdge entries so Stage 3 IPA
// can propagate EscapeSummary across packages to a whole-program fixed point.
func populateEscapeCallEdges(
	p *Package,
	f Func,
	knownCallee map[string]LocalEscape,
	allParams uint64,
	nResults int,
	le *LocalEscape,
) {
	nVals := f.NumValues()
	paramOrigin := make([]uint64, nVals)
	localRoot := make([]ssa.ValueID, nVals)
	allocSlotOrigin := make(map[ssa.ValueID]uint64)
	nParams := min(f.Sig().NumParams(), 64)

	valParamOrigin := func(id ssa.ValueID) uint64 {
		po := paramOrigin[id]
		if r := localRoot[id]; r != ssa.NoValue {
			po |= allocSlotOrigin[r]
		}
		return po
	}

	isUnresolvedCall := func(v Value) bool {
		if v.Op() != OpCall || v.SymName() == "" {
			return false
		}
		if callee := p.Func(v.SymName()); callee.Valid() && callee.Policy()&PolicyNoEscape != 0 {
			return false
		}
		if knownCallee != nil {
			if _, ok := knownCallee[v.SymName()]; ok {
				return false
			}
		}
		return true
	}

	// Pass 1: Seed OpParam and stack OpAlloc roots.
	for bi := range f.NumBlocks() {
		blk := f.BlockAt(bi)
		for vi := range blk.NumValues() {
			vid := blk.ValueID(vi)
			v := f.Value(vid)
			switch v.Op() {
			case OpParam:
				if idx := int(v.AuxInt()); idx >= 0 && idx < nParams && v.Type().HasPointers() {
					paramOrigin[vid] = 1 << idx
				}
			case OpSelectN:
				if v.AuxInt() == 0 && v.Arg(0).Op() == OpAlloc {
					localRoot[vid] = vid
				}
			}
		}
	}

	// Pass 2: Forward param provenance excluding unresolved OpCall return flow
	// (resolved instead via EscapeCallEdge in Stage 3 IPA).
	for {
		changed := false
		for bi := range f.NumBlocks() {
			blk := f.BlockAt(bi)
			for vi := range blk.NumValues() {
				vid := blk.ValueID(vi)
				v := f.Value(vid)
				var po uint64
				root := localRoot[vid]
				switch v.Op() {
				case OpParam:
					continue
				case OpFieldAddr, OpIndexAddr, OpPtrAdd, OpSlicePtr, OpStringPtr, OpSliceSub, OpConvert, OpIfaceData, OpTypeAssert:
					if v.NumArgs() > 0 {
						base := v.ArgID(0)
						po = paramOrigin[base]
						if r := localRoot[base]; r != ssa.NoValue {
							root = r
						}
					}
				case OpSliceMake:
					if v.NumArgs() >= 2 {
						k := v.Arg(0).Type().Kind()
						if k == TypePointer || k == TypeUnsafePtr {
							a0 := v.ArgID(0)
							po = paramOrigin[a0]
							if r := localRoot[a0]; r != ssa.NoValue {
								root = r
							}
						}
					}
				case OpMapLookup, OpMapIterInit, OpMapIterNext:
					if v.NumArgs() > 0 {
						po = valParamOrigin(v.ArgID(0))
					}
				case OpSliceAppend:
					if v.NumArgs() > 0 {
						po = valParamOrigin(v.ArgID(0))
						if st := v.Arg(0).Type(); st.Kind() != TypeSlice || st.Elem().HasPointers() {
							for k := 1; k < v.NumArgs(); k++ {
								po |= valParamOrigin(v.ArgID(k))
							}
						}
					}
				case OpCall:
					if isUnresolvedCall(v) {
						break
					}
					if knownCallee != nil {
						if ce, ok := knownCallee[v.SymName()]; ok {
							for k := range v.NumArgs() {
								if k < 64 && ce.RetAliasParamMask&(1<<k) != 0 {
									po |= valParamOrigin(v.ArgID(k))
								}
							}
							break
						}
					}
					for k := range v.NumArgs() {
						po |= valParamOrigin(v.ArgID(k))
					}
				case OpMakeTuple, OpMakeIface, OpMakeClosure, OpAtomic, OpIntrinsic, OpLLVMIntrinsic,
					OpCallIndirect, OpIfaceCall, OpForeignCall, OpPyCall:
					for k := range v.NumArgs() {
						po |= valParamOrigin(v.ArgID(k))
					}
				case OpSelectN:
					if v.IsMemory() {
						continue
					}
					src := v.Arg(0)
					switch src.Op() {
					case OpMakeTuple:
						if idx := int(v.AuxInt()); idx >= 0 && idx < src.NumArgs() {
							a := src.ArgID(idx)
							po = valParamOrigin(a)
							if r := localRoot[a]; r != ssa.NoValue {
								root = r
							}
						}
					case OpTypeAssert, OpConvert, OpMakeIface:
						if src.NumArgs() > 0 {
							a0 := src.ArgID(0)
							po = valParamOrigin(a0)
							if r := localRoot[a0]; r != ssa.NoValue {
								root = r
							}
						}
					case OpCall:
						if v.Type().HasPointers() && !isUnresolvedCall(src) {
							if knownCallee != nil {
								if ce, ok := knownCallee[src.SymName()]; ok {
									slot := int(v.AuxInt())
									if slot >= 0 && slot < len(ce.RetSlotParamMasks) {
										mask := ce.RetSlotParamMasks[slot]
										for k := range src.NumArgs() {
											if k < 64 && mask&(1<<k) != 0 {
												po |= valParamOrigin(src.ArgID(k))
											}
										}
										break
									}
									if len(ce.RetSlotParamMasks) == 0 && ce.RetAliasParamMask == 0 {
										break
									}
								}
							}
							po = paramOrigin[src.ID()]
						}
					case OpMapLookup, OpMapIterInit, OpMapIterNext, OpSliceAppend, OpSliceMake,
						OpMakeClosure, OpAtomic, OpIntrinsic, OpLLVMIntrinsic,
						OpCallIndirect, OpIfaceCall, OpForeignCall, OpPyCall:
						if v.Type().HasPointers() {
							po = paramOrigin[src.ID()]
						}
					default:
						if src.Type().Kind() == TypeStruct && v.Type().HasPointers() {
							po = valParamOrigin(src.ID())
						}
					}
				case OpPhi:
					if !v.IsMemory() {
						var commonRoot ssa.ValueID
						sameRoot := v.NumArgs() > 0
						for k := range v.NumArgs() {
							a := v.ArgID(k)
							po |= valParamOrigin(a)
							r := localRoot[a]
							if r == ssa.NoValue {
								sameRoot = false
							} else if commonRoot == ssa.NoValue {
								commonRoot = r
							} else if commonRoot != r {
								sameRoot = false
							}
						}
						if sameRoot && commonRoot != ssa.NoValue {
							root = commonRoot
						}
					}
				case OpStore, OpMemCopy, OpSliceCopy:
					if v.NumArgs() >= 2 {
						if dstRoot := localRoot[v.ArgID(0)]; dstRoot != ssa.NoValue {
							vpo := valParamOrigin(v.ArgID(1))
							if (allocSlotOrigin[dstRoot] | vpo) != allocSlotOrigin[dstRoot] {
								allocSlotOrigin[dstRoot] |= vpo
								changed = true
							}
						}
					}
				case OpLoad:
					if v.NumArgs() >= 1 && v.Type().HasPointers() {
						ptr := v.ArgID(0)
						if ptrRoot := localRoot[ptr]; ptrRoot != ssa.NoValue {
							po = allocSlotOrigin[ptrRoot]
						} else {
							po = paramOrigin[ptr]
						}
					}
				}
				if (paramOrigin[vid] | po) != paramOrigin[vid] {
					paramOrigin[vid] |= po
					changed = true
				}
				if root != ssa.NoValue && localRoot[vid] == ssa.NoValue {
					localRoot[vid] = root
					changed = true
				}
			}
		}
		if !changed {
			break
		}
	}

	// Build use-list once to classify unresolved call return sinks.
	users := make([][]ssa.ValueID, nVals)
	retUseSlots := make([]uint64, nVals)
	for bi := range f.NumBlocks() {
		blk := f.BlockAt(bi)
		for vi := range blk.NumValues() {
			vid := blk.ValueID(vi)
			v := f.Value(vid)
			for ai := range v.NumArgs() {
				arg := v.ArgID(ai)
				if int(arg) < nVals {
					users[arg] = append(users[arg], vid)
				}
			}
		}
		if blk.Kind() == BlockRet {
			for r := range min(blk.NumControls(), min(nResults, 64)) {
				rv := blk.Control(r)
				if int(rv) < nVals {
					retUseSlots[rv] |= 1 << r
				}
			}
		}
	}

	classifyCallRet := func(callID ssa.ValueID) (retEsc, retMut bool, retSlotMask uint64) {
		cv := f.Value(callID)
		var ptrRets []ssa.ValueID
		if cv.Type().IsTuple() {
			for _, u := range users[callID] {
				uv := f.Value(u)
				if uv.Op() == OpSelectN && !uv.IsMemory() && uv.Type().HasPointers() {
					ptrRets = append(ptrRets, u)
				}
			}
		} else if !cv.IsMemory() && cv.Type().HasPointers() {
			ptrRets = append(ptrRets, callID)
		}
		for _, rid := range ptrRets {
			retSlotMask |= retUseSlots[rid]
			for _, u := range users[rid] {
				uv := f.Value(u)
				switch uv.Op() {
				case OpCmpEQ, OpCmpNE, OpCmpLT, OpCmpLE, OpCmpGT, OpCmpGE,
					OpSliceLen, OpSliceCap, OpStringLen, OpNilCheck, OpIfaceType:
				default:
					retEsc = true
					retMut = true
				}
			}
		}
		return retEsc, retMut, retSlotMask
	}

	var baseEsc, baseMut, baseRetAlias uint64
	var baseRetSlots []uint64
	if nResults > 0 {
		baseRetSlots = make([]uint64, nResults)
	}
	var edges []EscapeCallEdge

	for bi := range f.NumBlocks() {
		blk := f.BlockAt(bi)
		for vi := range blk.NumValues() {
			vid := blk.ValueID(vi)
			v := f.Value(vid)
			switch v.Op() {
			case OpStore, OpMemCopy, OpSliceCopy:
				if v.NumArgs() >= 2 {
					dst, val := v.ArgID(0), v.ArgID(1)
					baseMut |= paramOrigin[dst]
					if localRoot[dst] == ssa.NoValue {
						baseEsc |= valParamOrigin(val)
					}
				}
			case OpMemZero, OpMapClear, OpMapDelete:
				if v.NumArgs() >= 1 {
					baseMut |= paramOrigin[v.ArgID(0)]
				}
			case OpMapAssign:
				if v.NumArgs() >= 3 {
					baseMut |= paramOrigin[v.ArgID(0)]
					baseEsc |= valParamOrigin(v.ArgID(1)) | valParamOrigin(v.ArgID(2))
				}
			case OpSliceAppend:
				if v.NumArgs() > 0 {
					dst := v.ArgID(0)
					baseMut |= paramOrigin[dst]
					if st := v.Arg(0).Type(); (st.Kind() != TypeSlice || st.Elem().HasPointers()) && localRoot[dst] == ssa.NoValue {
						for k := 1; k < v.NumArgs(); k++ {
							baseEsc |= valParamOrigin(v.ArgID(k))
						}
					}
				}
			case OpConvert:
				if v.NumArgs() > 0 && v.Arg(0).Type().HasPointers() && v.Type().Kind() == TypeUintptr {
					baseEsc |= valParamOrigin(v.ArgID(0))
				}
			case OpMakeIface, OpMakeClosure, OpChanSend, OpPanic:
				for k := range v.NumArgs() {
					baseEsc |= valParamOrigin(v.ArgID(k))
				}
			case OpChanSelect, OpAtomic, OpIntrinsic, OpLLVMIntrinsic,
				OpCallIndirect, OpIfaceCall, OpForeignCall, OpPyCall, OpGoSpawn, OpDeferPush:
				for k := range v.NumArgs() {
					a := v.ArgID(k)
					baseMut |= valParamOrigin(a)
					baseEsc |= valParamOrigin(a)
				}
			case OpCall:
				if callee := p.Func(v.SymName()); callee.Valid() && callee.Policy()&PolicyNoEscape != 0 {
					for k := range v.NumArgs() {
						baseMut |= paramOrigin[v.ArgID(k)]
					}
					break
				}
				if knownCallee != nil {
					if ce, ok := knownCallee[v.SymName()]; ok {
						for k := range v.NumArgs() {
							a := v.ArgID(k)
							if k >= 64 || ce.ReadOnlyParamMask&(1<<k) == 0 {
								baseMut |= paramOrigin[a]
							}
							if k >= 64 || ce.NoEscapeParamMask&(1<<k) == 0 {
								baseEsc |= valParamOrigin(a)
							}
						}
						break
					}
				}
				nArgs := min(v.NumArgs(), 64)
				var masks []uint64
				lastNonZero := -1
				for k := range nArgs {
					pm := valParamOrigin(v.ArgID(k))
					if pm != 0 {
						if masks == nil {
							masks = make([]uint64, nArgs)
						}
						masks[k] = pm
						lastNonZero = k
					}
				}
				for k := 64; k < v.NumArgs(); k++ {
					a := v.ArgID(k)
					baseMut |= valParamOrigin(a)
					baseEsc |= valParamOrigin(a)
				}
				if lastNonZero >= 0 {
					retEsc, retMut, retSlotMask := classifyCallRet(vid)
					edges = append(edges, EscapeCallEdge{
						Callee:        v.SymName(),
						ArgParamMasks: masks[:lastNonZero+1],
						RetEscapes:    retEsc,
						RetMutated:    retMut,
						RetSlotMask:   retSlotMask,
					})
				}
			}
		}
		if blk.Kind() == BlockRet {
			for r := range min(blk.NumControls(), nResults) {
				po := valParamOrigin(blk.Control(r)) & allParams
				baseRetSlots[r] |= po
				baseRetAlias |= po
			}
		}
	}

	if len(edges) == 0 {
		return
	}
	bEnd := len(baseRetSlots)
	for bEnd > 0 && baseRetSlots[bEnd-1] == 0 {
		bEnd--
	}
	if bEnd == 0 {
		baseRetSlots = nil
	} else {
		baseRetSlots = baseRetSlots[:bEnd]
	}
	le.BaseNoEscapeMask = allParams &^ baseEsc
	le.BaseReadOnlyMask = allParams &^ baseMut
	le.BaseRetAliasMask = baseRetAlias & allParams
	le.BaseRetSlotMasks = baseRetSlots
	le.CallEdges = edges
}

// refinePkgLocalEscapes refines intra-package LocalEscape summaries in bottom-up
// postorder across direct intra-package calls. Recursive SCCs stay conservative
// (only strictly visited callees are consulted), keeping analysis sound, O(V+E),
// and deterministic.
func refinePkgLocalEscapes(p *Package, funcs []FuncSummary) {
	if p == nil || len(funcs) == 0 {
		return
	}
	idxBySym := make(map[string]int, len(funcs))
	for i := range funcs {
		if funcs[i].Sym != "" {
			idxBySym[funcs[i].Sym] = i
		}
	}

	// State: 0=unvisited, 1=visiting (active on DFS stack), 2=done.
	state := make([]uint8, len(funcs))
	known := make(map[string]LocalEscape, len(funcs))
	order := make([]int, 0, len(funcs))

	var dfs func(i int)
	dfs = func(i int) {
		state[i] = 1
		for _, callee := range funcs[i].DirectCalls {
			if ci, ok := idxBySym[callee]; ok && state[ci] == 0 {
				dfs(ci)
			}
		}
		state[i] = 2
		order = append(order, i)
	}
	for i := range funcs {
		if state[i] == 0 {
			dfs(i)
		}
	}

	for _, i := range order {
		f := p.FuncAt(i)
		if !f.Valid() {
			continue
		}
		if f.IsDefined() {
			hasLocalCallee := false
			for _, callee := range funcs[i].DirectCalls {
				if _, ok := known[callee]; ok {
					hasLocalCallee = true
					break
				}
			}
			if hasLocalCallee {
				funcs[i].Escape = analyzeLocalEscape(p, f, known)
			}
		}
		if funcs[i].Sym != "" {
			known[funcs[i].Sym] = funcs[i].Escape
		}
	}
}
