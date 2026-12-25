package cabi

import "github.com/xgo-dev/llgo/internal/lir"

type win64Classifier struct{}

func (win64Classifier) Name() string { return "win64" }

func (win64Classifier) Matches(t Target, _ lir.CallConv) bool {
	return t.Family == FamilyWin64
}

func (win64Classifier) ScalarExt(_ Target, kind lir.PhysKind, _ lir.IntSign) ExtAttr {
	if kind == lir.PhysI1 {
		return ExtZeroExt
	}
	return ExtNone
}

func (win64Classifier) ClassifyReturn(_ Target, ty Type) RetPlan {
	return classifyWin64Return(ty)
}

func (win64Classifier) NewState(_ Target, _ bool) CallState { return nil }

func (win64Classifier) ClassifyParam(_ Target, ty Type, _ CallState) ParamPlan {
	return classifyWin64Param(ty)
}

func classifyWin64Param(ty Type) ParamPlan {
	base := ParamPlan{Size: ty.Size, Align: max(ty.Align, 1)}
	switch ty.Size {
	case 1, 2, 4, 8:
		base.Kind = PassCoerce
		base.CoerceTypes = []CoerceType{CoerceInt(ty.Size)}
		base.CoerceOffsets = []int64{0}
		return base
	default:
		base.Kind = PassIndirect
		return base
	}
}

func classifyWin64Return(ty Type) RetPlan {
	base := RetPlan{Size: ty.Size, Align: max(ty.Align, 1)}
	switch ty.Size {
	case 1, 2, 4, 8:
		base.Kind = RetCoerce
		base.CoerceTypes = []CoerceType{CoerceInt(ty.Size)}
		base.CoerceOffsets = []int64{0}
		return base
	default:
		base.Kind = RetSRet
		return base
	}
}
