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

func (aapcs64Classifier) ClassifyParam(t Target, ty Type, _ CallState) ParamPlan {
	return classifyAAPCS64Param(t, ty)
}

func aapcs64HFAStackAlign(t Target, ty Type) int64 {
	// AAPCS64 C.4: non-Darwin, non-Windows targets align spilled HFA/HVA stack
	// arguments to at least 8 bytes, or 16 bytes for naturally 16-byte-aligned
	// aggregates, capped at 16.
	if t.IsDarwin || t.IsWindows {
		return 0
	}
	if ty.Align >= 16 {
		return 16
	}
	return 8
}

func classifyAAPCS64Param(t Target, ty Type) ParamPlan {
	base := ParamPlan{Size: ty.Size, Align: max(ty.Align, 1)}
	if elem, cnt, ok := ClassifyHFA(ty, 4); ok {
		base.Kind = PassCoerce
		base.CoerceTypes = []CoerceType{CoerceExactArrayOf(elem, int64(cnt))}
		base.CoerceOffsets = []int64{0}
		base.StackAlign = aapcs64HFAStackAlign(t, ty)
		return base
	}
	if elem, lanes, cnt, ok := ClassifyHVA(ty, 4); ok {
		base.Kind = PassCoerce
		base.CoerceTypes = []CoerceType{CoerceVectorArrayOf(elem, lanes, int64(cnt))}
		base.CoerceOffsets = []int64{0}
		base.StackAlign = aapcs64HFAStackAlign(t, ty)
		return base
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

func classifyAAPCS64Return(ty Type) RetPlan {
	base := RetPlan{Size: ty.Size, Align: max(ty.Align, 1)}
	if elem, cnt, ok := ClassifyHFA(ty, 4); ok {
		base.Kind = RetCoerce
		base.CoerceTypes = []CoerceType{CoerceExactArrayOf(elem, int64(cnt))}
		base.CoerceOffsets = []int64{0}
		return base
	}
	if elem, lanes, cnt, ok := ClassifyHVA(ty, 4); ok {
		base.Kind = RetCoerce
		base.CoerceTypes = []CoerceType{CoerceVectorArrayOf(elem, lanes, int64(cnt))}
		base.CoerceOffsets = []int64{0}
		return base
	}
	if ty.Size <= 8 {
		base.Kind = RetCoerce
		base.CoerceTypes = []CoerceType{CoerceExactInt(ty.Size)}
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
