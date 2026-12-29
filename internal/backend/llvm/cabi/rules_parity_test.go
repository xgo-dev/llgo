package cabi_test

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/backend/llvm/cabi"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

func TestSysVAMD64AlignedNestedPackedAndVectorRules(t *testing.T) {
	cgu := lir.NewCGU("cabi.sysv.parity", 8)
	i8 := cgu.AddType(lir.PhysI8, 1, 1)
	i16 := cgu.AddType(lir.PhysI16, 2, 2)
	i32 := cgu.AddType(lir.PhysI32, 4, 4)
	i64 := cgu.AddType(lir.PhysI64, 8, 8)
	f32 := cgu.AddType(lir.PhysF32, 4, 4)
	f64 := cgu.AddType(lir.PhysF64, 8, 8)
	v2f32 := cgu.AddVecType(f32, 2)
	v4f32 := cgu.AddVecType(f32, 4)
	v2f64 := cgu.AddVecType(f64, 2)
	v4i32 := cgu.AddVecType(i32, 4)

	arr0i64 := cgu.AddArrayType(i64, 0)
	arr0v4i32 := cgu.AddArrayType(v4i32, 0)
	pad3 := cgu.AddArrayType(i8, 3)
	pad4 := cgu.AddArrayType(i8, 4)

	packed := cgu.AddStructType(9, 1, true, i8, i64)
	nestedPacked := cgu.AddStructType(9, 1, false, packed)
	packedAligned := cgu.AddStructType(8, 1, true, i64)
	stride := cgu.AddStructType(5, 1, true, i32, i8)
	arrStride := cgu.AddStructType(10, 1, false, cgu.AddArrayType(stride, 2))
	nestedStrideElem := cgu.AddStructType(3, 1, true, i16, i8)
	nestedStride := cgu.AddStructType(12, 1, false, cgu.AddArrayType(cgu.AddArrayType(nestedStrideElem, 2), 2))
	zeroTail := func(n int64) lir.TypeID {
		return cgu.AddStructType(n, 1, true, cgu.AddArrayType(i8, n), arr0i64)
	}
	overAlignedPacked := cgu.AddStructType(16, 16, false, arr0v4i32, packed)
	overAligned16I8 := cgu.AddStructType(16, 16, false, arr0v4i32, cgu.AddArrayType(i8, 16))
	overAligned16I32 := cgu.AddStructType(16, 16, false, arr0v4i32, cgu.AddArrayType(i32, 4))

	// Nested aggregate offset and widening cases (matching Clang SysV ABI).
	innerI8I32 := cgu.AddStructTypeWithPadding(8, 4, true, []lir.TypeID{i8, pad3, i32}, []bool{false, true, false})
	outerEmbeddedInt := cgu.AddStructTypeWithPadding(12, 4, true, []lir.TypeID{i8, pad3, innerI8I32}, []bool{false, true, false})
	innerF32Pair := cgu.AddStructType(8, 4, false, f32, f32)
	outerEmbeddedFloat := cgu.AddStructTypeWithPadding(12, 4, true, []lir.TypeID{i8, pad3, innerF32Pair}, []bool{false, true, false})
	alignedInt := cgu.AddStructTypeWithPadding(8, 8, true, []lir.TypeID{arr0i64, i32, pad4}, []bool{false, false, true})
	alignedFloat := cgu.AddStructTypeWithPadding(8, 8, true, []lir.TypeID{arr0i64, f32, pad4}, []bool{false, false, true})
	sepInts := cgu.AddStructTypeWithPadding(16, 8, true, []lir.TypeID{i32, pad4, alignedInt}, []bool{false, true, false})
	sepFloats := cgu.AddStructTypeWithPadding(16, 8, true, []lir.TypeID{f32, pad4, alignedFloat}, []bool{false, true, false})
	sepMixed := cgu.AddStructTypeWithPadding(16, 8, true, []lir.TypeID{f32, pad4, alignedInt}, []bool{false, true, false})
	emptyTailReg := cgu.AddStructTypeWithPadding(16, 16, true, []lir.TypeID{arr0v4i32, cgu.AddArrayType(i8, 3), cgu.AddArrayType(i8, 13)}, []bool{false, false, true})
	emptyFloatTail := cgu.AddStructTypeWithPadding(16, 16, true, []lir.TypeID{arr0v4i32, f32, f32, cgu.AddArrayType(i8, 8)}, []bool{false, false, false, true})
	overAlignedI8 := cgu.AddStructTypeWithPadding(16, 16, true, []lir.TypeID{i8, cgu.AddArrayType(i8, 15)}, []bool{false, true})

	// Vector and complex aggregate members.
	sv2f := cgu.AddStructType(8, 8, false, v2f32)
	sv2f2 := cgu.AddStructType(16, 8, false, v2f32, v2f32)
	sv4f := cgu.AddStructType(16, 16, false, v4f32)
	sv2d := cgu.AddStructType(16, 16, false, v2f64)
	c64 := cgu.AddStructType(8, 4, false, f32, f32)
	c128 := cgu.AddStructType(16, 8, false, f64, f64)

	cases := []struct {
		name string
		tid  lir.TypeID
		want string
	}{
		{"packed", packed, "void(ptr sret([9 x i8]), ptr byval([9 x i8]) align 8)"},
		{"nested-packed", nestedPacked, "void(ptr sret([9 x i8]), ptr byval([9 x i8]) align 8)"},
		{"packed-aligned", packedAligned, "i64(i64)"},
		{"array-stride", arrStride, "void(ptr sret([10 x i8]), ptr byval([10 x i8]) align 8)"},
		{"nested-array-stride", nestedStride, "void(ptr sret([12 x i8]), ptr byval([12 x i8]) align 8)"},
		{"zero1", zeroTail(1), "void(ptr sret([1 x i8]), ptr byval([1 x i8]) align 8)"},
		{"zero2", zeroTail(2), "void(ptr sret([2 x i8]), ptr byval([2 x i8]) align 8)"},
		{"zero8", zeroTail(8), "i64(i64)"},
		{"over-aligned-packed", overAlignedPacked, "void(ptr sret([16 x i8]) align 16, ptr byval([16 x i8]) align 16)"},
		{"over-aligned-16-i8", overAligned16I8, "{ i64, i64 }(i64, i64)"},
		{"over-aligned-16-i32", overAligned16I32, "{ i64, i64 }(i64, i64)"},
		{"embedded-int", outerEmbeddedInt, "{ i64, i32 }(i64, i32)"},
		{"embedded-float", outerEmbeddedFloat, "{ i64, float }(i64, float)"},
		{"separated-ints", sepInts, "{ i64, i32 }(i64, i32)"},
		{"separated-floats", sepFloats, "{ double, float }(double, float)"},
		{"separated-mixed", sepMixed, "{ double, i32 }(double, i32)"},
		{"empty-tail-reg", emptyTailReg, "i64(i64)"},
		{"empty-float-tail", emptyFloatTail, "<2 x float>(<2 x float>)"},
		{"over-aligned-single-i8", overAlignedI8, "i8(i8)"},
		{"struct-v2f32", sv2f, "double(double)"},
		{"struct-v2f32-pair", sv2f2, "{ double, double }(double, double)"},
		{"struct-v4f32", sv4f, "<4 x float>(<4 x float>)"},
		{"struct-v2f64", sv2d, "<2 x double>(<2 x double>)"},
		{"complex64", c64, "<2 x float>(<2 x float>)"},
		{"complex128", c128, "{ double, double }(double, double)"},
	}

	for _, spec := range []*target.Spec{
		{GOOS: "linux", GOARCH: "amd64", Triple: "x86_64-unknown-linux-gnu"},
		{GOOS: "darwin", GOARCH: "amd64", Triple: "x86_64-apple-darwin"},
	} {
		t.Run(spec.GOOS, func(t *testing.T) {
			for _, tc := range cases {
				sig := lir.FuncSig{
					CallConv: lir.CCC,
					Params:   []lir.ParamSpec{{TypeID: tc.tid}},
					Results:  []lir.TypeID{tc.tid},
				}
				got := formatPlanSig(planSignature(t, spec, 8, cgu, sig))
				if got != tc.want {
					t.Errorf("%s/%s:\n  got:  %s\n  want: %s", spec.GOOS, tc.name, got, tc.want)
				}
			}
		})
	}
}

func TestSysVAMD64RegisterRollbackAndSwiftSelf(t *testing.T) {
	cgu := lir.NewCGU("cabi.sysv.regs", 8)
	i32 := cgu.AddType(lir.PhysI32, 4, 4)
	i64 := cgu.AddType(lir.PhysI64, 8, 8)
	f32 := cgu.AddType(lir.PhysF32, 4, 4)
	f64 := cgu.AddType(lir.PhysF64, 8, 8)
	ptr := cgu.AddType(lir.PhysPtr, 8, 8)

	pairF := cgu.AddStructType(8, 4, false, f32, f32)
	ints := cgu.AddStructType(16, 8, false, i64, i64)
	wrapper := cgu.AddStructType(8, 8, false, i64)
	arrWrapper := cgu.AddStructType(8, 8, false, cgu.AddArrayType(i64, 1))
	smallInts := cgu.AddStructType(8, 4, false, i32, i32)
	mixed := cgu.AddStructType(16, 8, false, f64, i64)
	large := cgu.AddStructType(24, 8, false, i64, i64, i64)

	rep := func(tid lir.TypeID, n int) []lir.ParamSpec {
		out := make([]lir.ParamSpec, n)
		for i := range out {
			out[i] = lir.ParamSpec{TypeID: tid}
		}
		return out
	}
	spec := &target.Spec{GOOS: "linux", GOARCH: "amd64", Triple: "x86_64-unknown-linux-gnu"}

	cases := []struct {
		name         string
		ret          lir.TypeID
		params       []lir.ParamSpec
		checkIdx     int
		wantMemory   bool
		nextAggIdx   int
		nextAggInReg bool
	}{
		{"floating_full", f64, append(rep(f64, 8), lir.ParamSpec{TypeID: pairF}, lir.ParamSpec{TypeID: f64}), 8, true, -1, false},
		{"floating_last", f64, append(rep(f64, 7), lir.ParamSpec{TypeID: pairF}, lir.ParamSpec{TypeID: f64}), 7, false, -1, false},
		{"integer_partial", i64, append(rep(i64, 5), lir.ParamSpec{TypeID: ints}, lir.ParamSpec{TypeID: i64}), 5, true, -1, false},
		{"integer_fits", i64, append(rep(i64, 4), lir.ParamSpec{TypeID: ints}, lir.ParamSpec{TypeID: i64}), 4, false, -1, false},
		{"single_field_consumes_reg", i64, append(rep(i64, 4), lir.ParamSpec{TypeID: wrapper}, lir.ParamSpec{TypeID: ints}), 5, true, -1, false},
		{"single_array_consumes_reg", i64, append(rep(i64, 4), lir.ParamSpec{TypeID: arrWrapper}, lir.ParamSpec{TypeID: ints}), 5, true, -1, false},
		{"mixed_rolls_back_sse", f64, append(append(rep(f64, 7), rep(i64, 6)...), lir.ParamSpec{TypeID: mixed}, lir.ParamSpec{TypeID: pairF}), 13, true, 14, true},
		{"mixed_rolls_back_int", i64, append(append(rep(f64, 8), rep(i64, 4)...), lir.ParamSpec{TypeID: mixed}, lir.ParamSpec{TypeID: ints}), 12, true, 13, true},
		{"sret_decides_last_reg", large, append(rep(i64, 5), lir.ParamSpec{TypeID: smallInts}), 5, true, -1, false},
		{"without_sret_fits", i64, append(rep(i64, 5), lir.ParamSpec{TypeID: smallInts}), 5, false, -1, false},
		{"memory_consumes_no_reg", i64, []lir.ParamSpec{{TypeID: large}, {TypeID: i64}, {TypeID: i64}, {TypeID: i64}, {TypeID: i64}, {TypeID: ints}}, 5, false, -1, false},
		// Dedicated swiftself context register must NOT consume an ordinary GPR slot.
		{"swiftself_exempt", i64, []lir.ParamSpec{{TypeID: ptr, Attr: lir.ParamSwiftSelf}, {TypeID: i64}, {TypeID: i64}, {TypeID: i64}, {TypeID: i64}, {TypeID: ints}}, 5, false, -1, false},
		{"ordinary_ptr_consumes", i64, []lir.ParamSpec{{TypeID: ptr}, {TypeID: i64}, {TypeID: i64}, {TypeID: i64}, {TypeID: i64}, {TypeID: ints}}, 5, true, -1, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			plan := planSignature(t, spec, 8, cgu, lir.FuncSig{
				CallConv: lir.CCC,
				Params:   tc.params,
				Results:  []lir.TypeID{tc.ret},
			})
			got := plan.Params[tc.checkIdx]
			if (got.Kind == cabi.PassByVal) != tc.wantMemory {
				t.Fatalf("param[%d] kind=%v, wantMemory=%v (sig=%s)", tc.checkIdx, got.Kind, tc.wantMemory, formatPlanSig(plan))
			}
			if tc.wantMemory && got.Align < 8 {
				t.Fatalf("param[%d] byval align=%d, want >= 8", tc.checkIdx, got.Align)
			}
			if tc.nextAggIdx >= 0 {
				next := plan.Params[tc.nextAggIdx]
				if (next.Kind == cabi.PassCoerce) != tc.nextAggInReg {
					t.Fatalf("following aggregate param[%d] kind=%v, wantInReg=%v (rollback failed)", tc.nextAggIdx, next.Kind, tc.nextAggInReg)
				}
			}
		})
	}
}

func TestARM64HFAHVAAcrossOSAndEmitIR(t *testing.T) {
	cgu := lir.NewCGU("cabi.arm64.parity", 8)
	i8 := cgu.AddType(lir.PhysI8, 1, 1)
	f32 := cgu.AddType(lir.PhysF32, 4, 4)
	f64 := cgu.AddType(lir.PhysF64, 8, 8)
	v2f32 := cgu.AddVecType(f32, 2)
	v4f32 := cgu.AddVecType(f32, 4)

	empty := cgu.AddStructType(0, 1, false)
	s3 := cgu.AddStructType(3, 1, false, cgu.AddArrayType(i8, 3))
	hfa3 := cgu.AddStructType(12, 4, false, f32, cgu.AddArrayType(f32, 2))
	hfa2dAligned := cgu.AddStructType(16, 16, false, f64, f64)
	paddedNonHFA := cgu.AddStructTypeWithPadding(16, 16, true, []lir.TypeID{f32, cgu.AddArrayType(i8, 12)}, []bool{false, true})
	hva2 := cgu.AddStructType(32, 16, false, v4f32, v4f32)
	hva2_64 := cgu.AddStructType(16, 8, false, v2f32, v2f32)

	targets := []struct {
		name       string
		spec       *target.Spec
		stackAlign string
		align16    string
	}{
		{"linux-gnu", &target.Spec{GOOS: "linux", GOARCH: "arm64", Triple: "aarch64-unknown-linux-gnu"}, " alignstack(8)", " alignstack(16)"},
		{"darwin-apple", &target.Spec{GOOS: "darwin", GOARCH: "arm64", Triple: "arm64-apple-darwin"}, "", ""},
		{"darwin-macosx", &target.Spec{GOOS: "darwin", GOARCH: "arm64", Triple: "aarch64-unknown-macosx14.0.0"}, "", ""},
		{"windows-msvc", &target.Spec{GOOS: "windows", GOARCH: "arm64", Triple: "aarch64-pc-windows-msvc"}, "", ""},
		{"windows-gnu", &target.Spec{GOOS: "windows", GOARCH: "arm64", Triple: "aarch64-pc-windows-gnu"}, "", ""},
	}

	for _, tc := range targets {
		t.Run(tc.name, func(t *testing.T) {
			check := func(label string, tid lir.TypeID, want string) {
				t.Helper()
				sig := lir.FuncSig{CallConv: lir.CCC, Params: []lir.ParamSpec{{TypeID: tid}}, Results: []lir.TypeID{tid}}
				got := formatPlanSig(planSignature(t, tc.spec, 8, cgu, sig))
				if got != want {
					t.Errorf("%s/%s:\n  got:  %s\n  want: %s", tc.name, label, got, want)
				}
			}
			check("empty", empty, "void()")
			check("s3", s3, "i24(i64)")
			check("hfa3", hfa3, "[3 x float]([3 x float]"+tc.stackAlign+")")
			check("hfa2d-aligned", hfa2dAligned, "[2 x double]([2 x double]"+tc.align16+")")
			check("padded-non-hfa", paddedNonHFA, "[2 x i64]([2 x i64])")
			check("hva2-128", hva2, "[2 x <4 x float>]([2 x <4 x float>]"+tc.align16+")")
			check("hva2-64", hva2_64, "[2 x <2 x float>]([2 x <2 x float>]"+tc.stackAlign+")")
		})
	}

	// Verify emitted LLVM IR carries alignstack(8) on BOTH callee definition and call site on Linux ARM64.
	irCGU := lir.NewCGU("cabi.arm64.ir", 8)
	f32T := irCGU.AddType(lir.PhysF32, 4, 4)
	hfaT := irCGU.AddStructType(12, 4, false, f32T, f32T, f32T)
	fCallee := irCGU.AddFunc(lir.FuncSpec{
		Sym: "arm64_hfa_echo",
		Sig: lir.FuncSig{CallConv: lir.CCC, Params: []lir.ParamSpec{{TypeID: hfaT}}, Results: []lir.TypeID{hfaT}},
	})
	cb := fCallee.AddBlock()
	cp := fCallee.AddValue(cb, lir.OpParam, hfaT, 0, "")
	fCallee.SetBlock(cb, lir.BlockRet, []ssa.ValueID{cp}, nil)

	fCaller := irCGU.AddFunc(lir.FuncSpec{
		Sym: "arm64_hfa_caller",
		Sig: lir.FuncSig{CallConv: lir.CCC, Params: []lir.ParamSpec{{TypeID: hfaT}}, Results: []lir.TypeID{hfaT}},
	})
	kb := fCaller.AddBlock()
	kp := fCaller.AddValue(kb, lir.OpParam, hfaT, 0, "")
	kr := fCaller.AddValue(kb, lir.OpCall, hfaT, int64(lir.CCC), "arm64_hfa_echo", kp)
	fCaller.SetBlock(kb, lir.BlockRet, []ssa.ValueID{kr}, nil)

	linuxIR, err := llvm.EmitIR(irCGU, backend.Options{Target: &target.Spec{GOOS: "linux", GOARCH: "arm64", Triple: "aarch64-unknown-linux-gnu"}})
	if err != nil {
		t.Fatalf("EmitIR(linux/arm64): %v", err)
	}
	for _, want := range []string{
		`define [3 x float] @arm64_hfa_echo([3 x float] alignstack(8) %p0)`,
		`call [3 x float] @arm64_hfa_echo([3 x float] alignstack(8) `,
	} {
		if !strings.Contains(linuxIR, want) {
			t.Fatalf("linux/arm64 IR missing %q:\n%s", want, linuxIR)
		}
	}
	darwinIR, err := llvm.EmitIR(irCGU, backend.Options{Target: &target.Spec{GOOS: "darwin", GOARCH: "arm64", Triple: "arm64-apple-darwin"}})
	if err != nil {
		t.Fatalf("EmitIR(darwin/arm64): %v", err)
	}
	if strings.Contains(darwinIR, "alignstack") {
		t.Fatalf("darwin/arm64 IR must not emit alignstack:\n%s", darwinIR)
	}
}

func TestWin64VectorEmptyAndPOSIXTripleExclusion(t *testing.T) {
	// Cygwin / MSYS must NOT select Win64 ABI; MSVC & MinGW MUST select Win64 ABI.
	for _, tc := range []struct {
		triple string
		want   cabi.Family
		mingw  bool
	}{
		{"x86_64-pc-windows-msvc", cabi.FamilyWin64, false},
		{"x86_64-pc-windows-gnu", cabi.FamilyWin64, true},
		{"x86_64-w64-mingw32", cabi.FamilyWin64, true},
		{"x86_64-pc-cygwin", cabi.FamilySysVAMD64, false},
		{"x86_64-pc-msys", cabi.FamilySysVAMD64, false},
		{"x86_64-unknown-windows-cygnus", cabi.FamilySysVAMD64, false},
	} {
		ct := cabi.ResolveTarget(&target.Spec{GOOS: "windows", GOARCH: "amd64", Triple: tc.triple}, 8)
		if ct.Family != tc.want || ct.IsMinGW != tc.mingw {
			t.Errorf("ResolveTarget(%s) = (Family=%v, IsMinGW=%v), want (%v, %v)", tc.triple, ct.Family, ct.IsMinGW, tc.want, tc.mingw)
		}
	}

	cgu := lir.NewCGU("cabi.win64.parity", 8)
	f32 := cgu.AddType(lir.PhysF32, 4, 4)
	f64 := cgu.AddType(lir.PhysF64, 8, 8)
	v2f32 := cgu.AddVecType(f32, 2)
	v4f32 := cgu.AddVecType(f32, 4)
	v2f64 := cgu.AddVecType(f64, 2)
	empty := cgu.AddStructType(0, 1, false)

	msvc := &target.Spec{GOOS: "windows", GOARCH: "amd64", Triple: "x86_64-pc-windows-msvc"}
	mingw := &target.Spec{GOOS: "windows", GOARCH: "amd64", Triple: "x86_64-w64-mingw32"}
	linux := &target.Spec{GOOS: "linux", GOARCH: "amd64", Triple: "x86_64-unknown-linux-gnu"}

	for _, tc := range []struct {
		name string
		spec *target.Spec
		tid  lir.TypeID
		want string
	}{
		{"msvc-v4f32", msvc, v4f32, "<4 x float>(ptr)"},
		{"msvc-v2f64", msvc, v2f64, "<2 x double>(ptr)"},
		{"msvc-v2f32", msvc, v2f32, "<2 x float>(<2 x float>)"},
		{"mingw-v4f32", mingw, v4f32, "<4 x float>(ptr)"},
		{"linux-v4f32", linux, v4f32, "<4 x float>(<4 x float>)"},
		{"msvc-empty", msvc, empty, "i32(i32)"},
		{"mingw-empty", mingw, empty, "void(ptr sret([1 x i8]), ptr)"},
	} {
		sig := lir.FuncSig{CallConv: lir.CCC, Params: []lir.ParamSpec{{TypeID: tc.tid}}, Results: []lir.TypeID{tc.tid}}
		got := formatPlanSig(planSignature(t, tc.spec, 8, cgu, sig))
		if got != tc.want {
			t.Errorf("%s:\n  got:  %s\n  want: %s", tc.name, got, tc.want)
		}
	}
}

func TestX86_32EmptyPtrReturnAndExpansionRules(t *testing.T) {
	cgu := lir.NewCGU("cabi.x86.parity", 4)
	i8 := cgu.AddType(lir.PhysI8, 1, 1)
	i32 := cgu.AddType(lir.PhysI32, 4, 4)
	i64 := cgu.AddType(lir.PhysI64, 8, 8)
	ptr := cgu.AddType(lir.PhysPtr, 4, 4)

	empty := cgu.AddStructType(0, 1, false)
	sPtr := cgu.AddStructType(4, 4, false, ptr)
	sPaddedI32I64 := cgu.AddStructTypeWithPadding(16, 8, true, []lir.TypeID{i32, cgu.AddArrayType(i8, 4), i64}, []bool{false, true, false})

	msvc32 := &target.Spec{GOOS: "windows", GOARCH: "386", Triple: "i686-pc-windows-msvc"}
	mingw32 := &target.Spec{GOOS: "windows", GOARCH: "386", Triple: "i686-w64-mingw32"}
	linux32 := &target.Spec{GOOS: "linux", GOARCH: "386", Triple: "i386-unknown-linux-gnu"}

	for _, tc := range []struct {
		name string
		spec *target.Spec
		tid  lir.TypeID
		want string
	}{
		{"msvc-empty", msvc32, empty, "void(ptr byval([4 x i8]) align 4)"},
		{"mingw-empty", mingw32, empty, "void()"},
		{"linux-empty", linux32, empty, "void(ptr sret([1 x i8]))"},
		{"msvc-sptr", msvc32, sPtr, "ptr(ptr)"},
		{"linux-sptr", linux32, sPtr, "void(ptr sret([4 x i8]) align 4, ptr)"},
		{"msvc-padded-i32-i64", msvc32, sPaddedI32I64, "void(ptr sret([16 x i8]) align 8, ptr byval([16 x i8]) align 4)"},
	} {
		sig := lir.FuncSig{CallConv: lir.CCC, Params: []lir.ParamSpec{{TypeID: tc.tid}}, Results: []lir.TypeID{tc.tid}}
		got := formatPlanSig(planSignature(t, tc.spec, 4, cgu, sig))
		if got != tc.want {
			t.Errorf("%s:\n  got:  %s\n  want: %s", tc.name, got, tc.want)
		}
	}
}

func TestESP32BoardTargetResolvesToXtensa(t *testing.T) {
	spec, err := target.Resolve("", "", "esp32")
	if err != nil {
		t.Fatalf("target.Resolve(esp32): %v", err)
	}
	ct := cabi.ResolveTarget(spec, spec.PtrSize())
	if ct.Family != cabi.FamilyXtensa {
		t.Fatalf("esp32 target resolved to %v, want FamilyXtensa (triple=%q goarch=%q)", ct.Family, spec.Triple, spec.GOARCH)
	}
	clf, ok := cabi.LookupClassifier(ct, lir.CCC)
	if !ok || clf.Name() != "xtensa" {
		t.Fatalf("esp32 classifier = (%v, %v), want xtensa", clf, ok)
	}
}
