package goir

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
)

func TestAVRWord4Addr2Layout(t *testing.T) {
	pkg := NewPackage("avrpkg", 4, 2)
	if pkg.WordSize() != 4 || pkg.AddrSize() != 2 {
		t.Fatalf("WordSize=%d AddrSize=%d, want 4/2", pkg.WordSize(), pkg.AddrSize())
	}

	tInt := pkg.AddBasicType(TypeInt)
	tUint := pkg.AddBasicType(TypeUint)
	tUintptr := pkg.AddBasicType(TypeUintptr)
	tI64 := pkg.AddBasicType(TypeInt64)
	tF64 := pkg.AddBasicType(TypeFloat64)
	tByte := pkg.AddBasicType(TypeUint8)
	tPtr := pkg.AddPointerType(tByte)
	tStr := pkg.AddBasicType(TypeString)
	tSlice := pkg.AddSliceType(tInt)
	tIface := pkg.AddInterfaceType("any", nil)
	tGoFn := pkg.AddFuncType([]TypeID{tInt}, []TypeID{tInt}, directive.CallConvGo, false)
	tCFn := pkg.AddFuncType([]TypeID{tInt}, []TypeID{tInt}, directive.CallConvCdecl, false)
	tStruct := pkg.AddStructType("avrpkg.S", []FieldDesc{
		{Name: "B", TypeID: tByte},
		{Name: "N", TypeID: tInt},
		{Name: "P", TypeID: tPtr},
		{Name: "S", TypeID: tStr},
	})

	checks := []struct {
		name      string
		tid       TypeID
		wantSize  int64
		wantAlign int64
	}{
		{"int", tInt, 4, 1},
		{"uint", tUint, 4, 1},
		{"uintptr", tUintptr, 4, 1},
		{"int64", tI64, 8, 1},
		{"float64", tF64, 8, 1},
		{"*byte", tPtr, 4, 1},
		{"string", tStr, 8, 1},
		{"[]int", tSlice, 12, 1},
		{"any", tIface, 8, 1},
		{"GoFunc", tGoFn, 4, 1},
		{"CFunc", tCFn, 2, 1},
		{"struct", tStruct, 17, 1},
	}
	for _, tc := range checks {
		ty := pkg.Type(tc.tid)
		if ty.Size() != tc.wantSize || ty.Align() != tc.wantAlign {
			t.Errorf("%s: size=%d align=%d, want %d/%d", tc.name, ty.Size(), ty.Align(), tc.wantSize, tc.wantAlign)
		}
	}
	pkg.Freeze()
}
