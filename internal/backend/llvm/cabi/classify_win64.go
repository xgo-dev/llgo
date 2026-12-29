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

func (win64Classifier) ClassifyEmptyReturn(t Target, _ Type) RetPlan {
	if t.IsMinGW {
		return RetPlan{Kind: RetSRet, Size: 1, Align: 1}
	}
	// MSVC models empty C structs as a 4-byte integer on x64.
	return RetPlan{
		Kind:          RetCoerce,
		CoerceTypes:   []CoerceType{{Kind: CoerceI32}},
		CoerceOffsets: []int64{0},
		Size:          4,
		Align:         4,
	}
}

func (win64Classifier) ClassifyEmptyParam(t Target, _ Type, _ CallState) ParamPlan {
	if t.IsMinGW {
		return ParamPlan{Kind: PassIndirect, Size: 1, Align: 1}
	}
	return ParamPlan{
		Kind:          PassCoerce,
		CoerceTypes:   []CoerceType{{Kind: CoerceI32}},
		CoerceOffsets: []int64{0},
		Size:          4,
		Align:         4,
	}
}

// ClassifyVectorParam lowers 128-bit SIMD vector parameters to explicit
// caller-owned indirect pointers on Win64 (matching Microsoft x64 ABI; vector
// returns continue to use XMM0 directly).
func (win64Classifier) ClassifyVectorParam(_ Target, ty Type, _ CallState) (ParamPlan, bool) {
	if ty.Size == 16 {
		return ParamPlan{
			Kind:  PassIndirect,
			Size:  16,
			Align: 16,
		}, true
	}
	return ParamPlan{}, false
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
