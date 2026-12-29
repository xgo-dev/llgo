package cabi_test

import (
	"bytes"
	"fmt"
	"os/exec"
	"regexp"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/backend/llvm/cabi"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/target"
)

type fixtureTypes struct {
	cgu         *lir.CGU
	i1          lir.TypeID
	i8          lir.TypeID
	i16         lir.TypeID
	i32         lir.TypeID
	i64         lir.TypeID
	f32         lir.TypeID
	f64         lir.TypeID
	ptr         lir.TypeID
	f2          lir.TypeID
	i2          lir.TypeID
	padFD       lir.TypeID
	realPadFD   lir.TypeID
	trailDF     lir.TypeID
	realTrailDF lir.TypeID
	vec3        lir.TypeID
	vec2d       lir.TypeID
	s24         lir.TypeID
	s72         lir.TypeID
}

func makeFixtures(addrSize int64) fixtureTypes {
	cgu := lir.NewCGU("cabi.matrix", addrSize)
	i1 := cgu.AddType(lir.PhysI1, 1, 1)
	i8 := cgu.AddType(lir.PhysI8, 1, 1)
	i16 := cgu.AddType(lir.PhysI16, 2, 2)
	i32 := cgu.AddType(lir.PhysI32, 4, 4)
	i64 := cgu.AddType(lir.PhysI64, 8, 8)
	f32 := cgu.AddType(lir.PhysF32, 4, 4)
	f64 := cgu.AddType(lir.PhysF64, 8, 8)
	ptr := cgu.AddType(lir.PhysPtr, addrSize, addrSize)
	arr4u8 := cgu.AddArrayType(i8, 4)
	arr9i64 := cgu.AddArrayType(i64, 9)

	// Align of i64/f64 depends on target (4 on linux/386, 8 elsewhere), but for
	// classification matrix we model standard C struct alignments explicitly.
	i64Align := int64(8)
	if addrSize == 4 {
		i64Align = 8
	}

	return fixtureTypes{
		cgu: cgu,
		i1:  i1, i8: i8, i16: i16, i32: i32, i64: i64, f32: f32, f64: f64, ptr: ptr,
		f2:          cgu.AddStructType(8, 4, false, f32, f32),
		i2:          cgu.AddStructType(8, 4, false, i32, i32),
		padFD:       cgu.AddStructTypeWithPadding(16, i64Align, true, []lir.TypeID{f32, arr4u8, f64}, []bool{false, true, false}),
		realPadFD:   cgu.AddStructType(16, i64Align, true, f32, arr4u8, f64),
		trailDF:     cgu.AddStructTypeWithPadding(16, i64Align, true, []lir.TypeID{f64, f32, arr4u8}, []bool{false, false, true}),
		realTrailDF: cgu.AddStructType(16, i64Align, true, f64, f32, arr4u8),
		vec3:        cgu.AddStructType(12, 4, false, f32, f32, f32),
		vec2d:       cgu.AddStructType(16, i64Align, false, f64, f64),
		s24:         cgu.AddStructType(24, i64Align, false, i64, i64, i64),
		s72:         cgu.AddStructType(72, i64Align, false, arr9i64),
	}
}

func planSignature(t *testing.T, spec *target.Spec, addrSize int64, cgu *lir.CGU, sig lir.FuncSig) *cabi.Plan {
	t.Helper()
	ct := cabi.ResolveTarget(spec, addrSize)
	plan, err := cabi.ComputePlan(ct, cgu, sig, false)
	if err != nil {
		t.Fatalf("ComputePlan(%s): %v", spec.Triple, err)
	}
	return plan
}

func formatPlanSig(p *cabi.Plan) string {
	var sb strings.Builder
	if p.LLVMCallConv != "" {
		sb.WriteString(p.LLVMCallConv)
		sb.WriteByte(' ')
	}
	sb.WriteString(p.Ret.LLVMRetHeader())
	sb.WriteByte('(')
	for i, lp := range p.LLVMParams {
		if i > 0 {
			sb.WriteString(", ")
		}
		sb.WriteString(lp.TypeStr)
		if lp.Attrs != "" {
			sb.WriteByte(' ')
			sb.WriteString(lp.Attrs)
		}
	}
	if p.Variadic {
		if len(p.LLVMParams) > 0 {
			sb.WriteString(", ")
		}
		sb.WriteString("...")
	}
	sb.WriteByte(')')
	return sb.String()
}

func TestClassificationMatrixAcrossTargets(t *testing.T) {
	f64 := makeFixtures(8)
	f32 := makeFixtures(4)

	type targetCase struct {
		name     string
		spec     *target.Spec
		addrSize int64
		fx       fixtureTypes
		want     map[string]string
	}

	cases := []targetCase{
		{
			name:     "arm64-darwin",
			spec:     &target.Spec{GOOS: "darwin", GOARCH: "arm64", Triple: "arm64-apple-macosx14.0.0"},
			addrSize: 8,
			fx:       f64,
			want: map[string]string{
				"F2":          "[2 x float]([2 x float])",
				"I2":          "i64(i64)",
				"PadFD":       "[2 x i64]([2 x i64])",
				"RealPadFD":   "[2 x i64]([2 x i64])",
				"TrailDF":     "[2 x i64]([2 x i64])",
				"RealTrailDF": "[2 x i64]([2 x i64])",
				"SChar":       "signext i8(i8 signext)",
				"UChar":       "zeroext i8(i8 zeroext)",
				"S16":         "signext i16(i16 signext)",
				"U16":         "zeroext i16(i16 zeroext)",
				"Bool":        "zeroext i1(i1 zeroext)",
				"I32":         "i32(i32)",
				"Vec3":        "[3 x float]([3 x float])",
				"Vec2d":       "[2 x double]([2 x double])",
				"S24":         "void(ptr sret([24 x i8]) align 8, ptr)",
				"S72":         "void(ptr sret([72 x i8]) align 8, ptr)",
			},
		},
		{
			name:     "aarch64-linux",
			spec:     &target.Spec{GOOS: "linux", GOARCH: "arm64", Triple: "aarch64-unknown-linux-gnu"},
			addrSize: 8,
			fx:       f64,
			want: map[string]string{
				"F2":    "[2 x float]([2 x float])",
				"I2":    "i64(i64)",
				"SChar": "i8(i8)",
				"UChar": "i8(i8)",
				"Bool":  "i1(i1)",
				"Vec3":  "[3 x float]([3 x float])",
				"S24":   "void(ptr sret([24 x i8]) align 8, ptr)",
			},
		},
		{
			name:     "x86_64-linux",
			spec:     &target.Spec{GOOS: "linux", GOARCH: "amd64", Triple: "x86_64-unknown-linux-gnu"},
			addrSize: 8,
			fx:       f64,
			want: map[string]string{
				"F2":          "<2 x float>(<2 x float>)",
				"I2":          "i64(i64)",
				"PadFD":       "{ float, double }(float, double)",
				"RealPadFD":   "{ i64, double }(i64, double)",
				"TrailDF":     "{ double, float }(double, float)",
				"RealTrailDF": "{ double, i64 }(double, i64)",
				"SChar":       "signext i8(i8 signext)",
				"UChar":       "zeroext i8(i8 zeroext)",
				"S16":         "signext i16(i16 signext)",
				"U16":         "zeroext i16(i16 zeroext)",
				"Bool":        "zeroext i1(i1 zeroext)",
				"I32":         "i32(i32)",
				"Vec3":        "{ <2 x float>, float }(<2 x float>, float)",
				"Vec2d":       "{ double, double }(double, double)",
				"S24":         "void(ptr sret([24 x i8]) align 8, ptr byval([24 x i8]) align 8)",
				"S72":         "void(ptr sret([72 x i8]) align 8, ptr byval([72 x i8]) align 8)",
			},
		},
		{
			name:     "x86_64-windows",
			spec:     &target.Spec{GOOS: "windows", GOARCH: "amd64", Triple: "x86_64-pc-windows-msvc"},
			addrSize: 8,
			fx:       f64,
			want: map[string]string{
				"F2":        "i64(i64)",
				"I2":        "i64(i64)",
				"PadFD":     "void(ptr sret([16 x i8]) align 8, ptr)",
				"RealPadFD": "void(ptr sret([16 x i8]) align 8, ptr)",
				"SChar":     "i8(i8)",
				"UChar":     "i8(i8)",
				"Bool":      "zeroext i1(i1 zeroext)",
				"Vec3":      "void(ptr sret([12 x i8]) align 4, ptr)",
				"S24":       "void(ptr sret([24 x i8]) align 8, ptr)",
				"S72":       "void(ptr sret([72 x i8]) align 8, ptr)",
				"Stdcall":   "i32(i32, i32)",
			},
		},
		{
			name:     "i386-windows",
			spec:     &target.Spec{GOOS: "windows", GOARCH: "386", Triple: "i686-pc-windows-msvc"},
			addrSize: 4,
			fx:       f32,
			want: map[string]string{
				"F2":      "i64(ptr byval([8 x i8]) align 4)",
				"I2":      "i64(ptr byval([8 x i8]) align 4)",
				"PadFD":   "void(ptr sret([16 x i8]) align 8, ptr byval([16 x i8]) align 4)",
				"SChar":   "signext i8(i8 signext)",
				"UChar":   "zeroext i8(i8 zeroext)",
				"Bool":    "zeroext i1(i1 zeroext)",
				"Vec3":    "void(ptr sret([12 x i8]) align 4, ptr byval([12 x i8]) align 4)",
				"S24":     "void(ptr sret([24 x i8]) align 8, ptr byval([24 x i8]) align 4)",
				"S72":     "void(ptr sret([72 x i8]) align 8, ptr byval([72 x i8]) align 4)",
				"Stdcall": "x86_stdcallcc i32(i32, i32)",
			},
		},
		{
			name:     "arm-linux-gnueabihf",
			spec:     &target.Spec{GOOS: "linux", GOARCH: "arm", Triple: "arm-unknown-linux-gnueabihf"},
			addrSize: 4,
			fx:       f32,
			want: map[string]string{
				"F2":    "[2 x float]([2 x float])",
				"I2":    "void(ptr sret([8 x i8]) align 4, [2 x i32])",
				"SChar": "signext i8(i8 signext)",
				"UChar": "zeroext i8(i8 zeroext)",
				"Vec3":  "[3 x float]([3 x float])",
				"Vec2d": "[2 x double]([2 x double])",
				"S24":   "void(ptr sret([24 x i8]) align 8, [3 x i64])",
				"S72":   "void(ptr sret([72 x i8]) align 8, ptr byval([72 x i8]) align 8)",
			},
		},
		{
			name:     "riscv64-linux",
			spec:     &target.Spec{GOOS: "linux", GOARCH: "riscv64", Triple: "riscv64-unknown-linux-gnu"},
			addrSize: 8,
			fx:       f64,
			want: map[string]string{
				"F2":          "{ float, float }(float, float)",
				"I2":          "i64(i64)",
				"PadFD":       "{ float, double }(float, double)",
				"RealPadFD":   "[2 x i64]([2 x i64])",
				"TrailDF":     "{ double, float }(double, float)",
				"RealTrailDF": "[2 x i64]([2 x i64])",
				"SChar":       "signext i8(i8 signext)",
				"UChar":       "zeroext i8(i8 zeroext)",
				"I32":         "signext i32(i32 signext)",
				"U32":         "signext i32(i32 signext)",
				"Vec3":        "[2 x i64]([2 x i64])",
				"Vec2d":       "{ double, double }(double, double)",
				"S24":         "void(ptr sret([24 x i8]) align 8, ptr)",
				"S72":         "void(ptr sret([72 x i8]) align 8, ptr)",
			},
		},
		{
			name:     "wasm32",
			spec:     &target.Spec{GOOS: "wasip1", GOARCH: "wasm", Triple: "wasm32-unknown-wasi"},
			addrSize: 4,
			fx:       f32,
			want: map[string]string{
				"F2":    "void(ptr sret([8 x i8]) align 4, ptr byval([8 x i8]) align 4)",
				"I2":    "void(ptr sret([8 x i8]) align 4, ptr byval([8 x i8]) align 4)",
				"SChar": "signext i8(i8 signext)",
				"UChar": "zeroext i8(i8 zeroext)",
				"Bool":  "zeroext i1(i1 zeroext)",
				"S24":   "void(ptr sret([24 x i8]) align 8, ptr byval([24 x i8]) align 8)",
				"S72":   "void(ptr sret([72 x i8]) align 8, ptr byval([72 x i8]) align 8)",
			},
		},
	}

	buildSig := func(fx fixtureTypes, key string) lir.FuncSig {
		switch key {
		case "F2":
			return lir.FuncSig{CallConv: lir.CCC, Params: []lir.ParamSpec{{TypeID: fx.f2}}, Results: []lir.TypeID{fx.f2}}
		case "I2":
			return lir.FuncSig{CallConv: lir.CCC, Params: []lir.ParamSpec{{TypeID: fx.i2}}, Results: []lir.TypeID{fx.i2}}
		case "PadFD":
			return lir.FuncSig{CallConv: lir.CCC, Params: []lir.ParamSpec{{TypeID: fx.padFD}}, Results: []lir.TypeID{fx.padFD}}
		case "RealPadFD":
			return lir.FuncSig{CallConv: lir.CCC, Params: []lir.ParamSpec{{TypeID: fx.realPadFD}}, Results: []lir.TypeID{fx.realPadFD}}
		case "TrailDF":
			return lir.FuncSig{CallConv: lir.CCC, Params: []lir.ParamSpec{{TypeID: fx.trailDF}}, Results: []lir.TypeID{fx.trailDF}}
		case "RealTrailDF":
			return lir.FuncSig{CallConv: lir.CCC, Params: []lir.ParamSpec{{TypeID: fx.realTrailDF}}, Results: []lir.TypeID{fx.realTrailDF}}
		case "SChar":
			return lir.FuncSig{
				CallConv:    lir.CCC,
				Params:      []lir.ParamSpec{{TypeID: fx.i8, Sign: lir.SignSigned}},
				Results:     []lir.TypeID{fx.i8},
				ResultSpecs: []lir.ResultSpec{{TypeID: fx.i8, Sign: lir.SignSigned}},
			}
		case "UChar":
			return lir.FuncSig{
				CallConv:    lir.CCC,
				Params:      []lir.ParamSpec{{TypeID: fx.i8, Sign: lir.SignUnsigned}},
				Results:     []lir.TypeID{fx.i8},
				ResultSpecs: []lir.ResultSpec{{TypeID: fx.i8, Sign: lir.SignUnsigned}},
			}
		case "S16":
			return lir.FuncSig{
				CallConv:    lir.CCC,
				Params:      []lir.ParamSpec{{TypeID: fx.i16, Sign: lir.SignSigned}},
				Results:     []lir.TypeID{fx.i16},
				ResultSpecs: []lir.ResultSpec{{TypeID: fx.i16, Sign: lir.SignSigned}},
			}
		case "U16":
			return lir.FuncSig{
				CallConv:    lir.CCC,
				Params:      []lir.ParamSpec{{TypeID: fx.i16, Sign: lir.SignUnsigned}},
				Results:     []lir.TypeID{fx.i16},
				ResultSpecs: []lir.ResultSpec{{TypeID: fx.i16, Sign: lir.SignUnsigned}},
			}
		case "Bool":
			return lir.FuncSig{
				CallConv:    lir.CCC,
				Params:      []lir.ParamSpec{{TypeID: fx.i1, Sign: lir.SignUnsigned}},
				Results:     []lir.TypeID{fx.i1},
				ResultSpecs: []lir.ResultSpec{{TypeID: fx.i1, Sign: lir.SignUnsigned}},
			}
		case "I32":
			return lir.FuncSig{
				CallConv:    lir.CCC,
				Params:      []lir.ParamSpec{{TypeID: fx.i32, Sign: lir.SignSigned}},
				Results:     []lir.TypeID{fx.i32},
				ResultSpecs: []lir.ResultSpec{{TypeID: fx.i32, Sign: lir.SignSigned}},
			}
		case "U32":
			return lir.FuncSig{
				CallConv:    lir.CCC,
				Params:      []lir.ParamSpec{{TypeID: fx.i32, Sign: lir.SignUnsigned}},
				Results:     []lir.TypeID{fx.i32},
				ResultSpecs: []lir.ResultSpec{{TypeID: fx.i32, Sign: lir.SignUnsigned}},
			}
		case "Vec3":
			return lir.FuncSig{CallConv: lir.CCC, Params: []lir.ParamSpec{{TypeID: fx.vec3}}, Results: []lir.TypeID{fx.vec3}}
		case "Vec2d":
			return lir.FuncSig{CallConv: lir.CCC, Params: []lir.ParamSpec{{TypeID: fx.vec2d}}, Results: []lir.TypeID{fx.vec2d}}
		case "S24":
			return lir.FuncSig{CallConv: lir.CCC, Params: []lir.ParamSpec{{TypeID: fx.s24}}, Results: []lir.TypeID{fx.s24}}
		case "S72":
			return lir.FuncSig{
				CallConv: lir.CCC,
				Params: []lir.ParamSpec{
					{TypeID: fx.ptr, LogicalType: fx.s72, Attr: lir.ParamSRet, ByValSize: 72},
					{TypeID: fx.ptr, LogicalType: fx.s72, Attr: lir.ParamByVal, ByValSize: 72},
				},
			}
		case "Stdcall":
			return lir.FuncSig{
				CallConv: lir.CCStdcall,
				Params:   []lir.ParamSpec{{TypeID: fx.i32, Sign: lir.SignSigned}, {TypeID: fx.i32, Sign: lir.SignSigned}},
				Results:  []lir.TypeID{fx.i32},
			}
		default:
			panic("unknown key: " + key)
		}
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for key, want := range tc.want {
				plan := planSignature(t, tc.spec, tc.addrSize, tc.fx.cgu, buildSig(tc.fx, key))
				got := formatPlanSig(plan)
				if got != want {
					t.Errorf("%s/%s:\n  got:  %s\n  want: %s", tc.name, key, got, want)
				}
			}
		})
	}

	// Unsupported architecture fails loudly.
	unsup := cabi.ResolveTarget(&target.Spec{GOOS: "linux", GOARCH: "mips64", Triple: "mips64-unknown-linux-gnu"}, 8)
	if unsup.Family != cabi.FamilyUnsupported {
		t.Fatalf("expected FamilyUnsupported for mips64, got %s", unsup.Family)
	}
	if _, err := cabi.ComputePlan(unsup, f64.cgu, lir.FuncSig{CallConv: lir.CCC}, false); err == nil {
		t.Fatal("expected ComputePlan error for unsupported target")
	}
}

func TestSysVAMD64RegisterExhaustion(t *testing.T) {
	fx := makeFixtures(8)
	linuxAMD64 := &target.Spec{GOOS: "linux", GOARCH: "amd64", Triple: "x86_64-unknown-linux-gnu"}

	// 5 i64 scalars + 16B two-int struct (needs 2 int regs, only 1 left -> byval!).
	s16 := fx.cgu.AddStructType(16, 8, false, fx.i64, fx.i64)
	sig := lir.FuncSig{
		CallConv: lir.CCC,
		Params: []lir.ParamSpec{
			{TypeID: fx.i64}, {TypeID: fx.i64}, {TypeID: fx.i64}, {TypeID: fx.i64}, {TypeID: fx.i64},
			{TypeID: s16},
		},
		Results: []lir.TypeID{fx.i64},
	}
	plan := planSignature(t, linuxAMD64, 8, fx.cgu, sig)
	if plan.Params[5].Kind != cabi.PassByVal {
		t.Fatalf("expected 6th param S16 to spill to PassByVal when only 1 int reg remains, got %d", plan.Params[5].Kind)
	}

	// Hidden sret consumes rdi (1 int reg): 4 i64 scalars leave 1 int reg -> S16 spills to PassByVal!
	sigSRet := lir.FuncSig{
		CallConv: lir.CCC,
		Params: []lir.ParamSpec{
			{TypeID: fx.i64}, {TypeID: fx.i64}, {TypeID: fx.i64}, {TypeID: fx.i64},
			{TypeID: s16},
		},
		Results: []lir.TypeID{fx.s24},
	}
	planSRet := planSignature(t, linuxAMD64, 8, fx.cgu, sigSRet)
	if !planSRet.Ret.HiddenSRet {
		t.Fatal("expected HiddenSRet for S24 on SysV AMD64")
	}
	if planSRet.Params[4].Kind != cabi.PassByVal {
		t.Fatalf("expected S16 to spill to PassByVal after hidden sret + 4 ints, got %d", planSRet.Params[4].Kind)
	}
}

func TestClangCrossTargetIRAgreement(t *testing.T) {
	clangPath, err := exec.LookPath("clang")
	if err != nil {
		t.Skip("clang not found in PATH")
	}

	const cSrc = `
#include <stdint.h>
#include <stdbool.h>
struct F2 { float a, b; };
struct I2 { int32_t a, b; };
struct PadFD { float a; double b; };
struct RealPadFD { float a; uint8_t pad[4]; double b; };
struct Vec3 { float x, y, z; };
struct S24 { int64_t a, b, c; };
struct S72 { int64_t v[9]; };

struct F2 fn_F2(struct F2 x) { return x; }
struct I2 fn_I2(struct I2 x) { return x; }
struct PadFD fn_PadFD(struct PadFD x) { return x; }
struct RealPadFD fn_RealPadFD(struct RealPadFD x) { return x; }
int8_t fn_SChar(int8_t x) { return x; }
uint8_t fn_UChar(uint8_t x) { return x; }
bool fn_Bool(bool x) { return x; }
struct Vec3 fn_Vec3(struct Vec3 x) { return x; }
struct S24 fn_S24(struct S24 x) { return x; }
struct S72 fn_S72(struct S72 x) { return x; }
`

	fx64 := makeFixtures(8)
	fx32 := makeFixtures(4)

	targets := []struct {
		name     string
		spec     *target.Spec
		addrSize int64
		fx       fixtureTypes
	}{
		{"arm64-darwin", &target.Spec{GOOS: "darwin", GOARCH: "arm64", Triple: "arm64-apple-macosx14.0.0"}, 8, fx64},
		{"aarch64-linux", &target.Spec{GOOS: "linux", GOARCH: "arm64", Triple: "aarch64-unknown-linux-gnu"}, 8, fx64},
		{"x86_64-linux", &target.Spec{GOOS: "linux", GOARCH: "amd64", Triple: "x86_64-unknown-linux-gnu"}, 8, fx64},
		{"x86_64-windows", &target.Spec{GOOS: "windows", GOARCH: "amd64", Triple: "x86_64-pc-windows-msvc"}, 8, fx64},
		{"i386-windows", &target.Spec{GOOS: "windows", GOARCH: "386", Triple: "i686-pc-windows-msvc"}, 4, fx32},
		{"arm-linux-gnueabihf", &target.Spec{GOOS: "linux", GOARCH: "arm", Triple: "arm-unknown-linux-gnueabihf"}, 4, fx32},
		{"riscv64-linux", &target.Spec{GOOS: "linux", GOARCH: "riscv64", Triple: "riscv64-unknown-linux-gnu"}, 8, fx64},
		{"wasm32", &target.Spec{GOOS: "wasip1", GOARCH: "wasm", Triple: "wasm32-unknown-wasi"}, 4, fx32},
	}

	defRe := regexp.MustCompile(`(?m)^define\s+[^@]*@(fn_\w+)\((.*)\)\s*(?:#\d+\s*)?\{`)

	for _, tc := range targets {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command(clangPath, "--target="+tc.spec.Triple, "-O0", "-S", "-emit-llvm", "-x", "c", "-", "-o", "-")
			cmd.Stdin = strings.NewReader(cSrc)
			var stdout, stderr bytes.Buffer
			cmd.Stdout = &stdout
			cmd.Stderr = &stderr
			if err := cmd.Run(); err != nil {
				t.Skipf("clang lacks target %s support: %v (%s)", tc.spec.Triple, err, stderr.String())
			}
			ir := stdout.String()

			clangLines := map[string]string{}
			for _, line := range strings.Split(ir, "\n") {
				if m := defRe.FindStringSubmatch(line); m != nil {
					clangLines[m[1]] = line
				}
			}

			check := func(fnName string, sig lir.FuncSig) {
				line, ok := clangLines[fnName]
				if !ok {
					t.Fatalf("clang output missing %s", fnName)
				}
				plan := planSignature(t, tc.spec, tc.addrSize, tc.fx.cgu, sig)

				// Compare return attribute & return kind against clang define header.
				beforeAt, _, _ := strings.Cut(line, "@"+fnName)
				switch plan.Ret.Ext {
				case cabi.ExtSignExt:
					if !strings.Contains(beforeAt, "signext ") {
						t.Errorf("%s/%s: plan expects signext return, clang emitted: %s", tc.name, fnName, line)
					}
				case cabi.ExtZeroExt:
					if !strings.Contains(beforeAt, "zeroext ") {
						t.Errorf("%s/%s: plan expects zeroext return, clang emitted: %s", tc.name, fnName, line)
					}
				default:
					if strings.Contains(beforeAt, "signext ") || strings.Contains(beforeAt, "zeroext ") {
						t.Errorf("%s/%s: plan expects plain return, clang emitted: %s", tc.name, fnName, line)
					}
				}

				_, afterParen, _ := strings.Cut(line, "@"+fnName+"(")
				lastParen := strings.LastIndex(afterParen, ")")
				paramsStr := afterParen
				if lastParen >= 0 {
					paramsStr = afterParen[:lastParen]
				}

				if plan.Ret.Kind == cabi.RetSRet {
					if !strings.Contains(paramsStr, "sret(") {
						t.Errorf("%s/%s: plan expects sret, clang emitted: %s", tc.name, fnName, line)
					}
				} else if strings.Contains(paramsStr, "sret(") {
					t.Errorf("%s/%s: plan did NOT expect sret (got %s), clang emitted: %s", tc.name, fnName, plan.Ret.LLVMRetHeader(), line)
				}

				// Compare parameter passing strategy (byval / indirect / coerced / signext / zeroext).
				userParam := plan.Params[len(plan.Params)-1]
				switch userParam.Kind {
				case cabi.PassByVal:
					// On i386-windows, Clang expands small flat field-only structs
					// (e.g. F2 -> float, float; I2 -> i32, i32; Vec3 -> float, float, float)
					// onto the 4-byte stack frame, which is ABI-identical to byval align 4.
					isX86Expanded := tc.name == "i386-windows" && (fnName == "fn_F2" || fnName == "fn_I2" || fnName == "fn_Vec3")
					if !isX86Expanded && !strings.Contains(paramsStr, "byval(") {
						t.Errorf("%s/%s: plan expects byval, clang emitted: %s", tc.name, fnName, line)
					}
				case cabi.PassIndirect:
					if strings.Contains(paramsStr, "byval(") {
						t.Errorf("%s/%s: plan expects plain indirect ptr (not byval), clang emitted: %s", tc.name, fnName, line)
					}
				case cabi.PassCoerce:
					if strings.Contains(paramsStr, "byval(") {
						t.Errorf("%s/%s: plan expects PassCoerce %v, clang emitted byval: %s", tc.name, fnName, userParam.CoerceTypes, line)
					}
					// On ARM32 hard-float, Clang passes HFAs as %struct.Name which LLVM
					// lowers identically to [N x float]/[N x double] in VFP registers s0..s3/d0..d3.
					isARMHFA := tc.name == "arm-linux-gnueabihf" && strings.Contains(paramsStr, "%struct.")
					if !isARMHFA {
						for _, ct := range userParam.CoerceTypes {
							if !strings.Contains(paramsStr, ct.LLVMString()) {
								t.Errorf("%s/%s: plan coerced chunk %s not found in clang params: %s", tc.name, fnName, ct.LLVMString(), line)
							}
						}
					}
				case cabi.PassDirect:
					if userParam.Ext == cabi.ExtSignExt && !strings.Contains(paramsStr, "signext") {
						t.Errorf("%s/%s: plan expects signext param, clang emitted: %s", tc.name, fnName, line)
					}
					if userParam.Ext == cabi.ExtZeroExt && !strings.Contains(paramsStr, "zeroext") {
						t.Errorf("%s/%s: plan expects zeroext param, clang emitted: %s", tc.name, fnName, line)
					}
				}
			}

			fx := tc.fx
			check("fn_F2", lir.FuncSig{CallConv: lir.CCC, Params: []lir.ParamSpec{{TypeID: fx.f2}}, Results: []lir.TypeID{fx.f2}})
			check("fn_I2", lir.FuncSig{CallConv: lir.CCC, Params: []lir.ParamSpec{{TypeID: fx.i2}}, Results: []lir.TypeID{fx.i2}})
			check("fn_PadFD", lir.FuncSig{CallConv: lir.CCC, Params: []lir.ParamSpec{{TypeID: fx.padFD}}, Results: []lir.TypeID{fx.padFD}})
			check("fn_RealPadFD", lir.FuncSig{CallConv: lir.CCC, Params: []lir.ParamSpec{{TypeID: fx.realPadFD}}, Results: []lir.TypeID{fx.realPadFD}})
			check("fn_SChar", lir.FuncSig{CallConv: lir.CCC, Params: []lir.ParamSpec{{TypeID: fx.i8, Sign: lir.SignSigned}}, Results: []lir.TypeID{fx.i8}, ResultSpecs: []lir.ResultSpec{{TypeID: fx.i8, Sign: lir.SignSigned}}})
			check("fn_UChar", lir.FuncSig{CallConv: lir.CCC, Params: []lir.ParamSpec{{TypeID: fx.i8, Sign: lir.SignUnsigned}}, Results: []lir.TypeID{fx.i8}, ResultSpecs: []lir.ResultSpec{{TypeID: fx.i8, Sign: lir.SignUnsigned}}})
			check("fn_Bool", lir.FuncSig{CallConv: lir.CCC, Params: []lir.ParamSpec{{TypeID: fx.i1, Sign: lir.SignUnsigned}}, Results: []lir.TypeID{fx.i1}, ResultSpecs: []lir.ResultSpec{{TypeID: fx.i1, Sign: lir.SignUnsigned}}})
			check("fn_Vec3", lir.FuncSig{CallConv: lir.CCC, Params: []lir.ParamSpec{{TypeID: fx.vec3}}, Results: []lir.TypeID{fx.vec3}})
			check("fn_S24", lir.FuncSig{CallConv: lir.CCC, Params: []lir.ParamSpec{{TypeID: fx.s24}}, Results: []lir.TypeID{fx.s24}})
			check("fn_S72", lir.FuncSig{
				CallConv: lir.CCC,
				Params: []lir.ParamSpec{
					{TypeID: fx.ptr, LogicalType: fx.s72, Attr: lir.ParamSRet, ByValSize: 72},
					{TypeID: fx.ptr, LogicalType: fx.s72, Attr: lir.ParamByVal, ByValSize: 72},
				},
			})
		})
	}
}

func TestSysVAMD64PackedAndByValAlignment(t *testing.T) {
	cgu := lir.NewCGU("cabi.sysv.packed", 8)
	i8 := cgu.AddType(lir.PhysI8, 1, 1)
	i32 := cgu.AddType(lir.PhysI32, 4, 4)
	i64 := cgu.AddType(lir.PhysI64, 8, 8)
	v4i32 := cgu.AddVecType(i32, 4)
	arr0i64 := cgu.AddArrayType(i64, 0)
	arr0v4i32 := cgu.AddArrayType(v4i32, 0)

	packed := cgu.AddStructType(9, 1, true, i8, i64)
	nested := cgu.AddStructType(9, 1, false, packed)
	zero := func(n int64) lir.TypeID {
		return cgu.AddStructType(n, 1, true, cgu.AddArrayType(i8, n), arr0i64)
	}
	stride := cgu.AddStructType(5, 1, true, i32, i8)
	arrStruct := cgu.AddStructType(10, 1, false, cgu.AddArrayType(stride, 2))
	aligned := cgu.AddStructType(16, 16, false, arr0v4i32, packed)
	s17 := cgu.AddStructType(17, 1, false, cgu.AddArrayType(i8, 17))
	s20 := cgu.AddStructType(20, 4, false, cgu.AddArrayType(i32, 5))

	cases := []struct {
		name string
		tid  lir.TypeID
		want string
	}{
		{"S17", s17, "void(ptr sret([17 x i8]), ptr byval([17 x i8]) align 8)"},
		{"S20", s20, "void(ptr sret([20 x i8]) align 4, ptr byval([20 x i8]) align 8)"},
		{"Packed", packed, "void(ptr sret([9 x i8]), ptr byval([9 x i8]) align 8)"},
		{"Nested", nested, "void(ptr sret([9 x i8]), ptr byval([9 x i8]) align 8)"},
		{"Zero1", zero(1), "void(ptr sret([1 x i8]), ptr byval([1 x i8]) align 8)"},
		{"Zero2", zero(2), "void(ptr sret([2 x i8]), ptr byval([2 x i8]) align 8)"},
		{"Zero8", zero(8), "i64(i64)"},
		{"Array", arrStruct, "void(ptr sret([10 x i8]), ptr byval([10 x i8]) align 8)"},
		{"Aligned", aligned, "void(ptr sret([16 x i8]) align 16, ptr byval([16 x i8]) align 16)"},
	}

	sysvTargets := []*target.Spec{
		{GOOS: "linux", GOARCH: "amd64", Triple: "x86_64-unknown-linux-gnu"},
		{GOOS: "darwin", GOARCH: "amd64", Triple: "x86_64-apple-darwin"},
	}
	for _, spec := range sysvTargets {
		t.Run(spec.GOOS, func(t *testing.T) {
			for _, tc := range cases {
				sig := lir.FuncSig{CallConv: lir.CCC, Params: []lir.ParamSpec{{TypeID: tc.tid}}, Results: []lir.TypeID{tc.tid}}
				got := formatPlanSig(planSignature(t, spec, 8, cgu, sig))
				if got != tc.want {
					t.Errorf("%s/%s:\n  got:  %s\n  want: %s", spec.GOOS, tc.name, got, tc.want)
				}
			}
		})
	}

	clangPath, err := exec.LookPath("clang")
	if err != nil {
		return
	}
	const cSrc = `
typedef struct { unsigned char a[17]; } S17;
typedef struct { int a[5]; } S20;
typedef struct __attribute__((packed)) { unsigned char tag; long long value; } Packed;
typedef struct { Packed value; } Nested;
typedef struct __attribute__((packed)) { unsigned char tag[1]; long long tail[0]; } Zero1;
typedef struct __attribute__((packed)) { unsigned char tag[2]; long long tail[0]; } Zero2;
typedef struct __attribute__((packed)) { unsigned char tag[8]; long long tail[0]; } Zero8;
typedef struct __attribute__((packed)) { int value; unsigned char tag; } Stride;
typedef struct { Stride values[2]; } Array;
typedef struct __attribute__((aligned(16))) { Packed value; } Aligned;
#define FN(T) T fn_##T(T x) { return x; }
FN(S17) FN(S20) FN(Packed) FN(Nested) FN(Zero1) FN(Zero2) FN(Zero8) FN(Array) FN(Aligned)
`
	defRe := regexp.MustCompile(`(?m)^define\s+[^@]*@(fn_\w+)\((.*)\)\s*(?:#\d+\s*)?\{`)
	for _, spec := range sysvTargets {
		t.Run("clang-"+spec.GOOS, func(t *testing.T) {
			cmd := exec.Command(clangPath, "--target="+spec.Triple, "-O0", "-S", "-emit-llvm", "-x", "c", "-", "-o", "-")
			cmd.Stdin = strings.NewReader(cSrc)
			var stdout, stderr bytes.Buffer
			cmd.Stdout = &stdout
			cmd.Stderr = &stderr
			if err := cmd.Run(); err != nil {
				t.Skipf("clang lacks target %s: %v (%s)", spec.Triple, err, stderr.String())
			}
			lines := map[string]string{}
			for _, line := range strings.Split(stdout.String(), "\n") {
				if m := defRe.FindStringSubmatch(line); m != nil {
					lines[m[1]] = line
				}
			}
			for _, tc := range cases {
				line := lines["fn_"+tc.name]
				if line == "" {
					t.Fatalf("clang output missing fn_%s", tc.name)
				}
				sig := lir.FuncSig{CallConv: lir.CCC, Params: []lir.ParamSpec{{TypeID: tc.tid}}, Results: []lir.TypeID{tc.tid}}
				plan := planSignature(t, spec, 8, cgu, sig)
				if plan.Ret.Kind == cabi.RetSRet {
					if !strings.Contains(line, "sret(") || !strings.Contains(line, "byval(") {
						t.Errorf("%s/%s: expected sret+byval in clang IR: %s", spec.GOOS, tc.name, line)
					}
					wantSRetAlign := fmt.Sprintf("align %d", plan.Ret.Align)
					if _, afterSRet, ok := strings.Cut(line, "sret("); !ok || !strings.Contains(strings.Split(afterSRet, ",")[0], wantSRetAlign) {
						t.Errorf("%s/%s: expected sret %s in clang IR: %s", spec.GOOS, tc.name, wantSRetAlign, line)
					}
					wantByValAlign := fmt.Sprintf("align %d", plan.Params[0].Align)
					if _, afterByVal, ok := strings.Cut(line, "byval("); !ok || !strings.Contains(afterByVal, wantByValAlign) {
						t.Errorf("%s/%s: expected byval %s in clang IR: %s", spec.GOOS, tc.name, wantByValAlign, line)
					}
				} else if strings.Contains(line, "sret(") || strings.Contains(line, "byval(") {
					t.Errorf("%s/%s: plan expects register coerce, clang emitted sret/byval: %s", spec.GOOS, tc.name, line)
				}
			}
		})
	}
}
