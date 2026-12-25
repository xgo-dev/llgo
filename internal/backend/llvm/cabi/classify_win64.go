package cabi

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
