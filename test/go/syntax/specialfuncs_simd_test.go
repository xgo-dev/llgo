//go:build goexperiment.simd && (amd64 || arm64)

package syntax_test

import (
	"runtime"
	"simd/archsimd"
	"testing"
)

type vecAdder interface {
	AddVec(archsimd.Int32x4, archsimd.Int32x4) archsimd.Int32x4
}

type vecAdderImpl struct{}

func (vecAdderImpl) AddVec(a, b archsimd.Int32x4) archsimd.Int32x4 {
	return a.Add(b)
}

func TestArchSIMDAnd5FormInvocation(t *testing.T) {
	if runtime.GOARCH != "arm64" && !archsimd.X86.AVX() {
		t.Skip("128-bit archsimd requires AVX on amd64")
	}

	inA := [4]int32{10, -20, 30, 40}
	inB := [4]int32{1, 2, -5, 60}
	wantSum := [4]int32{11, -18, 25, 100}

	a := archsimd.LoadInt32x4Array(&inA)
	b := archsimd.LoadInt32x4Array(&inB)
	var out [4]int32

	// 1. Direct call
	a.Add(b).StoreArray(&out)
	if out != wantSum {
		t.Fatalf("direct Int32x4.Add = %v, want %v", out, wantSum)
	}

	// 2. Method value and method expression (funcval)
	mv := a.Add
	mv(b).StoreArray(&out)
	if out != wantSum {
		t.Fatalf("method value Int32x4.Add = %v, want %v", out, wantSum)
	}
	me := archsimd.Int32x4.Add
	me(a, b).StoreArray(&out)
	if out != wantSum {
		t.Fatalf("method expr Int32x4.Add = %v, want %v", out, wantSum)
	}

	// 3. Interface call (typed interface + any assertion)
	var adder vecAdder = vecAdderImpl{}
	adder.AddVec(a, b).StoreArray(&out)
	if out != wantSum {
		t.Fatalf("interface Int32x4.Add = %v, want %v", out, wantSum)
	}
	var anyMe any = archsimd.Int32x4.Add
	anyMe.(func(archsimd.Int32x4, archsimd.Int32x4) archsimd.Int32x4)(a, b).StoreArray(&out)
	if out != wantSum {
		t.Fatalf("any Int32x4.Add = %v, want %v", out, wantSum)
	}

	// 4. Closure capture
	cl := func(x archsimd.Int32x4) archsimd.Int32x4 { return a.Add(x) }
	cl(b).StoreArray(&out)
	if out != wantSum {
		t.Fatalf("closure Int32x4.Add = %v, want %v", out, wantSum)
	}

	// 5. Masks, partial load, float FMA/Sqrt, and feature-guarded ops
	mGt := a.Greater(b)
	a.IfElse(mGt, b).StoreArray(&out)
	if out != ([4]int32{10, 2, 30, 60}) {
		t.Fatalf("IfElse = %v", out)
	}
	vp, n := archsimd.LoadInt32x4Part([]int32{7, 8})
	vp.StoreArray(&out)
	if n != 2 || out != ([4]int32{7, 8, 0, 0}) {
		t.Fatalf("LoadInt32x4Part = (%d, %v)", n, out)
	}
	var fOut [4]float32
	archsimd.LoadFloat32x4([]float32{4, 9, 16, 25}).Sqrt().StoreArray(&fOut)
	if fOut != ([4]float32{2, 3, 4, 5}) {
		t.Fatalf("Float32x4.Sqrt = %v", fOut)
	}
	if runtime.GOARCH == "arm64" || archsimd.X86.FMA() {
		fa := archsimd.LoadFloat32x4([]float32{1.5, -2.0, 3.0, 4.0})
		fb := archsimd.LoadFloat32x4([]float32{2.0, 3.0, 4.0, 0.5})
		fc := archsimd.LoadFloat32x4([]float32{0.5, 1.0, -2.0, 1.0})
		fa.MulAdd(fb, fc).StoreArray(&fOut)
		if fOut != ([4]float32{3.5, -5.0, 10.0, 3.0}) {
			t.Fatalf("Float32x4.MulAdd = %v", fOut)
		}
	}
}
