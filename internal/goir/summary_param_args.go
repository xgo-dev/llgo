package goir

import (
	"slices"

	"github.com/xgo-dev/llgo/internal/ssa"
)

// ResolveCallFuncArg resolves a call-site function argument to a static
// function/closure symbol, a zero-func-param closure factory symbol, or a
// literal nil function value. Shared by summary extraction and ipa.ValueMaySuspend
// so IPA and coroutine splitting classify function arguments identically.
func ResolveCallFuncArg(v Value) (sym string, factorySym string, isNil bool) {
	sym, _, _, isNil = resolveLocalFuncVal(v)
	if sym != "" || isNil {
		return sym, "", isNil
	}
	if src := unwrapSimpleCopy(v); src.Valid() && src.Op() == OpCall && src.SymName() != "" {
		for sai := range src.NumArgs() {
			sa := src.Arg(sai)
			if !sa.IsMemory() && sa.Type().Kind() == TypeFunc {
				return "", "", false
			}
		}
		return "", src.SymName(), false
	}
	return "", "", false
}

// ifaceSliceBackingUnmodified verifies locally that a []Iface parameter's
// backing array cannot be mutated inside f:
//   - Case 1 (leaf reader): zero stores/copies/zeros to the backing array and
//     zero calls receiving the slice (only len/cap/element loads).
//   - Case 2 (pure forwarder): zero stores/copies/zeros, zero direct element
//     loads, and at most one direct OpCall forwarding the slice unchanged.
//
// Combined with whole-program NoEscapeParamMask in IPA, this guarantees the
// caller's fresh slice literal elements cannot be overwritten before reading.
func ifaceSliceBackingUnmodified(f Func, paramVal Value) bool {
	if !f.Valid() || !paramVal.Valid() || paramVal.Op() != OpParam {
		return false
	}
	sliceIDs := map[ssa.ValueID]bool{paramVal.ID(): true}
	ptrIDs := make(map[ssa.ValueID]bool, 4)
	elemPtrIDs := make(map[ssa.ValueID]bool, 4)

	// Collect transitive slice/pointer derivations to a small fixed point.
	for changed := true; changed; {
		changed = false
		for bi := range f.NumBlocks() {
			blk := f.BlockAt(bi)
			for vi := range blk.NumValues() {
				v := f.Value(blk.ValueID(vi))
				vid := v.ID()
				switch v.Op() {
				case OpConvert, OpSliceSub:
					if !sliceIDs[vid] && v.NumArgs() >= 1 && sliceIDs[v.ArgID(0)] {
						sliceIDs[vid] = true
						changed = true
					}
				case OpPhi:
					if !sliceIDs[vid] && v.Type().Kind() == TypeSlice {
						for ai := range v.NumArgs() {
							if sliceIDs[v.ArgID(ai)] {
								sliceIDs[vid] = true
								changed = true
								break
							}
						}
					}
				case OpSlicePtr:
					if !ptrIDs[vid] && v.NumArgs() >= 1 && sliceIDs[v.ArgID(0)] {
						ptrIDs[vid] = true
						changed = true
					}
				case OpIndexAddr, OpPtrAdd:
					if !elemPtrIDs[vid] && v.NumArgs() >= 1 && (ptrIDs[v.ArgID(0)] || elemPtrIDs[v.ArgID(0)]) {
						elemPtrIDs[vid] = true
						changed = true
					}
				}
			}
		}
	}

	callUses := 0
	loadUses := 0
	for bi := range f.NumBlocks() {
		blk := f.BlockAt(bi)
		for vi := range blk.NumValues() {
			v := f.Value(blk.ValueID(vi))
			usesSlice, usesPtr, usesElem := false, false, false
			for ai := range v.NumArgs() {
				aid := v.ArgID(ai)
				if sliceIDs[aid] {
					usesSlice = true
				}
				if ptrIDs[aid] {
					usesPtr = true
				}
				if elemPtrIDs[aid] {
					usesElem = true
				}
			}
			if !usesSlice && !usesPtr && !usesElem {
				continue
			}
			switch v.Op() {
			case OpSliceLen, OpSliceCap, OpSlicePtr, OpSliceSub, OpConvert, OpPhi, OpIndexAddr, OpPtrAdd:
				continue
			case OpLoad:
				if usesElem && !usesSlice && !usesPtr && v.NumArgs() >= 1 && elemPtrIDs[v.ArgID(0)] {
					loadUses++
					continue
				}
				return false
			case OpCall:
				if usesSlice && !usesPtr && !usesElem && v.SymName() != "" {
					callUses++
					continue
				}
				return false
			default:
				return false
			}
		}
		for ci := range blk.NumControls() {
			cid := blk.Control(ci)
			if sliceIDs[cid] || ptrIDs[cid] || elemPtrIDs[cid] {
				return false
			}
		}
	}
	return callUses == 0 || (callUses == 1 && loadUses == 0)
}

func resolveIfaceSliceParam(f Func, v Value) (int, bool) {
	seen := make(map[ssa.ValueID]bool, 4)
	for v.Valid() {
		if seen[v.ID()] {
			return -1, false
		}
		seen[v.ID()] = true
		switch v.Op() {
		case OpConvert:
			if v.NumArgs() == 1 && v.Type().Kind() == TypeSlice && v.Arg(0).Type().Kind() == TypeSlice {
				v = v.Arg(0)
				continue
			}
		case OpSliceSub:
			if v.NumArgs() >= 1 {
				v = v.Arg(0)
				continue
			}
		case OpPhi:
			var next Value
			ok := true
			for ai := range v.NumArgs() {
				arg := v.Arg(ai)
				if arg.IsMemory() || arg.ID() == v.ID() {
					continue
				}
				if arg.Op() == OpSliceSub && arg.NumArgs() >= 1 && arg.ArgID(0) == v.ID() {
					continue
				}
				if !next.Valid() {
					next = arg
				} else if next.ID() != arg.ID() {
					ok = false
					break
				}
			}
			if ok && next.Valid() {
				v = next
				continue
			}
		case OpParam:
			idx := int(v.AuxInt())
			if idx >= 0 && idx < 64 && v.Type().Kind() == TypeSlice && v.Type().Elem().Kind() == TypeInterface &&
				ifaceSliceBackingUnmodified(f, v) {
				return idx, true
			}
		}
		return -1, false
	}
	return -1, false
}

func fieldParamLoadUnmodified(loadVal, baseParam Value, fieldIdx int64) bool {
	if !loadVal.Valid() || loadVal.BlockID() != 0 {
		return false
	}
	blk := loadVal.Block()
	for vi := range blk.NumValues() {
		vid := blk.ValueID(vi)
		if vid == loadVal.ID() {
			return true
		}
		v := blk.Value(vi)
		switch v.Op() {
		case OpCall, OpCallIndirect, OpIfaceCall, OpForeignCall, OpMemCopy, OpMemZero, OpAtomic:
			return false
		case OpStore:
			if v.NumArgs() < 1 {
				return false
			}
			dst := v.Arg(0)
			if dst.ID() == baseParam.ID() {
				return false
			}
			if dst.Op() == OpFieldAddr && dst.NumArgs() >= 1 && dst.ArgID(0) == baseParam.ID() {
				if dst.AuxInt() == fieldIdx {
					return false
				}
				continue
			}
			// Any other store could alias baseParam unless to a distinct local OpAlloc.
			if dst.Op() == OpSelectN && dst.NumArgs() == 1 && dst.Arg(0).Op() == OpAlloc {
				continue
			}
			return false
		}
	}
	return false
}

func resolveLocalIfaceParam(f Func, v Value) (isParam bool, paramIdx int, viaTypeAssert bool, viaSliceElem bool, fieldIdxPlus1 uint16) {
	for v.Valid() {
		switch v.Op() {
		case OpConvert:
			if v.NumArgs() == 1 && v.Type().Kind() == TypeInterface && v.Arg(0).Type().Kind() == TypeInterface {
				v = v.Arg(0)
				continue
			}
		case OpSelectN:
			if !v.IsMemory() && v.AuxInt() == 0 && v.NumArgs() == 1 {
				src := v.Arg(0)
				if src.Op() == OpMakeIface {
					v = src
					continue
				}
				if src.Op() == OpTypeAssert && src.NumArgs() >= 1 {
					viaTypeAssert = true
					v = src.Arg(0)
					continue
				}
			}
		case OpTypeAssert:
			if v.NumArgs() >= 1 {
				viaTypeAssert = true
				v = v.Arg(0)
				continue
			}
		case OpLoad:
			if v.NumArgs() >= 1 {
				addr := v.Arg(0)
				switch addr.Op() {
				case OpIndexAddr, OpPtrAdd:
					if addr.NumArgs() >= 1 && addr.Arg(0).Op() == OpSlicePtr && addr.Arg(0).NumArgs() >= 1 {
						if pIdx, ok := resolveIfaceSliceParam(f, addr.Arg(0).Arg(0)); ok {
							return true, pIdx, viaTypeAssert, true, 0
						}
					}
				case OpFieldAddr:
					if addr.NumArgs() >= 1 && addr.AuxInt() >= 0 && addr.AuxInt() < 65534 {
						base := addr.Arg(0)
						if base.Op() == OpParam {
							idx := int(base.AuxInt())
							bt := base.Type()
							if idx >= 0 && idx < 64 && bt.Valid() && bt.Kind() == TypePointer && bt.Elem().Kind() == TypeStruct &&
								fieldParamLoadUnmodified(v, base, addr.AuxInt()) {
								return true, idx, viaTypeAssert, false, uint16(addr.AuxInt() + 1)
							}
						}
					}
				}
			}
			return false, -1, false, false, 0
		case OpParam:
			idx := int(v.AuxInt())
			if idx >= 0 && idx < 64 && v.Type().Kind() == TypeInterface {
				return true, idx, viaTypeAssert, false, 0
			}
			return false, -1, false, false, 0
		}
		return false, -1, false, false, 0
	}
	return false, -1, false, false, 0
}

func resolveSingleIfaceArgVal(p *Package, arg Value, ifaceMethodSets *map[string][]string) (ParamIfaceArg, bool) {
	iv := arg
	for iv.Valid() {
		if iv.Op() == OpSelectN && !iv.IsMemory() && iv.AuxInt() == 0 && iv.NumArgs() == 1 && iv.Arg(0).Op() == OpMakeIface {
			iv = iv.Arg(0)
			continue
		}
		if iv.Op() == OpConvert && iv.NumArgs() == 1 && iv.Arg(0).Type().Kind() == TypeInterface {
			iv = iv.Arg(0)
			continue
		}
		break
	}
	if !iv.Valid() {
		return ParamIfaceArg{}, false
	}
	switch iv.Op() {
	case OpConstNil, OpConstZero:
		return ParamIfaceArg{}, true
	case OpMakeIface:
		if p != nil && p.validTypeID(iv.AuxType()) {
			srcT := p.Type(iv.AuxType())
			if srcT.Kind() != TypeInterface {
				if recv := srcT.String(); recv != "" {
					return ParamIfaceArg{ConcreteRecv: recv}, true
				}
			} else if h, reqSlots := ifaceMethodSetHash(srcT); h != "" {
				if ifaceMethodSets != nil {
					if *ifaceMethodSets == nil {
						*ifaceMethodSets = make(map[string][]string)
					}
					if _, exists := (*ifaceMethodSets)["#"+h]; !exists {
						(*ifaceMethodSets)["#"+h] = reqSlots
					}
				}
				return ParamIfaceArg{IfaceSetHash: h}, true
			}
		}
	}
	return ParamIfaceArg{}, false
}

// ResolveCallIfaceArg resolves a call-site interface or fresh slice-of-interface
// argument into a ParamIfaceArg (with ParamIdx == 0). Shared by summary
// extraction and ipa.ValueMaySuspend.
func ResolveCallIfaceArg(p *Package, f Func, callVal, arg Value, ifaceMethodSets *map[string][]string) (ParamIfaceArg, bool) {
	if !arg.Valid() || !arg.Type().Valid() {
		return ParamIfaceArg{}, false
	}
	switch arg.Type().Kind() {
	case TypeInterface:
		return resolveSingleIfaceArgVal(p, arg, ifaceMethodSets)
	case TypeSlice:
		if arg.Type().Elem().Kind() != TypeInterface {
			return ParamIfaceArg{}, false
		}
		return resolveFreshIfaceSliceArg(p, f, callVal, arg, ifaceMethodSets)
	}
	return ParamIfaceArg{}, false
}

func resolveFreshIfaceSliceArg(p *Package, f Func, callVal, arg Value, ifaceMethodSets *map[string][]string) (ParamIfaceArg, bool) {
	if arg.Op() == OpConstNil || arg.Op() == OpConstZero {
		return ParamIfaceArg{IsSliceLit: true}, true
	}
	if !f.Valid() {
		return ParamIfaceArg{}, false
	}
	var rootID ssa.ValueID
	var sliceValID ssa.ValueID
	var arrLen int64 = -1
	if arg.Op() == OpSelectN && !arg.IsMemory() && arg.AuxInt() == 0 && arg.NumArgs() == 1 && arg.Arg(0).Op() == OpSliceMake {
		sm := arg.Arg(0)
		if sm.NumArgs() < 2 || sm.Arg(0).Op() != OpConstInt || sm.Arg(1).Op() != OpConstInt {
			return ParamIfaceArg{}, false
		}
		arrLen = sm.Arg(0).AuxInt()
		if arrLen < 0 || arrLen > 32 || sm.Arg(1).AuxInt() < arrLen {
			return ParamIfaceArg{}, false
		}
		rootID = sm.ID()
		sliceValID = arg.ID()
	} else if arg.Op() == OpSliceSub && arg.NumArgs() >= 1 {
		base := arg.Arg(0)
		if base.Op() == OpSelectN && !base.IsMemory() && base.AuxInt() == 0 && base.NumArgs() == 1 && base.Arg(0).Op() == OpAlloc {
			al := base.Arg(0)
			if p != nil && p.validTypeID(al.AuxType()) {
				at := p.Type(al.AuxType())
				if at.Kind() == TypeArray && at.Elem().Kind() == TypeInterface && at.ArrayLen() >= 0 && at.ArrayLen() <= 32 {
					arrLen = at.ArrayLen()
					rootID = al.ID()
					sliceValID = arg.ID()
				}
			}
		}
	}
	if rootID == ssa.NoValue || arrLen < 0 {
		return ParamIfaceArg{}, false
	}
	if arrLen == 0 {
		return ParamIfaceArg{IsSliceLit: true}, true
	}

	// Verify the fresh slice backing array never escapes or mutates outside
	// constant-index element stores and this single call consumer.
	ptrIDs := make(map[ssa.ValueID]bool, 4)
	elemPtrIDs := make(map[ssa.ValueID]bool, arrLen)
	if arg.Op() == OpSliceSub {
		ptrIDs[arg.ArgID(0)] = true
	}
	var elemDescs []string
	callUseCount := 0
	for bi := range f.NumBlocks() {
		blk := f.BlockAt(bi)
		for vi := range blk.NumValues() {
			v := f.Value(blk.ValueID(vi))
			usesRoot := false
			usesSlice := false
			usesPtr := false
			usesElem := false
			for ai := range v.NumArgs() {
				aid := v.ArgID(ai)
				if aid == rootID {
					usesRoot = true
				}
				if aid == sliceValID {
					usesSlice = true
				}
				if ptrIDs[aid] {
					usesPtr = true
				}
				if elemPtrIDs[aid] {
					usesElem = true
				}
			}
			if !usesRoot && !usesSlice && !usesPtr && !usesElem {
				continue
			}
			switch v.Op() {
			case OpSelectN:
				if usesRoot && v.NumArgs() == 1 && v.ArgID(0) == rootID && (v.IsMemory() || v.AuxInt() == 0) {
					continue
				}
				return ParamIfaceArg{}, false
			case OpSliceSub:
				if v.ID() == sliceValID {
					continue
				}
				return ParamIfaceArg{}, false
			case OpSlicePtr:
				if usesSlice && !usesRoot && !usesPtr && !usesElem && v.NumArgs() == 1 && v.ArgID(0) == sliceValID {
					ptrIDs[v.ID()] = true
					continue
				}
				return ParamIfaceArg{}, false
			case OpIndexAddr:
				if usesPtr && !usesRoot && !usesSlice && !usesElem && v.NumArgs() == 2 && ptrIDs[v.ArgID(0)] && v.Arg(1).Op() == OpConstInt {
					idx := v.Arg(1).AuxInt()
					if idx >= 0 && idx < arrLen {
						elemPtrIDs[v.ID()] = true
						continue
					}
				}
				return ParamIfaceArg{}, false
			case OpStore:
				if usesElem && !usesRoot && !usesSlice && !usesPtr && v.NumArgs() >= 2 && elemPtrIDs[v.ArgID(0)] {
					ia, ok := resolveSingleIfaceArgVal(p, v.Arg(1), ifaceMethodSets)
					if !ok {
						return ParamIfaceArg{}, false
					}
					desc := ia.ConcreteRecv
					if desc == "" && ia.IfaceSetHash != "" {
						desc = "#" + ia.IfaceSetHash
					}
					elemDescs = append(elemDescs, desc)
					continue
				}
				return ParamIfaceArg{}, false
			case OpCall, OpCallIndirect:
				if v.ID() == callVal.ID() && usesSlice && !usesRoot && !usesPtr && !usesElem {
					callUseCount++
					continue
				}
				return ParamIfaceArg{}, false
			default:
				return ParamIfaceArg{}, false
			}
		}
		for ci := range blk.NumControls() {
			cid := blk.Control(ci)
			if cid == rootID || cid == sliceValID || ptrIDs[cid] || elemPtrIDs[cid] {
				return ParamIfaceArg{}, false
			}
		}
	}
	if callUseCount != 1 {
		return ParamIfaceArg{}, false
	}
	if len(elemDescs) > 1 {
		slices.Sort(elemDescs)
		elemDescs = slices.Compact(elemDescs)
	}
	return ParamIfaceArg{IsSliceLit: true, ElemRecvs: elemDescs}, true
}

func structHasIfaceField(t Type) bool {
	if !t.Valid() || t.Kind() != TypeStruct {
		return false
	}
	for fi := range t.NumFields() {
		if t.FieldType(fi).Kind() == TypeInterface {
			return true
		}
	}
	return false
}

// ResolveLocalStructFieldIfaceArgs inspects a pointer-to-struct argument to a
// direct call; when the pointer is a non-escaping local OpAlloc passed only to
// callVal whose interface fields are written immediately before callVal in the
// same block, it returns field-scoped ParamIfaceArg / ParamForward facts.
func ResolveLocalStructFieldIfaceArgs(
	p *Package,
	f Func,
	callVal Value,
	arg Value,
	pOut uint8,
	ifaceMethodSets *map[string][]string,
) (ifaceArgs []ParamIfaceArg, fwds []ParamForward) {
	if !f.Valid() || !arg.Valid() || !arg.Type().Valid() ||
		arg.Type().Kind() != TypePointer || !structHasIfaceField(arg.Type().Elem()) {
		return nil, nil
	}
	if arg.Op() != OpSelectN || arg.IsMemory() || arg.AuxInt() != 0 || arg.NumArgs() != 1 ||
		(arg.Arg(0).Op() != OpAlloc && arg.Arg(0).Op() != OpHeapAlloc) {
		return nil, nil
	}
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
	for vi := callPos - 1; vi >= 0; vi-- {
		v := f.Value(blk.ValueID(vi))
		switch v.Op() {
		case OpCall, OpCallIndirect, OpIfaceCall, OpForeignCall:
			return ifaceArgs, fwds
		case OpMemCopy, OpMemZero:
			if v.NumArgs() >= 1 && v.ArgID(0) == ptrID {
				return ifaceArgs, fwds
			}
		case OpStore:
			if v.NumArgs() < 2 {
				continue
			}
			if v.ArgID(0) == ptrID {
				return ifaceArgs, fwds
			}
			fIdx, okF := fieldPtrs[v.ArgID(0)]
			if !okF || seenField[fIdx] {
				continue
			}
			seenField[fIdx] = true
			val := v.Arg(1)
			if !val.Valid() || val.Type().Kind() != TypeInterface {
				continue
			}
			if ia, ok := resolveSingleIfaceArgVal(p, val, ifaceMethodSets); ok {
				ia.ParamIdx = pOut
				ia.FieldIdxPlus1 = uint16(fIdx + 1)
				ifaceArgs = append(ifaceArgs, ia)
			} else if isP, pIdx, viaTA, viaSl, srcFP1 := resolveLocalIfaceParam(f, val); isP && !viaTA {
				fwds = append(fwds, ParamForward{
					CallerParam:   uint8(pIdx),
					CalleeParam:   pOut,
					ViaSliceElem:  viaSl,
					FieldIdxPlus1: srcFP1,
					CalleeFieldP1: uint16(fIdx + 1),
				})
			}
		}
	}
	return ifaceArgs, fwds
}
