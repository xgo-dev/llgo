package cabi

import "github.com/xgo-dev/llgo/internal/lir"

type arm32Classifier struct{}

func (arm32Classifier) Name() string { return "arm32" }

func (arm32Classifier) Matches(t Target, _ lir.CallConv) bool {
	return t.Family == FamilyARM32
}

func (arm32Classifier) ScalarExt(_ Target, kind lir.PhysKind, sign lir.IntSign) ExtAttr {
	return standardScalarExt(kind, sign)
}

func (arm32Classifier) ClassifyReturn(t Target, ty Type) RetPlan {
	return classifyARM32Return(t, ty)
}

func (arm32Classifier) NewState(_ Target, _ bool) CallState { return nil }

func (arm32Classifier) ClassifyParam(t Target, ty Type, _ CallState) ParamPlan {
	return classifyARM32Param(t, ty)
}

type riscv32Classifier struct{}

func (riscv32Classifier) Name() string { return "riscv32" }

func (riscv32Classifier) Matches(t Target, _ lir.CallConv) bool {
	return t.Family == FamilyRISCV32
}

func (riscv32Classifier) ScalarExt(_ Target, kind lir.PhysKind, sign lir.IntSign) ExtAttr {
	return standardScalarExt(kind, sign)
}

func (riscv32Classifier) ClassifyReturn(_ Target, ty Type) RetPlan {
	return classifyRISCV32Return(ty)
}

func (riscv32Classifier) NewState(_ Target, _ bool) CallState { return nil }

func (riscv32Classifier) ClassifyParam(_ Target, ty Type, _ CallState) ParamPlan {
	return classifyRISCV32Param(ty)
}

type riscv64Classifier struct{}

func (riscv64Classifier) Name() string { return "riscv64" }

func (riscv64Classifier) Matches(t Target, _ lir.CallConv) bool {
	return t.Family == FamilyRISCV64
}

func (riscv64Classifier) ScalarExt(_ Target, kind lir.PhysKind, sign lir.IntSign) ExtAttr {
	if kind == lir.PhysI32 {
		return ExtSignExt
	}
	return standardScalarExt(kind, sign)
}

func (riscv64Classifier) ClassifyReturn(t Target, ty Type) RetPlan {
	return classifyRISCV64Return(t, ty)
}

func (riscv64Classifier) NewState(_ Target, _ bool) CallState { return nil }

func (riscv64Classifier) ClassifyParam(t Target, ty Type, _ CallState) ParamPlan {
	return classifyRISCV64Param(t, ty)
}

type wasmClassifier struct{}

func (wasmClassifier) Name() string { return "wasm" }

func (wasmClassifier) Matches(t Target, _ lir.CallConv) bool {
	return t.Family == FamilyWasm
}

func (wasmClassifier) ScalarExt(_ Target, kind lir.PhysKind, sign lir.IntSign) ExtAttr {
	return standardScalarExt(kind, sign)
}

func (wasmClassifier) ClassifyReturn(_ Target, ty Type) RetPlan {
	return classifyWasmReturn(ty)
}

func (wasmClassifier) NewState(_ Target, _ bool) CallState { return nil }

func (wasmClassifier) ClassifyParam(_ Target, ty Type, _ CallState) ParamPlan {
	return classifyWasmParam(ty)
}

func classifyARM32Param(t Target, ty Type) ParamPlan {
	base := ParamPlan{Size: ty.Size, Align: max(ty.Align, 1)}
	if t.IsHardFloat {
		if elem, cnt, ok := ClassifyHFA(ty, 4); ok {
			base.Kind = PassCoerce
			base.CoerceTypes = []CoerceType{CoerceArrayOf(elem, int64(cnt))}
			base.CoerceOffsets = []int64{0}
			return base
		}
	}
	if ty.Size <= 64 {
		base.Kind = PassCoerce
		base.CoerceOffsets = []int64{0}
		if ty.Align >= 8 && ty.Size%8 == 0 {
			base.CoerceTypes = []CoerceType{CoerceArrayOf(CoerceI64, ty.Size/8)}
		} else if ty.Size <= 4 {
			base.CoerceTypes = []CoerceType{{Kind: CoerceI32}}
		} else {
			base.CoerceTypes = []CoerceType{CoerceArrayOf(CoerceI32, (ty.Size+3)/4)}
		}
		return base
	}
	base.Kind = PassByVal
	return base
}

func classifyARM32Return(t Target, ty Type) RetPlan {
	base := RetPlan{Size: ty.Size, Align: max(ty.Align, 1)}
	if t.IsHardFloat {
		if elem, cnt, ok := ClassifyHFA(ty, 4); ok {
			base.Kind = RetCoerce
			base.CoerceTypes = []CoerceType{CoerceArrayOf(elem, int64(cnt))}
			base.CoerceOffsets = []int64{0}
			return base
		}
	}
	if ty.Size <= 4 {
		base.Kind = RetCoerce
		base.CoerceTypes = []CoerceType{{Kind: CoerceI32}}
		base.CoerceOffsets = []int64{0}
		return base
	}
	base.Kind = RetSRet
	return base
}

type riscvLeaf struct {
	offset int64
	ct     CoerceType
	isFP   bool
}

// classifyRISCV64HardwareFP implements the RISC-V LP64D hardware floating-point
// aggregate flattening rule (at most 2 scalar fields with at least one float/double).
func classifyRISCV64HardwareFP(ty Type) ([]CoerceType, []int64, bool) {
	if ty.Kind != KindStruct || ty.Size <= 0 || ty.Size > 16 {
		return nil, nil, false
	}
	var leaves []riscvLeaf
	var walk func(cur Type, baseOff int64) bool
	walk = func(cur Type, baseOff int64) bool {
		if cur.Size == 0 {
			return true
		}
		switch cur.Kind {
		case KindFloat:
			if len(leaves) >= 2 || (cur.Size != 4 && cur.Size != 8) {
				return false
			}
			ct := CoerceType{Kind: CoerceF64}
			if cur.Size == 4 {
				ct = CoerceType{Kind: CoerceF32}
			}
			leaves = append(leaves, riscvLeaf{offset: baseOff, ct: ct, isFP: true})
			return true
		case KindInt:
			if len(leaves) >= 2 || cur.Size > 8 {
				return false
			}
			leaves = append(leaves, riscvLeaf{offset: baseOff, ct: CoerceInt(cur.Size), isFP: false})
			return true
		case KindPtr:
			if len(leaves) >= 2 {
				return false
			}
			leaves = append(leaves, riscvLeaf{offset: baseOff, ct: CoerceType{Kind: CoercePtr}, isFP: false})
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
		case KindArray:
			if cur.Elem == nil || cur.Length <= 0 {
				return true
			}
			for i := int64(0); i < cur.Length; i++ {
				if !walk(*cur.Elem, baseOff+i*cur.Elem.Size) {
					return false
				}
			}
			return true
		default:
			return false
		}
	}
	if !walk(ty, 0) || len(leaves) == 0 || len(leaves) > 2 {
		return nil, nil, false
	}
	hasFP := false
	for _, lf := range leaves {
		if lf.isFP {
			hasFP = true
		}
	}
	if !hasFP {
		return nil, nil, false
	}
	types := make([]CoerceType, len(leaves))
	offs := make([]int64, len(leaves))
	for i, lf := range leaves {
		types[i] = lf.ct
		offs[i] = lf.offset
	}
	return types, offs, true
}

func classifyRISCV64Param(t Target, ty Type) ParamPlan {
	base := ParamPlan{Size: ty.Size, Align: max(ty.Align, 1)}
	if t.IsHardFloat {
		if tys, offs, ok := classifyRISCV64HardwareFP(ty); ok {
			base.Kind = PassCoerce
			base.CoerceTypes = tys
			base.CoerceOffsets = offs
			return base
		}
	}
	if ty.Size <= 8 {
		base.Kind = PassCoerce
		base.CoerceTypes = []CoerceType{{Kind: CoerceI64}}
		base.CoerceOffsets = []int64{0}
		return base
	}
	if ty.Size <= 16 {
		base.Kind = PassCoerce
		base.CoerceTypes = []CoerceType{CoerceArrayOf(CoerceI64, 2)}
		base.CoerceOffsets = []int64{0}
		return base
	}
	base.Kind = PassIndirect
	return base
}

func classifyRISCV64Return(t Target, ty Type) RetPlan {
	base := RetPlan{Size: ty.Size, Align: max(ty.Align, 1)}
	if t.IsHardFloat {
		if tys, offs, ok := classifyRISCV64HardwareFP(ty); ok {
			base.Kind = RetCoerce
			base.CoerceTypes = tys
			base.CoerceOffsets = offs
			return base
		}
	}
	if ty.Size <= 8 {
		base.Kind = RetCoerce
		base.CoerceTypes = []CoerceType{{Kind: CoerceI64}}
		base.CoerceOffsets = []int64{0}
		return base
	}
	if ty.Size <= 16 {
		base.Kind = RetCoerce
		base.CoerceTypes = []CoerceType{CoerceArrayOf(CoerceI64, 2)}
		base.CoerceOffsets = []int64{0}
		return base
	}
	base.Kind = RetSRet
	return base
}

func classifyRISCV32Param(ty Type) ParamPlan {
	base := ParamPlan{Size: ty.Size, Align: max(ty.Align, 1)}
	if ty.Size <= 4 {
		base.Kind = PassCoerce
		base.CoerceTypes = []CoerceType{{Kind: CoerceI32}}
		base.CoerceOffsets = []int64{0}
		return base
	}
	if ty.Size <= 8 {
		base.Kind = PassCoerce
		base.CoerceTypes = []CoerceType{CoerceArrayOf(CoerceI32, 2)}
		base.CoerceOffsets = []int64{0}
		return base
	}
	base.Kind = PassIndirect
	return base
}

func classifyRISCV32Return(ty Type) RetPlan {
	base := RetPlan{Size: ty.Size, Align: max(ty.Align, 1)}
	if ty.Size <= 4 {
		base.Kind = RetCoerce
		base.CoerceTypes = []CoerceType{{Kind: CoerceI32}}
		base.CoerceOffsets = []int64{0}
		return base
	}
	if ty.Size <= 8 {
		base.Kind = RetCoerce
		base.CoerceTypes = []CoerceType{CoerceArrayOf(CoerceI32, 2)}
		base.CoerceOffsets = []int64{0}
		return base
	}
	base.Kind = RetSRet
	return base
}

func classifySingleScalarWasm(ty Type) (CoerceType, bool) {
	switch ty.Kind {
	case KindInt:
		return CoerceInt(ty.Size), true
	case KindPtr:
		return CoerceType{Kind: CoercePtr}, true
	case KindFloat:
		if ty.Size == 4 {
			return CoerceType{Kind: CoerceF32}, true
		}
		return CoerceType{Kind: CoerceF64}, true
	case KindStruct:
		var found *Field
		for i := range ty.Fields {
			if ty.Fields[i].Type.Size == 0 {
				continue
			}
			if found != nil {
				return CoerceType{}, false
			}
			found = &ty.Fields[i]
		}
		if found != nil && found.Offset == 0 && found.Type.Size == ty.Size {
			return classifySingleScalarWasm(found.Type)
		}
		return CoerceType{}, false
	case KindArray:
		if ty.Length == 1 && ty.Elem != nil {
			return classifySingleScalarWasm(*ty.Elem)
		}
		return CoerceType{}, false
	default:
		return CoerceType{}, false
	}
}

func classifyWasmParam(ty Type) ParamPlan {
	base := ParamPlan{Size: ty.Size, Align: max(ty.Align, 1)}
	if ct, ok := classifySingleScalarWasm(ty); ok {
		base.Kind = PassCoerce
		base.CoerceTypes = []CoerceType{ct}
		base.CoerceOffsets = []int64{0}
		return base
	}
	base.Kind = PassByVal
	return base
}

func classifyWasmReturn(ty Type) RetPlan {
	base := RetPlan{Size: ty.Size, Align: max(ty.Align, 1)}
	if ct, ok := classifySingleScalarWasm(ty); ok {
		base.Kind = RetCoerce
		base.CoerceTypes = []CoerceType{ct}
		base.CoerceOffsets = []int64{0}
		return base
	}
	base.Kind = RetSRet
	return base
}

type avrClassifier struct{}

func (avrClassifier) Name() string { return "avr" }

func (avrClassifier) Matches(t Target, _ lir.CallConv) bool {
	return t.Family == FamilyAVR
}

func (avrClassifier) ScalarExt(_ Target, kind lir.PhysKind, sign lir.IntSign) ExtAttr {
	// AVR C int is 16-bit: only i1 and i8 carry extension attributes.
	switch kind {
	case lir.PhysI1:
		return ExtZeroExt
	case lir.PhysI8:
		if sign == lir.SignSigned {
			return ExtSignExt
		}
		if sign == lir.SignUnsigned {
			return ExtZeroExt
		}
	}
	return ExtNone
}

func avrSmallCoerce(sz int64) CoerceType {
	switch sz {
	case 1, 2, 4, 8:
		return CoerceInt(sz)
	default:
		return CoerceArrayOf(CoerceI8, sz)
	}
}

func (avrClassifier) ClassifyReturn(t Target, ty Type) RetPlan {
	base := RetPlan{Size: ty.Size, Align: max(ty.Align, 1)}
	maxRetBytes := int64(8)
	if t.AVRReducedTiny {
		maxRetBytes = 4
	}
	if ty.Size <= maxRetBytes {
		base.Kind = RetCoerce
		base.CoerceTypes = []CoerceType{avrSmallCoerce(ty.Size)}
		base.CoerceOffsets = []int64{0}
		return base
	}
	base.Kind = RetSRet
	return base
}

func (avrClassifier) NewState(_ Target, _ bool) CallState { return nil }

func avrFieldCoerce(ty Type) CoerceType {
	switch ty.Kind {
	case KindInt:
		return CoerceInt(ty.Size)
	case KindFloat:
		if ty.PhysKind == lir.PhysF32 {
			return CoerceType{Kind: CoerceF32}
		}
		return CoerceType{Kind: CoerceF64}
	case KindPtr:
		return CoerceType{Kind: CoercePtr}
	case KindArray:
		if ty.Elem != nil && ty.Length > 0 {
			switch ty.Elem.Kind {
			case KindInt:
				return CoerceArrayOf(CoerceInt(ty.Elem.Size).Kind, ty.Length)
			case KindFloat:
				if ty.Elem.PhysKind == lir.PhysF32 {
					return CoerceArrayOf(CoerceF32, ty.Length)
				}
				return CoerceArrayOf(CoerceF64, ty.Length)
			case KindPtr:
				return CoerceArrayOf(CoercePtr, ty.Length)
			}
		}
		return CoerceArrayOf(CoerceI8, ty.Size)
	case KindStruct:
		if len(ty.Fields) == 1 && ty.Fields[0].Offset == 0 && ty.Fields[0].Type.Size == ty.Size {
			return avrFieldCoerce(ty.Fields[0].Type)
		}
		if len(ty.Fields) > 1 {
			first := avrFieldCoerce(ty.Fields[0].Type)
			if first.Kind != CoerceArray {
				same := true
				elemSz := ty.Fields[0].Type.Size
				for i, f := range ty.Fields {
					if f.Offset != int64(i)*elemSz || avrFieldCoerce(f.Type) != first {
						same = false
						break
					}
				}
				if same && int64(len(ty.Fields))*elemSz == ty.Size {
					return CoerceArrayOf(first.Kind, int64(len(ty.Fields)))
				}
			}
		}
		return CoerceArrayOf(CoerceI8, ty.Size)
	default:
		return CoerceArrayOf(CoerceI8, ty.Size)
	}
}

func (avrClassifier) ClassifyParam(_ Target, ty Type, _ CallState) ParamPlan {
	base := ParamPlan{Size: ty.Size, Align: max(ty.Align, 1)}
	// Clang's AVR ABI (DefaultABIInfo) never emits byval and has no 8-byte
	// parameter cutoff: top-level struct fields are expanded one level and
	// arrays are passed directly as [N x elem].
	if ty.Kind == KindStruct && len(ty.Fields) > 0 {
		tys := make([]CoerceType, 0, len(ty.Fields))
		offs := make([]int64, 0, len(ty.Fields))
		for _, f := range ty.Fields {
			if f.Type.Size == 0 {
				continue
			}
			tys = append(tys, avrFieldCoerce(f.Type))
			offs = append(offs, f.Offset)
		}
		if len(tys) == 0 {
			base.Kind = PassIgnore
			return base
		}
		base.Kind = PassCoerce
		base.CoerceTypes = tys
		base.CoerceOffsets = offs
		return base
	}
	base.Kind = PassCoerce
	base.CoerceTypes = []CoerceType{avrFieldCoerce(ty)}
	base.CoerceOffsets = []int64{0}
	return base
}
