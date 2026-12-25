package cabi

import "github.com/xgo-dev/llgo/internal/lir"

type x86_32Classifier struct{}

func (x86_32Classifier) Name() string { return "x86-32" }

func (x86_32Classifier) Matches(t Target, _ lir.CallConv) bool {
	return t.Family == FamilyX86_32
}

func (x86_32Classifier) ScalarExt(_ Target, kind lir.PhysKind, sign lir.IntSign) ExtAttr {
	return standardScalarExt(kind, sign)
}

func (x86_32Classifier) ClassifyReturn(t Target, ty Type) RetPlan {
	return classifyX86_32Return(t, ty)
}

func (x86_32Classifier) NewState(_ Target, _ bool) CallState { return nil }

func (x86_32Classifier) ClassifyParam(_ Target, ty Type, _ CallState) ParamPlan {
	return classifyX86_32Param(ty)
}

func classifyX86_32Param(ty Type) ParamPlan {
	return ParamPlan{
		Kind:  PassByVal,
		Size:  ty.Size,
		Align: min(max(ty.Align, 1), 4),
	}
}

func classifyX86_32Return(t Target, ty Type) RetPlan {
	base := RetPlan{Size: ty.Size, Align: max(ty.Align, 1)}
	if t.SmallRetInRegs {
		switch ty.Size {
		case 1, 2, 4, 8:
			base.Kind = RetCoerce
			base.CoerceTypes = []CoerceType{CoerceInt(ty.Size)}
			base.CoerceOffsets = []int64{0}
			return base
		}
	}
	base.Kind = RetSRet
	return base
}
