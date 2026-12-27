//go:build goexperiment.simd && (amd64 || arm64 || wasm)

package simd_test

import (
	"simd/archsimd"
	"testing"
)

//go:noinline
func archsimdZeroAllocKernel(a, b, out *[4]int32, fa, fb, fc, fout *[4]float32) {
	va := archsimd.LoadInt32x4Array(a)
	vb := archsimd.LoadInt32x4Array(b)
	sum := va.Add(vb).Max(vb)
	mask := va.Greater(vb)
	sum.IfElse(mask, vb).StoreArray(out)

	vfa := archsimd.LoadFloat32x4Array(fa)
	vfb := archsimd.LoadFloat32x4Array(fb)
	vfc := archsimd.LoadFloat32x4Array(fc)
	vfa.MulAdd(vfb, vfc).Sqrt().StoreArray(fout)
}

func TestSIMDHotKernelZeroAlloc(t *testing.T) {
	a := [4]int32{10, -2, 30, 4}
	b := [4]int32{3, 5, 10, 40}
	var out [4]int32
	fa := [4]float32{1, 2, 3, 4}
	fb := [4]float32{2, 3, 4, 5}
	fc := [4]float32{7, 10, 13, 16}
	var fout [4]float32

	allocs := testing.AllocsPerRun(100, func() {
		archsimdZeroAllocKernel(&a, &b, &out, &fa, &fb, &fc, &fout)
	})
	if allocs != 0 {
		t.Fatalf("archsimd hot kernel allocated %v allocs/run, want 0", allocs)
	}
	wantI := [4]int32{13, 5, 40, 40}
	if out != wantI {
		t.Fatalf("int32 kernel = %v, want %v", out, wantI)
	}
	wantF := [4]float32{3, 4, 5, 6}
	if fout != wantF {
		t.Fatalf("float32 kernel = %v, want %v", fout, wantF)
	}
}
