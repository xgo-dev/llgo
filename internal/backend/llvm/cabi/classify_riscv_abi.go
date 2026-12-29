package cabi

import "github.com/xgo-dev/llgo/internal/lir"

type riscv32Classifier struct{}

func (riscv32Classifier) Name() string { return "riscv32" }

func (riscv32Classifier) Matches(t Target, _ lir.CallConv) bool {
	return t.Family == FamilyRISCV32
}

func (riscv32Classifier) ScalarExt(_ Target, kind lir.PhysKind, sign lir.IntSign) ExtAttr {
	return standardScalarExt(kind, sign)
}

func (riscv32Classifier) ClassifyReturn(t Target, ty Type) RetPlan {
	return classifyRISCV32Return(t, ty)
}

func (riscv32Classifier) NewState(_ Target, _ bool) CallState { return nil }

func (riscv32Classifier) ClassifyParam(t Target, ty Type, _ CallState) ParamPlan {
	return classifyRISCV32Param(t, ty)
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

type riscvLeaf struct {
	offset int64
	ct     CoerceType
	isFP   bool
}

// classifyRISCVHardwareFP implements the RISC-V psABI hardware floating-point
// aggregate flattening rule across ilp32f/ilp32d and lp64f/lp64d:
// at most 2 non-empty scalar leaves with at least one FP leaf <= FLEN and any
// accompanying integer leaf <= XLEN. Pointer leaves are explicitly excluded by
// the RISC-V psABI hardware-FP rule and fall back to integer register/indirect
// classification.
func classifyRISCVHardwareFP(ty Type, xlen, flen int64) ([]CoerceType, []int64, bool) {
	if flen <= 0 || ty.Size <= 0 || (ty.Kind != KindStruct && ty.Kind != KindArray) {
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
			if len(leaves) >= 2 || (cur.Size != 4 && cur.Size != 8) || cur.Size > flen {
				return false
			}
			ct := CoerceType{Kind: CoerceF64}
			if cur.Size == 4 {
				ct = CoerceType{Kind: CoerceF32}
			}
			leaves = append(leaves, riscvLeaf{offset: baseOff, ct: ct, isFP: true})
			return true
		case KindInt:
			if len(leaves) >= 2 || cur.Size > xlen {
				return false
			}
			leaves = append(leaves, riscvLeaf{offset: baseOff, ct: CoerceInt(cur.Size), isFP: false})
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
	if t.RISCVFLen > 0 {
		if tys, offs, ok := classifyRISCVHardwareFP(ty, 8, t.RISCVFLen); ok {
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
	if t.RISCVFLen > 0 {
		if tys, offs, ok := classifyRISCVHardwareFP(ty, 8, t.RISCVFLen); ok {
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

func classifyRISCV32Param(t Target, ty Type) ParamPlan {
	base := ParamPlan{Size: ty.Size, Align: max(ty.Align, 1)}
	if t.RISCVFLen > 0 {
		if tys, offs, ok := classifyRISCVHardwareFP(ty, 4, t.RISCVFLen); ok {
			base.Kind = PassCoerce
			base.CoerceTypes = tys
			base.CoerceOffsets = offs
			return base
		}
	}
	if ty.Size <= 4 {
		base.Kind = PassCoerce
		base.CoerceTypes = []CoerceType{{Kind: CoerceI32}}
		base.CoerceOffsets = []int64{0}
		return base
	}
	if ty.Size <= 8 {
		base.Kind = PassCoerce
		if ty.Align >= 8 {
			// 2*XLEN-aligned 8-byte aggregates require an aligned even-odd GPR pair.
			base.CoerceTypes = []CoerceType{{Kind: CoerceI64}}
		} else {
			base.CoerceTypes = []CoerceType{CoerceArrayOf(CoerceI32, 2)}
		}
		base.CoerceOffsets = []int64{0}
		return base
	}
	base.Kind = PassIndirect
	return base
}

func classifyRISCV32Return(t Target, ty Type) RetPlan {
	base := RetPlan{Size: ty.Size, Align: max(ty.Align, 1)}
	if t.RISCVFLen > 0 {
		if tys, offs, ok := classifyRISCVHardwareFP(ty, 4, t.RISCVFLen); ok {
			base.Kind = RetCoerce
			base.CoerceTypes = tys
			base.CoerceOffsets = offs
			return base
		}
	}
	if ty.Size <= 4 {
		base.Kind = RetCoerce
		base.CoerceTypes = []CoerceType{{Kind: CoerceI32}}
		base.CoerceOffsets = []int64{0}
		return base
	}
	if ty.Size <= 8 {
		base.Kind = RetCoerce
		if ty.Align >= 8 {
			base.CoerceTypes = []CoerceType{{Kind: CoerceI64}}
		} else {
			base.CoerceTypes = []CoerceType{CoerceArrayOf(CoerceI32, 2)}
		}
		base.CoerceOffsets = []int64{0}
		return base
	}
	base.Kind = RetSRet
	return base
}
