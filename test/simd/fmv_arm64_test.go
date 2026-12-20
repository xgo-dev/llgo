//go:build goexperiment.simd && arm64

package simd_test

import (
	"simd/archsimd"
	"testing"
)

//go:noinline
func guardedPolynomialProduct(x, y archsimd.Uint64x2, lanes int) archsimd.Uint64x2 {
	if !archsimd.ARM64.PMULL() {
		return y
	}
	switch lanes {
	case 0:
		return x.CarrylessMultiplyEven(y)
	case 1:
		return x.CarrylessMultiplyEvenOdd(y)
	case 2:
		return x.CarrylessMultiplyOddEven(y)
	default:
		return x.CarrylessMultiplyOdd(y)
	}
}

func TestSIMDGuardedPMULL(t *testing.T) {
	x := archsimd.LoadUint64x2Array(&[2]uint64{3, 9})
	y := archsimd.LoadUint64x2Array(&[2]uint64{7, 11})
	// Products over GF(2), for low/low, low/high, high/low and high/high.
	for lanes, product := range []uint64{9, 29, 63, 83} {
		var got [2]uint64
		guardedPolynomialProduct(x, y, lanes).StoreArray(&got)
		want := [2]uint64{7, 11}
		if archsimd.ARM64.PMULL() {
			want = [2]uint64{product, 0}
		}
		if got != want {
			t.Fatalf("guarded product for lane pair %d = %v, want %v", lanes, got, want)
		}
	}
}
