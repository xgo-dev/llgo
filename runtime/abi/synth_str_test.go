package abi

import (
	"testing"
	"unsafe"
)

func TestTypeStringSynthesisAndMatches(t *testing.T) {
	// Verify shared Elem *Type offset assumption across Pointer/Slice/Array/Chan.
	ptrElemOff := unsafe.Offsetof(PtrType{}.Elem)
	if unsafe.Offsetof(SliceType{}.Elem) != ptrElemOff ||
		unsafe.Offsetof(ArrayType{}.Elem) != ptrElemOff ||
		unsafe.Offsetof(ChanType{}.Elem) != ptrElemOff {
		t.Fatal("Elem field offset mismatch across PtrType/SliceType/ArrayType/ChanType")
	}

	intT := &Type{Kind_: uint8(Int), TFlag: TFlagNamed, Str_: "int"}
	strT := &Type{Kind_: uint8(String), TFlag: TFlagNamed, Str_: "string"}
	namedT := &Type{Kind_: uint8(Struct), TFlag: TFlagNamed, Str_: "pkg.Item"}
	extraStarT := &Type{Kind_: uint8(Pointer), TFlag: TFlagExtraStar, Str_: "pkg.Item"}

	ptrT := &PtrType{Type: Type{Kind_: uint8(Pointer)}, Elem: namedT}
	ptrPtrT := &PtrType{Type: Type{Kind_: uint8(Pointer)}, Elem: &ptrT.Type}
	sliceT := &SliceType{Type: Type{Kind_: uint8(Slice)}, Elem: &ptrT.Type}
	arrT := &ArrayType{Type: Type{Kind_: uint8(Array)}, Elem: intT, Len: 4}
	arrZero := &ArrayType{Type: Type{Kind_: uint8(Array)}, Elem: intT, Len: 0}
	mapT := &MapType{Type: Type{Kind_: uint8(Map)}, Key: strT, Elem: &sliceT.Type}
	chanBoth := &ChanType{Type: Type{Kind_: uint8(Chan)}, Elem: intT, Dir: BothDir}
	chanSend := &ChanType{Type: Type{Kind_: uint8(Chan)}, Elem: intT, Dir: SendDir}
	chanRecv := &ChanType{Type: Type{Kind_: uint8(Chan)}, Elem: intT, Dir: RecvDir}

	sigTypes := []*Type{strT, &sliceT.Type, intT, strT}
	fnVar := &FuncType{
		Type:     Type{Kind_: uint8(Func), TFlag: TFlagVariadic},
		Types:    &sigTypes[0],
		InCount:  2,
		OutCount: 2,
	}
	singleTypes := []*Type{intT, strT}
	fnSingle := &FuncType{
		Type:     Type{Kind_: uint8(Func)},
		Types:    &singleTypes[0],
		InCount:  1,
		OutCount: 1,
	}
	fnZero := &FuncType{Type: Type{Kind_: uint8(Func)}}
	fnNonPub := &FuncType{
		Type:  Type{Kind_: uint8(Func), TFlag: TFlagDirectGoCallback},
		Types: &singleTypes[0],
	}
	fnNonPub.InCount = 1
	fnNonPub.OutCount = 1
	// Synthetic closure struct carrying an anonymous closure FuncType.
	closureStruct := &StructType{
		Type: Type{Kind_: uint8(Struct), TFlag: TFlagClosure},
		Fields: []StructField{
			NewStructField("$f", &fnSingle.Type, 0, "", false, false),
		},
	}
	ptrToClosure := &PtrType{Type: Type{Kind_: uint8(Pointer)}, Elem: &closureStruct.Type}

	emptyStruct := &StructType{Type: Type{Kind_: uint8(Struct)}}
	anonStruct := &StructType{
		Type: Type{Kind_: uint8(Struct)},
		Fields: []StructField{
			NewStructField("Item", namedT, 0, "", true, true),
			NewStructField("count", intT, 8, `json:"c"`, false, false),
		},
	}
	emptyIface := &InterfaceType{Type: Type{Kind_: uint8(Interface)}}
	expIface := &InterfaceType{
		Type: Type{Kind_: uint8(Interface)},
		Methods: []Imethod{
			{Name_: "Read", Typ_: fnVar},
			{Name_: "Close", Typ_: fnZero},
		},
	}

	cases := []struct {
		typ  *Type
		want string
	}{
		{intT, "int"},
		{extraStarT, "*pkg.Item"},
		{&ptrT.Type, "*pkg.Item"},
		{&ptrPtrT.Type, "**pkg.Item"},
		{&sliceT.Type, "[]*pkg.Item"},
		{&arrT.Type, "[4]int"},
		{&arrZero.Type, "[0]int"},
		{&mapT.Type, "map[string][]*pkg.Item"},
		{&chanBoth.Type, "chan int"},
		{&chanSend.Type, "chan<- int"},
		{&chanRecv.Type, "<-chan int"},
		{&fnVar.Type, "func(string, ...*pkg.Item) (int, string)"},
		{&fnSingle.Type, "func(int) string"},
		{&fnZero.Type, "func()"},
		{&closureStruct.Type, "func(int) string"},
		{&ptrToClosure.Type, "*func(int) string"},
		{&emptyStruct.Type, "struct {}"},
		{&anonStruct.Type, "struct { pkg.Item; count int }"},
		{&emptyIface.Type, "interface {}"},
		{&expIface.Type, "interface { Read(string, ...*pkg.Item) (int, string); Close() }"},
	}

	for _, tc := range cases {
		if got := tc.typ.String(); got != tc.want {
			t.Errorf("String() = %q, want %q", got, tc.want)
		}
		if !tc.typ.MatchesString(tc.want) {
			t.Errorf("MatchesString(%q) = false, want true", tc.want)
		}
		if tc.typ.MatchesString(tc.want+"x") || tc.typ.MatchesString("wrong") || tc.typ.MatchesString("") {
			t.Errorf("MatchesString false positive for %q", tc.want)
		}
	}

	// Cover nil element safety, ExtraStar inside nested composite, and depth guard on cyclic descriptors.
	ptrNil := &PtrType{Type: Type{Kind_: uint8(Pointer)}, Elem: nil}
	if got := ptrNil.String(); got != "*" {
		t.Fatalf("nil elem PtrType.String() = %q, want \"*\"", got)
	}
	sliceExtra := &SliceType{Type: Type{Kind_: uint8(Slice)}, Elem: extraStarT}
	if got := sliceExtra.String(); got != "[]*pkg.Item" {
		t.Fatalf("sliceExtra.String() = %q", got)
	}
	cyclic := &PtrType{Type: Type{Kind_: uint8(Pointer)}}
	cyclic.Elem = &cyclic.Type
	if got := cyclic.String(); len(got) != maxTypeStrDepth {
		t.Fatalf("cyclic PtrType.String() len = %d, want %d", len(got), maxTypeStrDepth)
	}
	var w typeStrBuf
	w.writeType(nil)
	if len(w.b) != 0 {
		t.Fatalf("writeType(nil) wrote %q", string(w.b))
	}
	_ = fnNonPub
}
