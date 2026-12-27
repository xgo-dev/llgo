package simd_test

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

func TestAMD64LoadPartMaskedAndShuffleSemantics(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}
	pkg := goir.NewPackage("demo.simdchecks", 8, 8)
	u8 := pkg.AddBasicType(goir.TypeUint8)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	u32 := pkg.AddBasicType(goir.TypeUint32)
	u64 := pkg.AddBasicType(goir.TypeUint64)
	intT := pkg.AddBasicType(goir.TypeInt)
	sliceU32 := pkg.AddSliceType(u32)
	sliceU64 := pkg.AddSliceType(u64)

	v16u32 := pkg.AddVectorType(u32, 16, 64)
	v2u64 := pkg.AddVectorType(u64, 2, 16)
	v4i64 := pkg.AddVectorType(i64, 4, 32)
	v8i32 := pkg.AddVectorType(pkg.AddBasicType(goir.TypeInt32), 8, 32)

	symLoad16 := pkg.InternSymbol("simd/archsimd.LoadUint32x16Part")
	symLoad2 := pkg.InternSymbol("simd/archsimd.LoadUint64x2Part")
	symConcatSel := pkg.InternSymbol("(simd/archsimd.Int64x4).concatSelectedConstant")
	symPerm128 := pkg.InternSymbol("(simd/archsimd.Int32x8).ConcatPermute128Scalars")

	// 1. LoadUint32x16Part + LoadUint64x2Part must emit llvm.masked.load on partial branch.
	{
		sig := pkg.AddFuncType([]goir.TypeID{sliceU32, sliceU64}, []goir.TypeID{v16u32, intT}, directive.CallConvGo, false)
		fb := pkg.NewFuncBuilder("demo.simdchecks.LoadParts", sig)
		b0 := fb.NewBlock()
		r16, m1 := b0.AddCall(fb.InitMem(), symLoad16, []goir.TypeID{v16u32, intT}, fb.Param(0))
		r2, _ := b0.AddCall(m1.ID(), symLoad2, []goir.TypeID{v2u64, intT}, fb.Param(1))
		_ = r2[0]
		b0.Set(goir.Ret(r16[0].ID(), r2[1].ID()))
		pkg.AddFunc(fb)
	}

	// 2. Int64x4.concatSelectedConstant with selector 0x05 (bits 0,2 set -> lanes [1, 4, 3, 6]).
	{
		sig := pkg.AddFuncType([]goir.TypeID{v4i64, v4i64}, []goir.TypeID{v4i64}, directive.CallConvGo, false)
		fb := pkg.NewFuncBuilder("demo.simdchecks.Shuffle64Const", sig)
		b0 := fb.NewBlock()
		cSel := fb.AddConstInt(0, u8, 0x05)
		res, _ := b0.AddCall(fb.InitMem(), symConcatSel, []goir.TypeID{v4i64}, fb.Param(0), cSel, fb.Param(1))
		b0.Set(goir.Ret(res[0].ID()))
		pkg.AddFunc(fb)
	}

	// 3. Int32x8.ConcatPermute128Scalars must range-check lo/hi selectors via runtime.panicSimdImm.
	{
		sig := pkg.AddFuncType([]goir.TypeID{v8i32, u8, u8, v8i32}, []goir.TypeID{v8i32}, directive.CallConvGo, false)
		fb := pkg.NewFuncBuilder("demo.simdchecks.Perm128Checked", sig)
		b0 := fb.NewBlock()
		res, _ := b0.AddCall(fb.InitMem(), symPerm128, []goir.TypeID{v8i32}, fb.Param(0), fb.Param(1), fb.Param(2), fb.Param(3))
		b0.Set(goir.Ret(res[0].ID()))
		pkg.AddFunc(fb)
	}

	if err := pkg.VerifyAndFreeze(); err != nil {
		t.Fatalf("pkg.VerifyAndFreeze: %v", err)
	}
	cgu, err := lower.Run(pkg, nil, lower.Options{Target: spec})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	ir, err := llvm.EmitIR(cgu, backend.Options{Target: spec, EmitIR: true})
	if err != nil {
		t.Fatalf("llvm.EmitIR: %v", err)
	}
	if !strings.Contains(ir, `@"llvm.masked.load.v16i32.`) {
		t.Errorf("LoadUint32x16Part missing llvm.masked.load.v16i32:\n%s", ir)
	}
	if !strings.Contains(ir, `@"llvm.masked.load.v2i64.`) {
		t.Errorf("LoadUint64x2Part missing llvm.masked.load.v2i64:\n%s", ir)
	}
	if !strings.Contains(ir, `<i32 1, i32 4, i32 3, i32 6>`) {
		t.Errorf("Int64x4.concatSelectedConstant(0x05) wrong shuffle mask (want <1, 4, 3, 6>):\n%s", ir)
	}
	if !strings.Contains(ir, `@"runtime.panicSimdImm"`) {
		t.Errorf("ConcatPermute128Scalars missing runtime.panicSimdImm bounds check:\n%s", ir)
	}
	_ = ssa.NoValue
}
