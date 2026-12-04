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
	zeroLen := byte(0)
	if !NameEqual(nil, &zeroLen) || !NameEqual(&zeroLen, nil) {
		t.Fatal("NameEqual(nil, zero-length encoding) = false")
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
