package goir

import (
	"github.com/xgo-dev/llgo/internal/ssa"
)

type escapeProvenance struct {
	paramOrigin          []uint64
	elemParamOrigin      []uint64
	derefParamOrigin     []uint64
	envOrigin            []uint64
	localRoot            []ssa.ValueID
	allocSlotOrigin      map[ssa.ValueID]uint64
	allocSlotElemOrigin  map[ssa.ValueID]uint64
	allocSlotDerefOrigin map[ssa.ValueID]uint64
	allocSlotEnv         map[ssa.ValueID]uint64
	envFieldsCount       int
	users                [][]ssa.ValueID
	ptrArithSrc          map[ssa.ValueID]ssa.ValueID
}

// valDirectParam returns the bitmask of parameters that id itself aliases (depth 0).
func (ep *escapeProvenance) valDirectParam(id ssa.ValueID) uint64 {
	return ep.paramOrigin[id]
}

// valElemParam returns the bitmask of parameters stored inside a container
// reachable through id (depth <= -1): escaping id OR escaping *id escapes them.
func (ep *escapeProvenance) valElemParam(id ssa.ValueID) uint64 {
	eo := ep.elemParamOrigin[id]
	if r := ep.localRoot[id]; r != ssa.NoValue {
		eo |= ep.allocSlotOrigin[r] | ep.allocSlotElemOrigin[r]
	}
	return eo
}

// valAllEscapeParam returns every parameter that escapes if id itself escapes.
func (ep *escapeProvenance) valAllEscapeParam(id ssa.ValueID) uint64 {
	return ep.valDirectParam(id) | ep.valElemParam(id)
}

// valDerefParam returns the bitmask of parameters whose dereferenced contents
// (depth >= +1) flow into id.
func (ep *escapeProvenance) valDerefParam(id ssa.ValueID) uint64 {
	dpo := ep.derefParamOrigin[id]
	if r := ep.localRoot[id]; r != ssa.NoValue {
		dpo |= ep.allocSlotDerefOrigin[r]
	}
	return dpo
}

// valMutatedParam returns the bitmask of parameters whose memory (at any depth)
// may be mutated through pointer id, excluding writes into a local stack slot
// that happens to hold a parameter pointer.
func (ep *escapeProvenance) valMutatedParam(id ssa.ValueID) uint64 {
	return ep.paramOrigin[id] | ep.elemParamOrigin[id] | ep.derefParamOrigin[id]
}

// valCallMutatedParam returns the bitmask of parameters whose memory (at any
// depth) may be mutated when id is passed to a callee, closure, or escaping
// sink. Unlike valMutatedParam (direct overwrites of *id itself), a callee or
// sink receiving a local container pointer can load pointers stored inside it
// and mutate their pointees.
func (ep *escapeProvenance) valCallMutatedParam(id ssa.ValueID) uint64 {
	return ep.valMutatedParam(id) | ep.valElemParam(id) | ep.valDerefParam(id)
}

func (ep *escapeProvenance) valEnvOrigin(id ssa.ValueID) uint64 {
	if ep.envOrigin == nil {
		return 0
	}
	eo := ep.envOrigin[id]
	if r := ep.localRoot[id]; r != ssa.NoValue {
		eo |= ep.allocSlotEnv[r]
	}
	return eo
}

func isUnresolvedEscapeCall(p *Package, v Value, knownCallee map[string]LocalEscape) bool {
	if v.Op() != OpCall || v.SymName() == "" || v.SymName() == "internal/abi.NoEscape" {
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

// propagateEscapeProvenance computes forward fixed-point parameter, closure-env,
// and local-alloc provenance across f's SSA graph. When skipUnresolved is true,
// unresolved direct OpCall return flows are excluded so IPA can resolve them
// accurately through EscapeCallEdge entries.
func propagateEscapeProvenance(
	p *Package,
	f Func,
	knownCallee map[string]LocalEscape,
	skipUnresolved bool,
	trackEnv bool,
) escapeProvenance {
	nVals := f.NumValues()
	nParams := min(f.Sig().NumParams(), 64)
	ep := escapeProvenance{
		paramOrigin:          make([]uint64, nVals),
		elemParamOrigin:      make([]uint64, nVals),
		derefParamOrigin:     make([]uint64, nVals),
		localRoot:            make([]ssa.ValueID, nVals),
		allocSlotOrigin:      make(map[ssa.ValueID]uint64),
		allocSlotElemOrigin:  make(map[ssa.ValueID]uint64),
		allocSlotDerefOrigin: make(map[ssa.ValueID]uint64),
	}
	if trackEnv {
		ep.envOrigin = make([]uint64, nVals)
		ep.allocSlotEnv = make(map[ssa.ValueID]uint64)
	}

	var envValID ssa.ValueID

	// Pass 1: Seed OpParam, OpClosureEnv, stack OpAlloc base roots, and
	// safe ptr->uintptr->ptr pointer arithmetic reconstructions.
	for bi := range f.NumBlocks() {
		blk := f.BlockAt(bi)
		for vi := range blk.NumValues() {
			vid := blk.ValueID(vi)
			v := f.Value(vid)
			switch v.Op() {
			case OpParam:
				if idx := int(v.AuxInt()); idx >= 0 && idx < nParams && v.Type().HasAnyPointer() {
					ep.paramOrigin[vid] = 1 << idx
				}
			case OpClosureEnv:
				if trackEnv {
					envValID = vid
					if v.Type().Kind() == TypePointer && v.Type().Elem().Kind() == TypeStruct {
						ep.envFieldsCount = min(v.Type().Elem().NumFields(), 64)
					}
				}
			case OpSelectN:
				if v.AuxInt() == 0 && v.NumArgs() == 1 {
					srcOp := v.Arg(0).Op()
					if srcOp == OpAlloc || (srcOp == OpHeapAlloc && v.Type().Kind() == TypePointer && v.Type().Elem().Size() <= 256) {
						ep.localRoot[vid] = vid
					}
				}
			case OpConvert:
				if v.NumArgs() > 0 && v.Arg(0).Type().HasAnyPointer() && v.Type().Kind() == TypeUintptr {
					if ep.users == nil {
						ep.users = BuildValueUsers(f)
					}
					if recons, ok := IsPointerArithUintptr(f, vid, ep.users); ok {
						if ep.ptrArithSrc == nil {
							ep.ptrArithSrc = make(map[ssa.ValueID]ssa.ValueID, len(recons))
						}
						srcID := v.ArgID(0)
						for _, rid := range recons {
							ep.ptrArithSrc[rid] = srcID
						}
					}
				}
			}
		}
	}

	// Pass 2: Fixed-point forward propagation.
	for {
		changed := false
		orSlot := func(m map[ssa.ValueID]uint64, k ssa.ValueID, bits uint64) {
			if (m[k] | bits) != m[k] {
				m[k] |= bits
				changed = true
			}
		}
		for bi := range f.NumBlocks() {
			blk := f.BlockAt(bi)
			for vi := range blk.NumValues() {
				vid := blk.ValueID(vi)
				v := f.Value(vid)
				var po, epo, dpo, eo uint64
				root := ep.localRoot[vid]

				switch v.Op() {
				case OpParam:
					continue
				case OpFieldAddr:
					base := v.ArgID(0)
					if trackEnv && base == envValID && envValID != ssa.NoValue {
						if fi := int(v.AuxInt()); fi >= 0 && fi < 64 {
							eo = 1 << fi
						}
					} else {
						po = ep.paramOrigin[base]
						epo = ep.elemParamOrigin[base]
						dpo = ep.derefParamOrigin[base]
						if trackEnv {
							eo = ep.envOrigin[base]
						}
						if r := ep.localRoot[base]; r != ssa.NoValue {
							root = r
						}
					}
				case OpIndexAddr, OpPtrAdd, OpSlicePtr, OpStringPtr, OpSliceSub, OpConvert, OpIfaceData, OpTypeAssert:
					if v.NumArgs() > 0 {
						base := v.ArgID(0)
						if v.Op() == OpConvert && ep.ptrArithSrc != nil {
							if orig, ok := ep.ptrArithSrc[vid]; ok {
								base = orig
							}
						}
						po = ep.paramOrigin[base]
						epo = ep.elemParamOrigin[base]
						dpo = ep.derefParamOrigin[base]
						if trackEnv {
							eo = ep.envOrigin[base]
						}
						if r := ep.localRoot[base]; r != ssa.NoValue {
							root = r
						}
					}
				case OpSliceMake:
					if v.NumArgs() >= 2 {
						arg0K := v.Arg(0).Type().Kind()
						if arg0K == TypePointer || arg0K == TypeUnsafePtr {
							a0 := v.ArgID(0)
							po = ep.paramOrigin[a0]
							epo = ep.elemParamOrigin[a0]
							dpo = ep.derefParamOrigin[a0]
							if trackEnv {
								eo = ep.envOrigin[a0]
							}
							if r := ep.localRoot[a0]; r != ssa.NoValue {
								root = r
							}
						}
					}
				case OpMapLookup:
					if v.NumArgs() > 0 {
						a0 := v.ArgID(0)
						po = ep.valElemParam(a0)
						epo = ep.valElemParam(a0)
						dpo = ep.valDirectParam(a0) | ep.valDerefParam(a0)
						eo = ep.valEnvOrigin(a0)
					}
				case OpMapIterInit, OpMapIterNext:
					if v.NumArgs() > 0 {
						a0 := v.ArgID(0)
						po = ep.valDirectParam(a0)
						epo = ep.valElemParam(a0)
						dpo = ep.valDerefParam(a0)
						eo = ep.valEnvOrigin(a0)
					}
				case OpSliceAppend:
					if v.NumArgs() > 0 {
						a0 := v.ArgID(0)
						po = ep.valDirectParam(a0)
						epo = ep.valElemParam(a0)
						dpo = ep.valDerefParam(a0)
						eo = ep.valEnvOrigin(a0)
						dstRoot := ep.localRoot[a0]
						if st := v.Arg(0).Type(); st.Kind() != TypeSlice || st.Elem().HasAnyPointer() {
							if v.AuxInt() != 0 && v.NumArgs() >= 2 {
								src := v.ArgID(1)
								srcElem := ep.valElemParam(src)
								srcDeref := ep.valDirectParam(src) | ep.valDerefParam(src)
								srcEnv := ep.valEnvOrigin(src)
								epo |= srcElem
								dpo |= srcDeref
								eo |= srcEnv
								if dstRoot != ssa.NoValue {
									if srcRoot := ep.localRoot[src]; srcRoot != ssa.NoValue {
										orSlot(ep.allocSlotOrigin, dstRoot, ep.allocSlotOrigin[srcRoot])
										orSlot(ep.allocSlotElemOrigin, dstRoot, ep.allocSlotElemOrigin[srcRoot])
									}
									if se := ep.elemParamOrigin[src]; se != 0 {
										orSlot(ep.allocSlotOrigin, dstRoot, se)
										orSlot(ep.allocSlotElemOrigin, dstRoot, se)
									}
									orSlot(ep.allocSlotDerefOrigin, dstRoot, srcDeref)
									if trackEnv {
										orSlot(ep.allocSlotEnv, dstRoot, srcEnv)
									}
								}
							} else {
								for k := 1; k < v.NumArgs(); k++ {
									a := v.ArgID(k)
									epo |= ep.valAllEscapeParam(a)
									dpo |= ep.valDerefParam(a)
									eo |= ep.valEnvOrigin(a)
									if dstRoot != ssa.NoValue {
										orSlot(ep.allocSlotOrigin, dstRoot, ep.valDirectParam(a))
										orSlot(ep.allocSlotElemOrigin, dstRoot, ep.valElemParam(a))
										orSlot(ep.allocSlotDerefOrigin, dstRoot, ep.valDerefParam(a))
										if trackEnv {
											orSlot(ep.allocSlotEnv, dstRoot, ep.valEnvOrigin(a))
										}
									}
								}
							}
						}
					}
				case OpCall:
					if v.SymName() == "internal/abi.NoEscape" || (skipUnresolved && isUnresolvedEscapeCall(p, v, knownCallee)) {
						break
					}
					if knownCallee != nil {
						if ce, ok := knownCallee[v.SymName()]; ok {
							for k := range v.NumArgs() {
								if k < 64 && ce.RetAliasParamMask&(1<<k) != 0 {
									a := v.ArgID(k)
									po |= ep.valDirectParam(a)
									epo |= ep.valElemParam(a)
									dpo |= ep.valDerefParam(a)
									eo |= ep.valEnvOrigin(a)
								}
							}
							break
						}
					}
					for k := range v.NumArgs() {
						a := v.ArgID(k)
						po |= ep.valDirectParam(a)
						epo |= ep.valAllEscapeParam(a)
						dpo |= ep.valDerefParam(a)
						eo |= ep.valEnvOrigin(a)
					}
				case OpIntrinsic:
					name := v.SymName()
					if isPureReadOnlyIntrinsic(name) {
						break
					}
					if (name == "unsafe.String" || name == "unsafe.Slice") && v.NumArgs() > 0 {
						a0 := v.ArgID(0)
						po = ep.valDirectParam(a0)
						epo = ep.valElemParam(a0)
						dpo = ep.valDerefParam(a0)
						eo = ep.valEnvOrigin(a0)
						break
					}
					for k := range v.NumArgs() {
						a := v.ArgID(k)
						po |= ep.valDirectParam(a)
						epo |= ep.valAllEscapeParam(a)
						dpo |= ep.valDerefParam(a)
						eo |= ep.valEnvOrigin(a)
					}
				case OpMakeTuple, OpMakeIface, OpMakeClosure,
					OpAtomic, OpLLVMIntrinsic,
					OpCallIndirect, OpIfaceCall, OpForeignCall:
					for k := range v.NumArgs() {
						a := v.ArgID(k)
						po |= ep.valDirectParam(a)
						epo |= ep.valElemParam(a)
						dpo |= ep.valDerefParam(a)
						eo |= ep.valEnvOrigin(a)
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
							po = ep.paramOrigin[a]
							epo = ep.elemParamOrigin[a]
							dpo = ep.derefParamOrigin[a]
							if trackEnv {
								eo = ep.envOrigin[a]
							}
							if r := ep.localRoot[a]; r != ssa.NoValue {
								root = r
							}
						}
					case OpTypeAssert, OpConvert, OpMakeIface:
						if src.NumArgs() > 0 {
							a0 := src.ArgID(0)
							po = ep.paramOrigin[a0]
							epo = ep.elemParamOrigin[a0]
							dpo = ep.derefParamOrigin[a0]
							if trackEnv {
								eo = ep.envOrigin[a0]
							}
							if r := ep.localRoot[a0]; r != ssa.NoValue {
								root = r
							}
						}
					case OpCall:
						if v.Type().HasAnyPointer() && !(skipUnresolved && isUnresolvedEscapeCall(p, src, knownCallee)) {
							if knownCallee != nil {
								if ce, ok := knownCallee[src.SymName()]; ok {
									slot := int(v.AuxInt())
									if slot >= 0 && slot < len(ce.RetSlotParamMasks) {
										mask := ce.RetSlotParamMasks[slot]
										for k := range src.NumArgs() {
											if k < 64 && mask&(1<<k) != 0 {
												a := src.ArgID(k)
												po |= ep.valDirectParam(a)
												epo |= ep.valElemParam(a)
												dpo |= ep.valDerefParam(a)
												eo |= ep.valEnvOrigin(a)
											}
										}
										break
									}
									if len(ce.RetSlotParamMasks) == 0 && ce.RetAliasParamMask == 0 {
										break
									}
								}
							}
							po = ep.paramOrigin[src.ID()]
							epo = ep.elemParamOrigin[src.ID()]
							dpo = ep.derefParamOrigin[src.ID()]
							if trackEnv {
								eo = ep.envOrigin[src.ID()]
							}
						}
					case OpMapLookup, OpMapIterInit, OpMapIterNext, OpSliceAppend, OpSliceMake,
						OpMakeClosure, OpAtomic, OpIntrinsic, OpLLVMIntrinsic,
						OpCallIndirect, OpIfaceCall, OpForeignCall:
						if v.Type().HasAnyPointer() {
							po = ep.paramOrigin[src.ID()]
							epo = ep.elemParamOrigin[src.ID()]
							dpo = ep.derefParamOrigin[src.ID()]
							if trackEnv {
								eo = ep.envOrigin[src.ID()]
							}
						}
					default:
						if (src.Type().Kind() == TypeStruct || src.Type().Kind() == TypeArray) && v.Type().HasAnyPointer() {
							po = ep.valDirectParam(src.ID())
							epo = ep.valElemParam(src.ID())
							dpo = ep.valDerefParam(src.ID())
							eo = ep.valEnvOrigin(src.ID())
						}
					}
				case OpPhi:
					if !v.IsMemory() {
						var commonRoot ssa.ValueID
						sameRoot := v.NumArgs() > 0
						for k := range v.NumArgs() {
							a := v.ArgID(k)
							po |= ep.valDirectParam(a)
							epo |= ep.valElemParam(a)
							dpo |= ep.valDerefParam(a)
							eo |= ep.valEnvOrigin(a)
							r := ep.localRoot[a]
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
					if v.NumArgs() >= 2 && (v.Op() == OpStore || !isScalarCopySource(v)) {
						if dstRoot := ep.localRoot[v.ArgID(0)]; dstRoot != ssa.NoValue {
							a1 := v.ArgID(1)
							if v.Op() == OpStore {
								orSlot(ep.allocSlotOrigin, dstRoot, ep.valDirectParam(a1))
								orSlot(ep.allocSlotElemOrigin, dstRoot, ep.valElemParam(a1))
								orSlot(ep.allocSlotDerefOrigin, dstRoot, ep.valDerefParam(a1))
							} else {
								// OpMemCopy/OpSliceCopy copies *src into *dst.
								if srcRoot := ep.localRoot[a1]; srcRoot != ssa.NoValue {
									orSlot(ep.allocSlotOrigin, dstRoot, ep.allocSlotOrigin[srcRoot])
									orSlot(ep.allocSlotElemOrigin, dstRoot, ep.allocSlotElemOrigin[srcRoot])
								}
								if se := ep.elemParamOrigin[a1]; se != 0 {
									orSlot(ep.allocSlotOrigin, dstRoot, se)
									orSlot(ep.allocSlotElemOrigin, dstRoot, se)
								}
								orSlot(ep.allocSlotDerefOrigin, dstRoot, ep.valDirectParam(a1)|ep.valDerefParam(a1))
							}
							if trackEnv {
								orSlot(ep.allocSlotEnv, dstRoot, ep.valEnvOrigin(a1))
							}
						}
					}
				case OpLoad:
					if v.NumArgs() >= 1 && v.Type().HasAnyPointer() {
						ptr := v.ArgID(0)
						if ptrRoot := ep.localRoot[ptr]; ptrRoot != ssa.NoValue {
							po = ep.allocSlotOrigin[ptrRoot] | ep.elemParamOrigin[ptr]
							epo = ep.allocSlotElemOrigin[ptrRoot] | ep.elemParamOrigin[ptr]
							dpo = ep.allocSlotDerefOrigin[ptrRoot] | ep.paramOrigin[ptr] | ep.derefParamOrigin[ptr]
							if trackEnv {
								eo = ep.allocSlotEnv[ptrRoot] | ep.envOrigin[ptr]
							}
						} else {
							// Loading through a non-local pointer dereferences depth by +1:
							// depth <= -1 yields depth 0 or <= -1; depth >= 0 yields depth >= +1.
							po = ep.elemParamOrigin[ptr]
							epo = ep.elemParamOrigin[ptr]
							dpo = ep.paramOrigin[ptr] | ep.derefParamOrigin[ptr]
							if trackEnv {
								eo = ep.envOrigin[ptr]
							}
						}
					}
				}

				if (ep.paramOrigin[vid] | po) != ep.paramOrigin[vid] {
					ep.paramOrigin[vid] |= po
					changed = true
				}
				if (ep.elemParamOrigin[vid] | epo) != ep.elemParamOrigin[vid] {
					ep.elemParamOrigin[vid] |= epo
					changed = true
				}
				if (ep.derefParamOrigin[vid] | dpo) != ep.derefParamOrigin[vid] {
					ep.derefParamOrigin[vid] |= dpo
					changed = true
				}
				if trackEnv && (ep.envOrigin[vid]|eo) != ep.envOrigin[vid] {
					ep.envOrigin[vid] |= eo
					changed = true
				}
				if root != ssa.NoValue && ep.localRoot[vid] == ssa.NoValue {
					ep.localRoot[vid] = root
					changed = true
				}
			}
		}
		if !changed {
			break
		}
	}
	return ep
}

type escapeSinkResult struct {
	escapes           uint64
	contentEscapes    uint64
	mutated           uint64
	envEscapes        uint64
	retAlias          uint64
	retSlots          []uint64
	hasUnresolvedCall bool
	edges             []EscapeCallEdge
}

// AnalyzeLocalEscape computes sound intra-procedural LocalEscape masks over f's
// SSA graph using knownCallee summaries for direct callees when provided.
func AnalyzeLocalEscape(p *Package, f Func, knownCallee map[string]LocalEscape) LocalEscape {
	return analyzeLocalEscape(p, f, knownCallee)
}

// analyzeLocalEscape computes sound intra-procedural LocalEscape masks over f's
// SSA graph (NoEscapeParamMask, ContentEscapeParamMask, ReadOnlyParamMask,
// RetAliasParamMask, RetSlotParamMasks, and EnvFieldNoEscapeMask). When
// knownCallee is non-nil, intra-package direct calls, local closures, and
// deferred calls consult already-computed callee summaries.
func analyzeLocalEscape(p *Package, f Func, knownCallee map[string]LocalEscape) LocalEscape {
	sig := f.Sig()
	if f.Sym() == "internal/abi.NoEscape" && sig.NumParams() == 1 {
		return LocalEscape{
			NoEscapeParamMask: 1,
			ReadOnlyParamMask: 1,
		}
	}
	if f.HasUintptrEscapes() {
		return LocalEscape{}
	}
	allParams := paramBitMask(min(sig.NumParams(), 64))
	nResults := sig.NumResults()

	ep := propagateEscapeProvenance(p, f, knownCallee, false, true)
	local := collectEscapeSinks(p, f, knownCallee, &ep, allParams, nResults, false)
	noEsc := allParams &^ local.escapes
	le := LocalEscape{
		NoEscapeParamMask:      noEsc,
		ReadOnlyParamMask:      allParams &^ local.mutated,
		RetAliasParamMask:      local.retAlias & allParams,
		RetSlotParamMasks:      local.retSlots,
		EnvFieldNoEscapeMask:   paramBitMask(ep.envFieldsCount) &^ local.envEscapes,
		ContentEscapeParamMask: local.contentEscapes & noEsc,
	}

	if local.hasUnresolvedCall {
		baseEP := propagateEscapeProvenance(p, f, knownCallee, true, false)
		base := collectEscapeSinks(p, f, knownCallee, &baseEP, allParams, nResults, true)
		if len(base.edges) > 0 {
			baseNoEsc := allParams &^ base.escapes
			le.BaseNoEscapeMask = baseNoEsc
			le.BaseReadOnlyMask = allParams &^ base.mutated
			le.BaseRetAliasMask = base.retAlias & allParams
			le.BaseRetSlotMasks = base.retSlots
			le.BaseContentEscapeMask = base.contentEscapes & baseNoEsc
			le.CallEdges = base.edges
		}
	}
	return le
}

// refinePkgLocalEscapes refines intra-package LocalEscape summaries in bottom-up
// postorder across direct intra-package calls, local closures, and deferred
// calls. Recursive SCCs stay conservative (only strictly visited callees are
// consulted), keeping analysis sound, O(V+E), and deterministic.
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

	extraDeps := make([][]int, len(funcs))
	for i := range funcs {
		extraDeps[i] = collectLocalEscapeDeps(p.FuncAt(i), idxBySym)
	}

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
		for _, ci := range extraDeps[i] {
			if state[ci] == 0 {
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

	noUnsafeCallee := make(map[string]uint64, len(funcs))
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
			if !hasLocalCallee {
				for _, ci := range extraDeps[i] {
					if _, ok := known[funcs[ci].Sym]; ok {
						hasLocalCallee = true
						break
					}
				}
			}
			if hasLocalCallee {
				funcs[i].Escape = analyzeLocalEscape(p, f, known)
			}
			if p.PkgPath() != "runtime" {
				if funcs[i].RuntimeInit&UsesAlloc == 0 || !funcs[i].LocalAlloc || !funcs[i].LocalSafepoint {
					mayPromote, mustPromote := funcHeapPromoteAllocClass(p, f, known, noUnsafeCallee)
					if mayPromote {
						funcs[i].RuntimeInit |= UsesAlloc
					}
					if mustPromote {
						funcs[i].LocalAlloc = true
						funcs[i].LocalSafepoint = true
					}
				}
				if funcs[i].Sym != "" {
					noUnsafeCallee[funcs[i].Sym] = computeNoUnsafeParamMask(p, f, noUnsafeCallee)
				}
			}
		}
		if funcs[i].Sym != "" && len(funcs[i].Escape.CallEdges) == 0 {
			known[funcs[i].Sym] = funcs[i].Escape
		}
	}
}
