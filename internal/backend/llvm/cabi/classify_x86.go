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

func (x86_32Classifier) ClassifyEmptyReturn(t Target, _ Type) RetPlan {
	if !t.SmallRetInRegs {
		// Linux System V i386 returns empty C structs via hidden sret align 1.
		return RetPlan{Kind: RetSRet, Size: 1, Align: 1}
	}
	return RetPlan{Kind: RetVoid, LLVMRetTypeStr: "void"}
}

func (x86_32Classifier) ClassifyEmptyParam(t Target, _ Type, _ CallState) ParamPlan {
	if t.IsWindows && !t.IsMinGW {
		// MSVC x86-32 passes empty C structs as 4-byte byval align 4.
		return ParamPlan{Kind: PassByVal, Size: 4, Align: 4}
	}
	return ParamPlan{Kind: PassIgnore}
}

func (x86_32Classifier) ClassifyReturn(t Target, ty Type) RetPlan {
	return classifyX86_32Return(t, ty)
}

func (x86_32Classifier) NewState(_ Target, _ bool) CallState { return nil }

func (x86_32Classifier) ClassifyParam(_ Target, ty Type, _ CallState) ParamPlan {
	return classifyX86_32Param(ty)
}

func x86_32ExpandableField(ty Type) (CoerceType, bool) {
	switch ty.Kind {
	case KindInt:
		if ty.Size == 4 {
			return CoerceType{Kind: CoerceI32}, true
		}
		if ty.Size == 8 {
			return CoerceType{Kind: CoerceI64}, true
		}
	case KindFloat:
		if ty.Size == 4 {
			return CoerceType{Kind: CoerceF32}, true
		}
		if ty.Size == 8 {
			return CoerceType{Kind: CoerceF64}, true
		}
	case KindPtr:
		return CoerceType{Kind: CoercePtr}, true
	}
	return CoerceType{}, false
}

func classifyX86_32Param(ty Type) ParamPlan {
	// Clang expands flat unpadded structs <= 16 bytes whose direct fields are
	// all 32/64-bit scalars (i32, i64, float, double, ptr) into separate
	// arguments on both Linux i386 and Windows x86-32.
	if ty.Kind == KindStruct && ty.Size > 0 && ty.Size <= 16 && len(ty.Fields) > 0 {
		tys := make([]CoerceType, 0, len(ty.Fields))
		offs := make([]int64, 0, len(ty.Fields))
		var expectOff int64
		ok := true
		for _, f := range ty.Fields {
			ct, fieldOK := x86_32ExpandableField(f.Type)
			if !fieldOK || f.Offset != expectOff {
				ok = false
				break
			}
			tys = append(tys, ct)
			offs = append(offs, f.Offset)
			expectOff += f.Type.Size
		}
		if ok && expectOff == ty.Size {
			return ParamPlan{
				Kind:          PassCoerce,
				CoerceTypes:   tys,
				CoerceOffsets: offs,
				Size:          ty.Size,
				Align:         max(ty.Align, 1),
			}
		}
	}
	return ParamPlan{
		Kind:  PassByVal,
		Size:  ty.Size,
		Align: 4,
	}
}

func classifyX86_32Return(t Target, ty Type) RetPlan {
	base := RetPlan{Size: ty.Size, Align: max(ty.Align, 1)}
	if t.SmallRetInRegs {
		switch ty.Size {
		case 1, 2, 4, 8:
			base.Kind = RetCoerce
			if ty.Size == 4 && ty.Kind == KindStruct && len(ty.Fields) == 1 && ty.Fields[0].Type.Kind == KindPtr {
				base.CoerceTypes = []CoerceType{{Kind: CoercePtr}}
			} else {
				base.CoerceTypes = []CoerceType{CoerceInt(ty.Size)}
			}
			base.CoerceOffsets = []int64{0}
			return base
		}
	}
	base.Kind = RetSRet
	return base
}
