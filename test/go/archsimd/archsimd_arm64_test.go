//go:build goexperiment.simd && arm64

package archsimd

import (
	"simd/archsimd"
	"testing"
)

func scalarClmul64(a, b uint64) (lo, hi uint64) {
	for i := 0; i < 64; i++ {
		if (b>>uint(i))&1 != 0 {
			lo ^= a << uint(i)
			if i > 0 {
				hi ^= a >> uint(64-i)
			}
		}
	}
	return lo, hi
}

func TestARM64NEONAndPMULL(t *testing.T) {
	a := archsimd.LoadInt32x4([]int32{10, -25, 40, -5})
	b := archsimd.LoadInt32x4([]int32{2, 3, 4, 5})
	if a.ReduceSum() != 20 || a.ReduceMin() != -25 || a.ReduceMax() != 40 {
		t.Fatalf("Reduce got (%d, %d, %d)", a.ReduceSum(), a.ReduceMin(), a.ReduceMax())
	}

	var o64 [2]int64
	a.MulWidenLo(b).StoreArray(&o64)
	if o64 != ([2]int64{20, -75}) {
		t.Fatalf("MulWidenLo = %v", o64)
	}

	tbl := archsimd.LoadUint8x16([]uint8{10, 11, 12, 13, 14, 15, 16, 17, 18, 19, 20, 21, 22, 23, 24, 25})
	idx := archsimd.LoadUint8x16([]uint8{15, 0, 5, 16, 255, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 14})
	var olut [16]uint8
	tbl.LookupOrZero(idx).StoreArray(&olut)
	if olut[0] != 25 || olut[1] != 10 || olut[2] != 15 || olut[3] != 0 || olut[4] != 0 {
		t.Fatalf("LookupOrZero = %v", olut)
	}

	if archsimd.ARM64.PMULL() {
		u1 := archsimd.LoadUint64x2([]uint64{0x123456789abcdef1, 0x0fedcba987654321})
		u2 := archsimd.LoadUint64x2([]uint64{0x1111222233334444, 0x5555666677778888})
		var op [2]uint64
		u1.CarrylessMultiplyEven(u2).StoreArray(&op)
		wLo, wHi := scalarClmul64(0x123456789abcdef1, 0x1111222233334444)
		if op[0] != wLo || op[1] != wHi {
			t.Fatalf("PMULL even = %#x, want [%#x %#x]", op, wLo, wHi)
		}
		u1.CarrylessMultiplyOdd(u2).StoreArray(&op)
		wLo, wHi = scalarClmul64(0x0fedcba987654321, 0x5555666677778888)
		if op[0] != wLo || op[1] != wHi {
			t.Fatalf("PMULL odd = %#x, want [%#x %#x]", op, wLo, wHi)
		}
	}
}
