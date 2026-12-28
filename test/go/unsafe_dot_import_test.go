package gotest

import (
	"testing"
	. "unsafe"
)

type dotUnsafeLayout struct {
	A byte
	B int64
}

func dotUnsafeGenericSizeAlign[T any](v T) (uintptr, uintptr) {
	return Sizeof(v), Alignof(v)
}

func TestSpecDotImportUnsafe(t *testing.T) {
	var b byte = 'Z'
	s := Slice(&b, 1)
	if len(s) != 1 || s == nil || s[0] != 'Z' {
		t.Fatalf("Slice(&b, 1) = (len=%d, nil=%v, val=%v), want len=1 non-nil 'Z'", len(s), s == nil, s)
	}
	if Add(Pointer(&b), 0) != Pointer(&b) {
		t.Fatal("Add(Pointer(&b), 0) != Pointer(&b)")
	}
	str := String(&b, 1)
	if len(str) != 1 || str != "Z" {
		t.Fatalf("String(&b, 1) = %q (len=%d), want \"Z\"", str, len(str))
	}
	if SliceData(s) != &b {
		t.Fatal("SliceData(s) != &b")
	}
	if StringData(str) != &b {
		t.Fatal("StringData(str) != &b")
	}

	arr := [4]byte{'a', 'b', 'c', 'd'}
	if *(*byte)(Add(Pointer(&arr[0]), 3)) != 'd' {
		t.Fatal("Add offset 3 failed")
	}

	var lay dotUnsafeLayout
	if Sizeof(lay.B) != 8 || Alignof(lay.B) == 0 || Offsetof(lay.B) == 0 {
		t.Fatalf("Sizeof/Alignof/Offsetof unexpected: %d %d %d", Sizeof(lay.B), Alignof(lay.B), Offsetof(lay.B))
	}
	gsz, gal := dotUnsafeGenericSizeAlign(lay.B)
	if gsz != 8 || gal == 0 {
		t.Fatalf("generic dot-imported Sizeof/Alignof = %d/%d", gsz, gal)
	}

	// Combine dot-imported unsafe with multi-result tuple forwarding.
	addPair := func() (Pointer, int) { return Pointer(&arr[0]), 2 }
	if *(*byte)(Add(addPair())) != 'c' {
		t.Fatal("dot-imported Add(pair()) failed")
	}
	slicePair := func() (*byte, int) { return &arr[1], 2 }
	sl2 := Slice(slicePair())
	if len(sl2) != 2 || sl2[0] != 'b' || sl2[1] != 'c' {
		t.Fatalf("dot-imported Slice(pair()) = %q, want \"bc\"", sl2)
	}
	strPair := func() (*byte, int) { return &arr[0], 4 }
	if got := String(strPair()); got != "abcd" {
		t.Fatalf("dot-imported String(pair()) = %q, want \"abcd\"", got)
	}
}
