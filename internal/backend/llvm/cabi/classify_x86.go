package cabi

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
