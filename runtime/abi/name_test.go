package abi

import (
	"strings"
	"testing"
	"unsafe"
)

func TestEncodeDecodeName(t *testing.T) {
	cases := []string{
		"",
		"a",
		"int",
		"github.com/xgo-dev/llgo/runtime/abi.Type",
		strings.Repeat("pkg/", 40) + "LongName",
	}
	for _, s := range cases {
		p := NewName(s)
		if (s == "") != (p == nil) {
			t.Fatalf("NewName(%q): nil=%v, want %v", s, p == nil, s == "")
		}
		if got := DecodeName(p); got != s {
			t.Fatalf("DecodeName(NewName(%q)) = %q", s, got)
		}
		p2 := NewName(s)
		if !NameEqual(p, p2) {
			t.Fatalf("NameEqual(%q, %q) = false", s, s)
		}
	}
	if NameEqual(NewName("Alpha"), NewName("Beta")) {
		t.Fatal("NameEqual(Alpha, Beta) = true")
	}
	if NameEqual(NewName("Alpha"), nil) || NameEqual(nil, NewName("Alpha")) {
		t.Fatal("NameEqual(non-nil, nil) = true")
	}
	if !NameEqual(nil, nil) {
		t.Fatal("NameEqual(nil, nil) = false")
	}
	if got := EncodeName(""); got != "" {
		t.Fatalf("EncodeName(\"\") = %q, want empty", got)
	}
	zeroLen := byte(0)
	if !NameEqual(nil, &zeroLen) || !NameEqual(&zeroLen, nil) {
		t.Fatal("NameEqual(nil, zero-length encoding) = false")
	}

	st := StructType{PkgPath_: NewName("example.com/pkg")}
	if got := st.PkgPath(); got != "example.com/pkg" {
		t.Fatalf("StructType.PkgPath() = %q", got)
	}
	it := InterfaceType{PkgPath_: NewName("example.com/iface")}
	if got := it.PkgPath(); got != "example.com/iface" {
		t.Fatalf("InterfaceType.PkgPath() = %q", got)
	}
	ut := UncommonType{PkgPath_: NewName("example.com/uncommon")}
	if got := ut.PkgPath(); got != "example.com/uncommon" {
		t.Fatalf("UncommonType.PkgPath() = %q", got)
	}
	imExp := Imethod{Name_: NewName("Read")}
	if !imExp.Exported() || imExp.FullName() != "Read" || imExp.Name() != "Read" || imExp.PkgPath() != "" {
		t.Fatalf("exported Imethod mismatch: %+v", imExp)
	}
	imUnexp := Imethod{Name_: NewName("example.com/pkg.read")}
	if imUnexp.Exported() || imUnexp.FullName() != "example.com/pkg.read" || imUnexp.Name() != "read" || imUnexp.PkgPath() != "example.com/pkg" {
		t.Fatalf("unexported Imethod mismatch: %+v", imUnexp)
	}
	plain := Type{Str_: NewName("pkg.Foo")}
	if plain.RawStr() != "pkg.Foo" || plain.String() != "pkg.Foo" {
		t.Fatalf("plain Type RawStr/String = %q / %q", plain.RawStr(), plain.String())
	}
	extraStar := Type{TFlag: TFlagExtraStar, Str_: NewName("pkg.Foo")}
	if extraStar.RawStr() != "pkg.Foo" || extraStar.String() != "*pkg.Foo" {
		t.Fatalf("extraStar Type RawStr/String = %q / %q", extraStar.RawStr(), extraStar.String())
	}
	// Verify compact struct sizes relative to pointer size.
	ptrSize := unsafe.Sizeof((*byte)(nil))
	if got, want := unsafe.Sizeof(Method{}), 4*ptrSize; got != want {
		t.Fatalf("sizeof(Method) = %d, want %d", got, want)
	}
	if got, want := unsafe.Sizeof(Imethod{}), 2*ptrSize; got != want {
		t.Fatalf("sizeof(Imethod) = %d, want %d", got, want)
	}
	if got, want := unsafe.Sizeof(UncommonType{}), ptrSize+8; got != want {
		t.Fatalf("sizeof(UncommonType) = %d, want %d", got, want)
	}
}
