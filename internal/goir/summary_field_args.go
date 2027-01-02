package goir

import (
	"cmp"
	"slices"
	"strconv"

	"github.com/xgo-dev/llgo/internal/ssa"
)

func structHasFuncField(t Type) bool {
	if !t.Valid() || t.Kind() != TypeStruct {
		return false
	}
	for fi := range t.NumFields() {
		if t.FieldType(fi).Kind() == TypeFunc && t.Field(fi).Name != "" && t.Field(fi).Name != "_" {
			return true
		}
	}
	return false
}

func typeContainsFuncField(t Type, memo map[TypeID]bool, active map[TypeID]bool) bool {
	if !t.Valid() {
		return false
	}
	id := t.ID()
	if res, ok := memo[id]; ok {
		return res
	}
	if active[id] {
		return false
	}
	active[id] = true
	res := false
	switch t.Kind() {
	case TypeStruct:
		for fi := range t.NumFields() {
			f := t.Field(fi)
			if f.Name == "" || f.Name == "_" {
				continue
			}
			ft := t.FieldType(fi)
			if ft.Kind() == TypeFunc || typeContainsFuncField(ft, memo, active) {
				res = true
				break
			}
		}
	case TypeArray:
		res = typeContainsFuncField(t.Elem(), memo, active)
	}
	delete(active, id)
	memo[id] = res
	return res
}

func structFuncFieldKey(st Type, fi int) string {
	if !st.Valid() || st.Kind() != TypeStruct || fi < 0 || fi >= st.NumFields() {
		return ""
	}
	f := st.Field(fi)
	if f.Name == "" || f.Name == "_" || st.FieldType(fi).Kind() != TypeFunc {
		return ""
	}
	tk := CanonicalTypeKey(st)
	if tk == "" || tk == "invalid" {
		return ""
	}
	return tk + "#" + strconv.Itoa(fi)
}

func globalStructFuncArgs(globalSym string, st Type, pOut uint8) []ParamStaticArg {
	if globalSym == "" || !st.Valid() || st.Kind() != TypeStruct {
		return nil
	}
	var out []ParamStaticArg
	for fi := range min(st.NumFields(), 65534) {
		f := st.Field(fi)
		if f.Name == "" || f.Name == "_" || st.FieldType(fi).Kind() != TypeFunc {
			continue
		}
		out = append(out, ParamStaticArg{
			ParamIdx:      pOut,
			FieldIdxPlus1: uint16(fi + 1),
			IsGlobalSlot:  true,
			TargetSym:     globalSym + "#" + strconv.Itoa(fi),
		})
	}
	return out
}

// ResolveLocalStructFieldFuncArgs inspects a pointer-to-struct argument to a
// direct call; when the pointer is a non-escaping local OpAlloc/OpHeapAlloc
// passed only to callVal whose func fields are initialized immediately before
// callVal in the same block (or left zero-initialized as nil), it returns
// field-scoped ParamStaticArg / ParamForward facts.
func ResolveLocalStructFieldFuncArgs(
	f Func,
	callVal Value,
	arg Value,
	pOut uint8,
) (staticArgs []ParamStaticArg, fwds []ParamForward) {
	if !f.Valid() || !arg.Valid() || !arg.Type().Valid() ||
		arg.Type().Kind() != TypePointer || !structHasFuncField(arg.Type().Elem()) {
		return nil, nil
	}
	if arg.Op() != OpSelectN || arg.IsMemory() || arg.AuxInt() != 0 || arg.NumArgs() != 1 ||
		(arg.Arg(0).Op() != OpAlloc && arg.Arg(0).Op() != OpHeapAlloc) {
		return nil, nil
	}
	st := arg.Type().Elem()
	allocID := arg.ArgID(0)
	ptrID := arg.ID()
	fieldPtrs := make(map[ssa.ValueID]int)
	for bi := range f.NumBlocks() {
		blk := f.BlockAt(bi)
		for vi := range blk.NumValues() {
			v := f.Value(blk.ValueID(vi))
			usesAlloc, usesPtr, usesFld := false, false, false
			for ai := range v.NumArgs() {
				aid := v.ArgID(ai)
				if aid == allocID {
					usesAlloc = true
				}
				if aid == ptrID {
					usesPtr = true
				}
				if _, ok := fieldPtrs[aid]; ok {
					usesFld = true
				}
			}
			if !usesAlloc && !usesPtr && !usesFld {
				continue
			}
			switch v.Op() {
			case OpSelectN:
				if usesAlloc && v.NumArgs() == 1 && v.ArgID(0) == allocID && (v.IsMemory() || v.AuxInt() == 0) {
					continue
				}
				return nil, nil
			case OpFieldAddr:
				if usesPtr && !usesAlloc && !usesFld && v.NumArgs() == 1 && v.ArgID(0) == ptrID && v.AuxInt() >= 0 && v.AuxInt() < 65534 {
					fieldPtrs[v.ID()] = int(v.AuxInt())
					continue
				}
				return nil, nil
			case OpLoad:
				_, isFld := fieldPtrs[v.ArgID(0)]
				if (usesPtr || usesFld) && !usesAlloc && v.NumArgs() >= 1 && (v.ArgID(0) == ptrID || isFld) {
					continue
				}
				return nil, nil
			case OpStore:
				_, isFldDst := fieldPtrs[v.ArgID(0)]
				if (usesPtr || usesFld) && !usesAlloc && v.NumArgs() >= 2 && (v.ArgID(0) == ptrID || isFldDst) &&
					v.ArgID(1) != ptrID && v.ArgID(1) != allocID {
					if _, storedFld := fieldPtrs[v.ArgID(1)]; !storedFld {
						continue
					}
				}
				return nil, nil
			case OpMemZero:
				if (usesPtr || usesFld) && !usesAlloc && v.NumArgs() >= 1 && v.ArgID(0) == ptrID {
					continue
				}
				return nil, nil
			case OpNilCheck, OpCmpEQ, OpCmpNE:
				if !usesAlloc {
					continue
				}
				return nil, nil
			case OpCall:
				if v.ID() == callVal.ID() && usesPtr && !usesAlloc && !usesFld {
					continue
				}
				return nil, nil
			default:
				return nil, nil
			}
		}
		for ci := range blk.NumControls() {
			cid := blk.Control(ci)
			if cid == allocID || cid == ptrID {
				return nil, nil
			}
			if _, ok := fieldPtrs[cid]; ok {
				return nil, nil
			}
		}
	}

	blk := f.Block(callVal.BlockID())
	callPos := -1
	for vi := range blk.NumValues() {
		if blk.ValueID(vi) == callVal.ID() {
			callPos = vi
			break
		}
	}
	if callPos <= 0 {
		return nil, nil
	}
	seenField := make(map[int]bool)
	reachedInit := false
	for vi := callPos - 1; vi >= 0; vi-- {
		v := f.Value(blk.ValueID(vi))
		if v.ID() == allocID || v.ID() == ptrID {
			reachedInit = true
			break
		}
		switch v.Op() {
		case OpCall, OpCallIndirect, OpIfaceCall, OpForeignCall:
			return staticArgs, fwds
		case OpMemCopy:
			if v.NumArgs() >= 1 && v.ArgID(0) == ptrID {
				return staticArgs, fwds
			}
		case OpMemZero:
			if v.NumArgs() >= 1 && v.ArgID(0) == ptrID {
				reachedInit = true
				goto doneScan
			}
		case OpStore:
			if v.NumArgs() < 2 {
				continue
			}
			if v.ArgID(0) == ptrID {
				if v.Arg(1).Op() == OpConstZero {
					reachedInit = true
					goto doneScan
				}
				return staticArgs, fwds
			}
			fIdx, okF := fieldPtrs[v.ArgID(0)]
			if !okF || seenField[fIdx] {
				continue
			}
			seenField[fIdx] = true
			val := v.Arg(1)
			if !val.Valid() || val.Type().Kind() != TypeFunc {
				continue
			}
			sym, isParam, pIdx, isNil := resolveLocalFuncVal(val)
			switch {
			case sym != "":
				staticArgs = append(staticArgs, ParamStaticArg{
					ParamIdx:      pOut,
					FieldIdxPlus1: uint16(fIdx + 1),
					TargetSym:     sym,
				})
			case isNil:
				staticArgs = append(staticArgs, ParamStaticArg{
					ParamIdx:      pOut,
					FieldIdxPlus1: uint16(fIdx + 1),
				})
			case isParam:
				fwds = append(fwds, ParamForward{
					CallerParam:   uint8(pIdx),
					CalleeParam:   pOut,
					CalleeFieldP1: uint16(fIdx + 1),
				})
			default:
				if _, fSym, _ := ResolveCallFuncArg(val); fSym != "" {
					staticArgs = append(staticArgs, ParamStaticArg{
						ParamIdx:      pOut,
						FieldIdxPlus1: uint16(fIdx + 1),
						TargetSym:     fSym,
						IsFactoryRet:  true,
					})
				}
			}
		}
	}
doneScan:
	if reachedInit {
		for fi := range min(st.NumFields(), 65534) {
			if seenField[fi] {
				continue
			}
			fDesc := st.Field(fi)
			if fDesc.Name == "" || fDesc.Name == "_" || st.FieldType(fi).Kind() != TypeFunc {
				continue
			}
			staticArgs = append(staticArgs, ParamStaticArg{
				ParamIdx:      pOut,
				FieldIdxPlus1: uint16(fi + 1),
			})
		}
	}
	return staticArgs, fwds
}

func mergeSortedStrings(a, b []string) []string {
	if len(b) == 0 {
		return a
	}
	out := append(slices.Clone(a), b...)
	slices.Sort(out)
	return slices.Compact(out)
}

func sortAndCompactFuncSlotStores(in []FuncSlotStore) []FuncSlotStore {
	if len(in) <= 1 {
		return in
	}
	cmpStore := func(a, b FuncSlotStore) int {
		return cmp.Or(
			cmp.Compare(a.SlotKey, b.SlotKey),
			cmp.Compare(a.Kind, b.Kind),
			cmp.Compare(a.TargetSym, b.TargetSym),
			cmp.Compare(a.ParamIdx, b.ParamIdx),
			compareParamCallEdge(a.FactoryEdge, b.FactoryEdge),
		)
	}
	slices.SortFunc(in, cmpStore)
	return slices.CompactFunc(in, func(a, b FuncSlotStore) bool { return cmpStore(a, b) == 0 })
}

func sortAndCompactGlobalAddrEdges(in []GlobalAddrCallEdge) []GlobalAddrCallEdge {
	if len(in) <= 1 {
		return in
	}
	cmpEdge := func(a, b GlobalAddrCallEdge) int {
		return cmp.Or(
			cmp.Compare(a.GlobalSym, b.GlobalSym),
			cmp.Compare(a.Callee, b.Callee),
			cmp.Compare(a.ParamIdx, b.ParamIdx),
		)
	}
	slices.SortFunc(in, cmpEdge)
	return slices.CompactFunc(in, func(a, b GlobalAddrCallEdge) bool { return cmpEdge(a, b) == 0 })
}

func sortAndCompactFieldFuncCalls(in []FieldFuncCall) []FieldFuncCall {
	if len(in) <= 1 {
		return in
	}
	cmpCall := func(a, b FieldFuncCall) int {
		return cmp.Or(
			cmp.Compare(a.FieldKey, b.FieldKey),
			cmp.Compare(a.SigKey, b.SigKey),
			cmp.Compare(a.ParamIdx, b.ParamIdx),
			cmp.Compare(a.FieldIdxPlus1, b.FieldIdxPlus1),
			compareParamCallEdge(a.CallArgs, b.CallArgs),
		)
	}
	slices.SortFunc(in, cmpCall)
	return slices.CompactFunc(in, func(a, b FieldFuncCall) bool { return cmpCall(a, b) == 0 })
}

func isFreshLocalAllocPtr(v Value) bool {
	return v.Valid() && v.Op() == OpSelectN && !v.IsMemory() && v.AuxInt() == 0 && v.NumArgs() == 1 &&
		(v.Arg(0).Op() == OpAlloc || v.Arg(0).Op() == OpHeapAlloc)
}

// resolveLocalFuncContainers resolves OpCallIndirect sites whose callee is
// loaded from a local non-escaping [N]func or []func container initialized
// solely with static functions, function parameters, or nil.
func resolveLocalFuncContainers(
	p *Package,
	f Func,
	fs *FuncSummary,
	resolvedIndirect map[string]map[ssa.ValueID]bool,
	ifaceMethodSets *map[string][]string,
) {
	sym := f.Sym()
	type containerRoot struct {
		rootID  ssa.ValueID
		isSlice bool
	}
	var roots []containerRoot
	for bi := range f.NumBlocks() {
		blk := f.BlockAt(bi)
		for vi := range blk.NumValues() {
			v := f.Value(blk.ValueID(vi))
			switch v.Op() {
			case OpAlloc, OpHeapAlloc:
				if p.validTypeID(v.AuxType()) {
					at := p.Type(v.AuxType())
					if at.Kind() == TypeArray && at.Elem().Kind() == TypeFunc {
						roots = append(roots, containerRoot{rootID: v.ID()})
					}
				}
			case OpSliceMake:
				t := v.Type()
				if t.IsTuple() && t.NumTupleElems() > 0 {
					t = t.TupleElem(0)
				}
				if t.Valid() && t.Kind() == TypeSlice && t.Elem().Kind() == TypeFunc {
					roots = append(roots, containerRoot{rootID: v.ID(), isSlice: true})
				}
			}
		}
	}
	if len(roots) == 0 {
		return
	}

	var extraDirect []string
	var extraParamSigs []ParamSig
	var extraEdges []ParamCallEdge

	for _, cr := range roots {
		sliceIDs := make(map[ssa.ValueID]bool, 4)
		ptrIDs := make(map[ssa.ValueID]bool, 4)
		elemPtrIDs := make(map[ssa.ValueID]bool, 8)
		loadIDs := make(map[ssa.ValueID]bool, 4)

		for changed := true; changed; {
			changed = false
			for bi := range f.NumBlocks() {
				blk := f.BlockAt(bi)
				for vi := range blk.NumValues() {
					v := f.Value(blk.ValueID(vi))
					vid := v.ID()
					switch v.Op() {
					case OpSelectN:
						if !v.IsMemory() && v.AuxInt() == 0 && v.NumArgs() == 1 && v.ArgID(0) == cr.rootID {
							if cr.isSlice {
								if !sliceIDs[vid] {
									sliceIDs[vid] = true
									changed = true
								}
							} else if !ptrIDs[vid] {
								ptrIDs[vid] = true
								changed = true
							}
						}
					case OpSliceSub:
						if v.NumArgs() >= 1 && (ptrIDs[v.ArgID(0)] || sliceIDs[v.ArgID(0)]) && !sliceIDs[vid] {
							sliceIDs[vid] = true
							changed = true
						}
					case OpPhi:
						if v.Type().Kind() == TypeSlice && !sliceIDs[vid] {
							for ai := range v.NumArgs() {
								if sliceIDs[v.ArgID(ai)] {
									sliceIDs[vid] = true
									changed = true
									break
								}
							}
						}
					case OpConvert:
						if v.NumArgs() == 1 {
							if v.Type().Kind() == TypeSlice && sliceIDs[v.ArgID(0)] && !sliceIDs[vid] {
								sliceIDs[vid] = true
								changed = true
							} else if v.Type().Kind() == TypeFunc && v.Arg(0).Type().Kind() == TypeFunc && loadIDs[v.ArgID(0)] && !loadIDs[vid] {
								loadIDs[vid] = true
								changed = true
							}
						}
					case OpSlicePtr:
						if v.NumArgs() >= 1 && sliceIDs[v.ArgID(0)] && !ptrIDs[vid] {
							ptrIDs[vid] = true
							changed = true
						}
					case OpIndexAddr, OpPtrAdd:
						if v.NumArgs() >= 1 && (ptrIDs[v.ArgID(0)] || elemPtrIDs[v.ArgID(0)]) && !elemPtrIDs[vid] {
							elemPtrIDs[vid] = true
							changed = true
						}
					case OpLoad:
						if v.NumArgs() >= 1 && elemPtrIDs[v.ArgID(0)] && !loadIDs[vid] {
							loadIDs[vid] = true
							changed = true
						}
					}
				}
			}
		}

		ok := true
		var staticTargets []string
		var paramMask uint64
		var paramSigs []ParamSig
		var callVals []Value

		for bi := range f.NumBlocks() {
			blk := f.BlockAt(bi)
			for vi := range blk.NumValues() {
				v := f.Value(blk.ValueID(vi))
				usesRoot, usesSlice, usesPtr, usesElem, usesLoad := false, false, false, false, false
				for ai := range v.NumArgs() {
					aid := v.ArgID(ai)
					if aid == cr.rootID {
						usesRoot = true
					}
					if sliceIDs[aid] {
						usesSlice = true
					}
					if ptrIDs[aid] {
						usesPtr = true
					}
					if elemPtrIDs[aid] {
						usesElem = true
					}
					if loadIDs[aid] {
						usesLoad = true
					}
				}
				if !usesRoot && !usesSlice && !usesPtr && !usesElem && !usesLoad {
					continue
				}
				switch v.Op() {
				case OpSelectN:
					if usesRoot && v.NumArgs() == 1 && v.ArgID(0) == cr.rootID && (v.IsMemory() || v.AuxInt() == 0) {
						continue
					}
					ok = false
				case OpSliceLen, OpSliceCap, OpSlicePtr, OpSliceSub, OpPhi, OpCmpEQ, OpCmpNE, OpNilCheck:
					if usesRoot {
						ok = false
					}
				case OpConvert:
					if usesRoot || usesPtr || usesElem {
						ok = false
					}
				case OpIndexAddr, OpPtrAdd:
					if usesRoot || usesSlice || usesLoad || !(ptrIDs[v.ArgID(0)] || elemPtrIDs[v.ArgID(0)]) {
						ok = false
					}
				case OpLoad:
					if usesRoot || usesSlice || usesPtr || usesLoad || !elemPtrIDs[v.ArgID(0)] {
						ok = false
					}
				case OpMemZero:
					if usesRoot || usesSlice || usesElem || usesLoad || !ptrIDs[v.ArgID(0)] {
						ok = false
					}
				case OpStore:
					if usesRoot || usesSlice || usesPtr || usesLoad || v.NumArgs() < 2 || !elemPtrIDs[v.ArgID(0)] {
						ok = false
						break
					}
					tSym, isP, pIdx, isNil := resolveLocalFuncVal(v.Arg(1))
					switch {
					case tSym != "":
						staticTargets = append(staticTargets, tSym)
					case isNil:
					case isP:
						paramMask |= 1 << uint(pIdx)
						if sk := CanonicalFuncSigKey(v.Arg(1).Type()); sk != "" {
							paramSigs = append(paramSigs, ParamSig{ParamIdx: uint8(pIdx), SigKey: sk})
						}
					default:
						ok = false
					}
				case OpCallIndirect:
					if usesRoot || usesSlice || usesPtr || usesElem || v.NumArgs() == 0 || !loadIDs[v.ArgID(0)] {
						ok = false
						break
					}
					for ai := 1; ai < v.NumArgs(); ai++ {
						if loadIDs[v.ArgID(ai)] {
							ok = false
							break
						}
					}
					if ok && !v.HasFlag(FlagDirectCall) {
						callVals = append(callVals, v)
					}
				default:
					ok = false
				}
				if !ok {
					break
				}
			}
			for ci := range blk.NumControls() {
				cid := blk.Control(ci)
				if cid == cr.rootID || sliceIDs[cid] || ptrIDs[cid] || elemPtrIDs[cid] || loadIDs[cid] {
					ok = false
					break
				}
			}
			if !ok {
				break
			}
		}
		if !ok || len(callVals) == 0 {
			continue
		}
		for _, cv := range callVals {
			if resolvedIndirect[sym] == nil {
				resolvedIndirect[sym] = make(map[ssa.ValueID]bool)
			}
			resolvedIndirect[sym][cv.ID()] = true
			for _, tSym := range staticTargets {
				if edge, okE := buildIndirectParamCallEdge(p, f, cv, tSym, ifaceMethodSets); okE {
					extraEdges = append(extraEdges, edge)
				}
			}
		}
		extraDirect = append(extraDirect, staticTargets...)
		if paramMask != 0 {
			fs.ParamCallMask |= paramMask
			fs.ParamInvokeIncompleteMask |= paramMask
			extraParamSigs = append(extraParamSigs, paramSigs...)
		}
	}

	if len(extraDirect) > 0 {
		fs.DirectCalls = mergeSortedStrings(fs.DirectCalls, extraDirect)
	}
	if len(extraParamSigs) > 0 {
		fs.ParamCallSigs = sortAndCompactParamSigs(append(fs.ParamCallSigs, extraParamSigs...))
	}
	if len(extraEdges) > 0 {
		fs.ParamCallEdges = sortAndCompactParamCallEdges(append(fs.ParamCallEdges, extraEdges...))
	}
}
