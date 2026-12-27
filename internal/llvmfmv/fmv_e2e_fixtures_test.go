package llvmfmv_test

const nativeArchSIMDMainSrc = `package main

import (
	"fmt"
	"math"
	"runtime"
	"simd/archsimd"
)

type vecBox struct {
	tag byte
	v   archsimd.Int32x4
	end int64
}

func testLoadStoreAndElem() {
	if runtime.GOARCH != "arm64" && !archsimd.X86.AVX() {
		return
	}
	arr := [4]int32{10, -20, 30, -40}
	v := archsimd.LoadInt32x4Array(&arr)
	var out [4]int32
	v.StoreArray(&out)
	fmt.Println("load_store_arr:", out)

	s := []int32{100, 200, 300, 400, 500}
	vs := archsimd.LoadInt32x4(s[1:])
	dst := make([]int32, 4)
	vs.Store(dst)
	fmt.Println("load_store_slice:", dst)

	vp, n := archsimd.LoadInt32x4Part([]int32{7, 8})
	var partOut [4]int32
	vp.StoreArray(&partOut)
	pDst := []int32{-1, -1, -1}
	vp.StorePart(pDst)
	fmt.Println("part:", n, partOut, pDst)

	bc := archsimd.BroadcastInt32x4(-77)
	bc = bc.SetElem(2, 999)
	fmt.Println("broadcast_elem:", bc.GetElem(0), bc.GetElem(2), bc.Len())

	// Dynamic out-of-bounds GetElem & SetElem panic must be catchable via recover().
	fmt.Println("oob_getelem:", catchGetElemOOB(bc, 4), catchGetElemOOB(bc, 2))
	fmt.Println("oob_setelem:", catchSetElemOOB(bc, 5))
}

//go:noinline
func catchGetElemOOB(v archsimd.Int32x4, idx uint8) (caught bool) {
	defer func() {
		if r := recover(); r != nil {
			caught = true
		}
	}()
	_ = v.GetElem(idx)
	return false
}

//go:noinline
func catchSetElemOOB(v archsimd.Int32x4, idx uint8) (caught bool) {
	defer func() {
		if r := recover(); r != nil {
			caught = true
		}
	}()
	fn := archsimd.Int32x4.SetElem
	_ = fn(v, idx, 123)
	return false
}

func testIntArithBitwiseShift() {
	if runtime.GOARCH != "arm64" && !archsimd.X86.AVX() {
		return
	}
	a := archsimd.LoadInt32x4([]int32{10, -20, 1000, math.MaxInt32})
	b := archsimd.LoadInt32x4([]int32{3, 7, -50, 1})
	var o [4]int32

	a.Add(b).StoreArray(&o)
	fmt.Println("i32_add:", o)
	a.Sub(b).StoreArray(&o)
	fmt.Println("i32_sub:", o)
	a.Mul(b).StoreArray(&o)
	fmt.Println("i32_mul:", o)
	a.Neg().StoreArray(&o)
	fmt.Println("i32_neg:", o)
	a.Abs().StoreArray(&o)
	fmt.Println("i32_abs:", o)
	a.Min(b).StoreArray(&o)
	fmt.Println("i32_min:", o)
	a.Max(b).StoreArray(&o)
	fmt.Println("i32_max:", o)

	a.And(b).StoreArray(&o)
	fmt.Println("i32_and:", o)
	a.AndNot(b).StoreArray(&o)
	fmt.Println("i32_andnot:", o)
	a.Or(b).StoreArray(&o)
	fmt.Println("i32_or:", o)
	a.Xor(b).StoreArray(&o)
	fmt.Println("i32_xor:", o)
	a.Not().StoreArray(&o)
	fmt.Println("i32_not:", o)

	sh := archsimd.LoadInt32x4([]int32{1, -8, 0x12345678, math.MinInt32})
	sh.ShiftAllLeft(3).StoreArray(&o)
	fmt.Println("i32_shl:", o)
	sh.ShiftAllRight(2).StoreArray(&o)
	fmt.Println("i32_shr:", o)
	sh.RotateAllLeft(4).StoreArray(&o)
	fmt.Println("i32_rotl:", o)
	sh.RotateAllRight(4).StoreArray(&o)
	fmt.Println("i32_rotr:", o)
	if runtime.GOARCH == "arm64" || archsimd.X86.AVX512() {
		sh.LeadingZeros().StoreArray(&o)
		fmt.Println("i32_clz:", o)
	}

	s16a := archsimd.LoadInt16x8([]int16{30000, -30000, 100, -100, 32767, -32768, 0, 42})
	s16b := archsimd.LoadInt16x8([]int16{10000, -10000, 200, -200, 1, -1, 5, -5})
	var o16 [8]int16
	s16a.AddSaturated(s16b).StoreArray(&o16)
	fmt.Println("i16_addsat:", o16)
	s16a.SubSaturated(s16b).StoreArray(&o16)
	fmt.Println("i16_subsat:", o16)

	u8a := archsimd.LoadUint8x16([]uint8{250, 10, 0, 255, 128, 64, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10})
	u8b := archsimd.LoadUint8x16([]uint8{20, 20, 1, 255, 128, 65, 1, 3, 0, 255, 10, 6, 8, 7, 15, 0})
	var o8 [16]uint8
	u8a.AddSaturated(u8b).StoreArray(&o8)
	fmt.Println("u8_addsat:", o8)
	u8a.SubSaturated(u8b).StoreArray(&o8)
	fmt.Println("u8_subsat:", o8)
	u8a.Average(u8b).StoreArray(&o8)
	fmt.Println("u8_avg:", o8)
	if runtime.GOARCH == "arm64" || archsimd.X86.AVX512BITALG() {
		u8a.OnesCount().StoreArray(&o8)
		fmt.Println("u8_popcnt:", o8)
	}
}

func testFloatOps() {
	if runtime.GOARCH != "arm64" && !archsimd.X86.AVX() {
		return
	}
	a := archsimd.LoadFloat32x4([]float32{1.5, -2.25, 9.0, 2.5})
	b := archsimd.LoadFloat32x4([]float32{2.0, 4.0, 3.0, -0.5})
	c := archsimd.LoadFloat32x4([]float32{0.5, 1.0, -2.0, 3.25})
	var o [4]float32

	a.Add(b).StoreArray(&o)
	fmt.Println("f32_add:", o)
	a.Sub(b).StoreArray(&o)
	fmt.Println("f32_sub:", o)
	a.Mul(b).StoreArray(&o)
	fmt.Println("f32_mul:", o)
	a.Div(b).StoreArray(&o)
	fmt.Println("f32_div:", o)
	if runtime.GOARCH == "arm64" || archsimd.X86.FMA() {
		a.MulAdd(b, c).StoreArray(&o)
		fmt.Println("f32_fma:", o)
	}
	archsimd.LoadFloat32x4([]float32{4, 9, 16, 25}).Sqrt().StoreArray(&o)
	fmt.Println("f32_sqrt:", o)
	a.Abs().StoreArray(&o)
	fmt.Println("f32_abs:", o)
	a.Neg().StoreArray(&o)
	fmt.Println("f32_neg:", o)
	a.Min(b).StoreArray(&o)
	fmt.Println("f32_min:", o)
	a.Max(b).StoreArray(&o)
	fmt.Println("f32_max:", o)

	r := archsimd.LoadFloat32x4([]float32{-2.5, -1.5, 1.5, 2.5})
	r.Ceil().StoreArray(&o)
	fmt.Println("f32_ceil:", o)
	r.Floor().StoreArray(&o)
	fmt.Println("f32_floor:", o)
	r.Trunc().StoreArray(&o)
	fmt.Println("f32_trunc:", o)
	r.Round().StoreArray(&o)
	fmt.Println("f32_round:", o)

	if runtime.GOARCH == "arm64" || archsimd.X86.FMA() {
		d1 := archsimd.LoadFloat64x2([]float64{3.5, -7.25})
		d2 := archsimd.LoadFloat64x2([]float64{2.0, 4.0})
		d3 := archsimd.LoadFloat64x2([]float64{1.25, -0.75})
		var od [2]float64
		d1.MulAdd(d2, d3).StoreArray(&od)
		fmt.Println("f64_fma:", od)
	}
}

func testCmpMasksConversionsShuffles() {
	if runtime.GOARCH != "arm64" && !archsimd.X86.AVX() {
		return
	}
	a := archsimd.LoadInt32x4([]int32{1, 5, -3, 10})
	b := archsimd.LoadInt32x4([]int32{1, 2, 0, 20})
	var o [4]int32

	mEq := a.Equal(b)
	mLt := a.Less(b)
	mGt := a.Greater(b)
	mOr := mEq.Or(mLt)
	mAnd := mOr.And(mLt)
	mEq.ToInt32x4().StoreArray(&o)
	fmt.Println("cmp_eq:", o)
	mOr.ToInt32x4().StoreArray(&o)
	fmt.Println("cmp_or:", o)
	mAnd.ToInt32x4().StoreArray(&o)
	fmt.Println("cmp_and:", o)
	a.IfElse(mGt, b).StoreArray(&o)
	fmt.Println("ifelse:", o)
	a.Masked(mOr).StoreArray(&o)
	fmt.Println("masked:", o)

	var of [4]float32
	a.ConvertToFloat32().StoreArray(&of)
	fmt.Println("i32_to_f32:", of)
	var oi [4]int32
	archsimd.LoadFloat32x4([]float32{1.9, -2.9, 42.1, 0.0}).ConvertToInt32().StoreArray(&oi)
	fmt.Println("f32_to_i32:", oi)
	var o64 [2]int64
	a.ExtendLo2ToInt64().StoreArray(&o64)
	fmt.Println("ext_i32_i64:", o64)
	if runtime.GOARCH == "arm64" || archsimd.X86.AVX512() {
		var o16 [8]int16
		archsimd.LoadInt32x4([]int32{40000, -40000, 123, -456}).SaturateToInt16().StoreArray(&o16)
		fmt.Println("sat_i32_i16:", o16)
		archsimd.LoadInt32x4([]int32{0x12345678, -1, 7, 8}).TruncToInt16().StoreArray(&o16)
		fmt.Println("trunc_i32_i16:", o16)
	}
	var ou [4]uint32
	a.ToBits().StoreArray(&ou)
	fmt.Println("tobits:", ou)
	var ou16 [8]uint16
	a.ToBits().ReshapeToUint16s().StoreArray(&ou16)
	fmt.Println("reshape_u16:", ou16)

	a.InterleaveLo(b).StoreArray(&o)
	fmt.Println("interleave_lo:", o)
	a.InterleaveHi(b).StoreArray(&o)
	fmt.Println("interleave_hi:", o)
	a.ConcatAddPairs(b).StoreArray(&o)
	fmt.Println("concat_add_pairs:", o)

	b1 := archsimd.LoadUint8x16([]uint8{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15})
	b2 := archsimd.LoadUint8x16([]uint8{16, 17, 18, 19, 20, 21, 22, 23, 24, 25, 26, 27, 28, 29, 30, 31})
	var ob [16]uint8
	b1.ConcatShiftBytesRight(b2, 5).StoreArray(&ob)
	fmt.Println("concat_shift_bytes:", ob)
}

func testStructSliceAndMethodExpr() {
	if runtime.GOARCH != "arm64" && !archsimd.X86.AVX() {
		return
	}
	box := &vecBox{
		tag: 0x5a,
		v:   archsimd.LoadInt32x4([]int32{11, 22, 33, 44}),
		end: 987654321,
	}
	addFn := archsimd.Int32x4.Add
	res := addFn(box.v, archsimd.BroadcastInt32x4(100))
	var o [4]int32
	res.StoreArray(&o)
	fmt.Println("struct_method_expr:", box.tag, o, box.end)

	vecs := make([]archsimd.Int32x4, 3)
	for i := range vecs {
		vecs[i] = archsimd.BroadcastInt32x4(int32(i + 1))
	}
	acc := vecs[0].Add(vecs[1]).Add(vecs[2])
	acc.StoreArray(&o)
	fmt.Println("slice_vecs:", o)
}

func main() {
	testLoadStoreAndElem()
	testIntArithBitwiseShift()
	testFloatOps()
	testCmpMasksConversionsShuffles()
	testStructSliceAndMethodExpr()
	testArchExtra()
	fmt.Println("ALL_COMMON_OK")
}
`

const nativeArchSIMDArm64ExtraSrc = `//go:build arm64

package main

import (
	"fmt"
	"simd/archsimd"
)

func testArchExtra() {
	a := archsimd.LoadInt32x4([]int32{10, -25, 40, -5})
	b := archsimd.LoadInt32x4([]int32{2, 3, 4, 5})
	var o [4]int32
	a.MulAdd(b, archsimd.BroadcastInt32x4(1)).StoreArray(&o)
	fmt.Println("arm64_i32_mla:", o)
	fmt.Println("arm64_reduce:", a.ReduceSum(), a.ReduceMin(), a.ReduceMax())

	var o64 [2]int64
	a.MulWidenLo(b).StoreArray(&o64)
	fmt.Println("arm64_mulwiden:", o64)

	a.LeadingSignBits().StoreArray(&o)
	fmt.Println("arm64_cls:", o)

	a.ConcatEven(b).StoreArray(&o)
	fmt.Println("arm64_concateven:", o)
	a.ConcatOdd(b).StoreArray(&o)
	fmt.Println("arm64_concatodd:", o)

	tbl := archsimd.LoadUint8x16([]uint8{10, 11, 12, 13, 14, 15, 16, 17, 18, 19, 20, 21, 22, 23, 24, 25})
	idx := archsimd.LoadUint8x16([]uint8{15, 0, 5, 16, 255, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 14})
	var olut [16]uint8
	tbl.LookupOrZero(idx).StoreArray(&olut)
	fmt.Println("arm64_lookup:", olut)

	var od [2]float64
	archsimd.LoadFloat32x4([]float32{1.25, -3.5, 99, 100}).ConvertLo2ToFloat64().StoreArray(&od)
	fmt.Println("arm64_f32_to_f64:", od)

	if archsimd.ARM64.PMULL() {
		u1 := archsimd.LoadUint64x2([]uint64{0x123456789abcdef1, 0x0fedcba987654321})
		u2 := archsimd.LoadUint64x2([]uint64{0x1111222233334444, 0x5555666677778888})
		var op [2]uint64
		u1.CarrylessMultiplyEven(u2).StoreArray(&op)
		fmt.Println("arm64_pmull_even:", op)
		u1.CarrylessMultiplyOdd(u2).StoreArray(&op)
		fmt.Println("arm64_pmull_odd:", op)
		u1.CarrylessMultiplyEvenOdd(u2).StoreArray(&op)
		fmt.Println("arm64_pmull_eo:", op)
		u1.CarrylessMultiplyOddEven(u2).StoreArray(&op)
		fmt.Println("arm64_pmull_oe:", op)
	}
}
`

const nativeArchSIMDAmd64ExtraSrc = `//go:build amd64

package main

import (
	"fmt"
	"simd/archsimd"
)

func testArchExtra() {
	fmt.Println("amd64_features:", archsimd.X86.AVX(), archsimd.X86.AVX2(), archsimd.X86.FMA(), archsimd.X86.AVX512())
	if archsimd.X86.AVX2() {
		a := archsimd.LoadInt32x8([]int32{1, 2, 3, 4, 5, 6, 7, 8})
		b := archsimd.LoadInt32x8([]int32{10, 20, 30, 40, 50, 60, 70, 80})
		var o [8]int32
		a.Add(b).StoreArray(&o)
		fmt.Println("amd64_avx2_add:", o)
	}
	if archsimd.X86.AVX512() {
		a := archsimd.LoadInt32x16([]int32{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16})
		var o [16]int32
		a.Add(archsimd.BroadcastInt32x16(100)).StoreArray(&o)
		fmt.Println("amd64_avx512_add:", o)
	}
	if archsimd.X86.AVX512VPCLMULQDQ() {
		u1 := archsimd.LoadUint64x8([]uint64{1, 2, 3, 4, 5, 6, 7, 8})
		u2 := archsimd.LoadUint64x8([]uint64{9, 10, 11, 12, 13, 14, 15, 16})
		var op [8]uint64
		u1.CarrylessMultiplyEven(u2).StoreArray(&op)
		fmt.Println("amd64_vpclmul:", op)
	}
	if archsimd.X86.AVX512VBMI2() {
		s1 := archsimd.LoadInt16x16([]int16{1, 5, 2, 8, 3, 9, 4, 7, 6, 0, 10, -1, 12, -2, 14, -3})
		s2 := archsimd.BroadcastInt16x16(4)
		var oc [16]int16
		s1.Compress(s1.Greater(s2)).StoreArray(&oc)
		fmt.Println("amd64_vbmi2_compress:", oc)
	}
}
`

const crossAmd64FMVSrc = `package main

import "simd/archsimd"

//go:noinline
func Add256(a, b []int32, dst []int32) {
	if archsimd.X86.AVX2() {
		archsimd.LoadInt32x8(a).Add(archsimd.LoadInt32x8(b)).Store(dst)
		return
	}
	for i := 0; i < 8; i++ {
		dst[i] = a[i] + b[i]
	}
}

//go:noinline
func TieredAdd(a, b []int32, dst []int32) {
	if archsimd.X86.AVX512() {
		archsimd.LoadInt32x16(a).Add(archsimd.LoadInt32x16(b)).Store(dst)
		return
	}
	if archsimd.X86.AVX2() {
		archsimd.LoadInt32x8(a).Add(archsimd.LoadInt32x8(b)).Store(dst)
		return
	}
	for i := 0; i < len(dst); i++ {
		dst[i] = a[i] + b[i]
	}
}

//go:noinline
func Clmul512(a, b []uint64, dst []uint64) {
	if archsimd.X86.AVX512VPCLMULQDQ() {
		archsimd.LoadUint64x8(a).CarrylessMultiplyEven(archsimd.LoadUint64x8(b)).Store(dst)
		return
	}
	dst[0] = a[0] ^ b[0]
}

//go:noinline
func CompressVBMI2(a, b []int16, dst []int16) {
	if archsimd.X86.AVX512VBMI2() {
		va := archsimd.LoadInt16x16(a)
		vb := archsimd.LoadInt16x16(b)
		va.Compress(va.Greater(vb)).Store(dst)
		return
	}
	copy(dst, a)
}

func main() {
	a := make([]int32, 16)
	b := make([]int32, 16)
	dst := make([]int32, 16)
	Add256(a, b, dst)
	TieredAdd(a, b, dst)
	u1, u2, ud := make([]uint64, 8), make([]uint64, 8), make([]uint64, 8)
	Clmul512(u1, u2, ud)
	s1, s2, sd := make([]int16, 16), make([]int16, 16), make([]int16, 16)
	CompressVBMI2(s1, s2, sd)
}
`

const crossArm64FMVSrc = `package main

import "simd/archsimd"

//go:noinline
func PmullKernel(a, b []uint64, dst []uint64) {
	if archsimd.ARM64.PMULL() {
		archsimd.LoadUint64x2(a).CarrylessMultiplyEven(archsimd.LoadUint64x2(b)).Store(dst)
		return
	}
	dst[0] = a[0] ^ b[0]
	dst[1] = a[1] ^ b[1]
}

func main() {
	a := []uint64{0x12345678, 0x9abcdef0}
	b := []uint64{0x0fedcba9, 0x87654321}
	dst := make([]uint64, 2)
	PmullKernel(a, b, dst)
}
`
