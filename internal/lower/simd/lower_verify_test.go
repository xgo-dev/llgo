package simd_test

import (
	"os/exec"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/target"
)

func TestLowerSIMDCoreOpsAndLLVMVerify(t *testing.T) {
	for _, tc := range []struct {
		goos, goarch string
	}{
		{"linux", "amd64"},
		{"linux", "arm64"},
	} {
		targetName := tc.goos + "/" + tc.goarch
		t.Run(targetName, func(t *testing.T) {
			spec, err := target.Resolve(tc.goos, tc.goarch, "")
			if err != nil {
				t.Fatalf("target.Resolve(%s): %v", targetName, err)
			}
			pkg := goir.NewPackage("demo/simdunit", spec.WordSize(), spec.PtrSize())
			i32 := pkg.AddBasicType(goir.TypeInt32)
			i16 := pkg.AddBasicType(goir.TypeInt16)
			u8 := pkg.AddBasicType(goir.TypeUint8)
			f32 := pkg.AddBasicType(goir.TypeFloat32)

			addNamedVec := func(name string, elem goir.TypeID, lanes int64) goir.TypeID {
				id := pkg.DeclareNamedType(name)
				pkg.CompleteVectorType(id, elem, lanes, 8)
				return id
			}
			v4i32 := addNamedVec("simd/archsimd.Int32x4", i32, 4)
			v4m32 := addNamedVec("simd/archsimd.Mask32x4", i32, 4)
			v8i16 := addNamedVec("simd/archsimd.Int16x8", i16, 8)
			v4f32 := addNamedVec("simd/archsimd.Float32x4", f32, 4)

			// Function exercising arithmetic, saturated add, compare, mask bits, shuffle, narrow.
			fnSig := pkg.AddFuncType([]goir.TypeID{v4i32, v4i32}, []goir.TypeID{u8}, directive.CallConvGo, false)
			fb := pkg.NewFuncBuilder("demo/simdunit.KernelI32", fnSig)
			b0 := fb.NewBlock()
			px := fb.Param(0)
			py := fb.Param(1)
			mem := fb.InitMem()
			sumR, memV := b0.AddCall(mem, pkg.InternSymbol("(simd/archsimd.Int32x4).Add"), []goir.TypeID{v4i32}, px, py)
			satR, memV := b0.AddCall(memV.ID(), pkg.InternSymbol("(simd/archsimd.Int32x4).AddSaturated"), []goir.TypeID{v4i32}, sumR[0].ID(), py)
			interR, memV := b0.AddCall(memV.ID(), pkg.InternSymbol("(simd/archsimd.Int32x4).InterleaveLo"), []goir.TypeID{v4i32}, satR[0].ID(), px)
			_, memV = b0.AddCall(memV.ID(), pkg.InternSymbol("(simd/archsimd.Int32x4).SaturateToInt16"), []goir.TypeID{v8i16}, interR[0].ID())
			mskR, memV := b0.AddCall(memV.ID(), pkg.InternSymbol("(simd/archsimd.Int32x4).Equal"), []goir.TypeID{v4m32}, interR[0].ID(), py)
			bitsR, _ := b0.AddCall(memV.ID(), pkg.InternSymbol("(simd/archsimd.Mask32x4).ToBits"), []goir.TypeID{u8}, mskR[0].ID())
			b0.Set(goir.Ret(bitsR[0].ID()))
			pkg.AddFunc(fb)

			// Function exercising float FMA.
			fSig := pkg.AddFuncType([]goir.TypeID{v4f32, v4f32, v4f32}, []goir.TypeID{v4f32}, directive.CallConvGo, false)
			ffb := pkg.NewFuncBuilder("demo/simdunit.KernelFMA", fSig)
			fb0 := ffb.NewBlock()
			fres, _ := fb0.AddCall(ffb.InitMem(), pkg.InternSymbol("(simd/archsimd.Float32x4).MulAdd"), []goir.TypeID{v4f32}, ffb.Param(0), ffb.Param(1), ffb.Param(2))
			fb0.Set(goir.Ret(fres[0].ID()))
			pkg.AddFunc(ffb)

			// Function exercising dynamic-index GetElem/SetElem bounds checking.
			elemSig := pkg.AddFuncType([]goir.TypeID{v4i32, u8, i32}, []goir.TypeID{i32}, directive.CallConvGo, false)
			efb := pkg.NewFuncBuilder("demo/simdunit.KernelElem", elemSig)
			eb0 := efb.NewBlock()
			setR, emem := eb0.AddCall(efb.InitMem(), pkg.InternSymbol("(simd/archsimd.Int32x4).SetElem"), []goir.TypeID{v4i32}, efb.Param(0), efb.Param(1), efb.Param(2))
			getR, _ := eb0.AddCall(emem.ID(), pkg.InternSymbol("(simd/archsimd.Int32x4).GetElem"), []goir.TypeID{i32}, setR[0].ID(), efb.Param(1))
			eb0.Set(goir.Ret(getR[0].ID()))
			pkg.AddFunc(efb)

			pkg.Freeze()
			cgu, err := lower.Run(pkg, nil, lower.Options{Target: spec})
			if err != nil {
				t.Fatalf("lower.Run: %v", err)
			}
			if err := cgu.Verify(); err != nil {
				t.Fatalf("CGU.Verify: %v", err)
			}
			ir, err := llvm.EmitIR(cgu, backend.Options{Target: spec, EmitIR: true})
			if err != nil {
				t.Fatalf("EmitIR: %v", err)
			}
			for _, want := range []string{
				"add <4 x i32>",
				"llvm.sadd.sat.v4i32",
				"shufflevector <4 x i32>",
				"icmp eq <4 x i32>",
				"llvm.fma.v4f32",
				`"runtime.panicBoundsCode"`,
			} {
				if !strings.Contains(ir, want) {
					t.Errorf("IR missing %q:\n%s", want, ir)
				}
			}
			if strings.Contains(ir, "runtime.panicIndex") {
				t.Errorf("IR must not reference non-existent runtime.panicIndex:\n%s", ir)
			}

			if _, err := exec.LookPath("clang"); err == nil {
				be, err := llvm.New(llvm.Config{})
				if err != nil {
					t.Fatalf("llvm.New: %v", err)
				}
				defer be.Close()
				out, err := be.CompileCGU(cgu, backend.Options{Target: spec, OptLevel: 2, EmitObject: true})
				if err != nil {
					t.Fatalf("CompileCGU(%s): %v", targetName, err)
				}
				if len(out.Object) == 0 {
					t.Fatalf("CompileCGU(%s) returned empty object", targetName)
				}
			}
		})
	}
}
