package cabi_test

import (
	"testing"

	"github.com/xgo-dev/llgo/internal/backend/llvm/cabi"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/target"
)

func TestCABIHelpersLayoutsAndEdgeCases(t *testing.T) {
	// NeedsCABI + Family.String + LLVMCallConv.
	if !cabi.NeedsCABI(lir.CCC) || !cabi.NeedsCABI(lir.CCStdcall) {
		t.Fatal("NeedsCABI must be true for CCC and CCStdcall")
	}
	if cabi.NeedsCABI(lir.CCGo) || cabi.NeedsCABI(lir.CCPreserveMost) || cabi.NeedsCABI(lir.CCWasm) {
		t.Fatal("NeedsCABI must be false for CCGo/CCPreserveMost/CCWasm")
	}
	for _, fam := range []cabi.Family{
		cabi.FamilySysVAMD64, cabi.FamilyAAPCS64, cabi.FamilyWin64, cabi.FamilyX86_32,
		cabi.FamilyARM32, cabi.FamilyRISCV32, cabi.FamilyRISCV64, cabi.FamilyWasm, cabi.FamilyUnsupported,
	} {
		if fam.String() == "" {
			t.Fatalf("empty Family.String() for %d", fam)
		}
	}

	// ResolveTarget nil / BSD / RISC-V32 / ARM32 soft-float / Wasm64.
	if got := cabi.ResolveTarget(nil, 4); got.Family != cabi.FamilyX86_32 {
		t.Fatalf("ResolveTarget(nil, 4) = %s, want x86-32", got.Family)
	}
	if got := cabi.ResolveTarget(nil, 8); got.Family != cabi.FamilySysVAMD64 {
		t.Fatalf("ResolveTarget(nil, 8) = %s, want sysv-amd64", got.Family)
	}
	if got := cabi.ResolveTarget(nil, 0); got.AddrSize != 8 {
		t.Fatalf("ResolveTarget(nil, 0).AddrSize = %d, want 8", got.AddrSize)
	}
	bsd32 := cabi.ResolveTarget(&target.Spec{GOOS: "freebsd", GOARCH: "386", Triple: "i386-unknown-freebsd"}, 4)
	if !bsd32.IsBSD || !bsd32.SmallRetInRegs {
		t.Fatalf("expected BSD SmallRetInRegs=true: %+v", bsd32)
	}
	linux32 := cabi.ResolveTarget(&target.Spec{GOOS: "linux", GOARCH: "386", Triple: "i686-unknown-linux-gnu"}, 4)
	if linux32.SmallRetInRegs {
		t.Fatalf("expected Linux 386 SmallRetInRegs=false: %+v", linux32)
	}
	rv32 := cabi.ResolveTarget(&target.Spec{GOOS: "linux", GOARCH: "riscv32", Triple: "riscv32-unknown-elf"}, 4)
	if rv32.Family != cabi.FamilyRISCV32 {
		t.Fatalf("expected FamilyRISCV32, got %s", rv32.Family)
	}
	armSoft := cabi.ResolveTarget(&target.Spec{GOOS: "linux", GOARCH: "arm", Triple: "arm-unknown-linux-gnueabi"}, 4)
	if armSoft.Family != cabi.FamilyARM32 || armSoft.IsHardFloat {
		t.Fatalf("expected soft-float ARM32: %+v", armSoft)
	}
	if cc, err := cabi.LLVMCallConv(rv32, lir.CCPreserveMost); err != nil || cc != "preserve_mostcc" {
		t.Fatalf("LLVMCallConv(CCPreserveMost) = %q, %v", cc, err)
	}
	if _, err := cabi.LLVMCallConv(rv32, lir.CallConv(99)); err == nil {
		t.Fatal("expected error for unknown CallConv")
	}

	// Build a rich CGU covering scalars, vectors, arrays, empty/packed/unpacked structs.
	cgu := lir.NewCGU("cabi.extra", 8)
	voidT := cgu.AddType(lir.PhysVoid, 0, 1)
	i1T := cgu.AddType(lir.PhysI1, 1, 1)
	i8T := cgu.AddType(lir.PhysI8, 1, 1)
	i16T := cgu.AddType(lir.PhysI16, 2, 2)
	i32T := cgu.AddType(lir.PhysI32, 4, 4)
	i64T := cgu.AddType(lir.PhysI64, 8, 8)
	f32T := cgu.AddType(lir.PhysF32, 4, 4)
	f64T := cgu.AddType(lir.PhysF64, 8, 8)
	ptrT := cgu.AddType(lir.PhysPtr, 8, 8)
	vec4fT := cgu.AddVecType(f32T, 4)
	arr1i32T := cgu.AddArrayType(i32T, 1)
	emptyT := cgu.AddStructType(0, 1, false)
	emptyPackedT := cgu.AddStructType(0, 1, true)
	s1T := cgu.AddStructType(1, 1, false, i8T)
	s2T := cgu.AddStructType(2, 2, false, i16T)
	s4T := cgu.AddStructType(4, 4, false, i32T)
	s4fT := cgu.AddStructType(4, 4, false, f32T)
	s8fT := cgu.AddStructType(8, 8, false, f64T)
	s8pT := cgu.AddStructType(8, 8, false, ptrT)
	s8aT := cgu.AddStructType(4, 4, false, arr1i32T)
	s12uT := cgu.AddStructType(12, 4, false, i32T, i32T, i32T)
	s24T := cgu.AddStructType(24, 8, false, i64T, i64T, i64T)
	// Packed unaligned struct { i8, i64 } -> forces SysV memory classification.
	unalignedT := cgu.AddStructType(9, 1, true, i8T, i64T)
	// Mixed float + int in same eightbyte { float, int32 } -> SysV merges SSE+Int -> Integer.
	mixFI := cgu.AddStructType(8, 4, false, f32T, i32T)
	// Nested HFA { [2]float, { float } } -> 3-float HFA; 5-float struct -> non-HFA.
	arr2fT := cgu.AddArrayType(f32T, 2)
	nestedHFA := cgu.AddStructType(12, 4, false, arr2fT, s4fT)
	arr5fT := cgu.AddArrayType(f32T, 5)
	hfa5 := cgu.AddStructType(20, 4, false, arr5fT)
	mixedFP := cgu.AddStructType(16, 8, false, f32T, f64T)

	// FormatLLVMType across all PhysKinds + invalid ID.
	for tid, want := range map[lir.TypeID]string{
		voidT:        "void",
		i1T:          "i1",
		i8T:          "i8",
		i16T:         "i16",
		i32T:         "i32",
		i64T:         "i64",
		f32T:         "float",
		f64T:         "double",
		ptrT:         "ptr",
		vec4fT:       "<4 x float>",
		arr1i32T:     "[1 x i32]",
		emptyT:       "{}",
		emptyPackedT: "<{}>",
		unalignedT:   "<{ i8, i64 }>",
		mixFI:        "{ float, i32 }",
	} {
		got, err := cabi.FormatLLVMType(cgu, tid)
		if err != nil || got != want {
			t.Errorf("FormatLLVMType(%d) = (%q, %v), want %q", tid, got, err, want)
		}
	}
	if _, err := cabi.FormatLLVMType(cgu, lir.TypeID(9999)); err == nil {
		t.Fatal("expected error for out-of-range TypeID in FormatLLVMType")
	}

	// CoerceType helpers, Align, CoerceBufferLayout, OffsetSafeAlign, ClassifyHFA.
	sysv := cabi.ResolveTarget(&target.Spec{GOOS: "linux", GOARCH: "amd64", Triple: "x86_64-unknown-linux-gnu"}, 8)
	for _, ct := range []cabi.CoerceType{
		cabi.CoerceInt(1), cabi.CoerceInt(2), cabi.CoerceInt(4), cabi.CoerceInt(8),
		{Kind: cabi.CoerceF32}, {Kind: cabi.CoerceF64}, {Kind: cabi.CoercePtr}, {Kind: cabi.CoerceVec2F32},
		cabi.CoerceArrayOf(cabi.CoerceF32, 1), cabi.CoerceArrayOf(cabi.CoerceF32, 3),
		{Kind: cabi.CoerceNone},
	} {
		_ = ct.LLVMString()
		_ = ct.Size(8)
		_ = ct.Align(sysv)
	}
	bufSz, bufAl := cabi.CoerceBufferLayout(sysv, 12, 4,
		[]cabi.CoerceType{{Kind: cabi.CoerceVec2F32}, {Kind: cabi.CoerceF32}}, []int64{0, 8})
	if bufSz != 12 || bufAl != 8 {
		t.Fatalf("CoerceBufferLayout = (%d, %d), want (12, 8)", bufSz, bufAl)
	}
	if al := cabi.OffsetSafeAlign(8, 4, 8); al != 4 {
		t.Fatalf("OffsetSafeAlign(8, 4, 8) = %d, want 4", al)
	}
	if _, cnt, ok := cabi.ClassifyHFA(cabi.FromLIRType(cgu, nestedHFA, lir.SignUnknown), 4); !ok || cnt != 3 {
		t.Fatalf("expected 3-float nested HFA, got cnt=%d ok=%v", cnt, ok)
	}
	if _, _, ok := cabi.ClassifyHFA(cabi.FromLIRType(cgu, hfa5, lir.SignUnknown), 4); ok {
		t.Fatal("5-float aggregate must not classify as HFA(max=4)")
	}
	if _, _, ok := cabi.ClassifyHFA(cabi.FromLIRType(cgu, mixedFP, lir.SignUnknown), 4); ok {
		t.Fatal("mixed float32+float64 must not classify as HFA")
	}

	// Target-specific edge classifications: RISC-V32, Wasm single-scalar, Linux 386, Win64 1/2/4B, ARM32 soft-float, SysV unaligned/mixed/multi-return/empty.
	checkTargetSig := func(ct cabi.Target, sig lir.FuncSig, want string) {
		t.Helper()
		p, err := cabi.ComputePlan(ct, cgu, sig, true)
		if err != nil {
			t.Fatalf("ComputePlan(%s): %v", ct.Family, err)
		}
		if got := formatPlanSig(p); got != want {
			t.Errorf("%s: got %q, want %q", ct.Family, got, want)
		}
		_ = p.Ret.NeedsPostCallUnmarshal()
		_ = p.LLVMParamTypeList()
		_, _ = p.ParamForLIRIndex(0)
		_, _ = p.ParamForLIRIndex(-1)
	}

	// RISC-V32: <=4B -> i32, <=8B -> [2 x i32], >8B -> indirect / sret.
	checkTargetSig(rv32, lir.FuncSig{CallConv: lir.CCC, Params: []lir.ParamSpec{{TypeID: s4T}}, Results: []lir.TypeID{s4T}}, "i32(i32)")
	checkTargetSig(rv32, lir.FuncSig{CallConv: lir.CCC, Params: []lir.ParamSpec{{TypeID: s8fT}}, Results: []lir.TypeID{s8fT}}, "[2 x i32]([2 x i32])")
	checkTargetSig(rv32, lir.FuncSig{CallConv: lir.CCC, Params: []lir.ParamSpec{{TypeID: s12uT}}, Results: []lir.TypeID{s12uT}}, "void(ptr sret([12 x i8]) align 4, ptr)")

	// Wasm single-scalar structs ({i32}, {f32}, {f64}, {ptr}, {[1]i32}).
	wasmT := cabi.ResolveTarget(&target.Spec{GOOS: "wasip1", GOARCH: "wasm", Triple: "wasm32-unknown-wasi"}, 4)
	checkTargetSig(wasmT, lir.FuncSig{CallConv: lir.CCC, Params: []lir.ParamSpec{{TypeID: s4T}}, Results: []lir.TypeID{s4T}}, "i32(i32)")
	checkTargetSig(wasmT, lir.FuncSig{CallConv: lir.CCC, Params: []lir.ParamSpec{{TypeID: s4fT}}, Results: []lir.TypeID{s4fT}}, "float(float)")
	checkTargetSig(wasmT, lir.FuncSig{CallConv: lir.CCC, Params: []lir.ParamSpec{{TypeID: s8fT}}, Results: []lir.TypeID{s8fT}}, "double(double)")
	checkTargetSig(wasmT, lir.FuncSig{CallConv: lir.CCC, Params: []lir.ParamSpec{{TypeID: s8pT}}, Results: []lir.TypeID{s8pT}}, "ptr(ptr)")
	checkTargetSig(wasmT, lir.FuncSig{CallConv: lir.CCC, Params: []lir.ParamSpec{{TypeID: s8aT}}, Results: []lir.TypeID{s8aT}}, "i32(i32)")

	// Linux 386 (SmallRetInRegs=false) always uses sret for struct returns, while ARM32 soft-float returns <=4B in i32.
	checkTargetSig(linux32, lir.FuncSig{CallConv: lir.CCC, Params: []lir.ParamSpec{{TypeID: s4T}}, Results: []lir.TypeID{s4T}}, "void(ptr sret([4 x i8]) align 4, ptr byval([4 x i8]) align 4)")
	checkTargetSig(armSoft, lir.FuncSig{CallConv: lir.CCC, Params: []lir.ParamSpec{{TypeID: s4fT}}, Results: []lir.TypeID{s4fT}}, "i32(i32)")

	// Win64 1/2/4B structs -> i8/i16/i32.
	win64 := cabi.ResolveTarget(&target.Spec{GOOS: "windows", GOARCH: "amd64", Triple: "x86_64-pc-windows-msvc"}, 8)
	checkTargetSig(win64, lir.FuncSig{CallConv: lir.CCC, Params: []lir.ParamSpec{{TypeID: s1T}, {TypeID: s2T}, {TypeID: s4T}}, Results: []lir.TypeID{s2T}}, "i16(i8, i16, i32)")

	// SysV AMD64: unaligned packed struct -> sret+byval; mixFI -> i64; empty struct -> PassIgnore/RetVoid;
	// multi-return tuple <=16B -> RetCoerce; multi-return >16B -> HiddenSRet; non-ABI attrs + vector scalar.
	checkTargetSig(sysv, lir.FuncSig{CallConv: lir.CCC, Params: []lir.ParamSpec{{TypeID: unalignedT}}, Results: []lir.TypeID{unalignedT}}, "void(ptr sret([9 x i8]), ptr byval([9 x i8]))")
	checkTargetSig(sysv, lir.FuncSig{CallConv: lir.CCC, Params: []lir.ParamSpec{{TypeID: mixFI}}, Results: []lir.TypeID{mixFI}}, "i64(i64)")
	checkTargetSig(sysv, lir.FuncSig{
		CallConv: lir.CCC,
		Params: []lir.ParamSpec{
			{TypeID: emptyT},
			{TypeID: ptrT, Attr: lir.ParamNoCapture | lir.ParamReadOnly | lir.ParamSwiftSelf},
			{TypeID: vec4fT},
		},
		Results: []lir.TypeID{emptyT},
	}, "void(ptr nocapture readonly swiftself, <4 x float>)")
	checkTargetSig(sysv, lir.FuncSig{
		CallConv: lir.CCC,
		Params:   []lir.ParamSpec{{TypeID: i32T}},
		Results:  []lir.TypeID{i64T, f64T},
		Variadic: true,
	}, "{ i64, double }(i32, ...)")
	checkTargetSig(sysv, lir.FuncSig{
		CallConv: lir.CCC,
		Params:   []lir.ParamSpec{{TypeID: i32T}},
		Results:  []lir.TypeID{i64T, i64T, i64T},
	}, "void(ptr sret([24 x i8]) align 8, i32)")

	// ClassifyVariadicArg coverage: f32 -> f64, i1 -> i32, aggregate, unsupported target error.
	if vp, err := cabi.ClassifyVariadicArg(sysv, cgu, f32T, lir.SignUnknown); err != nil || vp.PromotedTo != cabi.CoerceF64 {
		t.Fatalf("ClassifyVariadicArg(f32) = (%+v, %v)", vp, err)
	}
	if vp, err := cabi.ClassifyVariadicArg(sysv, cgu, i1T, lir.SignUnsigned); err != nil || vp.PromotedTo != cabi.CoerceI32 {
		t.Fatalf("ClassifyVariadicArg(i1) = (%+v, %v)", vp, err)
	}
	if vp, err := cabi.ClassifyVariadicArg(sysv, cgu, s24T, lir.SignUnknown); err != nil || vp.Kind != cabi.PassByVal {
		t.Fatalf("ClassifyVariadicArg(s24) = (%+v, %v)", vp, err)
	}
	unsup := cabi.ResolveTarget(&target.Spec{GOOS: "linux", GOARCH: "mips64", Triple: "mips64-unknown-linux-gnu"}, 8)
	if _, err := cabi.ClassifyVariadicArg(unsup, cgu, i32T, lir.SignUnknown); err == nil {
		t.Fatal("expected ClassifyVariadicArg error for unsupported target")
	}
}
