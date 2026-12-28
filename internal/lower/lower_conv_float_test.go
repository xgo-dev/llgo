package lower_test

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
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
		name   string
		src    goir.TypeKind
		dst    goir.TypeKind
		intrin lir.HWIntrinsic
	}{
		{"f64_to_u32", goir.TypeFloat64, goir.TypeUint32, lir.HWFPToUISat},
		{"f32_to_u32", goir.TypeFloat32, goir.TypeUint32, lir.HWFPToUISat},
		{"f64_to_u64", goir.TypeFloat64, goir.TypeUint64, lir.HWFPToUISat},
		{"f64_to_i32", goir.TypeFloat64, goir.TypeInt32, lir.HWFPToSISat},
		{"f64_to_u8", goir.TypeFloat64, goir.TypeUint8, lir.HWFPToSISat},
	}

	for _, spec := range []*target.Spec{amd64Spec, arm64Spec} {
		for _, tc := range cases {
			t.Run(spec.GOARCH+"_"+tc.name, func(t *testing.T) {
				pkg := buildFloatConvPkg(t, tc.src, tc.dst)
				cgu, err := lower.Run(pkg, nil, lower.Options{
					Target:               spec,
					SaturatingFloatToInt: true,
				})
				if err != nil {
					t.Fatalf("lower.Run(%s): %v", spec.GOARCH, err)
				}
				if err := cgu.Verify(); err != nil {
					t.Fatalf("cgu.Verify(%s): %v", spec.GOARCH, err)
				}
				fn := cgu.Func("example.com/fconv.Conv")
				if fn == nil {
					t.Fatal("missing lowered func")
				}
				if got := countLIRHWIntrinsic(fn, tc.intrin); got == 0 {
					t.Errorf("%s saturating mode missing expected intrinsic %d", spec.GOARCH, tc.intrin)
				}
				if got := countLIROp(fn, lir.OpFPToSI); got != 0 {
					t.Errorf("%s saturating mode unexpectedly emitted %d OpFPToSI", spec.GOARCH, got)
				}
			})
		}
	}
}
