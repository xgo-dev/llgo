package cabi

import "github.com/xgo-dev/llgo/internal/lir"

type xtensaClassifier struct{}

func (xtensaClassifier) Name() string { return "xtensa" }

func (xtensaClassifier) Matches(t Target, _ lir.CallConv) bool {
	return t.Family == FamilyXtensa
}

func (xtensaClassifier) ScalarExt(_ Target, kind lir.PhysKind, sign lir.IntSign) ExtAttr {
	return standardScalarExt(kind, sign)
}

func (xtensaClassifier) ClassifyEmptyReturn(_ Target, _ Type) RetPlan {
	return RetPlan{Kind: RetSRet, Size: 1, Align: 1}
}

func (xtensaClassifier) ClassifyReturn(_ Target, ty Type) RetPlan {
	return classifyXtensaReturn(ty)
}

func (xtensaClassifier) NewState(_ Target, _ bool) CallState { return nil }

func (xtensaClassifier) ClassifyParam(_ Target, ty Type, _ CallState) ParamPlan {
	return classifyXtensaParam(ty)
}

func classifyXtensaParam(ty Type) ParamPlan {
	base := ParamPlan{Size: ty.Size, Align: max(ty.Align, 1)}
	if ty.Size > 24 {
		base.Kind = PassByVal
		return base
	}
	base.Kind = PassCoerce
	base.CoerceOffsets = []int64{0}
	if ty.Align >= 8 {
		base.CoerceTypes = []CoerceType{CoerceExactArrayOf(CoerceI64, (ty.Size+7)/8)}
	} else if ty.Size <= 4 {
		base.CoerceTypes = []CoerceType{{Kind: CoerceI32}}
	} else {
		base.CoerceTypes = []CoerceType{CoerceExactArrayOf(CoerceI32, (ty.Size+3)/4)}
	}
	return base
}

func classifyXtensaReturn(ty Type) RetPlan {
	base := RetPlan{Size: ty.Size, Align: max(ty.Align, 1)}
	if ty.Size > 16 || (ty.Size <= 4 && ty.Align < 4) || (ty.Size < 8 && ty.Align >= 4) {
		base.Kind = RetSRet
		return base
	}
	base.Kind = RetCoerce
	base.CoerceOffsets = []int64{0}
	if ty.Align >= 8 {
		base.CoerceTypes = []CoerceType{CoerceExactArrayOf(CoerceI64, (ty.Size+7)/8)}
	} else {
		base.CoerceTypes = []CoerceType{CoerceExactArrayOf(CoerceI32, (ty.Size+3)/4)}
	}
	return base
}
