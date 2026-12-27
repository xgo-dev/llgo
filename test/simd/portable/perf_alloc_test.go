//go:build goexperiment.simd && (amd64 || arm64 || wasm)

package portable

import (
	"simd"
	"testing"
)

//go:noinline
func portableZeroAllocLoop(dst, a, b []int32, fdst, fa, fb, fc []float32) {
	n := (simd.Int32s{}).Len()
	for i := 0; i+n <= len(a); i += n {
		va := simd.LoadInt32s(a[i:])
		vb := simd.LoadInt32s(b[i:])
		sum := va.Add(vb).Max(vb)
		sum.IfElse(va.Greater(vb), vb).Store(dst[i:])
	}
	fn := (simd.Float32s{}).Len()
	for i := 0; i+fn <= len(fa); i += fn {
		vfa := simd.LoadFloat32s(fa[i:])
		vfb := simd.LoadFloat32s(fb[i:])
		vfc := simd.LoadFloat32s(fc[i:])
		vfa.MulAdd(vfb, vfc).Sqrt().Store(fdst[i:])
	}
}

func TestPortableHotLoopZeroAlloc(t *testing.T) {
	a := make([]int32, 64)
	b := make([]int32, 64)
	dst := make([]int32, 64)
	fa := make([]float32, 64)
	fb := make([]float32, 64)
	fc := make([]float32, 64)
	fdst := make([]float32, 64)
	for i := range 64 {
		a[i] = int32(i + 10)
		b[i] = int32(i%7 + 1)
		fa[i] = 2
		fb[i] = 3
		fc[i] = 10
	}

	allocs := testing.AllocsPerRun(100, func() {
		portableZeroAllocLoop(dst, a, b, fdst, fa, fb, fc)
	})
	if allocs != 0 {
		t.Fatalf("portable simd hot loop allocated %v allocs/run, want 0 (emulated=%v width=%d)",
			allocs, simd.Emulated(), simd.VectorBitSize())
	}
	if dst[0] != 11 || fdst[0] != 4 {
		t.Fatalf("portable simd result mismatch: dst[0]=%d fdst[0]=%v", dst[0], fdst[0])
	}
}
