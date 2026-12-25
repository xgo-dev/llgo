package cabi

import "github.com/xgo-dev/llgo/internal/lir"

type aapcs64Classifier struct{}

func (aapcs64Classifier) Name() string { return "aapcs64" }

func (aapcs64Classifier) Matches(t Target, _ lir.CallConv) bool {
	return t.Family == FamilyAAPCS64
}

func (aapcs64Classifier) ScalarExt(t Target, kind lir.PhysKind, sign lir.IntSign) ExtAttr {
	if !t.IsDarwin {
		return ExtNone
	}
	return standardScalarExt(kind, sign)
}

func (aapcs64Classifier) ClassifyReturn(_ Target, ty Type) RetPlan {
	return classifyAAPCS64Return(ty)
}

func (aapcs64Classifier) NewState(_ Target, _ bool) CallState { return nil }

func (aapcs64Classifier) ClassifyParam(_ Target, ty Type, _ CallState) ParamPlan {
	return classifyAAPCS64Param(ty)
}

func classifyAAPCS64Param(ty Type) ParamPlan {
	base := ParamPlan{Size: ty.Size, Align: max(ty.Align, 1)}
	if elem, cnt, ok := ClassifyHFA(ty, 4); ok {
		base.Kind = PassCoerce
		base.CoerceTypes = []CoerceType{CoerceArrayOf(elem, int64(cnt))}
		base.CoerceOffsets = []int64{0}
		return base
	}
	if ty.Size <= 8 {
		base.Kind = PassCoerce
		base.CoerceTypes = []CoerceType{CoerceInt(ty.Size)}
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

func classifyAAPCS64Return(ty Type) RetPlan {
	base := RetPlan{Size: ty.Size, Align: max(ty.Align, 1)}
	if elem, cnt, ok := ClassifyHFA(ty, 4); ok {
		base.Kind = RetCoerce
		base.CoerceTypes = []CoerceType{CoerceArrayOf(elem, int64(cnt))}
		base.CoerceOffsets = []int64{0}
		return base
	}
	if ty.Size <= 8 {
		base.Kind = RetCoerce
		base.CoerceTypes = []CoerceType{CoerceInt(ty.Size)}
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
