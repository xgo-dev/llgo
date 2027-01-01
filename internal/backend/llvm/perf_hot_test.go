package llvm_test

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/target"
)

func TestEmitPerfHotFlagsIntrinsicsAndTargetCPU(t *testing.T) {
	cgu := lir.NewCGU("example.com/perfhot", 8)
	f64T := cgu.AddType(lir.PhysF64, 8, 8)
	f32T := cgu.AddType(lir.PhysF32, 4, 4)
	i64T := cgu.AddType(lir.PhysI64, 8, 8)
	i32T := cgu.AddType(lir.PhysI32, 4, 4)
	i1T := cgu.AddType(lir.PhysI1, 1, 1)
	ptrT := cgu.AddType(lir.PhysPtr, 8, 8)
	u64Pair := cgu.AddStructType(16, 8, false, i64T, i64T)
	u32Pair := cgu.AddStructType(8, 4, false, i32T, i32T)

	// 1. FlagContract on fadd/fsub/fmul + llvm.arithmetic.fence + llvm.fmuladd.
	fnFP := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/perfhot.FP",
		Linkage: lir.LinkExternal,
		Sig: lir.FuncSig{
			CallConv: lir.CCGo,
			Params:   []lir.ParamSpec{{TypeID: f64T}, {TypeID: f64T}, {TypeID: f64T}, {TypeID: f32T}},
			Results:  []lir.TypeID{f64T},
		},
	})
	b := fnFP.AddBlock()
	a := fnFP.AddValue(b, lir.OpParam, f64T, 0, "a")
	bb := fnFP.AddValue(b, lir.OpParam, f64T, 1, "b")
	c := fnFP.AddValue(b, lir.OpParam, f64T, 2, "c")
	s := fnFP.AddValue(b, lir.OpParam, f32T, 3, "s")
	mul := fnFP.AddValue(b, lir.OpFMul, f64T, 0, "", a, bb)
	fnFP.Value(mul).AddFlags(lir.FlagContract)
	fenced := fnFP.AddValue(b, lir.OpLLVMIntrinsic, f64T, 0, "llvm.arithmetic.fence.f64", mul)
	add := fnFP.AddValue(b, lir.OpFAdd, f64T, 0, "", fenced, c)
	fnFP.Value(add).AddFlags(lir.FlagContract)
	sub := fnFP.AddValue(b, lir.OpFSub, f64T, 0, "", add, a)
	fnFP.Value(sub).AddFlags(lir.FlagContract)
	fma := fnFP.AddValue(b, lir.OpLLVMIntrinsic, f64T, 0, "llvm.fmuladd.f64", a, bb, sub)
	_ = fnFP.AddValue(b, lir.OpLLVMIntrinsic, f32T, 0, "llvm.arithmetic.fence.f32", s)
	fnFP.SetBlock(b, lir.BlockRet, []lir.ValueID{fma}, nil)

	// 2. HWUMulFull for i64 and i32.
	fnMul := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/perfhot.UMulFull",
		Linkage: lir.LinkExternal,
		Sig: lir.FuncSig{
			CallConv: lir.CCGo,
			Params:   []lir.ParamSpec{{TypeID: i64T}, {TypeID: i64T}, {TypeID: i32T}, {TypeID: i32T}},
			Results:  []lir.TypeID{u64Pair},
		},
	})
	bm := fnMul.AddBlock()
	x64 := fnMul.AddValue(bm, lir.OpParam, i64T, 0, "x64")
	y64 := fnMul.AddValue(bm, lir.OpParam, i64T, 1, "y64")
	x32 := fnMul.AddValue(bm, lir.OpParam, i32T, 2, "x32")
	y32 := fnMul.AddValue(bm, lir.OpParam, i32T, 3, "y32")
	p64 := fnMul.AddValue(bm, lir.OpHWIntrinsic, u64Pair, int64(lir.HWUMulFull), "", x64, y64)
	_ = fnMul.AddValue(bm, lir.OpHWIntrinsic, u32Pair, int64(lir.HWUMulFull), "", x32, y32)
	fnMul.SetBlock(bm, lir.BlockRet, []lir.ValueID{p64}, nil)

	// 3. AttrReadOnly + AttrNoUnwind external declaration.
	cgu.AddFunc(lir.FuncSpec{
		Sym:     "runtime.memequal",
		Linkage: lir.LinkExternal,
		Attr:    lir.AttrReadOnly | lir.AttrNoUnwind,
		Sig: lir.FuncSig{
			CallConv: lir.CCGo,
			Params:   []lir.ParamSpec{{TypeID: ptrT}, {TypeID: ptrT}, {TypeID: i64T}},
			Results:  []lir.TypeID{i1T},
		},
	})

	if err := cgu.Verify(); err != nil {
		t.Fatalf("Verify: %v", err)
	}

	darwinARM64, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}
	ir, err := llvm.EmitIR(cgu, backend.Options{
		Target:   darwinARM64,
		OptLevel: backend.OptO2,
	})
	if err != nil {
		t.Fatalf("EmitIR: %v", err)
	}
	assertContainsAll(t, ir,
		`fmul contract double`,
		`fadd contract double`,
		`fsub contract double`,
		`call double @"llvm.arithmetic.fence.f64"(double`,
		`call float @"llvm.arithmetic.fence.f32"(float`,
		`call double @"llvm.fmuladd.f64"(double`,
		`zext i64 %p0 to i128`,
		`mul nuw i128`,
		`lshr i128`,
		`zext i32 %p2 to i64`,
		`mul nuw i64`,
		`memory(read)`,
		`"target-cpu"="apple-m1"`,
	)

	// Explicit CPU override must not be overwritten by the darwin/arm64 default.
	customSpec := *darwinARM64
	customSpec.CPU = "apple-m2"
	irCustom, err := llvm.EmitIR(cgu, backend.Options{
		Target:   &customSpec,
		OptLevel: backend.OptO2,
	})
	if err != nil {
		t.Fatalf("EmitIR custom CPU: %v", err)
	}
	if !strings.Contains(irCustom, `"target-cpu"="apple-m2"`) {
		t.Fatalf("expected explicit target-cpu apple-m2 in IR:\n%s", irCustom)
	}
}

func TestEmitUMulFullValidationErrors(t *testing.T) {
	darwinARM64, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		build func(cgu *lir.CGU)
	}{
		{
			name: "wrong_arg_count",
			build: func(cgu *lir.CGU) {
				i64T := cgu.AddType(lir.PhysI64, 8, 8)
				pairT := cgu.AddStructType(16, 8, false, i64T, i64T)
				fn := cgu.AddFunc(lir.FuncSpec{
					Sym: "example.com/err.OneArg", Linkage: lir.LinkExternal,
					Sig: lir.FuncSig{CallConv: lir.CCGo, Params: []lir.ParamSpec{{TypeID: i64T}}, Results: []lir.TypeID{pairT}},
				})
				b := fn.AddBlock()
				p := fn.AddValue(b, lir.OpParam, i64T, 0, "x")
				r := fn.AddValue(b, lir.OpHWIntrinsic, pairT, int64(lir.HWUMulFull), "", p)
				fn.SetBlock(b, lir.BlockRet, []lir.ValueID{r}, nil)
			},
		},
		{
			name: "mismatched_types",
			build: func(cgu *lir.CGU) {
				i64T := cgu.AddType(lir.PhysI64, 8, 8)
				i32T := cgu.AddType(lir.PhysI32, 4, 4)
				pairT := cgu.AddStructType(16, 8, false, i64T, i64T)
				fn := cgu.AddFunc(lir.FuncSpec{
					Sym: "example.com/err.Mismatch", Linkage: lir.LinkExternal,
					Sig: lir.FuncSig{CallConv: lir.CCGo, Params: []lir.ParamSpec{{TypeID: i64T}, {TypeID: i32T}}, Results: []lir.TypeID{pairT}},
				})
				b := fn.AddBlock()
				p0 := fn.AddValue(b, lir.OpParam, i64T, 0, "x")
				p1 := fn.AddValue(b, lir.OpParam, i32T, 1, "y")
				r := fn.AddValue(b, lir.OpHWIntrinsic, pairT, int64(lir.HWUMulFull), "", p0, p1)
				fn.SetBlock(b, lir.BlockRet, []lir.ValueID{r}, nil)
			},
		},
		{
			name: "unsupported_kind",
			build: func(cgu *lir.CGU) {
				i8T := cgu.AddType(lir.PhysI8, 1, 1)
				pairT := cgu.AddStructType(2, 1, false, i8T, i8T)
				fn := cgu.AddFunc(lir.FuncSpec{
					Sym: "example.com/err.I8", Linkage: lir.LinkExternal,
					Sig: lir.FuncSig{CallConv: lir.CCGo, Params: []lir.ParamSpec{{TypeID: i8T}, {TypeID: i8T}}, Results: []lir.TypeID{pairT}},
				})
				b := fn.AddBlock()
				p0 := fn.AddValue(b, lir.OpParam, i8T, 0, "x")
				p1 := fn.AddValue(b, lir.OpParam, i8T, 1, "y")
				r := fn.AddValue(b, lir.OpHWIntrinsic, pairT, int64(lir.HWUMulFull), "", p0, p1)
				fn.SetBlock(b, lir.BlockRet, []lir.ValueID{r}, nil)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cgu := lir.NewCGU("example.com/err", 8)
			tc.build(cgu)
			if _, err := llvm.EmitIR(cgu, backend.Options{Target: darwinARM64, OptLevel: backend.OptO2}); err == nil {
				t.Fatalf("expected EmitIR error for %s", tc.name)
			}
		})
	}
}

func TestEmitUDivRemFullAMD64AndValidation(t *testing.T) {
	buildCGU := func() *lir.CGU {
		cgu := lir.NewCGU("example.com/udivrem", 8)
		i64T := cgu.AddType(lir.PhysI64, 8, 8)
		u64Pair := cgu.AddStructType(16, 8, false, i64T, i64T)
		fn := cgu.AddFunc(lir.FuncSpec{
			Sym:     "example.com/udivrem.Div128",
			Linkage: lir.LinkExternal,
			Sig: lir.FuncSig{
				CallConv: lir.CCGo,
				Params:   []lir.ParamSpec{{TypeID: i64T}, {TypeID: i64T}, {TypeID: i64T}},
				Results:  []lir.TypeID{u64Pair},
			},
		})
		b := fn.AddBlock()
		hi := fn.AddValue(b, lir.OpParam, i64T, 0, "hi")
		lo := fn.AddValue(b, lir.OpParam, i64T, 1, "lo")
		y := fn.AddValue(b, lir.OpParam, i64T, 2, "y")
		pair := fn.AddValue(b, lir.OpHWIntrinsic, u64Pair, int64(lir.HWUDivRemFull), "", hi, lo, y)
		fn.SetBlock(b, lir.BlockRet, []lir.ValueID{pair}, nil)
		if err := cgu.Verify(); err != nil {
			t.Fatalf("Verify: %v", err)
		}
		return cgu
	}

	for _, tc := range []struct{ goos, goarch string }{
		{"linux", "amd64"},
		{"windows", "amd64"},
	} {
		spec, err := target.Resolve(tc.goos, tc.goarch, "")
		if err != nil {
			t.Fatal(err)
		}
		ir, err := llvm.EmitIR(buildCGU(), backend.Options{Target: spec, OptLevel: backend.OptO2})
		if err != nil {
			t.Fatalf("%s/%s EmitIR: %v", tc.goos, tc.goarch, err)
		}
		want := `call { i64, i64 } asm "divq $4", "={ax},={dx},{ax},{dx},r,~{cc},~{dirflag},~{fpsr},~{flags}"(i64 %p1, i64 %p0, i64 %p2) nounwind memory(none)`
		if !strings.Contains(ir, want) {
			t.Fatalf("%s/%s missing expected divq inline asm %q:\n%s", tc.goos, tc.goarch, want, ir)
		}
	}

	darwinARM64, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := llvm.EmitIR(buildCGU(), backend.Options{Target: darwinARM64, OptLevel: backend.OptO2}); err == nil {
		t.Fatal("expected EmitIR error for HWUDivRemFull on darwin/arm64")
	}

	linuxAMD64, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		build func(cgu *lir.CGU)
	}{
		{
			name: "wrong_arg_count",
			build: func(cgu *lir.CGU) {
				i64T := cgu.AddType(lir.PhysI64, 8, 8)
				pairT := cgu.AddStructType(16, 8, false, i64T, i64T)
				fn := cgu.AddFunc(lir.FuncSpec{
					Sym: "example.com/err.DivTwoArgs", Linkage: lir.LinkExternal,
					Sig: lir.FuncSig{CallConv: lir.CCGo, Params: []lir.ParamSpec{{TypeID: i64T}, {TypeID: i64T}}, Results: []lir.TypeID{pairT}},
				})
				b := fn.AddBlock()
				p0 := fn.AddValue(b, lir.OpParam, i64T, 0, "hi")
				p1 := fn.AddValue(b, lir.OpParam, i64T, 1, "lo")
				r := fn.AddValue(b, lir.OpHWIntrinsic, pairT, int64(lir.HWUDivRemFull), "", p0, p1)
				fn.SetBlock(b, lir.BlockRet, []lir.ValueID{r}, nil)
			},
		},
		{
			name: "non_i64_operand",
			build: func(cgu *lir.CGU) {
				i32T := cgu.AddType(lir.PhysI32, 4, 4)
				pairT := cgu.AddStructType(8, 4, false, i32T, i32T)
				fn := cgu.AddFunc(lir.FuncSpec{
					Sym: "example.com/err.DivI32", Linkage: lir.LinkExternal,
					Sig: lir.FuncSig{CallConv: lir.CCGo, Params: []lir.ParamSpec{{TypeID: i32T}, {TypeID: i32T}, {TypeID: i32T}}, Results: []lir.TypeID{pairT}},
				})
				b := fn.AddBlock()
				p0 := fn.AddValue(b, lir.OpParam, i32T, 0, "hi")
				p1 := fn.AddValue(b, lir.OpParam, i32T, 1, "lo")
				p2 := fn.AddValue(b, lir.OpParam, i32T, 2, "y")
				r := fn.AddValue(b, lir.OpHWIntrinsic, pairT, int64(lir.HWUDivRemFull), "", p0, p1, p2)
				fn.SetBlock(b, lir.BlockRet, []lir.ValueID{r}, nil)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cgu := lir.NewCGU("example.com/err", 8)
			tc.build(cgu)
			if _, err := llvm.EmitIR(cgu, backend.Options{Target: linuxAMD64, OptLevel: backend.OptO2}); err == nil {
				t.Fatalf("expected EmitIR error for %s", tc.name)
			}
		})
	}
}
