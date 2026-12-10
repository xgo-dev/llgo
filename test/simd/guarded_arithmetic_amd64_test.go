//go:build goexperiment.simd && amd64

package simd_test

import (
	"math/bits"
	"simd/archsimd"
	"testing"
)

//go:noinline
func guardedFunnel16(out, a, b, count *[8]uint16) {
	if archsimd.X86.AVX512VBMI2() {
		x, y := archsimd.LoadUint16x8Array(a), archsimd.LoadUint16x8Array(b)
		x.ShiftLeftConcatMod16(y, archsimd.LoadUint16x8Array(count)).StoreArray(out)
	}
}

func TestSIMDX86GuardedFunnel(t *testing.T) {
	a := [8]uint16{0x1234, 0x8765, 0xa127, 5, 0xabc7, 42, 0xcdef, 0x17}
	b := [8]uint16{0xfedc, 0x4321, 0xdfef, 0x74, 0x9721, 2, 0x5643, 0x821}
	count := [8]uint16{0, 1, 15, 16, 17, 47, 64, 65535}
	got := [8]uint16{1, 2, 3, 4, 5, 6, 7, 8}
	want := got
	enabled := archsimd.X86.AVX512VBMI2()
	t.Logf("VBMI2=%t", enabled)
	if enabled {
		for i, k := range count {
			k &= 15
			want[i] = a[i]<<k | b[i]>>(16-k)
		}
	}
	guardedFunnel16(&got, &a, &b, &count)
	if got != want {
		t.Fatalf("guarded 16-bit funnel shift = %x, want %x", got, want)
	}
}

//go:noinline
func guardedRotateAndLeadingZeros(rotate, leading, a, count *[4]uint32) {
	if archsimd.X86.AVX512() {
		x := archsimd.LoadUint32x4Array(a)
		x.RotateLeft(archsimd.LoadUint32x4Array(count)).StoreArray(rotate)
		x.LeadingZeros().StoreArray(leading)
	}
}

func TestSIMDX86GuardedRotateAndLeadingZeros(t *testing.T) {
	a := [4]uint32{0, 0x1234, 0x87654321, 1}
	count := [4]uint32{0, 31, 32, 63}
	rotate, leading := [4]uint32{4, 5, 6, 7}, [4]uint32{8, 9, 10, 11}
	wantRotate, wantLeading := rotate, leading
	enabled := archsimd.X86.AVX512()
	t.Logf("AVX512=%t", enabled)
	if enabled {
		for i, v := range a {
			wantRotate[i] = bits.RotateLeft32(v, int(count[i]))
			wantLeading[i] = uint32(bits.LeadingZeros32(v))
		}
	}
	guardedRotateAndLeadingZeros(&rotate, &leading, &a, &count)
	if rotate != wantRotate || leading != wantLeading {
		t.Fatalf("rotate and leading zeros = %x/%d, want %x/%d", rotate, leading, wantRotate, wantLeading)
	}
}

//go:noinline
func guardedAlternatingFMA(even, odd, a, b, c *[4]float32) {
	if archsimd.X86.FMA() {
		x, y, z := archsimd.LoadFloat32x4Array(a), archsimd.LoadFloat32x4Array(b), archsimd.LoadFloat32x4Array(c)
		x.MulAddEvenSubOdd(y, z).StoreArray(even)
		x.MulAddOddSubEven(y, z).StoreArray(odd)
	}
}

func TestSIMDX86GuardedAlternatingFMA(t *testing.T) {
	const x, y = 1 + 0x1p-23, 1 - 0x1p-23
	a, b := [4]float32{x, x, x, x}, [4]float32{y, y, y, y}
	c := [4]float32{1, 1, -1, -1}
	even, odd := [4]float32{7, 8, 9, 10}, [4]float32{11, 12, 13, 14}
	wantEven, wantOdd := even, odd
	enabled := archsimd.X86.FMA()
	t.Logf("FMA=%t", enabled)
	if enabled {
		// x*y rounds to 1 without fusion. A fused subtraction retains the residual.
		const residual = -0x1p-46
		wantEven, wantOdd = [4]float32{residual, 2, 2, residual}, [4]float32{2, residual, residual, 2}
	}
	guardedAlternatingFMA(&even, &odd, &a, &b, &c)
	if even != wantEven || odd != wantOdd {
		t.Fatalf("alternating FMA = %v/%v, want %v/%v", even, odd, wantEven, wantOdd)
	}
}

//go:noinline
func guardedPackedBytes(dot *[16]int16, permuted *[32]uint8, x *[32]uint8, indices *[32]int8) {
	if archsimd.X86.AVX2() {
		v, idx := archsimd.LoadUint8x32Array(x), archsimd.LoadInt8x32Array(indices)
		v.DotProductPairsSaturated(idx).StoreArray(dot)
		v.PermuteOrZeroGrouped(idx).StoreArray(permuted)
	}
}

func TestSIMDX86GuardedPackedBytes(t *testing.T) {
	var x [32]uint8
	var idx [32]int8
	for i := range x {
		x[i], idx[i] = uint8(200+i), int8(i*13)
	}
	idx[0], idx[1], idx[2], idx[3] = 127, 127, -128, -128
	var dot [16]int16
	var permuted [32]uint8
	dot[0], permuted[0] = 42, 42
	wantDot, wantPermuted := dot, permuted
	enabled := archsimd.X86.AVX2()
	t.Logf("AVX2=%t", enabled)
	if enabled {
		for i := range wantDot {
			d := int32(x[2*i])*int32(idx[2*i]) + int32(x[2*i+1])*int32(idx[2*i+1])
			wantDot[i] = int16(max(-32768, min(32767, d)))
		}
		for i, k := range idx {
			wantPermuted[i] = 0
			if k >= 0 {
				wantPermuted[i] = x[(i/16)*16+int(k)%16]
			}
		}
	}
	guardedPackedBytes(&dot, &permuted, &x, &idx)
	if dot != wantDot || permuted != wantPermuted {
		t.Fatalf("guarded dot and grouped shuffle = %v/%v, want %v/%v", dot, permuted, wantDot, wantPermuted)
	}
}

//go:noinline
func guardedSaturatingPack(small *[8]uint16, signed *[32]int16, unsigned *[32]uint16, x, y *[16]int32) {
	if archsimd.X86.AVX() {
		a := archsimd.LoadInt32x4Array((*[4]int32)(x[:4]))
		b := archsimd.LoadInt32x4Array((*[4]int32)(y[:4]))
		a.SaturateToUint16Concat(b).StoreArray(small)
	}
	if archsimd.X86.AVX512() {
		a, b := archsimd.LoadInt32x16Array(x), archsimd.LoadInt32x16Array(y)
		a.SaturateToInt16ConcatGrouped(b).StoreArray(signed)
		a.SaturateToUint16ConcatGrouped(b).StoreArray(unsigned)
	}
}

func TestSIMDX86GuardedSaturatingPack(t *testing.T) {
	x := [16]int32{-65537, -32769, -32768, -1, 0, 1, 32767, 32768, 65534, 65535, 65536, 65537, 2, 3, 4, 5}
	var y [16]int32
	for i := range x {
		y[i] = -x[len(x)-1-i]
	}
	small, signed, unsigned := [8]uint16{7}, [32]int16{8}, [32]uint16{9}
	wantSmall, wantSigned, wantUnsigned := small, signed, unsigned
	avx, avx512 := archsimd.X86.AVX(), archsimd.X86.AVX512()
	t.Logf("AVX=%t AVX512=%t", avx, avx512)
	for i := range wantSigned {
		group, lane := i/8, i%4
		v := x[4*group+lane]
		if i%8 >= 4 {
			v = y[4*group+lane]
		}
		u := uint16(max(0, min(65535, v)))
		if avx && i < len(small) {
			wantSmall[i] = u
		}
		if avx512 {
			wantSigned[i], wantUnsigned[i] = int16(max(-32768, min(32767, v))), u
		}
	}
	guardedSaturatingPack(&small, &signed, &unsigned, &x, &y)
	if small != wantSmall || signed != wantSigned || unsigned != wantUnsigned {
		t.Fatalf("packed lanes = %v/%v/%v, want %v/%v/%v", small, signed, unsigned, wantSmall, wantSigned, wantUnsigned)
	}
}
