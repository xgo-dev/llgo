package cabi

import "github.com/xgo-dev/llgo/internal/lir"

type sysvAMD64Classifier struct{}

func (sysvAMD64Classifier) Name() string { return "sysv-amd64" }

func (sysvAMD64Classifier) Matches(t Target, _ lir.CallConv) bool {
	return t.Family == FamilySysVAMD64
}

func (sysvAMD64Classifier) ScalarExt(_ Target, kind lir.PhysKind, sign lir.IntSign) ExtAttr {
	return standardScalarExt(kind, sign)
}

func (sysvAMD64Classifier) ClassifyReturn(t Target, ty Type) RetPlan {
	return classifySysVAMD64Return(t, ty)
}

func (sysvAMD64Classifier) NewState(_ Target, hasSRet bool) CallState {
	st := newSysVRegState(hasSRet)
	return &st
}

func (sysvAMD64Classifier) ClassifyParam(t Target, ty Type, state CallState) ParamPlan {
	var regs *sysvRegState
	if state != nil {
		regs, _ = state.(*sysvRegState)
	}
	return classifySysVAMD64Param(t, ty, regs)
}

type sysvClass uint8

const (
	sysvNoClass sysvClass = iota
	sysvSSE
	sysvInteger
	sysvMemory
)

func mergeSysV(a, b sysvClass) sysvClass {
	if a == b {
		return a
	}
	if a == sysvNoClass {
		return b
	}
	if b == sysvNoClass {
		return a
	}
	if a == sysvMemory || b == sysvMemory {
		return sysvMemory
	}
	if a == sysvInteger || b == sysvInteger {
		return sysvInteger
	}
	return sysvSSE
}

type sysvRegState struct {
	freeInt int
	freeSSE int
}

func newSysVRegState(hasSRet bool) sysvRegState {
	st := sysvRegState{freeInt: 6, freeSSE: 8}
	if hasSRet {
		st.freeInt--
	}
	return st
}

// classifySysVAggregate implements System V AMD64 ABI eightbyte classification
// for aggregates <= 16 bytes, returning coerced LLVM chunk types, their byte
// offsets, and the required (intRegs, sseRegs) counts.
func classifySysVAggregate(t Target, ty Type) ([]CoerceType, []int64, int, int, bool) {
	if ty.Size <= 0 || ty.Size > 16 {
		return nil, nil, 0, 0, false
	}
	var classes [2]sysvClass
	onlyF32 := [2]bool{true, true}
	var maxEnd [2]int64
	var leafCount [2]int
	var singleLeaf [2]CoerceType
	var wholeVec CoerceType
	hasWholeVec := false
	totalLeaves := 0

	var checkZeroSizedAlign func(cur Type, baseOff int64) bool
	checkZeroSizedAlign = func(cur Type, baseOff int64) bool {
		if cur.Align > 1 && baseOff%cur.Align != 0 {
			return false
		}
		switch cur.Kind {
		case KindArray:
			if cur.Elem != nil {
				return checkZeroSizedAlign(*cur.Elem, baseOff)
			}
		case KindStruct:
			for _, f := range cur.Fields {
				if !checkZeroSizedAlign(f.Type, baseOff+f.Offset) {
					return false
				}
			}
		}
		return true
	}

	var checkZeroSizedAlign func(cur Type, baseOff int64) bool
	checkZeroSizedAlign = func(cur Type, baseOff int64) bool {
		if cur.Align > 1 && baseOff%cur.Align != 0 {
			return false
		}
		switch cur.Kind {
		case KindArray:
			if cur.Elem != nil {
				return checkZeroSizedAlign(*cur.Elem, baseOff)
			}
		case KindStruct:
			for _, f := range cur.Fields {
				if !checkZeroSizedAlign(f.Type, baseOff+f.Offset) {
					return false
				}
			}
		}
		return true
	}

	var walk func(cur Type, baseOff int64) bool
	walk = func(cur Type, baseOff int64) bool {
		if cur.Size == 0 {
			return checkZeroSizedAlign(cur, baseOff)
		}
		switch cur.Kind {
		case KindInt, KindPtr:
			if cur.Align > 1 && baseOff%cur.Align != 0 {
				return false
			}
			startEB := int(baseOff / 8)
			endEB := int((baseOff + cur.Size - 1) / 8)
			if endEB > 1 {
				return false
			}
			totalLeaves++
			ct := CoerceExactInt(cur.Size)
			if cur.Kind == KindPtr {
				ct = CoerceType{Kind: CoercePtr}
			}
			for eb := startEB; eb <= endEB; eb++ {
				classes[eb] = mergeSysV(classes[eb], sysvInteger)
				onlyF32[eb] = false
				leafCount[eb]++
				if leafCount[eb] == 1 {
					singleLeaf[eb] = ct
				}
				ebEnd := min(baseOff+cur.Size-int64(eb*8), 8)
				if ebEnd > maxEnd[eb] {
					maxEnd[eb] = ebEnd
				}
			}
			return true
		case KindFloat:
			if cur.Align > 1 && baseOff%cur.Align != 0 {
				return false
			}
			eb := int(baseOff / 8)
			if eb > 1 || (baseOff+cur.Size-1)/8 != int64(eb) {
				return false
			}
			totalLeaves++
			classes[eb] = mergeSysV(classes[eb], sysvSSE)
			ct := CoerceType{Kind: CoerceF64}
			if cur.Size == 4 {
				ct = CoerceType{Kind: CoerceF32}
			} else {
				onlyF32[eb] = false
			}
			leafCount[eb]++
			if leafCount[eb] == 1 {
				singleLeaf[eb] = ct
			}
			ebEnd := baseOff + cur.Size - int64(eb*8)
			if ebEnd > maxEnd[eb] {
				maxEnd[eb] = ebEnd
			}
			return true
		case KindVector:
			if cur.Align > 1 && baseOff%cur.Align != 0 {
				return false
			}
			if cur.Elem == nil || cur.Length <= 0 {
				return false
			}
			ek, ok := scalarCoerceKind(*cur.Elem)
			if !ok {
				return false
			}
			totalLeaves++
			if cur.Size == 16 && baseOff == 0 && ty.Size == 16 {
				// 128-bit vector leaf occupies SSE + SSEUP in one XMM register.
				hasWholeVec = true
				wholeVec = CoerceVectorOf(ek, cur.Length)
				classes[0] = mergeSysV(classes[0], sysvSSE)
				classes[1] = mergeSysV(classes[1], sysvSSE)
				onlyF32[0], onlyF32[1] = false, false
				leafCount[0]++
				leafCount[1]++
				maxEnd[0], maxEnd[1] = 8, 8
				return true
			}
			if cur.Size <= 8 {
				eb := int(baseOff / 8)
				if eb > 1 || (baseOff+cur.Size-1)/8 != int64(eb) {
					return false
				}
				classes[eb] = mergeSysV(classes[eb], sysvSSE)
				onlyF32[eb] = false
				leafCount[eb]++
				if leafCount[eb] == 1 {
					singleLeaf[eb] = CoerceType{Kind: CoerceF64}
				}
				ebEnd := baseOff + cur.Size - int64(eb*8)
				if ebEnd > maxEnd[eb] {
					maxEnd[eb] = ebEnd
				}
				return true
			}
			return false
		case KindArray:
			if cur.Elem == nil {
				return false
			}
			for i := int64(0); i < cur.Length; i++ {
				if !walk(*cur.Elem, baseOff+i*cur.Elem.Size) {
					return false
				}
			}
			return true
		case KindStruct:
			for _, f := range cur.Fields {
				if !walk(f.Type, baseOff+f.Offset) {
					return false
				}
			}
			return true
		default:
			return false
		}
	}

	if !walk(ty, 0) {
		return nil, nil, 0, 0, false
	}

	if hasWholeVec && totalLeaves == 1 {
		return []CoerceType{wholeVec}, []int64{0}, 0, 1, true
	}

	nEB := 1
	if ty.Size > 8 {
		nEB = 2
	}
	activeEBs := 0
	for i := range nEB {
		if classes[i] == sysvMemory {
			return nil, nil, 0, 0, false
		}
		if classes[i] != sysvNoClass {
			activeEBs++
		}
	}
	if activeEBs == 0 {
		return nil, nil, 0, 0, false
	}

	types := make([]CoerceType, 0, activeEBs)
	offs := make([]int64, 0, activeEBs)
	needInt, needSSE := 0, 0
	effAlign := min(max(ty.Align, 1), 8)
	for i := range nEB {
		switch classes[i] {
		case sysvNoClass:
			continue
		case sysvSSE:
			needSSE++
			if leafCount[i] == 1 {
				types = append(types, singleLeaf[i])
			} else if onlyF32[i] && maxEnd[i] <= 4 {
				types = append(types, CoerceType{Kind: CoerceF32})
			} else if onlyF32[i] {
				types = append(types, CoerceType{Kind: CoerceVec2F32})
			} else {
				types = append(types, CoerceType{Kind: CoerceF64})
			}
			offs = append(offs, int64(i*8))
		case sysvInteger:
			needInt++
			if leafCount[i] == 1 {
				types = append(types, singleLeaf[i])
			} else if i == 0 && activeEBs == 2 {
				types = append(types, CoerceType{Kind: CoerceI64})
			} else {
				end := maxEnd[i]
				if end <= 0 {
					end = min(ty.Size-int64(i*8), 8)
				}
				n := min(alignUp(end, effAlign), 8)
				types = append(types, CoerceExactInt(n))
			}
			offs = append(offs, int64(i*8))
		}
	}
	if len(types) == 0 {
		return nil, nil, 0, 0, false
	}
	if len(types) == 2 {
		// Ensure {types[0], types[1]} places the second register chunk at byte 8
		// while preserving the first chunk's INTEGER vs SSE class.
		if alignUp(types[0].Size(t.AddrSize), types[1].Align(t)) < 8 {
			if types[0].Kind == CoerceF32 {
				types[0] = CoerceType{Kind: CoerceF64}
			} else {
				types[0] = CoerceType{Kind: CoerceI64}
			}
		}
	}
	return types, offs, needInt, needSSE, true
}

func classifySysVAMD64Return(t Target, ty Type) RetPlan {
	base := RetPlan{Size: ty.Size, Align: max(ty.Align, 1)}
	if tys, offs, _, _, ok := classifySysVAggregate(t, ty); ok {
		base.Kind = RetCoerce
		base.CoerceTypes = tys
		base.CoerceOffsets = offs
		return base
	}
	base.Kind = RetSRet
	return base
}

func classifySysVAMD64Param(t Target, ty Type, regs *sysvRegState) ParamPlan {
	base := ParamPlan{Size: ty.Size, Align: max(ty.Align, 1)}
	if tys, offs, needInt, needSSE, ok := classifySysVAggregate(t, ty); ok {
		if regs == nil || (needInt <= regs.freeInt && needSSE <= regs.freeSSE) {
			if regs != nil {
				regs.freeInt -= needInt
				regs.freeSSE -= needSSE
			}
			base.Kind = PassCoerce
			base.CoerceTypes = tys
			base.CoerceOffsets = offs
			return base
		}
	}
	base.Kind = PassByVal
	// SysV AMD64 stack argument slots are always at least 8-byte aligned.
	base.Align = max(ty.Align, 8)
	return base
}

func (regs *sysvRegState) AccountDirectScalar(ty Type) {
	if regs == nil {
		return
	}
	switch ty.Kind {
	case KindInt, KindPtr:
		if regs.freeInt > 0 {
			regs.freeInt--
		}
	case KindFloat, KindVector:
		if regs.freeSSE > 0 {
			regs.freeSSE--
		}
	}
}
