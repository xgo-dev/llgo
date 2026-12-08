//go:build goexperiment.simd && amd64

package simd_test

import (
	"math"
	"simd/archsimd"
	"testing"
)

type guardedConversions struct {
	round [4]float64
	i32   [4]int32
	u32   [4]uint32
	i64   [4]int64
	u64   [4]uint64
}

//go:noinline
func guardedConvert(out *guardedConversions, in *[4]float64) {
	if archsimd.X86.AVX() {
		x := archsimd.LoadFloat64x4Array(in)
		x.Round().StoreArray(&out.round)
		x.ConvertToInt32().StoreArray(&out.i32)
	}
	if archsimd.X86.AVX512() {
		x := archsimd.LoadFloat64x4Array(in)
		x.ConvertToUint32().StoreArray(&out.u32)
		x.ConvertToInt64().StoreArray(&out.i64)
		x.ConvertToUint64().StoreArray(&out.u64)
	}
}

func TestSIMDX86GuardedRoundAndConvert(t *testing.T) {
	avx, avx512 := archsimd.X86.AVX(), archsimd.X86.AVX512()
	for _, in := range [][4]float64{
		{math.Copysign(0, -1), -0.5, -1.5, 2.5},
		{math.NaN(), math.Inf(1), math.Inf(-1), math.SmallestNonzeroFloat64},
		{-1, math.Nextafter(-1, 0), 0x1p31, -0x1p31 - 1},
		{0x1p32 - 1, 0x1p32, -0x1p63, 0x1p63},
		{math.Nextafter(0x1p63, 0), math.Nextafter(0x1p64, 0), 0x1p64, math.Nextafter(-0x1p63, math.Inf(-1))},
	} {
		var got guardedConversions
		for i := range in {
			got.round[i], got.i32[i], got.u32[i], got.i64[i], got.u64[i] = 3, 5, 7, 11, 13
		}
		want := got
		guardedConvert(&got, &in)
		for i, x := range in {
			if avx {
				want.round[i], want.i32[i] = math.RoundToEven(x), math.MinInt32
				if x >= -0x1p31 && x < 0x1p31 {
					want.i32[i] = int32(x)
				}
			}
			if avx512 {
				// CVTT returns the signed minimum or unsigned maximum on invalid input.
				want.u32[i], want.i64[i], want.u64[i] = math.MaxUint32, math.MinInt64, math.MaxUint64
				if x > -1 && x < 0x1p32 {
					want.u32[i] = uint32(x)
				}
				if x >= -0x1p63 && x < 0x1p63 {
					want.i64[i] = int64(x)
				}
				if x > -1 && x < 0x1p64 {
					want.u64[i] = uint64(x)
				}
			}
			if !math.IsNaN(want.round[i]) && math.Float64bits(got.round[i]) != math.Float64bits(want.round[i]) ||
				math.IsNaN(want.round[i]) && !math.IsNaN(got.round[i]) {
				t.Fatalf("Round(%g) = %x, want %x", x, math.Float64bits(got.round[i]), math.Float64bits(want.round[i]))
			}
		}
		if got.i32 != want.i32 || got.u32 != want.u32 || got.i64 != want.i64 || got.u64 != want.u64 {
			t.Fatalf("convert %v: got %+v, want %+v", in, got, want)
		}
	}
}
