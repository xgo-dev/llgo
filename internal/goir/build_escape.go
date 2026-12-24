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
// RetSlotParamMasks, and EnvFieldNoEscapeMask). When knownCallee is non-nil,
// intra-package direct calls consult already-computed callee summaries.
func analyzeLocalEscape(p *Package, f Func, knownCallee map[string]LocalEscape) LocalEscape {
	sig := f.Sig()
	nParams := min(sig.NumParams(), 64)
	allParams := paramBitMask(nParams)

	if f.HasUintptrEscapes() {
		return LocalEscape{}
	}

	nVals := f.NumValues()
	paramOrigin := make([]uint64, nVals)    // Bit k: value may carry/derive pointer from param k
	envOrigin := make([]uint64, nVals)      // Bit f: value may carry/derive pointer from closure env field f
	localRoot := make([]ssa.ValueID, nVals) // Root OpAlloc pointer ValueID for local allocs and derived addresses
	allocSlotOrigin := make(map[ssa.ValueID]uint64)
	allocSlotEnv := make(map[ssa.ValueID]uint64)

	valParamOrigin := func(id ssa.ValueID) uint64 {
		po := paramOrigin[id]
		if r := localRoot[id]; r != ssa.NoValue {
			po |= allocSlotOrigin[r]
		}
		return po
	}
	valEnvOrigin := func(id ssa.ValueID) uint64 {
		eo := envOrigin[id]
		if r := localRoot[id]; r != ssa.NoValue {
			eo |= allocSlotEnv[r]
		}
		return eo
	}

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
					localRoot[vid] = vid
				}
			}
		}
	}

	// Pass 2: Fixed-point forward propagation of parameter, closure-env, and local-slot provenance.
	for {
		changed := false
		for bi := range f.NumBlocks() {
			blk := f.BlockAt(bi)
			for vi := range blk.NumValues() {
				vid := blk.ValueID(vi)
				v := f.Value(vid)
				var po, eo uint64
				root := localRoot[vid]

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
						if r := localRoot[base]; r != ssa.NoValue {
							root = r
						}
					}
				case OpIndexAddr, OpPtrAdd, OpSlicePtr, OpStringPtr, OpSliceSub, OpConvert, OpIfaceData, OpTypeAssert:
					if v.NumArgs() > 0 {
						base := v.ArgID(0)
						po = paramOrigin[base]
						eo = envOrigin[base]
						if r := localRoot[base]; r != ssa.NoValue {
							root = r
						}
					}
				case OpSliceMake:
					if v.NumArgs() >= 2 {
						arg0K := v.Arg(0).Type().Kind()
						if arg0K == TypePointer || arg0K == TypeUnsafePtr {
							a0 := v.ArgID(0)
							po = paramOrigin[a0]
							eo = envOrigin[a0]
							if r := localRoot[a0]; r != ssa.NoValue {
								root = r
							}
						}
					}
				case OpMapLookup, OpMapIterInit, OpMapIterNext:
					if v.NumArgs() > 0 {
						po = valParamOrigin(v.ArgID(0))
						eo = valEnvOrigin(v.ArgID(0))
					}
				case OpSliceAppend:
					if v.NumArgs() > 0 {
						a0 := v.ArgID(0)
						po = valParamOrigin(a0)
						eo = valEnvOrigin(a0)
						elemHasPtrs := true
						if st := v.Arg(0).Type(); st.Kind() == TypeSlice {
							elemHasPtrs = st.Elem().HasPointers()
						}
						if elemHasPtrs {
							for k := 1; k < v.NumArgs(); k++ {
								a := v.ArgID(k)
								po |= valParamOrigin(a)
								eo |= valEnvOrigin(a)
							}
						}
					}
				case OpCall:
					if knownCallee != nil {
						if ce, ok := knownCallee[v.SymName()]; ok {
							for k := range v.NumArgs() {
								if k < 64 && ce.RetAliasParamMask&(1<<k) != 0 {
									a := v.ArgID(k)
									po |= valParamOrigin(a)
									eo |= valEnvOrigin(a)
								}
							}
							break
						}
					}
					for k := range v.NumArgs() {
						a := v.ArgID(k)
						po |= valParamOrigin(a)
						eo |= valEnvOrigin(a)
					}
				case OpMakeTuple, OpMakeIface, OpMakeClosure,
					OpAtomic, OpIntrinsic, OpLLVMIntrinsic,
					OpCallIndirect, OpIfaceCall, OpForeignCall, OpPyCall:
					for k := range v.NumArgs() {
						a := v.ArgID(k)
						po |= valParamOrigin(a)
						eo |= valEnvOrigin(a)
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
							po = valParamOrigin(a)
							eo = valEnvOrigin(a)
							if r := localRoot[a]; r != ssa.NoValue {
								root = r
							}
						}
					case OpTypeAssert, OpConvert, OpMakeIface:
						if src.NumArgs() > 0 {
							a0 := src.ArgID(0)
							po = valParamOrigin(a0)
							eo = valEnvOrigin(a0)
							if r := localRoot[a0]; r != ssa.NoValue {
								root = r
							}
						}
					case OpCall:
						if v.Type().HasPointers() {
							if knownCallee != nil {
								if ce, ok := knownCallee[src.SymName()]; ok {
									slot := int(v.AuxInt())
									if slot >= 0 && slot < len(ce.RetSlotParamMasks) {
										mask := ce.RetSlotParamMasks[slot]
										for k := range src.NumArgs() {
											if k < 64 && mask&(1<<k) != 0 {
												a := src.ArgID(k)
												po |= valParamOrigin(a)
												eo |= valEnvOrigin(a)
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
							eo = envOrigin[src.ID()]
						}
					case OpMapLookup, OpMapIterInit, OpMapIterNext, OpSliceAppend, OpSliceMake,
						OpMakeClosure, OpAtomic, OpIntrinsic, OpLLVMIntrinsic,
						OpCallIndirect, OpIfaceCall, OpForeignCall, OpPyCall:
						if v.Type().HasPointers() {
							po = paramOrigin[src.ID()]
							eo = envOrigin[src.ID()]
						}
					default:
						if src.Type().Kind() == TypeStruct && v.Type().HasPointers() {
							po = valParamOrigin(src.ID())
							eo = valEnvOrigin(src.ID())
						}
					}
				case OpPhi:
					if !v.IsMemory() {
						var commonRoot ssa.ValueID
						sameRoot := v.NumArgs() > 0
						for k := range v.NumArgs() {
							a := v.ArgID(k)
							po |= valParamOrigin(a)
							eo |= valEnvOrigin(a)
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
				case OpStore:
					if v.NumArgs() >= 2 {
						dst, val := v.ArgID(0), v.ArgID(1)
						if dstRoot := localRoot[dst]; dstRoot != ssa.NoValue {
							vpo := valParamOrigin(val)
							veo := valEnvOrigin(val)
							if (allocSlotOrigin[dstRoot] | vpo) != allocSlotOrigin[dstRoot] {
								allocSlotOrigin[dstRoot] |= vpo
								changed = true
							}
							if (allocSlotEnv[dstRoot] | veo) != allocSlotEnv[dstRoot] {
								allocSlotEnv[dstRoot] |= veo
								changed = true
							}
						}
					}
				case OpMemCopy, OpSliceCopy:
					if v.NumArgs() >= 2 {
						dst, src := v.ArgID(0), v.ArgID(1)
						if dstRoot := localRoot[dst]; dstRoot != ssa.NoValue {
							spo := valParamOrigin(src)
							seo := valEnvOrigin(src)
							if (allocSlotOrigin[dstRoot] | spo) != allocSlotOrigin[dstRoot] {
								allocSlotOrigin[dstRoot] |= spo
								changed = true
							}
							if (allocSlotEnv[dstRoot] | seo) != allocSlotEnv[dstRoot] {
								allocSlotEnv[dstRoot] |= seo
								changed = true
							}
						}
					}
				case OpLoad:
					if v.NumArgs() >= 1 && v.Type().HasPointers() {
						ptr := v.ArgID(0)
						if ptrRoot := localRoot[ptr]; ptrRoot != ssa.NoValue {
							po = allocSlotOrigin[ptrRoot]
							eo = allocSlotEnv[ptrRoot]
						} else {
							po = paramOrigin[ptr]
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
	hasUnresolvedCall := false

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
					if localRoot[dst] == ssa.NoValue {
						escapes |= valParamOrigin(val)
						envEscapes |= valEnvOrigin(val)
					}
				}
			case OpMemCopy, OpSliceCopy:
				if v.NumArgs() >= 2 {
					dst, src := v.ArgID(0), v.ArgID(1)
					mutated |= paramOrigin[dst]
					if localRoot[dst] == ssa.NoValue {
						escapes |= valParamOrigin(src)
						envEscapes |= valEnvOrigin(src)
					}
				}
			case OpMemZero, OpMapClear, OpMapDelete:
				if v.NumArgs() >= 1 {
					mutated |= paramOrigin[v.ArgID(0)]
				}
			case OpMapAssign:
				if v.NumArgs() >= 3 {
					mutated |= paramOrigin[v.ArgID(0)]
					escapes |= valParamOrigin(v.ArgID(1)) | valParamOrigin(v.ArgID(2))
					envEscapes |= valEnvOrigin(v.ArgID(1)) | valEnvOrigin(v.ArgID(2))
				}
			case OpSliceAppend:
				if v.NumArgs() > 0 {
					dst := v.ArgID(0)
					mutated |= paramOrigin[dst]
					elemHasPtrs := true
					if st := v.Arg(0).Type(); st.Kind() == TypeSlice {
						elemHasPtrs = st.Elem().HasPointers()
					}
					if elemHasPtrs && localRoot[dst] == ssa.NoValue {
						for k := 1; k < v.NumArgs(); k++ {
							a := v.ArgID(k)
							escapes |= valParamOrigin(a)
							envEscapes |= valEnvOrigin(a)
						}
					}
				}
			case OpConvert:
				if v.NumArgs() > 0 && v.Arg(0).Type().HasPointers() && v.Type().Kind() == TypeUintptr {
					a := v.ArgID(0)
					escapes |= valParamOrigin(a)
					envEscapes |= valEnvOrigin(a)
				}
			case OpMakeIface, OpMakeClosure, OpChanSend, OpPanic:
				for k := range v.NumArgs() {
					a := v.ArgID(k)
					escapes |= valParamOrigin(a)
					envEscapes |= valEnvOrigin(a)
				}
			case OpChanSelect, OpAtomic, OpIntrinsic, OpLLVMIntrinsic:
				for k := range v.NumArgs() {
					a := v.ArgID(k)
					mutated |= valParamOrigin(a)
					escapes |= valParamOrigin(a)
					envEscapes |= valEnvOrigin(a)
				}
			case OpCall:
				if callee := p.Func(v.SymName()); callee.Valid() && callee.Policy()&PolicyNoEscape != 0 {
					for k := range v.NumArgs() {
						mutated |= paramOrigin[v.ArgID(k)]
					}
					break
				}
				if knownCallee != nil {
					if ce, ok := knownCallee[v.SymName()]; ok {
						for k := range v.NumArgs() {
							a := v.ArgID(k)
							if k >= 64 || ce.ReadOnlyParamMask&(1<<k) == 0 {
								mutated |= paramOrigin[a]
							}
							if k >= 64 || ce.NoEscapeParamMask&(1<<k) == 0 {
								escapes |= valParamOrigin(a)
								envEscapes |= valEnvOrigin(a)
							}
						}
						break
					}
				}
				for k := range v.NumArgs() {
					a := v.ArgID(k)
					pm := valParamOrigin(a)
					if pm != 0 {
						hasUnresolvedCall = true
					}
					mutated |= paramOrigin[a]
					escapes |= pm
					envEscapes |= valEnvOrigin(a)
				}
			case OpCallIndirect, OpIfaceCall, OpForeignCall, OpPyCall, OpGoSpawn, OpDeferPush:
				for k := range v.NumArgs() {
					a := v.ArgID(k)
					mutated |= paramOrigin[a]
					escapes |= valParamOrigin(a)
					envEscapes |= valEnvOrigin(a)
				}
			}
		}

		if blk.Kind() == BlockRet {
			for r := range min(blk.NumControls(), nResults) {
				rv := blk.Control(r)
				po := valParamOrigin(rv) & allParams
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

	le := LocalEscape{
		NoEscapeParamMask:    allParams &^ escapes,
		ReadOnlyParamMask:    allParams &^ mutated,
		RetAliasParamMask:    retAlias & allParams,
		RetSlotParamMasks:    retSlots,
		EnvFieldNoEscapeMask: paramBitMask(envFieldsCount) &^ envEscapes,
	}
	if hasUnresolvedCall {
		populateEscapeCallEdges(p, f, knownCallee, allParams, nResults, &le)
	}
	return le
}
