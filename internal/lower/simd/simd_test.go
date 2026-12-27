package simd

import (
	"testing"
)

func TestParseArchSIMDSym(t *testing.T) {
	cases := []struct {
		sym      string
		wantRecv string
		wantName string
		wantOK   bool
	}{
		{"simd/archsimd.LoadInt32x4Array", "", "LoadInt32x4Array", true},
		{"simd/archsimd.BroadcastInt32x4", "", "BroadcastInt32x4", true},
		{"simd/archsimd.ClearAVXUpperBits", "", "ClearAVXUpperBits", true},
		{"(simd/archsimd.Int32x4).Add", "Int32x4", "Add", true},
		{"(simd/archsimd.Mask32x4).ToBits", "Mask32x4", "ToBits", true},
		{"(*simd/archsimd.Int32x4).SetElem", "", "", false},
		{"(simd/archsimd.Uint64x2).carrylessMultiplyWidenLo", "Uint64x2", "carrylessMultiplyWidenLo", true},
		{"(simd/archsimd.X86Features).AVX2", "X86Features", "AVX2", true},
		{"(simd/archsimd.ARM64Features).PMULL", "ARM64Features", "PMULL", true},
		{"fmt.Println", "", "", false},
		{"(main.Vec).Add", "", "", false},
		{"", "", "", false},
	}
	for _, tc := range cases {
		recv, name, ok := parseArchSIMDSym(tc.sym)
		if ok != tc.wantOK || recv != tc.wantRecv || name != tc.wantName {
			t.Errorf("parseArchSIMDSym(%q) = (%q, %q, %v), want (%q, %q, %v)",
				tc.sym, recv, name, ok, tc.wantRecv, tc.wantName, tc.wantOK)
		}
		if IsArchSIMDSym(tc.sym) != tc.wantOK {
			t.Errorf("IsArchSIMDSym(%q) = %v, want %v", tc.sym, !tc.wantOK, tc.wantOK)
		}
	}
}

func TestFormatHelpers(t *testing.T) {
	if got := formatShuffleMask([]int{0, 2, -1, 3}); got != "0,2,poison,3" {
		t.Fatalf("formatShuffleMask = %q, want 0,2,poison,3", got)
	}
	if got := formatIntVecConst([]int64{-1, 0, 7, 15}); got != "-1,0,7,15" {
		t.Fatalf("formatIntVecConst = %q, want -1,0,7,15", got)
	}
	if got := vecTypeSuffix(32, 4, false); got != "v4i32" {
		t.Fatalf("vecTypeSuffix(32, 4, false) = %q, want v4i32", got)
	}
	if got := vecTypeSuffix(64, 2, true); got != "v2f64" {
		t.Fatalf("vecTypeSuffix(64, 2, true) = %q, want v2f64", got)
	}
}
