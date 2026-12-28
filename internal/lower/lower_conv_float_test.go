package lower_test

import (
	"math"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

func buildFloatConvPkg(t *testing.T, srcKind, dstKind goir.TypeKind) *goir.Package {
	t.Helper()
	pkg := goir.NewPackage("example.com/fconv", 8, 8)
	srcT := pkg.AddBasicType(srcKind)
	dstT := pkg.AddBasicType(dstKind)
	sig := pkg.AddFuncType([]goir.TypeID{srcT}, []goir.TypeID{dstT}, directive.CallConvGo, false)
	fb := pkg.NewFuncBuilder("example.com/fconv.Conv", sig)
	b0 := fb.NewBlock()
	res := b0.AddOp(goir.OpConvert, dstT, ssa.NoValue, 0, 0, 0, fb.Param(0))
	b0.Set(goir.Ret(res.ID()))
	pkg.AddFunc(fb)
	pkg.Freeze()
	if err := pkg.Verify(); err != nil {
		t.Fatalf("pkg.Verify: %v", err)
	}
	return pkg
}

func countLIRHWIntrinsic(fn *lir.Func, intrin lir.HWIntrinsic) int {
	n := 0
	for bi := range fn.NumBlocks() {
		b := fn.Block(ssa.BlockID(bi))
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op == lir.OpHWIntrinsic && lir.HWIntrinsic(v.AuxInt) == intrin {
				n++
			}
		}
	}
	return n
}

func TestFloatToIntLoweringAMD64VsARM64(t *testing.T) {
	amd64Spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatalf("resolve amd64: %v", err)
	}
	arm64Spec, err := target.Resolve("linux", "arm64", "")
	if err != nil {
		t.Fatalf("resolve arm64: %v", err)
	}

	cases := []struct {
		name         string
		src          goir.TypeKind
		dst          goir.TypeKind
		arm64Intrin  lir.HWIntrinsic
		wantAMD64F2I int
		wantAMD64Or  bool
	}{
		{"f64_to_i64", goir.TypeFloat64, goir.TypeInt64, lir.HWFPToSISat, 1, false},
		{"f64_to_i32", goir.TypeFloat64, goir.TypeInt32, lir.HWFPToSISat, 1, false},
		{"f64_to_i8", goir.TypeFloat64, goir.TypeInt8, lir.HWFPToSISat, 1, false},
		{"f32_to_i64", goir.TypeFloat32, goir.TypeInt64, lir.HWFPToSISat, 1, false},
		{"f64_to_u8", goir.TypeFloat64, goir.TypeUint8, lir.HWFPToSISat, 1, false},
		{"f64_to_u16", goir.TypeFloat64, goir.TypeUint16, lir.HWFPToSISat, 1, false},
		{"f64_to_u32", goir.TypeFloat64, goir.TypeUint32, lir.HWFPToSISat, 1, false},
		{"f64_to_u64", goir.TypeFloat64, goir.TypeUint64, lir.HWFPToUISat, 1, true},
		{"f32_to_u64", goir.TypeFloat32, goir.TypeUint64, lir.HWFPToUISat, 1, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pkg := buildFloatConvPkg(t, tc.src, tc.dst)

			// AMD64: must lower via guarded OpFPToSI (never saturating intrinsics).
			amd64CGU, err := lower.Run(pkg, nil, lower.Options{Target: amd64Spec})
			if err != nil {
				t.Fatalf("lower.Run(amd64): %v", err)
			}
			if err := amd64CGU.Verify(); err != nil {
				t.Fatalf("amd64CGU.Verify: %v", err)
			}
			amd64Fn := amd64CGU.Func("example.com/fconv.Conv")
			if amd64Fn == nil {
				t.Fatal("missing lowered amd64 func")
			}
			if got := countLIRHWIntrinsic(amd64Fn, lir.HWFPToSISat) + countLIRHWIntrinsic(amd64Fn, lir.HWFPToUISat); got != 0 {
				t.Errorf("amd64 unexpectedly emitted %d saturating float-to-int intrinsics", got)
			}
			if got := countLIROp(amd64Fn, lir.OpFPToSI); got < tc.wantAMD64F2I {
				t.Errorf("amd64 emitted %d OpFPToSI ops, want at least %d", got, tc.wantAMD64F2I)
			}
			if got := countLIROp(amd64Fn, lir.OpSelect); got == 0 {
				t.Errorf("amd64 expected guarded OpSelect to avoid LLVM fptosi poison on NaN/overflow")
			}
			if tc.wantAMD64Or && countLIROp(amd64Fn, lir.OpOr) < 2 {
				t.Errorf("amd64 uint64 conversion expected OpOr for 2^63 split path")
			}

			// ARM64: must retain hardware saturating float-to-int intrinsic.
			arm64CGU, err := lower.Run(pkg, nil, lower.Options{Target: arm64Spec})
			if err != nil {
				t.Fatalf("lower.Run(arm64): %v", err)
			}
			if err := arm64CGU.Verify(); err != nil {
				t.Fatalf("arm64CGU.Verify: %v", err)
			}
			arm64Fn := arm64CGU.Func("example.com/fconv.Conv")
			if arm64Fn == nil {
				t.Fatal("missing lowered arm64 func")
			}
			if got := countLIRHWIntrinsic(arm64Fn, tc.arm64Intrin); got == 0 {
				t.Errorf("arm64 missing expected intrinsic %d", tc.arm64Intrin)
			}
		})
	}
}

func TestFloatToIntSaturatingModeAMD64AndARM64(t *testing.T) {
	amd64Spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatalf("resolve amd64: %v", err)
	}
	arm64Spec, err := target.Resolve("linux", "arm64", "")
	if err != nil {
		t.Fatalf("resolve arm64: %v", err)
	}

	cases := []struct {
		name        string
		src         goir.TypeKind
		dst         goir.TypeKind
		arm64Intrin lir.HWIntrinsic
		amd64OrMin  int
	}{
		{"f64_to_u32", goir.TypeFloat64, goir.TypeUint32, lir.HWFPToUISat, 2},
		{"f32_to_u32", goir.TypeFloat32, goir.TypeUint32, lir.HWFPToUISat, 2},
		{"f64_to_u64", goir.TypeFloat64, goir.TypeUint64, lir.HWFPToUISat, 2},
		{"f64_to_i32", goir.TypeFloat64, goir.TypeInt32, lir.HWFPToSISat, 1},
		{"f64_to_i64", goir.TypeFloat64, goir.TypeInt64, lir.HWFPToSISat, 1},
		{"f64_to_u8", goir.TypeFloat64, goir.TypeUint8, lir.HWFPToSISat, 1},
	}

	for _, tc := range cases {
		t.Run("arm64_"+tc.name, func(t *testing.T) {
			pkg := buildFloatConvPkg(t, tc.src, tc.dst)
			cgu, err := lower.Run(pkg, nil, lower.Options{
				Target:               arm64Spec,
				SaturatingFloatToInt: true,
			})
			if err != nil {
				t.Fatalf("lower.Run(arm64): %v", err)
			}
			if err := cgu.Verify(); err != nil {
				t.Fatalf("cgu.Verify(arm64): %v", err)
			}
			fn := cgu.Func("example.com/fconv.Conv")
			if fn == nil {
				t.Fatal("missing lowered func")
			}
			if got := countLIRHWIntrinsic(fn, tc.arm64Intrin); got == 0 {
				t.Errorf("arm64 saturating mode missing expected intrinsic %d", tc.arm64Intrin)
			}
			if got := countLIROp(fn, lir.OpFPToSI); got != 0 {
				t.Errorf("arm64 saturating mode unexpectedly emitted %d OpFPToSI", got)
			}
		})

		t.Run("amd64_"+tc.name, func(t *testing.T) {
			pkg := buildFloatConvPkg(t, tc.src, tc.dst)
			cgu, err := lower.Run(pkg, nil, lower.Options{
				Target:               amd64Spec,
				SaturatingFloatToInt: true,
			})
			if err != nil {
				t.Fatalf("lower.Run(amd64): %v", err)
			}
			if err := cgu.Verify(); err != nil {
				t.Fatalf("cgu.Verify(amd64): %v", err)
			}
			fn := cgu.Func("example.com/fconv.Conv")
			if fn == nil {
				t.Fatal("missing lowered func")
			}
			// AMD64 converthash must preserve Go 1.27 sign-dependent +/-qNaN
			// results via guarded OpFPToSI + sign-bit XOR/SAR fixup rather than
			// llvm.fptosi.sat/fptoui.sat (which return 0 for all NaNs).
			if got := countLIRHWIntrinsic(fn, lir.HWFPToSISat) + countLIRHWIntrinsic(fn, lir.HWFPToUISat); got != 0 {
				t.Errorf("amd64 saturating mode must not emit llvm.fptosi.sat/fptoui.sat (got %d)", got)
			}
			if got := countLIROp(fn, lir.OpFPToSI); got == 0 {
				t.Error("amd64 saturating mode missing guarded OpFPToSI")
			}
			if got := countLIROp(fn, lir.OpBitCast); got == 0 {
				t.Error("amd64 saturating mode missing float-sign OpBitCast")
			}
			if got := countLIROp(fn, lir.OpAShr); got == 0 {
				t.Error("amd64 saturating mode missing sign-mask OpAShr")
			}
			if got := countLIROp(fn, lir.OpXor); got < 2 {
				t.Errorf("amd64 saturating mode emitted %d OpXor, want >= 2", got)
			}
			if got := countLIROp(fn, lir.OpOr); got < tc.amd64OrMin {
				t.Errorf("amd64 saturating mode emitted %d OpOr, want >= %d", got, tc.amd64OrMin)
			}
		})
	}
}

func evalAMD64SignedSat(x float64, bits uint) int64 {
	bound := float64(uint64(1) << (bits - 1))
	minInt := int64(-1) << (bits - 1)
	var y int64
	if math.IsNaN(x) || x < -bound || x >= bound {
		y = minInt
	} else {
		y = int64(x)
	}
	var signAligned int64
	if bits == 32 {
		signAligned = int64(int32(math.Float64bits(x) >> 32))
		y = int64(int32(y))
		notSign := ^int32(signAligned)
		flip := (int32(y) & notSign) >> 31
		return int64(int32(y) ^ flip)
	}
	signAligned = int64(math.Float64bits(x))
	flip := (y & ^signAligned) >> 63
	return y ^ flip
}

func evalAMD64UnsignedSat(x float64, bits uint) uint64 {
	cutoff := float64(uint64(1) << (bits - 1))
	if x < cutoff {
		if x < 0 {
			return 0
		}
		if bits == 32 {
			return uint64(uint32(evalAMD64SignedSat(x, 32)))
		}
		return uint64(evalAMD64SignedSat(x, 64))
	}
	// Preserve original sign bit of x for +/-qNaN just as lowering passes src as signSrc.
	adj := x - cutoff
	bound := cutoff
	minInt := int64(-1) << (bits - 1)
	var y int64
	if math.IsNaN(adj) || adj < -bound || adj >= bound {
		y = minInt
	} else {
		y = int64(adj)
	}
	if bits == 32 {
		signAligned := int32(math.Float64bits(x) >> 32)
		flip := (int32(y) & ^signAligned) >> 31
		ret := uint32(int32(y) ^ flip)
		return uint64(ret | (uint32(1) << 31))
	}
	signAligned := int64(math.Float64bits(x))
	flip := (y & ^signAligned) >> 63
	return uint64(y^flip) | (uint64(1) << 63)
}

func TestFloatToIntAMD64SaturatingEmitIRAndNaNParity(t *testing.T) {
	amd64Spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatalf("resolve amd64: %v", err)
	}

	for _, tc := range []struct {
		name string
		src  goir.TypeKind
		dst  goir.TypeKind
	}{
		{"f64_to_i32", goir.TypeFloat64, goir.TypeInt32},
		{"f64_to_i64", goir.TypeFloat64, goir.TypeInt64},
		{"f64_to_u32", goir.TypeFloat64, goir.TypeUint32},
		{"f64_to_u64", goir.TypeFloat64, goir.TypeUint64},
		{"f32_to_u32", goir.TypeFloat32, goir.TypeUint32},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pkg := buildFloatConvPkg(t, tc.src, tc.dst)
			cgu, err := lower.Run(pkg, nil, lower.Options{
				Target:               amd64Spec,
				SaturatingFloatToInt: true,
			})
			if err != nil {
				t.Fatalf("lower.Run: %v", err)
			}
			ir, err := llvm.EmitIR(cgu, backend.Options{Target: amd64Spec})
			if err != nil {
				t.Fatalf("llvm.EmitIR: %v", err)
			}
			if strings.Contains(ir, "llvm.fptosi.sat") || strings.Contains(ir, "llvm.fptoui.sat") {
				t.Fatalf("amd64 saturating IR must not call llvm.fptosi.sat/fptoui.sat:\n%s", ir)
			}
			for _, want := range []string{"fptosi ", "bitcast ", "ashr ", "xor "} {
				if !strings.Contains(ir, want) {
					t.Fatalf("amd64 saturating IR missing %q:\n%s", want, ir)
				}
			}
		})
	}

	posNaN := math.Float64frombits(0x7ff8000000000001)
	negNaN := math.Float64frombits(0xfff8000000000001)
	posInf := math.Inf(1)
	negInf := math.Inf(-1)

	if got := evalAMD64SignedSat(posNaN, 32); got != math.MaxInt32 {
		t.Fatalf("int32(+qNaN) = %d, want MaxInt32", got)
	}
	if got := evalAMD64SignedSat(negNaN, 32); got != math.MinInt32 {
		t.Fatalf("int32(-qNaN) = %d, want MinInt32", got)
	}
	if got := evalAMD64SignedSat(posInf, 64); got != math.MaxInt64 {
		t.Fatalf("int64(+Inf) = %d, want MaxInt64", got)
	}
	if got := evalAMD64SignedSat(negInf, 64); got != math.MinInt64 {
		t.Fatalf("int64(-Inf) = %d, want MinInt64", got)
	}
	if got := evalAMD64UnsignedSat(posNaN, 32); got != math.MaxUint32 {
		t.Fatalf("uint32(+qNaN) = %#x, want MaxUint32", got)
	}
	if got := evalAMD64UnsignedSat(negNaN, 32); got != 1<<31 {
		t.Fatalf("uint32(-qNaN) = %#x, want 0x80000000", got)
	}
	if got := evalAMD64UnsignedSat(-1.0, 32); got != 0 {
		t.Fatalf("uint32(-1.0) = %#x, want 0", got)
	}
	if got := evalAMD64UnsignedSat(posNaN, 64); got != math.MaxUint64 {
		t.Fatalf("uint64(+qNaN) = %#x, want MaxUint64", got)
	}
	if got := evalAMD64UnsignedSat(negNaN, 64); got != 1<<63 {
		t.Fatalf("uint64(-qNaN) = %#x, want 0x8000000000000000", got)
	}
	if got := evalAMD64UnsignedSat(negInf, 64); got != 0 {
		t.Fatalf("uint64(-Inf) = %#x, want 0", got)
	}
}

func TestLowerDisableInlineAndDisableOptAttrs(t *testing.T) {
	amd64Spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatalf("resolve amd64: %v", err)
	}
	const src = `package caller

func Add(x int64) int64 { return x + 1 }

func Call(x int64) int64 { return Add(x) }
`
	pkg, _ := buildLowerFromGoSrc(t, "example.com/caller", src, gc.ProfilePrecise)

	t.Run("disable_inline_stamps_func_and_call_site", func(t *testing.T) {
		cgu, err := lower.Run(pkg, nil, lower.Options{
			Target:        amd64Spec,
			DisableInline: true,
		})
		if err != nil {
			t.Fatalf("lower.Run: %v", err)
		}
		fn := cgu.Func("example.com/caller.Call")
		if fn == nil || !fn.Spec.HasAttr(lir.AttrNoInline) {
			t.Fatalf("DisableInline must stamp lir.AttrNoInline on package-defined func, got %v", fn)
		}
		foundCall := false
		for bi := range fn.NumBlocks() {
			b := fn.Block(ssa.BlockID(bi))
			for vi := range b.NumValues() {
				v := b.Value(vi)
				if v.Op == lir.OpCall && v.AuxSym == "example.com/caller.Add" {
					foundCall = true
					if !v.HasFlag(lir.FlagNoInline) {
						t.Fatal("DisableInline must stamp lir.FlagNoInline on call site in caller")
					}
				}
			}
		}
		if !foundCall {
			t.Fatal("missing call to example.com/caller.Add")
		}
		ir, err := llvm.EmitIR(cgu, backend.Options{Target: amd64Spec, OptLevel: backend.OptO2})
		if err != nil {
			t.Fatalf("llvm.EmitIR: %v", err)
		}
		if !strings.Contains(ir, ") noinline") {
			t.Fatalf("DisableInline LLVM IR missing call-site noinline:\n%s", ir)
		}
	})

	t.Run("disable_opt_stamps_optnone_noinline_and_suppresses_minsize", func(t *testing.T) {
		cgu, err := lower.Run(pkg, nil, lower.Options{
			Target:     amd64Spec,
			DisableOpt: true,
		})
		if err != nil {
			t.Fatalf("lower.Run: %v", err)
		}
		fn := cgu.Func("example.com/caller.Call")
		if fn == nil || !fn.Spec.HasAttr(lir.AttrOptNone) || !fn.Spec.HasAttr(lir.AttrNoInline) {
			t.Fatalf("DisableOpt must stamp AttrOptNone|AttrNoInline, got %v", fn)
		}
		ir, err := llvm.EmitIR(cgu, backend.Options{Target: amd64Spec, OptLevel: backend.OptOz})
		if err != nil {
			t.Fatalf("llvm.EmitIR: %v", err)
		}
		if !strings.Contains(ir, "noinline optnone") {
			t.Fatalf("DisableOpt LLVM IR missing noinline optnone:\n%s", ir)
		}
		if strings.Contains(ir, "minsize") || strings.Contains(ir, "optsize") {
			t.Fatalf("DisableOpt LLVM IR must suppress minsize/optsize under OptOz:\n%s", ir)
		}
	})

	t.Run("staticdata_rejects_static_runtime_gtls_reloc", func(t *testing.T) {
		badPkg := goir.NewPackage("example.com/badtls", 8, 8)
		ptrT := badPkg.AddBasicType(goir.TypeUnsafePtr)
		g := goir.Global{Sym: "example.com/badtls.ptr", TypeID: ptrT}
		g.SetData(make([]byte, 8))
		g.SetRelocs([]goir.GlobalReloc{{Offset: 0, Sym: "runtime.gTLS"}})
		badPkg.AddGlobal(g)
		badPkg.Freeze()
		if _, err := lower.Run(badPkg, nil, lower.Options{Target: amd64Spec}); err == nil {
			t.Fatal("lower.Run must reject static global relocation targeting thread_local runtime.gTLS")
		} else if !strings.Contains(err.Error(), "runtime.gTLS") {
			t.Fatalf("unexpected error for static runtime.gTLS reloc: %v", err)
		}
	})
}
