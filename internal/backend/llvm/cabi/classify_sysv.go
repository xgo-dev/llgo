package cabi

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
func classifySysVAggregate(ty Type) ([]CoerceType, []int64, int, int, bool) {
	if ty.Size <= 0 || ty.Size > 16 {
		return nil, nil, 0, 0, false
	}
	var classes [2]sysvClass
	onlyF32 := [2]bool{true, true}
	var maxEnd [2]int64

	var walk func(cur Type, baseOff int64) bool
	walk = func(cur Type, baseOff int64) bool {
		if cur.Size == 0 {
			return true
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
			for eb := startEB; eb <= endEB; eb++ {
				classes[eb] = mergeSysV(classes[eb], sysvInteger)
				onlyF32[eb] = false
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
			classes[eb] = mergeSysV(classes[eb], sysvSSE)
			if cur.Size != 4 {
				onlyF32[eb] = false
			}
			ebEnd := baseOff + cur.Size - int64(eb*8)
			if ebEnd > maxEnd[eb] {
				maxEnd[eb] = ebEnd
			}
			return true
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
				if f.Type.Size == 0 {
					continue
				}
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

	nEB := 1
	if ty.Size > 8 {
		nEB = 2
	}
	types := make([]CoerceType, 0, nEB)
	offs := make([]int64, 0, nEB)
	needInt, needSSE := 0, 0
	for i := range nEB {
		switch classes[i] {
		case sysvMemory:
			return nil, nil, 0, 0, false
		case sysvNoClass:
			continue
		case sysvSSE:
			needSSE++
			if onlyF32[i] && maxEnd[i] <= 4 {
				types = append(types, CoerceType{Kind: CoerceF32})
			} else if onlyF32[i] {
				types = append(types, CoerceType{Kind: CoerceVec2F32})
			} else {
				types = append(types, CoerceType{Kind: CoerceF64})
			}
			offs = append(offs, int64(i*8))
		case sysvInteger:
			needInt++
			end := maxEnd[i]
			if end <= 0 {
				end = min(ty.Size-int64(i*8), 8)
			}
			types = append(types, CoerceInt(end))
			offs = append(offs, int64(i*8))
		}
	}
	if len(types) == 0 {
		return nil, nil, 0, 0, false
	}
	return types, offs, needInt, needSSE, true
}

func classifySysVAMD64Return(ty Type) RetPlan {
	base := RetPlan{Size: ty.Size, Align: max(ty.Align, 1)}
	if tys, offs, _, _, ok := classifySysVAggregate(ty); ok {
		base.Kind = RetCoerce
		base.CoerceTypes = tys
		base.CoerceOffsets = offs
		return base
	}
	base.Kind = RetSRet
	return base
}

func classifySysVAMD64Param(ty Type, regs *sysvRegState) ParamPlan {
	base := ParamPlan{Size: ty.Size, Align: max(ty.Align, 1)}
	if tys, offs, needInt, needSSE, ok := classifySysVAggregate(ty); ok {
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
	return base
}

func accountSysVDirectScalar(ty Type, regs *sysvRegState) {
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
