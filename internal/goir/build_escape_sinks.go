package goir

import "github.com/xgo-dev/llgo/internal/ssa"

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

	users := ep.users
	ensureUsers := func() [][]ssa.ValueID {
		if users == nil {
			users = BuildValueUsers(f)
			ep.users = users
		}
		return users
	}

	var retUseSlots []uint64
	var usedInExit []bool
	if collectEdges {
		nVals := f.NumValues()
		ensureUsers()
		retUseSlots = make([]uint64, nVals)
		for bi := range f.NumBlocks() {
			blk := f.BlockAt(bi)
			if blk.Kind() == BlockRet {
				for r := range min(blk.NumControls(), min(nResults, 64)) {
					if rv := blk.Control(r); int(rv) < nVals {
						retUseSlots[rv] |= 1 << r
					}
				}
			} else if blk.Kind() == BlockExit && blk.NumControls() > 0 {
				if rv := blk.Control(0); int(rv) < nVals {
					if usedInExit == nil {
						usedInExit = make([]bool, nVals)
					}
					usedInExit[rv] = true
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
				if uv.Op() == OpSelectN && !uv.IsMemory() && uv.Type().HasAnyPointer() {
					ptrRets = append(ptrRets, u)
				}
			}
		} else if !cv.IsMemory() && cv.Type().HasAnyPointer() {
			ptrRets = append(ptrRets, callID)
		}
		for _, rid := range ptrRets {
			retSlotMask |= retUseSlots[rid]
			if usedInExit != nil && usedInExit[rid] {
				retEsc = true
				retMut = true
			}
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

	markFullEscape := func(a ssa.ValueID) {
		res.escapes |= ep.valAllEscapeParam(a)
		res.contentEscapes |= ep.valDerefParam(a)
		res.mutated |= ep.valCallMutatedParam(a)
		res.envEscapes |= ep.valEnvOrigin(a)
	}

	markContentEscape := func(a ssa.ValueID) {
		res.escapes |= ep.valElemParam(a)
		res.contentEscapes |= ep.valDirectParam(a) | ep.valDerefParam(a)
		res.mutated |= ep.valCallMutatedParam(a)
		res.envEscapes |= ep.valEnvOrigin(a)
	}

	applyKnownCalleeArgs := func(v Value, argOffset int, ce LocalEscape) {
		for k := argOffset; k < v.NumArgs(); k++ {
			paramIdx := k - argOffset
			a := v.ArgID(k)
			if paramIdx >= 64 || ce.ReadOnlyParamMask&(1<<paramIdx) == 0 {
				res.mutated |= ep.valCallMutatedParam(a)
			}
			if paramIdx >= 64 || ce.NoEscapeParamMask&(1<<paramIdx) == 0 {
				markFullEscape(a)
			} else if ce.ContentEscapeParamMask&(1<<paramIdx) != 0 {
				markContentEscape(a)
			}
		}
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
					res.mutated |= ep.valMutatedParam(dst)
					if ep.localRoot[dst] == ssa.NoValue {
						markFullEscape(val)
					}
				}
			case OpMemCopy, OpSliceCopy:
				if v.NumArgs() >= 2 {
					dst, val := v.ArgID(0), v.ArgID(1)
					res.mutated |= ep.valMutatedParam(dst)
					if ep.localRoot[dst] == ssa.NoValue && !isScalarCopySource(v) {
						markContentEscape(val)
					}
				}
			case OpMemZero, OpMapClear, OpMapDelete:
				if v.NumArgs() >= 1 {
					res.mutated |= ep.valMutatedParam(v.ArgID(0))
				}
			case OpMapAssign:
				if v.NumArgs() >= 3 {
					res.mutated |= ep.valMutatedParam(v.ArgID(0))
					markFullEscape(v.ArgID(1))
					markFullEscape(v.ArgID(2))
				}
			case OpSliceAppend:
				if v.NumArgs() > 0 {
					dst := v.ArgID(0)
					res.mutated |= ep.valMutatedParam(dst)
					if st := v.Arg(0).Type(); (st.Kind() != TypeSlice || st.Elem().HasAnyPointer()) && ep.localRoot[dst] == ssa.NoValue {
						if v.AuxInt() != 0 && v.NumArgs() >= 2 {
							markContentEscape(v.ArgID(1))
						} else {
							for k := 1; k < v.NumArgs(); k++ {
								markFullEscape(v.ArgID(k))
							}
						}
					}
				}
			case OpConvert:
				if v.NumArgs() > 0 && v.Arg(0).Type().HasAnyPointer() && v.Type().Kind() == TypeUintptr {
					u := ensureUsers()
					if !IsPureAddressCompareUintptr(f, vid, u) {
						if _, ok := IsPointerArithUintptr(f, vid, u); ok {
							break
						}
						a := v.ArgID(0)
						if IsNoEscapeCallOnlyUintptr(p, f, vid, u) {
							res.mutated |= ep.valCallMutatedParam(a)
						} else {
							markFullEscape(a)
						}
					}
				}
			case OpMakeClosure:
				if knownCallee != nil {
					if ce, ok := knownCallee[v.SymName()]; ok && isLocalCallOnlyClosure(f, vid, ensureUsers()) {
						for k := range v.NumArgs() {
							a := v.ArgID(k)
							res.mutated |= ep.valCallMutatedParam(a)
							if k >= 64 || ce.EnvFieldNoEscapeMask&(1<<k) == 0 {
								markFullEscape(a)
							}
						}
						break
					}
				}
				for k := range v.NumArgs() {
					markFullEscape(v.ArgID(k))
				}
			case OpMakeIface, OpChanSend, OpPanic:
				for k := range v.NumArgs() {
					markFullEscape(v.ArgID(k))
				}
			case OpChanRecv, OpChanClose:
				if v.NumArgs() > 0 {
					res.mutated |= ep.valCallMutatedParam(v.ArgID(0))
				}
			case OpIntrinsic, OpForeignCall:
				if v.Op() == OpIntrinsic && (isPureReadOnlyIntrinsic(v.SymName()) || v.SymName() == "unsafe.String" || v.SymName() == "unsafe.Slice") {
					break
				}
				noEsc := v.HasFlag(FlagNoEscape)
				for k := range v.NumArgs() {
					a := v.ArgID(k)
					res.mutated |= ep.valCallMutatedParam(a)
					if !noEsc {
						markFullEscape(a)
					}
				}
			case OpCallIndirect:
				if v.NumArgs() > 0 && knownCallee != nil {
					if cloID, cSym, ok := resolveLocalClosureVal(f, v.ArgID(0)); ok && isLocalCallOnlyClosure(f, cloID, ensureUsers()) {
						if ce, hasCE := knownCallee[cSym]; hasCE {
							applyKnownCalleeArgs(v, 1, ce)
							break
						}
					}
				}
				if v.NumArgs() > 0 {
					res.mutated |= ep.valCallMutatedParam(v.ArgID(0))
				}
				for k := 1; k < v.NumArgs(); k++ {
					a := v.ArgID(k)
					res.mutated |= ep.valCallMutatedParam(a)
					markFullEscape(a)
				}
			case OpDeferPush:
				handled := false
				sym := v.SymName()
				if sym != "" {
					argOffset := 0
					if v.NumArgs() >= 1 && v.Arg(0).Type().Kind() == TypeFunc {
						if callee := p.Func(sym); callee.Valid() && callee.Sig().NumParams() == v.NumArgs()-1 {
							argOffset = 1
						}
					}
					arg0OK := argOffset == 0
					if argOffset == 1 {
						if cloID, _, ok := resolveLocalClosureVal(f, v.ArgID(0)); ok && isLocalCallOnlyClosure(f, cloID, ensureUsers()) {
							arg0OK = true
						} else if f.Value(v.ArgID(0)).Op() == OpFuncAddr {
							arg0OK = true
						}
					}
					if arg0OK {
						if callee := p.Func(sym); callee.Valid() && callee.Policy()&PolicyNoEscape != 0 && !callee.HasUintptrEscapes() {
							for k := argOffset; k < v.NumArgs(); k++ {
								res.mutated |= ep.valCallMutatedParam(v.ArgID(k))
							}
							handled = true
						} else if knownCallee != nil {
							if ce, ok := knownCallee[sym]; ok {
								applyKnownCalleeArgs(v, argOffset, ce)
								handled = true
							}
						}
					}
				} else if v.NumArgs() >= 1 && knownCallee != nil {
					if cloID, cSym, ok := resolveLocalClosureVal(f, v.ArgID(0)); ok && isLocalCallOnlyClosure(f, cloID, ensureUsers()) {
						if ce, hasCE := knownCallee[cSym]; hasCE {
							applyKnownCalleeArgs(v, 1, ce)
							handled = true
						}
					}
				}
				if !handled {
					for k := range v.NumArgs() {
						a := v.ArgID(k)
						res.mutated |= ep.valCallMutatedParam(a)
						markFullEscape(a)
					}
				}
			case OpChanSelect, OpAtomic, OpLLVMIntrinsic, OpIfaceCall, OpGoSpawn:
				for k := range v.NumArgs() {
					a := v.ArgID(k)
					res.mutated |= ep.valCallMutatedParam(a)
					markFullEscape(a)
				}
			case OpCall:
				if v.SymName() == "internal/abi.NoEscape" {
					if v.NumArgs() > 0 {
						res.mutated |= ep.valCallMutatedParam(v.ArgID(0))
					}
					break
				}
				if callee := p.Func(v.SymName()); callee.Valid() && callee.Policy()&PolicyNoEscape != 0 && !callee.HasUintptrEscapes() {
					for k := range v.NumArgs() {
						res.mutated |= ep.valCallMutatedParam(v.ArgID(k))
					}
					break
				}
				if knownCallee != nil {
					if ce, ok := knownCallee[v.SymName()]; ok {
						applyKnownCalleeArgs(v, 0, ce)
						break
					}
				}
				if !collectEdges {
					for k := range v.NumArgs() {
						a := v.ArgID(k)
						pm := ep.valAllEscapeParam(a)
						dpm := ep.valDerefParam(a)
						if pm != 0 || dpm != 0 {
							res.hasUnresolvedCall = true
						}
						res.mutated |= ep.valCallMutatedParam(a)
						res.escapes |= pm
						res.contentEscapes |= dpm
						res.envEscapes |= ep.valEnvOrigin(a)
					}
					break
				}
				nArgs := min(v.NumArgs(), 64)
				var masks, derefMasks, elemMasks []uint64
				lastDirect, lastDeref, lastElem := -1, -1, -1
				for k := range nArgs {
					a := v.ArgID(k)
					if pm := ep.valDirectParam(a); pm != 0 {
						if masks == nil {
							masks = make([]uint64, nArgs)
						}
						masks[k] = pm
						lastDirect = k
					}
					if dpm := ep.valDerefParam(a); dpm != 0 {
						if derefMasks == nil {
							derefMasks = make([]uint64, nArgs)
						}
						derefMasks[k] = dpm
						lastDeref = k
					}
					if em := ep.valElemParam(a); em != 0 {
						if elemMasks == nil {
							elemMasks = make([]uint64, nArgs)
						}
						elemMasks[k] = em
						lastElem = k
					}
				}
				for k := 64; k < v.NumArgs(); k++ {
					a := v.ArgID(k)
					res.mutated |= ep.valCallMutatedParam(a)
					markFullEscape(a)
				}
				if lastDirect >= 0 || lastDeref >= 0 || lastElem >= 0 {
					retEsc, retMut, retSlotMask := classifyCallRet(vid)
					var argMasks, argDerefMasks, argElemMasks []uint64
					if lastDirect >= 0 {
						argMasks = masks[:lastDirect+1]
					}
					if lastDeref >= 0 {
						argDerefMasks = derefMasks[:lastDeref+1]
					}
					if lastElem >= 0 {
						argElemMasks = elemMasks[:lastElem+1]
					}
					res.edges = append(res.edges, EscapeCallEdge{
						Callee:             v.SymName(),
						ArgParamMasks:      argMasks,
						ArgDerefParamMasks: argDerefMasks,
						ArgElemParamMasks:  argElemMasks,
						RetEscapes:         retEsc,
						RetMutated:         retMut,
						RetSlotMask:        retSlotMask,
					})
				}
			}
		}

		if blk.Kind() == BlockRet {
			for r := range min(blk.NumControls(), nResults) {
				ctrl := blk.Control(r)
				po := ep.valAllEscapeParam(ctrl) & allParams
				res.retSlots[r] |= po
				res.retAlias |= po
				res.escapes |= ep.valElemParam(ctrl) & allParams
				res.contentEscapes |= ep.valDerefParam(ctrl) & allParams
				res.envEscapes |= ep.valEnvOrigin(ctrl)
			}
		} else if blk.Kind() == BlockExit && blk.NumControls() > 0 {
			markFullEscape(blk.Control(0))
		}
	}

	res.retSlots = trimZeroMasks(res.retSlots)
	return res
}
