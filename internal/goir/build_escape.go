package goir

import (
	"github.com/xgo-dev/llgo/internal/ssa"
)

type escapeProvenance struct {
	paramOrigin     []uint64
	envOrigin       []uint64
	localRoot       []ssa.ValueID
	allocSlotOrigin map[ssa.ValueID]uint64
	allocSlotEnv    map[ssa.ValueID]uint64
	envFieldsCount  int
}

func (ep *escapeProvenance) valParamOrigin(id ssa.ValueID) uint64 {
	po := ep.paramOrigin[id]
	if r := ep.localRoot[id]; r != ssa.NoValue {
		po |= ep.allocSlotOrigin[r]
	}
	return po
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
		paramOrigin:     make([]uint64, nVals),
		localRoot:       make([]ssa.ValueID, nVals),
		allocSlotOrigin: make(map[ssa.ValueID]uint64),
	}
	if trackEnv {
		ep.envOrigin = make([]uint64, nVals)
		ep.allocSlotEnv = make(map[ssa.ValueID]uint64)
	}

	var envValID ssa.ValueID

	// Pass 1: Seed OpParam, OpClosureEnv, and stack OpAlloc base roots.
	for bi := range f.NumBlocks() {
		blk := f.BlockAt(bi)
		for vi := range blk.NumValues() {
			vid := blk.ValueID(vi)
			v := f.Value(vid)
			switch v.Op() {
			case OpParam:
				if idx := int(v.AuxInt()); idx >= 0 && idx < nParams && v.Type().HasPointers() {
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
				if v.AuxInt() == 0 && v.Arg(0).Op() == OpAlloc {
					ep.localRoot[vid] = vid
				}
			}
		}
	}

	// Pass 2: Fixed-point forward propagation.
	for {
		changed := false
		for bi := range f.NumBlocks() {
			blk := f.BlockAt(bi)
			for vi := range blk.NumValues() {
				vid := blk.ValueID(vi)
				v := f.Value(vid)
				var po, eo uint64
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
						po = ep.paramOrigin[base]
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
							if trackEnv {
								eo = ep.envOrigin[a0]
							}
							if r := ep.localRoot[a0]; r != ssa.NoValue {
								root = r
							}
						}
					}
				case OpMapLookup, OpMapIterInit, OpMapIterNext:
					if v.NumArgs() > 0 {
						po = ep.valParamOrigin(v.ArgID(0))
						eo = ep.valEnvOrigin(v.ArgID(0))
					}
				case OpSliceAppend:
					if v.NumArgs() > 0 {
						a0 := v.ArgID(0)
						po = ep.valParamOrigin(a0)
						eo = ep.valEnvOrigin(a0)
						if st := v.Arg(0).Type(); st.Kind() != TypeSlice || st.Elem().HasPointers() {
							for k := 1; k < v.NumArgs(); k++ {
								a := v.ArgID(k)
								po |= ep.valParamOrigin(a)
								eo |= ep.valEnvOrigin(a)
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
									po |= ep.valParamOrigin(a)
									eo |= ep.valEnvOrigin(a)
								}
							}
							break
						}
					}
					for k := range v.NumArgs() {
						a := v.ArgID(k)
						po |= ep.valParamOrigin(a)
						eo |= ep.valEnvOrigin(a)
					}
				case OpIntrinsic:
					name := v.SymName()
					if isPureReadOnlyIntrinsic(name) {
						break
					}
					if (name == "unsafe.String" || name == "unsafe.Slice") && v.NumArgs() > 0 {
						a0 := v.ArgID(0)
						po = ep.valParamOrigin(a0)
						eo = ep.valEnvOrigin(a0)
						break
					}
					for k := range v.NumArgs() {
						a := v.ArgID(k)
						po |= ep.valParamOrigin(a)
						eo |= ep.valEnvOrigin(a)
					}
				case OpMakeTuple, OpMakeIface, OpMakeClosure,
					OpAtomic, OpLLVMIntrinsic,
					OpCallIndirect, OpIfaceCall, OpForeignCall:
					for k := range v.NumArgs() {
						a := v.ArgID(k)
						po |= ep.valParamOrigin(a)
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
							po = ep.valParamOrigin(a)
							eo = ep.valEnvOrigin(a)
							if r := ep.localRoot[a]; r != ssa.NoValue {
								root = r
							}
						}
					case OpTypeAssert, OpConvert, OpMakeIface:
						if src.NumArgs() > 0 {
							a0 := src.ArgID(0)
							po = ep.valParamOrigin(a0)
							eo = ep.valEnvOrigin(a0)
							if r := ep.localRoot[a0]; r != ssa.NoValue {
								root = r
							}
						}
					case OpCall:
						if v.Type().HasPointers() && !(skipUnresolved && isUnresolvedEscapeCall(p, src, knownCallee)) {
							if knownCallee != nil {
								if ce, ok := knownCallee[src.SymName()]; ok {
									slot := int(v.AuxInt())
									if slot >= 0 && slot < len(ce.RetSlotParamMasks) {
										mask := ce.RetSlotParamMasks[slot]
										for k := range src.NumArgs() {
											if k < 64 && mask&(1<<k) != 0 {
												a := src.ArgID(k)
												po |= ep.valParamOrigin(a)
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
							if trackEnv {
								eo = ep.envOrigin[src.ID()]
							}
						}
					case OpMapLookup, OpMapIterInit, OpMapIterNext, OpSliceAppend, OpSliceMake,
						OpMakeClosure, OpAtomic, OpIntrinsic, OpLLVMIntrinsic,
						OpCallIndirect, OpIfaceCall, OpForeignCall:
						if v.Type().HasPointers() {
							po = ep.paramOrigin[src.ID()]
							if trackEnv {
								eo = ep.envOrigin[src.ID()]
							}
						}
					default:
						if src.Type().Kind() == TypeStruct && v.Type().HasPointers() {
							po = ep.valParamOrigin(src.ID())
							eo = ep.valEnvOrigin(src.ID())
						}
					}
				case OpPhi:
					if !v.IsMemory() {
						var commonRoot ssa.ValueID
						sameRoot := v.NumArgs() > 0
						for k := range v.NumArgs() {
							a := v.ArgID(k)
							po |= ep.valParamOrigin(a)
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
							vpo := ep.valParamOrigin(v.ArgID(1))
							if (ep.allocSlotOrigin[dstRoot] | vpo) != ep.allocSlotOrigin[dstRoot] {
								ep.allocSlotOrigin[dstRoot] |= vpo
								changed = true
							}
							if trackEnv {
								veo := ep.valEnvOrigin(v.ArgID(1))
								if (ep.allocSlotEnv[dstRoot] | veo) != ep.allocSlotEnv[dstRoot] {
									ep.allocSlotEnv[dstRoot] |= veo
									changed = true
								}
							}
						}
					}
				case OpLoad:
					if v.NumArgs() >= 1 && v.Type().HasPointers() {
						ptr := v.ArgID(0)
						if ptrRoot := ep.localRoot[ptr]; ptrRoot != ssa.NoValue {
							po = ep.allocSlotOrigin[ptrRoot]
							if trackEnv {
								eo = ep.allocSlotEnv[ptrRoot]
							}
						} else {
							po = ep.paramOrigin[ptr]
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

func trimZeroMasks(masks []uint64) []uint64 {
	end := len(masks)
	for end > 0 && masks[end-1] == 0 {
		end--
	}
	if end == 0 {
		return nil
	}
	return masks[:end]
}

type escapeSinkResult struct {
	escapes           uint64
	mutated           uint64
	envEscapes        uint64
	retAlias          uint64
	retSlots          []uint64
	hasUnresolvedCall bool
	edges             []EscapeCallEdge
}

func collectEscapeSinks(
	p *Package,
	f Func,
	knownCallee map[string]LocalEscape,
	ep *escapeProvenance,
	allParams uint64,
	nResults int,
	collectEdges bool,
) escapeSinkResult {
	var res escapeSinkResult
	if nResults > 0 {
		res.retSlots = make([]uint64, nResults)
	}

	var users [][]ssa.ValueID
	var retUseSlots []uint64
	if collectEdges {
		nVals := f.NumValues()
		users = BuildValueUsers(f)
		retUseSlots = make([]uint64, nVals)
		for bi := range f.NumBlocks() {
			blk := f.BlockAt(bi)
			if blk.Kind() == BlockRet {
				for r := range min(blk.NumControls(), min(nResults, 64)) {
					if rv := blk.Control(r); int(rv) < nVals {
						retUseSlots[rv] |= 1 << r
					}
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
				switch f.Value(u).Op() {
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

	for bi := range f.NumBlocks() {
		blk := f.BlockAt(bi)
		for vi := range blk.NumValues() {
			vid := blk.ValueID(vi)
			v := f.Value(vid)
			switch v.Op() {
			case OpStore, OpMemCopy, OpSliceCopy:
				if v.NumArgs() >= 2 {
					dst, val := v.ArgID(0), v.ArgID(1)
					res.mutated |= ep.paramOrigin[dst]
					if ep.localRoot[dst] == ssa.NoValue && (v.Op() == OpStore || !isScalarCopySource(v)) {
						res.escapes |= ep.valParamOrigin(val)
						res.envEscapes |= ep.valEnvOrigin(val)
					}
				}
			case OpMemZero, OpMapClear, OpMapDelete:
				if v.NumArgs() >= 1 {
					res.mutated |= ep.paramOrigin[v.ArgID(0)]
				}
			case OpMapAssign:
				if v.NumArgs() >= 3 {
					res.mutated |= ep.paramOrigin[v.ArgID(0)]
					res.escapes |= ep.valParamOrigin(v.ArgID(1)) | ep.valParamOrigin(v.ArgID(2))
					res.envEscapes |= ep.valEnvOrigin(v.ArgID(1)) | ep.valEnvOrigin(v.ArgID(2))
				}
			case OpSliceAppend:
				if v.NumArgs() > 0 {
					dst := v.ArgID(0)
					res.mutated |= ep.paramOrigin[dst]
					if st := v.Arg(0).Type(); (st.Kind() != TypeSlice || st.Elem().HasPointers()) && ep.localRoot[dst] == ssa.NoValue {
						for k := 1; k < v.NumArgs(); k++ {
							a := v.ArgID(k)
							res.escapes |= ep.valParamOrigin(a)
							res.envEscapes |= ep.valEnvOrigin(a)
						}
					}
				}
			case OpConvert:
				if v.NumArgs() > 0 && v.Arg(0).Type().HasPointers() && v.Type().Kind() == TypeUintptr {
					if users == nil {
						users = BuildValueUsers(f)
					}
					if !IsPureAddressCompareUintptr(f, vid, users) {
						a := v.ArgID(0)
						if IsNoEscapeCallOnlyUintptr(p, f, vid, users) {
							res.mutated |= ep.paramOrigin[a]
						} else {
							res.escapes |= ep.valParamOrigin(a)
							res.envEscapes |= ep.valEnvOrigin(a)
						}
					}
				}
			case OpMakeIface, OpMakeClosure, OpChanSend, OpPanic:
				for k := range v.NumArgs() {
					a := v.ArgID(k)
					res.escapes |= ep.valParamOrigin(a)
					res.envEscapes |= ep.valEnvOrigin(a)
				}
			case OpIntrinsic, OpForeignCall:
				if v.Op() == OpIntrinsic && (isPureReadOnlyIntrinsic(v.SymName()) || v.SymName() == "unsafe.String" || v.SymName() == "unsafe.Slice") {
					break
				}
				noEsc := v.HasFlag(FlagNoEscape)
				for k := range v.NumArgs() {
					a := v.ArgID(k)
					res.mutated |= ep.paramOrigin[a]
					if !noEsc {
						res.escapes |= ep.valParamOrigin(a)
						res.envEscapes |= ep.valEnvOrigin(a)
					}
				}
			case OpCallIndirect:
				if v.NumArgs() > 0 {
					res.mutated |= ep.paramOrigin[v.ArgID(0)]
				}
				for k := 1; k < v.NumArgs(); k++ {
					a := v.ArgID(k)
					res.mutated |= ep.paramOrigin[a]
					res.escapes |= ep.valParamOrigin(a)
					res.envEscapes |= ep.valEnvOrigin(a)
				}
			case OpChanSelect, OpAtomic, OpLLVMIntrinsic, OpIfaceCall, OpGoSpawn, OpDeferPush:
				for k := range v.NumArgs() {
					a := v.ArgID(k)
					res.mutated |= ep.valParamOrigin(a)
					res.escapes |= ep.valParamOrigin(a)
					res.envEscapes |= ep.valEnvOrigin(a)
				}
			case OpCall:
				if v.SymName() == "internal/abi.NoEscape" {
					break
				}
				if callee := p.Func(v.SymName()); callee.Valid() && callee.Policy()&PolicyNoEscape != 0 {
					for k := range v.NumArgs() {
						res.mutated |= ep.paramOrigin[v.ArgID(k)]
					}
					break
				}
				if knownCallee != nil {
					if ce, ok := knownCallee[v.SymName()]; ok {
						for k := range v.NumArgs() {
							a := v.ArgID(k)
							if k >= 64 || ce.ReadOnlyParamMask&(1<<k) == 0 {
								res.mutated |= ep.paramOrigin[a]
							}
							if k >= 64 || ce.NoEscapeParamMask&(1<<k) == 0 {
								res.escapes |= ep.valParamOrigin(a)
								res.envEscapes |= ep.valEnvOrigin(a)
							}
						}
						break
					}
				}
				if !collectEdges {
					for k := range v.NumArgs() {
						a := v.ArgID(k)
						pm := ep.valParamOrigin(a)
						if pm != 0 {
							res.hasUnresolvedCall = true
						}
						res.mutated |= ep.paramOrigin[a]
						res.escapes |= pm
						res.envEscapes |= ep.valEnvOrigin(a)
					}
					break
				}
				nArgs := min(v.NumArgs(), 64)
				var masks []uint64
				lastNonZero := -1
				for k := range nArgs {
					if pm := ep.valParamOrigin(v.ArgID(k)); pm != 0 {
						if masks == nil {
							masks = make([]uint64, nArgs)
						}
						masks[k] = pm
						lastNonZero = k
					}
				}
				for k := 64; k < v.NumArgs(); k++ {
					a := v.ArgID(k)
					res.mutated |= ep.valParamOrigin(a)
					res.escapes |= ep.valParamOrigin(a)
				}
				if lastNonZero >= 0 {
					retEsc, retMut, retSlotMask := classifyCallRet(vid)
					res.edges = append(res.edges, EscapeCallEdge{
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
				ctrl := blk.Control(r)
				po := ep.valParamOrigin(ctrl) & allParams
				res.retSlots[r] |= po
				res.retAlias |= po
				res.envEscapes |= ep.valEnvOrigin(ctrl)
			}
		} else if blk.Kind() == BlockExit && blk.NumControls() > 0 {
			ctrl := blk.Control(0)
			res.escapes |= ep.valParamOrigin(ctrl)
			res.envEscapes |= ep.valEnvOrigin(ctrl)
		}
	}

	res.retSlots = trimZeroMasks(res.retSlots)
	return res
}

// analyzeLocalEscape computes sound intra-procedural LocalEscape masks over f's
// SSA graph (NoEscapeParamMask, ReadOnlyParamMask, RetAliasParamMask,
// RetSlotParamMasks, and EnvFieldNoEscapeMask). When knownCallee is non-nil,
// intra-package direct calls consult already-computed callee summaries.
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
	le := LocalEscape{
		NoEscapeParamMask:    allParams &^ local.escapes,
		ReadOnlyParamMask:    allParams &^ local.mutated,
		RetAliasParamMask:    local.retAlias & allParams,
		RetSlotParamMasks:    local.retSlots,
		EnvFieldNoEscapeMask: paramBitMask(ep.envFieldsCount) &^ local.envEscapes,
	}

	if local.hasUnresolvedCall {
		baseEP := propagateEscapeProvenance(p, f, knownCallee, true, false)
		base := collectEscapeSinks(p, f, knownCallee, &baseEP, allParams, nResults, true)
		if len(base.edges) > 0 {
			le.BaseNoEscapeMask = allParams &^ base.escapes
			le.BaseReadOnlyMask = allParams &^ base.mutated
			le.BaseRetAliasMask = base.retAlias & allParams
			le.BaseRetSlotMasks = base.retSlots
			le.CallEdges = base.edges
		}
	}
	return le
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
