//go:build goexperiment.simd && (arm64 || amd64)

package archsimd

import (
	"math"
	"runtime"
	"simd/archsimd"
	"testing"
)

type vecBox struct {
	tag byte
	v   archsimd.Int32x4
	end int64
}

func TestLoadStoreBroadcastAndElem(t *testing.T) {
	if runtime.GOARCH != "arm64" && !archsimd.X86.AVX() {
		t.Skip("128-bit archsimd ops require AVX on amd64")
	}
	in := [4]int32{10, -20, 30, -40}
	v := archsimd.LoadInt32x4Array(&in)
	var out [4]int32
	v.StoreArray(&out)
	if out != in {
		t.Fatalf("Load/StoreArray = %v, want %v", out, in)
	}

	s := []int32{1, 2, 3, 4, 5}
	vs := archsimd.LoadInt32x4(s[1:])
	dst := make([]int32, 4)
	vs.Store(dst)
	if dst[0] != 2 || dst[1] != 3 || dst[2] != 4 || dst[3] != 5 {
		t.Fatalf("Load/Store slice = %v, want [2 3 4 5]", dst)
	}

	vp, n := archsimd.LoadInt32x4Part([]int32{7, 8})
	if n != 2 {
		t.Fatalf("LoadInt32x4Part len = %d, want 2", n)
	}
	vp.StoreArray(&out)
	if out != ([4]int32{7, 8, 0, 0}) {
		t.Fatalf("LoadInt32x4Part = %v, want [7 8 0 0]", out)
	}
	pDst := []int32{-1, -1, -1}
	vp.StorePart(pDst)
	if pDst[0] != 7 || pDst[1] != 8 || pDst[2] != 0 {
		t.Fatalf("StorePart = %v, want [7 8 0]", pDst)
	}

	bc := archsimd.BroadcastInt32x4(-77).SetElem(2, 999)
	if bc.GetElem(0) != -77 || bc.GetElem(2) != 999 || bc.Len() != 4 {
		t.Fatalf("Broadcast/SetElem/GetElem got (%d, %d, %d)", bc.GetElem(0), bc.GetElem(2), bc.Len())
	}
	if !catchGetElemOOB(bc, 4) || catchGetElemOOB(bc, 2) {
		t.Fatalf("GetElem OOB recover failed")
	}
	if !catchSetElemOOB(bc, 5) {
		t.Fatalf("SetElem OOB recover failed")
	}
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
	_ = fn(v, idx, 1)
	return false
}

func TestIntArithmeticBitwiseShiftAndSaturated(t *testing.T) {
	if runtime.GOARCH != "arm64" && !archsimd.X86.AVX() {
		t.Skip("128-bit archsimd ops require AVX on amd64")
	}
	a := archsimd.LoadInt32x4([]int32{10, -20, 1000, math.MaxInt32})
	b := archsimd.LoadInt32x4([]int32{3, 7, -50, 1})
	var o [4]int32

	a.Add(b).StoreArray(&o)
	if o != ([4]int32{13, -13, 950, math.MinInt32}) {
		t.Fatalf("Add = %v", o)
	}
	a.Sub(b).StoreArray(&o)
	if o != ([4]int32{7, -27, 1050, math.MaxInt32 - 1}) {
		t.Fatalf("Sub = %v", o)
	}
	a.Mul(b).StoreArray(&o)
	if o != ([4]int32{30, -140, -50000, math.MaxInt32}) {
		t.Fatalf("Mul = %v", o)
	}
	a.Min(b).StoreArray(&o)
	if o != ([4]int32{3, -20, -50, 1}) {
		t.Fatalf("Min = %v", o)
	}
	a.Max(b).StoreArray(&o)
	if o != ([4]int32{10, 7, 1000, math.MaxInt32}) {
		t.Fatalf("Max = %v", o)
	}
	a.AndNot(b).StoreArray(&o)
	if o != ([4]int32{10 &^ 3, -20 &^ 7, 1000 &^ -50, math.MaxInt32 &^ 1}) {
		t.Fatalf("AndNot = %v", o)
	}

	sh := archsimd.LoadInt32x4([]int32{1, -8, 0x100, 0})
	sh.ShiftAllLeft(3).StoreArray(&o)
	if o != ([4]int32{8, -64, 0x800, 0}) {
		t.Fatalf("ShiftAllLeft = %v", o)
	}
	sh.ShiftAllRight(2).StoreArray(&o)
	if o != ([4]int32{0, -2, 0x40, 0}) {
		t.Fatalf("ShiftAllRight = %v", o)
	}
	if runtime.GOARCH == "arm64" || archsimd.X86.AVX512() {
		sh.LeadingZeros().StoreArray(&o)
		if o != ([4]int32{31, 0, 23, 32}) {
			t.Fatalf("LeadingZeros = %v", o)
		}
	}

	s16a := archsimd.LoadInt16x8([]int16{30000, -30000, 100, -100, 32767, -32768, 0, 42})
	s16b := archsimd.LoadInt16x8([]int16{10000, -10000, 200, -200, 1, -1, 5, -5})
	var o16 [8]int16
	s16a.AddSaturated(s16b).StoreArray(&o16)
	if o16 != ([8]int16{32767, -32768, 300, -300, 32767, -32768, 5, 37}) {
		t.Fatalf("Int16x8.AddSaturated = %v", o16)
	}
	s16a.SubSaturated(s16b).StoreArray(&o16)
	if o16 != ([8]int16{20000, -20000, -100, 100, 32766, -32767, -5, 47}) {
		t.Fatalf("Int16x8.SubSaturated = %v", o16)
	}

	u8a := archsimd.LoadUint8x16([]uint8{250, 10, 0, 255, 128, 64, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10})
	u8b := archsimd.LoadUint8x16([]uint8{20, 20, 1, 255, 128, 65, 1, 3, 0, 255, 10, 6, 8, 7, 15, 0})
	var o8 [16]uint8
	u8a.AddSaturated(u8b).StoreArray(&o8)
	if o8[0] != 255 || o8[1] != 30 || o8[3] != 255 || o8[4] != 255 {
		t.Fatalf("Uint8x16.AddSaturated = %v", o8)
	}
	u8a.SubSaturated(u8b).StoreArray(&o8)
	if o8[0] != 230 || o8[1] != 0 || o8[2] != 0 || o8[3] != 0 {
		t.Fatalf("Uint8x16.SubSaturated = %v", o8)
	}
	u8a.Average(u8b).StoreArray(&o8)
	if o8[0] != 135 || o8[1] != 15 || o8[2] != 1 || o8[3] != 255 {
		t.Fatalf("Uint8x16.Average = %v", o8)
	}
	if runtime.GOARCH == "arm64" || archsimd.X86.AVX512BITALG() {
		u8a.OnesCount().StoreArray(&o8)
		if o8[2] != 0 || o8[3] != 8 || o8[4] != 1 || o8[6] != 1 {
			t.Fatalf("Uint8x16.OnesCount = %v", o8)
		}
	}
}

func TestFloatOpsAndFMA(t *testing.T) {
	if runtime.GOARCH != "arm64" && !archsimd.X86.AVX() {
		t.Skip("128-bit archsimd ops require AVX on amd64")
	}
	a := archsimd.LoadFloat32x4([]float32{1.5, -2.25, 9.0, 2.5})
	b := archsimd.LoadFloat32x4([]float32{2.0, 4.0, 3.0, -0.5})
	c := archsimd.LoadFloat32x4([]float32{0.5, 1.0, -2.0, 3.25})
	var o [4]float32

	if runtime.GOARCH == "arm64" || archsimd.X86.FMA() {
		a.MulAdd(b, c).StoreArray(&o)
		if o != ([4]float32{3.5, -8.0, 25.0, 2.0}) {
			t.Fatalf("Float32x4.MulAdd = %v", o)
		}
	}
	archsimd.LoadFloat32x4([]float32{4, 9, 16, 25}).Sqrt().StoreArray(&o)
	if o != ([4]float32{2, 3, 4, 5}) {
		t.Fatalf("Float32x4.Sqrt = %v", o)
	}
	r := archsimd.LoadFloat32x4([]float32{-2.5, -1.5, 1.5, 2.5})
	r.Round().StoreArray(&o)
	if o != ([4]float32{-2, -2, 2, 2}) {
		t.Fatalf("Float32x4.Round (ties-to-even) = %v", o)
	}
}

func TestMasksConversionsShufflesAndABI(t *testing.T) {
	if runtime.GOARCH != "arm64" && !archsimd.X86.AVX() {
		t.Skip("128-bit archsimd ops require AVX on amd64")
	}
	a := archsimd.LoadInt32x4([]int32{1, 5, -3, 10})
	b := archsimd.LoadInt32x4([]int32{1, 2, 0, 20})
	var o [4]int32

	mGt := a.Greater(b)
	a.IfElse(mGt, b).StoreArray(&o)
	if o != ([4]int32{1, 5, 0, 20}) {
		t.Fatalf("IfElse = %v", o)
	}
	a.Masked(a.Equal(b).Or(a.Less(b))).StoreArray(&o)
	if o != ([4]int32{1, 0, -3, 10}) {
		t.Fatalf("Masked = %v", o)
	}

	var o64 [2]int64
	a.ExtendLo2ToInt64().StoreArray(&o64)
	if o64 != ([2]int64{1, 5}) {
		t.Fatalf("ExtendLo2ToInt64 = %v", o64)
	}
	if runtime.GOARCH == "arm64" || archsimd.X86.AVX512() {
		var o16 [8]int16
		archsimd.LoadInt32x4([]int32{40000, -40000, 123, -456}).SaturateToInt16().StoreArray(&o16)
		if o16 != ([8]int16{32767, -32768, 123, -456, 0, 0, 0, 0}) {
			t.Fatalf("SaturateToInt16 = %v", o16)
		}
	}

	a.InterleaveLo(b).StoreArray(&o)
	if o != ([4]int32{1, 1, 5, 2}) {
		t.Fatalf("InterleaveLo = %v", o)
	}
	a.ConcatAddPairs(b).StoreArray(&o)
	if o != ([4]int32{6, 7, 3, 20}) {
		t.Fatalf("ConcatAddPairs = %v", o)
	}

	box := &vecBox{tag: 0x5a, v: a, end: 42}
	addFn := archsimd.Int32x4.Add
	addFn(box.v, b).StoreArray(&o)
	if box.tag != 0x5a || box.end != 42 || o != ([4]int32{2, 7, -3, 30}) {
		t.Fatalf("struct/method-expr = (%x, %v, %d)", box.tag, o, box.end)
	}
}
