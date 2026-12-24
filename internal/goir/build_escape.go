package goir

import (
	"github.com/xgo-dev/llgo/internal/ssa"
)

func summarizeDeclEscape(f Func) LocalEscape {
	sig := f.Sig()
	nParams := min(sig.NumParams(), 64)
	if nParams == 0 {
		return LocalEscape{}
	}
	allMask := paramBitMask(nParams)
	var le LocalEscape
	if f.Policy()&PolicyNoEscape != 0 {
		le.NoEscapeParamMask = allMask
	}
	// Mark non-pointer parameters as trivially non-escaping & read-only.
	var nonPtrMask uint64
	for i := range nParams {
		if !sig.Param(i).HasPointers() {
			nonPtrMask |= 1 << i
		}
	}
	le.NoEscapeParamMask |= nonPtrMask
	le.ReadOnlyParamMask |= nonPtrMask
	if f.Policy()&PolicyUintptrEscapes != 0 {
		le.NoEscapeParamMask = 0
		le.ReadOnlyParamMask = 0
	}
	return le
}

func paramBitMask(n int) uint64 {
	if n <= 0 {
		return 0
	}
	if n >= 64 {
		return ^uint64(0)
	}
	return (uint64(1) << n) - 1
}

// analyzeLocalEscape computes sound intra-procedural LocalEscape masks over f's
// SSA graph (NoEscapeParamMask, ReadOnlyParamMask, RetAliasParamMask,
// RetSlotParamMasks, and EnvFieldNoEscapeMask).
func analyzeLocalEscape(p *Package, f Func) LocalEscape {
	sig := f.Sig()
	nParams := min(sig.NumParams(), 64)
	allParams := paramBitMask(nParams)

	if f.HasUintptrEscapes() {
		return LocalEscape{}
	}

	nVals := f.NumValues()
	paramOrigin := make([]uint64, nVals) // Bit k: value may carry/derive pointer from param k
	envOrigin := make([]uint64, nVals)   // Bit f: value may carry/derive pointer from closure env field f
	isLocalAlloc := make([]bool, nVals)  // True for stack OpAlloc pointers (and OpFieldAddr/OpIndexAddr of them)
	allocSlotOrigin := make(map[ssa.ValueID]uint64)
	allocSlotEnv := make(map[ssa.ValueID]uint64)

	var envFieldsCount int
	var envValID ssa.ValueID

	// Pass 1: Identify OpParam, OpClosureEnv, and stack OpAlloc base roots.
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
			case OpClosureEnv:
				envValID = vid
				if v.Type().Kind() == TypePointer && v.Type().Elem().Kind() == TypeStruct {
					envFieldsCount = min(v.Type().Elem().NumFields(), 64)
				}
			case OpSelectN:
				if v.AuxInt() == 0 && v.Arg(0).Op() == OpAlloc {
					isLocalAlloc[vid] = true
				}
			}
		}
	}

	// Pass 2: Fixed-point forward propagation of parameter & closure-env provenance.
	for {
		changed := false
		for bi := range f.NumBlocks() {
			blk := f.BlockAt(bi)
			for vi := range blk.NumValues() {
				vid := blk.ValueID(vi)
				v := f.Value(vid)
				var po, eo uint64
				local := isLocalAlloc[vid]

				switch v.Op() {
				case OpParam:
					continue
				case OpFieldAddr:
					base := v.ArgID(0)
					if base == envValID && envValID != ssa.NoValue {
						if fi := int(v.AuxInt()); fi >= 0 && fi < 64 {
							eo = 1 << fi
						}
					} else {
						po = paramOrigin[base]
						eo = envOrigin[base]
						if isLocalAlloc[base] {
							local = true
						}
					}
				case OpIndexAddr, OpPtrAdd, OpSlicePtr, OpStringPtr, OpSliceSub, OpConvert, OpIfaceData, OpTypeAssert:
					if v.NumArgs() > 0 {
						base := v.ArgID(0)
						po = paramOrigin[base]
						eo = envOrigin[base]
						if isLocalAlloc[base] && (v.Op() == OpIndexAddr || v.Op() == OpPtrAdd) {
							local = true
						}
					}
				case OpSelectN:
					src := v.Arg(0)
					if src.Op() == OpTypeAssert || src.Op() == OpConvert || src.Op() == OpMakeIface {
						if src.NumArgs() > 0 {
							po = paramOrigin[src.ArgID(0)]
							eo = envOrigin[src.ArgID(0)]
						}
					}
				case OpPhi:
					if !v.IsMemory() {
						for k := range v.NumArgs() {
							a := v.ArgID(k)
							po |= paramOrigin[a]
							eo |= envOrigin[a]
						}
					}
				case OpStore:
					if v.NumArgs() >= 2 {
						dst, val := v.ArgID(0), v.ArgID(1)
						if isLocalAlloc[dst] {
							if (allocSlotOrigin[dst] | paramOrigin[val]) != allocSlotOrigin[dst] {
								allocSlotOrigin[dst] |= paramOrigin[val]
								changed = true
							}
							if (allocSlotEnv[dst] | envOrigin[val]) != allocSlotEnv[dst] {
								allocSlotEnv[dst] |= envOrigin[val]
								changed = true
							}
						}
					}
				case OpLoad:
					if v.NumArgs() >= 1 {
						ptr := v.ArgID(0)
						if isLocalAlloc[ptr] {
							po = allocSlotOrigin[ptr]
							eo = allocSlotEnv[ptr]
						} else if envOrigin[ptr] != 0 {
							// Loading captured cell pointer from env field f propagates env field f.
							eo = envOrigin[ptr]
						}
					}
				}

				if (paramOrigin[vid] | po) != paramOrigin[vid] {
					paramOrigin[vid] |= po
					changed = true
				}
				if (envOrigin[vid] | eo) != envOrigin[vid] {
					envOrigin[vid] |= eo
					changed = true
				}
				if local && !isLocalAlloc[vid] {
					isLocalAlloc[vid] = true
					changed = true
				}
			}
		}
		if !changed {
			break
		}
	}

	// Pass 3: Collect local escape, mutation, and per-return-slot aliasing sinks.
	var escapes uint64
	var mutated uint64
	var envEscapes uint64
	var retAlias uint64
	nResults := sig.NumResults()
	var retSlots []uint64
	if nResults > 0 {
		retSlots = make([]uint64, nResults)
	}

	for bi := range f.NumBlocks() {
		blk := f.BlockAt(bi)
		for vi := range blk.NumValues() {
			vid := blk.ValueID(vi)
			v := f.Value(vid)
			switch v.Op() {
			case OpStore:
				if v.NumArgs() >= 2 {
					dst, val := v.ArgID(0), v.ArgID(1)
					mutated |= paramOrigin[dst]
					if !isLocalAlloc[dst] {
						escapes |= paramOrigin[val]
						envEscapes |= envOrigin[val]
					}
				}
			case OpMemCopy, OpSliceCopy:
				if v.NumArgs() >= 2 {
					dst, src := v.ArgID(0), v.ArgID(1)
					mutated |= paramOrigin[dst]
					if !isLocalAlloc[dst] {
						escapes |= paramOrigin[src]
						envEscapes |= envOrigin[src]
					}
				}
			case OpMemZero, OpMapClear, OpMapDelete:
				if v.NumArgs() >= 1 {
					mutated |= paramOrigin[v.ArgID(0)]
				}
			case OpMapAssign:
				if v.NumArgs() >= 3 {
					mutated |= paramOrigin[v.ArgID(0)]
					escapes |= paramOrigin[v.ArgID(1)] | paramOrigin[v.ArgID(2)]
					envEscapes |= envOrigin[v.ArgID(1)] | envOrigin[v.ArgID(2)]
				}
			case OpSliceAppend:
				for k := range v.NumArgs() {
					a := v.ArgID(k)
					if k == 0 {
						mutated |= paramOrigin[a]
					}
					escapes |= paramOrigin[a]
					envEscapes |= envOrigin[a]
				}
			case OpMakeIface, OpMakeClosure, OpChanSend, OpPanic:
				for k := range v.NumArgs() {
					a := v.ArgID(k)
					escapes |= paramOrigin[a]
					envEscapes |= envOrigin[a]
				}
			case OpCall, OpCallIndirect, OpIfaceCall, OpForeignCall, OpPyCall, OpGoSpawn, OpDeferPush:
				noEscapeCallee := false
				if v.Op() == OpCall {
					if callee := p.Func(v.SymName()); callee.Valid() && callee.Policy()&PolicyNoEscape != 0 {
						noEscapeCallee = true
					}
				}
				for k := range v.NumArgs() {
					a := v.ArgID(k)
					mutated |= paramOrigin[a]
					if !noEscapeCallee {
						escapes |= paramOrigin[a]
						envEscapes |= envOrigin[a]
					}
				}
			}
		}

		if blk.Kind() == BlockRet {
			for r := range min(blk.NumControls(), nResults) {
				rv := blk.Control(r)
				po := paramOrigin[rv] & allParams
				retSlots[r] |= po
				retAlias |= po
			}
		}
	}

	// Trim trailing zero return-slot masks for canonical Digest stability.
	end := len(retSlots)
	for end > 0 && retSlots[end-1] == 0 {
		end--
	}
	if end == 0 {
		retSlots = nil
	} else {
		retSlots = retSlots[:end]
	}

	return LocalEscape{
		NoEscapeParamMask:    allParams &^ escapes,
		ReadOnlyParamMask:    allParams &^ mutated,
		RetAliasParamMask:    retAlias & allParams,
		RetSlotParamMasks:    retSlots,
		EnvFieldNoEscapeMask: paramBitMask(envFieldsCount) &^ envEscapes,
	}
}
