package cabi_test

import (
	"bytes"
	"os/exec"
	"regexp"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/backend/llvm/cabi"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

// stdcallWin32StackBytes computes the MSVC x86-32 __stdcall stack byte counts
// for a computed cabi.Plan:
//   - mangleBytes is the @N suffix emitted on MSVC decorated symbols (each
//     argument slot rounded up to a 4-byte boundary; hidden sret is excluded
//     from the MSVC @N symbol suffix when synthesized by the ABI, matching
//     LLVM's X86 COFF mangler).
//   - retPopBytes is the total byte count popped by the callee's `ret N`
//     instruction (including any 4-byte sret pointer slot).
func stdcallWin32StackBytes(plan *cabi.Plan) (mangleBytes, retPopBytes int64) {
	round4 := func(n int64) int64 {
		if n <= 0 {
			return 0
		}
		return (n + 3) &^ 3
	}
	for _, lp := range plan.LLVMParams {
		var slotBytes int64
		switch {
		case lp.Piece.IsHiddenSRet:
			slotBytes = 4
		case strings.Contains(lp.Attrs, "byval("):
			slotBytes = round4(lp.Piece.BitSize / 8)
		default:
			slotBytes = round4(lp.Piece.BitSize / 8)
			if slotBytes == 0 {
				slotBytes = 4
			}
		}
		retPopBytes += slotBytes
		if !lp.Piece.IsHiddenSRet {
			mangleBytes += slotBytes
		}
	}
	return mangleBytes, retPopBytes
}

func TestWin32StdcallCABIClassificationAndStackBytes(t *testing.T) {
	win32Specs := []*target.Spec{
		{GOOS: "windows", GOARCH: "386", Triple: "i386-pc-windows-msvc"},
		{GOOS: "windows", GOARCH: "386", Triple: "i686-pc-windows-msvc"},
	}
	win64Spec := &target.Spec{GOOS: "windows", GOARCH: "amd64", Triple: "x86_64-pc-windows-msvc"}

	if !cabi.NeedsCABI(lir.CCStdcall) {
		t.Fatal("cabi.NeedsCABI(CCStdcall) must be true")
	}
	specCC := lir.CCStdcall.Spec()
	if !specCC.CalleeCleanupOn386 || specCC.AllowTailCall {
		t.Fatalf("unexpected CCStdcall spec: %+v", specCC)
	}

	cgu32 := lir.NewCGU("cabi.win32.stdcall", 4)
	i8_32 := cgu32.AddType(lir.PhysI8, 1, 1)
	i16_32 := cgu32.AddType(lir.PhysI16, 2, 2)
	i32_32 := cgu32.AddType(lir.PhysI32, 4, 4)
	i64_32 := cgu32.AddType(lir.PhysI64, 8, 8)
	f32_32 := cgu32.AddType(lir.PhysF32, 4, 4)
	f64_32 := cgu32.AddType(lir.PhysF64, 8, 8)
	ptr_32 := cgu32.AddType(lir.PhysPtr, 4, 4)
	arr3_32 := cgu32.AddArrayType(i8_32, 3)
	arr4_32 := cgu32.AddArrayType(i8_32, 4)
	arr9_32 := cgu32.AddArrayType(i64_32, 9)
	s1_32 := cgu32.AddStructType(1, 1, false, i8_32)
	s2_32 := cgu32.AddStructType(2, 2, false, i16_32)
	s3_32 := cgu32.AddStructType(3, 1, false, arr3_32)
	s4_32 := cgu32.AddStructType(4, 4, false, i32_32)
	s8_32 := cgu32.AddStructType(8, 4, false, i32_32, i32_32)
	s12_32 := cgu32.AddStructType(12, 4, false, f32_32, f32_32, f32_32)
	pad_32 := cgu32.AddStructTypeWithPadding(16, 8, true, []lir.TypeID{f32_32, arr4_32, f64_32}, []bool{false, true, false})
	s24_32 := cgu32.AddStructType(24, 8, false, i64_32, i64_32, i64_32)
	s72_32 := cgu32.AddStructType(72, 8, false, arr9_32)

	cgu64 := lir.NewCGU("cabi.win64.stdcall", 8)
	i8_64 := cgu64.AddType(lir.PhysI8, 1, 1)
	i16_64 := cgu64.AddType(lir.PhysI16, 2, 2)
	i32_64 := cgu64.AddType(lir.PhysI32, 4, 4)
	i64_64 := cgu64.AddType(lir.PhysI64, 8, 8)
	f32_64 := cgu64.AddType(lir.PhysF32, 4, 4)
	f64_64 := cgu64.AddType(lir.PhysF64, 8, 8)
	ptr_64 := cgu64.AddType(lir.PhysPtr, 8, 8)
	arr3_64 := cgu64.AddArrayType(i8_64, 3)
	arr4_64 := cgu64.AddArrayType(i8_64, 4)
	arr9_64 := cgu64.AddArrayType(i64_64, 9)
	s1_64 := cgu64.AddStructType(1, 1, false, i8_64)
	s2_64 := cgu64.AddStructType(2, 2, false, i16_64)
	s3_64 := cgu64.AddStructType(3, 1, false, arr3_64)
	s4_64 := cgu64.AddStructType(4, 4, false, i32_64)
	s8_64 := cgu64.AddStructType(8, 4, false, i32_64, i32_64)
	s12_64 := cgu64.AddStructType(12, 4, false, f32_64, f32_64, f32_64)
	pad_64 := cgu64.AddStructTypeWithPadding(16, 8, true, []lir.TypeID{f32_64, arr4_64, f64_64}, []bool{false, true, false})
	s24_64 := cgu64.AddStructType(24, 8, false, i64_64, i64_64, i64_64)
	s72_64 := cgu64.AddStructType(72, 8, false, arr9_64)

	cases := []struct {
		name            string
		sig32           lir.FuncSig
		sig64           lir.FuncSig
		want32          string
		want64          string
		wantMangleBytes int64
		wantRetPopBytes int64
	}{
		{
			name:            "VoidZero",
			sig32:           lir.FuncSig{CallConv: lir.CCStdcall},
			sig64:           lir.FuncSig{CallConv: lir.CCStdcall},
			want32:          "x86_stdcallcc void()",
			want64:          "void()",
			wantMangleBytes: 0,
			wantRetPopBytes: 0,
		},
		{
			name: "ScalarAdd",
			sig32: lir.FuncSig{
				CallConv: lir.CCStdcall,
				Params:   []lir.ParamSpec{{TypeID: i32_32}, {TypeID: i32_32}},
				Results:  []lir.TypeID{i32_32},
			},
			sig64: lir.FuncSig{
				CallConv: lir.CCStdcall,
				Params:   []lir.ParamSpec{{TypeID: i32_64}, {TypeID: i32_64}},
				Results:  []lir.TypeID{i32_64},
			},
			want32:          "x86_stdcallcc i32(i32, i32)",
			want64:          "i32(i32, i32)",
			wantMangleBytes: 8,
			wantRetPopBytes: 8,
		},
		{
			name: "MixedScalars",
			sig32: lir.FuncSig{
				CallConv: lir.CCStdcall,
				Params: []lir.ParamSpec{
					{TypeID: i8_32, Sign: lir.SignSigned},
					{TypeID: i16_32, Sign: lir.SignUnsigned},
					{TypeID: i64_32},
					{TypeID: ptr_32},
				},
				Results:     []lir.TypeID{i8_32},
				ResultSpecs: []lir.ResultSpec{{TypeID: i8_32, Sign: lir.SignSigned}},
			},
			sig64: lir.FuncSig{
				CallConv: lir.CCStdcall,
				Params: []lir.ParamSpec{
					{TypeID: i8_64, Sign: lir.SignSigned},
					{TypeID: i16_64, Sign: lir.SignUnsigned},
					{TypeID: i64_64},
					{TypeID: ptr_64},
				},
				Results:     []lir.TypeID{i8_64},
				ResultSpecs: []lir.ResultSpec{{TypeID: i8_64, Sign: lir.SignSigned}},
			},
			want32:          "x86_stdcallcc signext i8(i8 signext, i16 zeroext, i64, ptr)",
			want64:          "i8(i8, i16, i64, ptr)",
			wantMangleBytes: 20,
			wantRetPopBytes: 20,
		},
		{
			name: "SmallStructs124",
			sig32: lir.FuncSig{
				CallConv: lir.CCStdcall,
				Params:   []lir.ParamSpec{{TypeID: s1_32}, {TypeID: s2_32}, {TypeID: s4_32}},
				Results:  []lir.TypeID{s2_32},
			},
			sig64: lir.FuncSig{
				CallConv: lir.CCStdcall,
				Params:   []lir.ParamSpec{{TypeID: s1_64}, {TypeID: s2_64}, {TypeID: s4_64}},
				Results:  []lir.TypeID{s2_64},
			},
			want32:          "x86_stdcallcc i16(ptr byval([1 x i8]), ptr byval([2 x i8]) align 2, ptr byval([4 x i8]) align 4)",
			want64:          "i16(i8, i16, i32)",
			wantMangleBytes: 12,
			wantRetPopBytes: 12,
		},
		{
			name: "SmallStruct8BInRegs",
			sig32: lir.FuncSig{
				CallConv: lir.CCStdcall,
				Params:   []lir.ParamSpec{{TypeID: i32_32}, {TypeID: s8_32}},
				Results:  []lir.TypeID{s8_32},
			},
			sig64: lir.FuncSig{
				CallConv: lir.CCStdcall,
				Params:   []lir.ParamSpec{{TypeID: i32_64}, {TypeID: s8_64}},
				Results:  []lir.TypeID{s8_64},
			},
			want32:          "x86_stdcallcc i64(i32, ptr byval([8 x i8]) align 4)",
			want64:          "i64(i32, i64)",
			wantMangleBytes: 12,
			wantRetPopBytes: 12,
		},
		{
			name: "OddSize3BSRet",
			sig32: lir.FuncSig{
				CallConv: lir.CCStdcall,
				Params:   []lir.ParamSpec{{TypeID: s3_32}},
				Results:  []lir.TypeID{s3_32},
			},
			sig64: lir.FuncSig{
				CallConv: lir.CCStdcall,
				Params:   []lir.ParamSpec{{TypeID: s3_64}},
				Results:  []lir.TypeID{s3_64},
			},
			want32:          "x86_stdcallcc void(ptr sret([3 x i8]), ptr byval([3 x i8]))",
			want64:          "void(ptr sret([3 x i8]), ptr)",
			wantMangleBytes: 4,
			wantRetPopBytes: 8,
		},
		{
			name: "Vec3_12BSRet",
			sig32: lir.FuncSig{
				CallConv: lir.CCStdcall,
				Params:   []lir.ParamSpec{{TypeID: s12_32}},
				Results:  []lir.TypeID{s12_32},
			},
			sig64: lir.FuncSig{
				CallConv: lir.CCStdcall,
				Params:   []lir.ParamSpec{{TypeID: s12_64}},
				Results:  []lir.TypeID{s12_64},
			},
			want32:          "x86_stdcallcc void(ptr sret([12 x i8]) align 4, ptr byval([12 x i8]) align 4)",
			want64:          "void(ptr sret([12 x i8]) align 4, ptr)",
			wantMangleBytes: 12,
			wantRetPopBytes: 16,
		},
		{
			name: "Padded16BByVal",
			sig32: lir.FuncSig{
				CallConv: lir.CCStdcall,
				Params:   []lir.ParamSpec{{TypeID: i32_32}, {TypeID: pad_32}},
				Results:  []lir.TypeID{i32_32},
			},
			sig64: lir.FuncSig{
				CallConv: lir.CCStdcall,
				Params:   []lir.ParamSpec{{TypeID: i32_64}, {TypeID: pad_64}},
				Results:  []lir.TypeID{i32_64},
			},
			want32:          "x86_stdcallcc i32(i32, ptr byval([16 x i8]) align 4)",
			want64:          "i32(i32, ptr)",
			wantMangleBytes: 20,
			wantRetPopBytes: 20,
		},
		{
			name: "Aggregate24BSRet",
			sig32: lir.FuncSig{
				CallConv: lir.CCStdcall,
				Params:   []lir.ParamSpec{{TypeID: i32_32}, {TypeID: s24_32}},
				Results:  []lir.TypeID{s24_32},
			},
			sig64: lir.FuncSig{
				CallConv: lir.CCStdcall,
				Params:   []lir.ParamSpec{{TypeID: i32_64}, {TypeID: s24_64}},
				Results:  []lir.TypeID{s24_64},
			},
			want32:          "x86_stdcallcc void(ptr sret([24 x i8]) align 8, i32, ptr byval([24 x i8]) align 4)",
			want64:          "void(ptr sret([24 x i8]) align 8, i32, ptr)",
			wantMangleBytes: 28,
			wantRetPopBytes: 32,
		},
		{
			name: "ExplicitLIRSRet72B",
			sig32: lir.FuncSig{
				CallConv: lir.CCStdcall,
				Params: []lir.ParamSpec{
					{TypeID: ptr_32, LogicalType: s72_32, Attr: lir.ParamSRet, ByValSize: 72},
					{TypeID: ptr_32, LogicalType: s72_32, Attr: lir.ParamByVal, ByValSize: 72},
				},
			},
			sig64: lir.FuncSig{
				CallConv: lir.CCStdcall,
				Params: []lir.ParamSpec{
					{TypeID: ptr_64, LogicalType: s72_64, Attr: lir.ParamSRet, ByValSize: 72},
					{TypeID: ptr_64, LogicalType: s72_64, Attr: lir.ParamByVal, ByValSize: 72},
				},
			},
			want32:          "x86_stdcallcc void(ptr sret([72 x i8]) align 8, ptr byval([72 x i8]) align 4)",
			want64:          "void(ptr sret([72 x i8]) align 8, ptr)",
			wantMangleBytes: 72,
			wantRetPopBytes: 76,
		},
	}

	win64Target := cabi.ResolveTarget(win64Spec, 8)
	if win64Target.Family != cabi.FamilyWin64 || !win64Target.IsWindows || win64Target.AddrSize != 8 {
		t.Fatalf("unexpected win64 target: %+v", win64Target)
	}
	if kw, err := cabi.LLVMCallConv(win64Target, lir.CCStdcall); err != nil || kw != "" {
		t.Fatalf("LLVMCallConv(win64, CCStdcall) = (%q, %v), want empty default CC", kw, err)
	}

	for _, w32 := range win32Specs {
		t32 := cabi.ResolveTarget(w32, 4)
		if t32.Family != cabi.FamilyX86_32 || !t32.IsWindows || !t32.SmallRetInRegs || t32.I64Align != 8 {
			t.Fatalf("unexpected win32 target for %s: %+v", w32.Triple, t32)
		}
		if kw, err := cabi.LLVMCallConv(t32, lir.CCStdcall); err != nil || kw != "x86_stdcallcc" {
			t.Fatalf("LLVMCallConv(%s, CCStdcall) = (%q, %v), want x86_stdcallcc", w32.Triple, kw, err)
		}
		for _, tc := range cases {
			p32 := planSignature(t, w32, 4, cgu32, tc.sig32)
			if got := formatPlanSig(p32); got != tc.want32 {
				t.Errorf("%s/%s: got %q, want %q", w32.Triple, tc.name, got, tc.want32)
			}
			gotMangle, gotPop := stdcallWin32StackBytes(p32)
			if gotMangle != tc.wantMangleBytes || gotPop != tc.wantRetPopBytes {
				t.Errorf("%s/%s: stack bytes = (@%d, ret %d), want (@%d, ret %d)",
					w32.Triple, tc.name, gotMangle, gotPop, tc.wantMangleBytes, tc.wantRetPopBytes)
			}
		}
	}

	for _, tc := range cases {
		p64 := planSignature(t, win64Spec, 8, cgu64, tc.sig64)
		if p64.LLVMCallConv != "" {
			t.Errorf("win64/%s must ignore x86_stdcallcc, got %q", tc.name, p64.LLVMCallConv)
		}
		if got := formatPlanSig(p64); got != tc.want64 {
			t.Errorf("win64/%s: got %q, want %q", tc.name, got, tc.want64)
		}
	}
}

func buildStdcallCrossTargetCGU(addrSize int64) *lir.CGU {
	cgu := lir.NewCGU("cabi.win.stdcall.matrix", addrSize)
	voidT := cgu.AddType(lir.PhysVoid, 0, 1)
	i8T := cgu.AddType(lir.PhysI8, 1, 1)
	i16T := cgu.AddType(lir.PhysI16, 2, 2)
	i32T := cgu.AddType(lir.PhysI32, 4, 4)
	i64T := cgu.AddType(lir.PhysI64, 8, 8)
	ptrT := cgu.AddType(lir.PhysPtr, addrSize, addrSize)
	s8T := cgu.AddStructType(8, 4, false, i32T, i32T)
	s24T := cgu.AddStructType(24, 8, false, i64T, i64T, i64T)

	// 1. Zero-arg stdcall: @0, bare ret.
	fZero := cgu.AddFunc(lir.FuncSpec{
		Sym: "StdZero",
		Sig: lir.FuncSig{CallConv: lir.CCStdcall},
	})
	zb := fZero.AddBlock()
	fZero.SetBlock(zb, lir.BlockRet, nil, nil)

	// 2. Scalar stdcall: @8, ret 8.
	fAdd := cgu.AddFunc(lir.FuncSpec{
		Sym: "StdAdd",
		Sig: lir.FuncSig{
			CallConv: lir.CCStdcall,
			Params:   []lir.ParamSpec{{TypeID: i32T}, {TypeID: i32T}},
			Results:  []lir.TypeID{i32T},
		},
	})
	ab := fAdd.AddBlock()
	aa := fAdd.AddValue(ab, lir.OpParam, i32T, 0, "")
	abv := fAdd.AddValue(ab, lir.OpParam, i32T, 1, "")
	asum := fAdd.AddValue(ab, lir.OpIAdd, i32T, 0, "", aa, abv)
	fAdd.SetBlock(ab, lir.BlockRet, []ssa.ValueID{asum}, nil)

	// 3. Mixed narrow signed/unsigned + i64 + ptr stdcall: @20, ret 20.
	fMix := cgu.AddFunc(lir.FuncSpec{
		Sym: "StdMixed",
		Sig: lir.FuncSig{
			CallConv: lir.CCStdcall,
			Params: []lir.ParamSpec{
				{TypeID: i8T, Sign: lir.SignSigned},
				{TypeID: i16T, Sign: lir.SignUnsigned},
				{TypeID: i64T},
				{TypeID: ptrT},
			},
			Results: []lir.TypeID{i32T},
		},
	})
	mb := fMix.AddBlock()
	mp0 := fMix.AddValue(mb, lir.OpParam, i8T, 0, "")
	mp1 := fMix.AddValue(mb, lir.OpParam, i16T, 1, "")
	_ = fMix.AddValue(mb, lir.OpParam, i64T, 2, "")
	_ = fMix.AddValue(mb, lir.OpParam, ptrT, 3, "")
	ms0 := fMix.AddValue(mb, lir.OpSExt, i32T, 0, "", mp0)
	mz1 := fMix.AddValue(mb, lir.OpZExt, i32T, 0, "", mp1)
	msum := fMix.AddValue(mb, lir.OpIAdd, i32T, 0, "", ms0, mz1)
	fMix.SetBlock(mb, lir.BlockRet, []ssa.ValueID{msum}, nil)

	// 4. Small 8B aggregate return in EAX:EDX on win32 / RAX on win64: @12, ret 12.
	fS8 := cgu.AddFunc(lir.FuncSpec{
		Sym: "StdSmallStruct",
		Sig: lir.FuncSig{
			CallConv: lir.CCStdcall,
			Params:   []lir.ParamSpec{{TypeID: i32T}, {TypeID: s8T}},
			Results:  []lir.TypeID{s8T},
		},
	})
	s8b := fS8.AddBlock()
	_ = fS8.AddValue(s8b, lir.OpParam, i32T, 0, "")
	s8p := fS8.AddValue(s8b, lir.OpParam, s8T, 1, "")
	fS8.SetBlock(s8b, lir.BlockRet, []ssa.ValueID{s8p}, nil)

	// 5. Large 24B aggregate return via hidden sret: @28, ret 32 on win32.
	s24Sig := lir.FuncSig{
		CallConv: lir.CCStdcall,
		Params:   []lir.ParamSpec{{TypeID: i32T}, {TypeID: s24T}},
		Results:  []lir.TypeID{s24T},
	}
	fS24 := cgu.AddFunc(lir.FuncSpec{Sym: "StdSRetStruct", Sig: s24Sig})
	s24b := fS24.AddBlock()
	_ = fS24.AddValue(s24b, lir.OpParam, i32T, 0, "")
	s24p := fS24.AddValue(s24b, lir.OpParam, s24T, 1, "")
	fS24.SetBlock(s24b, lir.BlockRet, []ssa.ValueID{s24p}, nil)

	// 6. C-to-Go callback wrapper (CCStdcall) calling internal Go impl (CCGo).
	fGoImpl := cgu.AddFunc(lir.FuncSpec{
		Sym:     "pkg.goImpl",
		Linkage: lir.LinkInternal,
		Sig: lir.FuncSig{
			CallConv: lir.CCGo,
			Params:   []lir.ParamSpec{{TypeID: ptrT}, {TypeID: i32T}, {TypeID: s8T}},
			Results:  []lir.TypeID{s8T},
		},
	})
	gb := fGoImpl.AddBlock()
	_ = fGoImpl.AddValue(gb, lir.OpParam, ptrT, 0, "")
	_ = fGoImpl.AddValue(gb, lir.OpParam, i32T, 1, "")
	gp2 := fGoImpl.AddValue(gb, lir.OpParam, s8T, 2, "")
	fGoImpl.SetBlock(gb, lir.BlockRet, []ssa.ValueID{gp2}, nil)

	fCb := cgu.AddFunc(lir.FuncSpec{
		Sym: "WinGoCallback",
		Sig: lir.FuncSig{
			CallConv: lir.CCStdcall,
			Params:   []lir.ParamSpec{{TypeID: ptrT}, {TypeID: i32T}, {TypeID: s8T}},
			Results:  []lir.TypeID{s8T},
		},
	})
	cbb := fCb.AddBlock()
	cbp0 := fCb.AddValue(cbb, lir.OpParam, ptrT, 0, "")
	cbp1 := fCb.AddValue(cbb, lir.OpParam, i32T, 1, "")
	cbp2 := fCb.AddValue(cbb, lir.OpParam, s8T, 2, "")
	tok := fCb.AddValue(cbb, lir.OpCall, i32T, int64(lir.CCGo), "runtime.cgocallbackEnter")
	fCb.Value(tok).AddFlags(lir.FlagNoUnwind)
	goRes := fCb.AddValue(cbb, lir.OpCall, s8T, int64(lir.CCGo), "pkg.goImpl", cbp0, cbp1, cbp2)
	exitC := fCb.AddValue(cbb, lir.OpCall, voidT, int64(lir.CCGo), "runtime.cgocallbackExit", tok)
	fCb.Value(exitC).AddFlags(lir.FlagNoUnwind)
	fCb.SetBlock(cbb, lir.BlockRet, []ssa.ValueID{goRes}, nil)

	// 7. Go caller exercising direct defined call, external undeclared call
	// (with FlagTail to confirm tail-call suppression on CCStdcall), and both
	// scalar and sret+byval indirect function-pointer stdcall calls.
	extSig := lir.FuncSig{
		CallConv: lir.CCStdcall,
		Params:   []lir.ParamSpec{{TypeID: i32T}, {TypeID: ptrT}, {TypeID: i32T}},
		Results:  []lir.TypeID{i32T},
	}
	scalarFnSig := lir.FuncSig{
		CallConv: lir.CCStdcall,
		Params:   []lir.ParamSpec{{TypeID: i32T}, {TypeID: i32T}},
		Results:  []lir.TypeID{i32T},
	}
	fCaller := cgu.AddFunc(lir.FuncSpec{
		Sym: "pkg.GoCaller",
		Sig: lir.FuncSig{
			CallConv: lir.CCGo,
			Params: []lir.ParamSpec{
				{TypeID: ptrT}, // scalar stdcall fn ptr
				{TypeID: ptrT}, // s24 stdcall fn ptr
				{TypeID: i32T},
				{TypeID: s24T},
			},
			Results: []lir.TypeID{i32T},
		},
	})
	cb := fCaller.AddBlock()
	fnScalar := fCaller.AddValue(cb, lir.OpParam, ptrT, 0, "")
	fnS24 := fCaller.AddValue(cb, lir.OpParam, ptrT, 1, "")
	x := fCaller.AddValue(cb, lir.OpParam, i32T, 2, "")
	v24 := fCaller.AddValue(cb, lir.OpParam, s24T, 3, "")

	d1 := fCaller.AddValue(cb, lir.OpCall, i32T, int64(lir.CCStdcall), "StdAdd", x, x)
	extCall := fCaller.AddValue(cb, lir.OpCall, i32T, int64(lir.CCStdcall), "WinExtApi", d1, fnScalar, x)
	fCaller.SetCallSig(extCall, extSig)
	fCaller.Value(extCall).AddFlags(llvm.FlagTail)

	indScalar := fCaller.AddValue(cb, lir.OpCallIndirect, i32T, int64(lir.CCStdcall), "", fnScalar, extCall, x)
	fCaller.SetCallSig(indScalar, scalarFnSig)

	indS24 := fCaller.AddValue(cb, lir.OpCallIndirect, s24T, int64(lir.CCStdcall), "", fnS24, indScalar, v24)
	fCaller.SetCallSig(indS24, s24Sig)

	out := fCaller.AddValue(cb, lir.OpIAdd, i32T, 0, "", d1, indScalar)
	fCaller.SetBlock(cb, lir.BlockRet, []ssa.ValueID{out}, nil)

	return cgu
}

func TestWin32StdcallDirectIndirectCallbackIRAndWin64Parity(t *testing.T) {
	cgu32 := buildStdcallCrossTargetCGU(4)
	if err := cgu32.Verify(); err != nil {
		t.Fatalf("cgu32.Verify: %v", err)
	}
	win32 := &target.Spec{GOOS: "windows", GOARCH: "386", Triple: "i386-pc-windows-msvc"}
	ir32, err := llvm.EmitIR(cgu32, backend.Options{Target: win32})
	if err != nil {
		t.Fatalf("EmitIR(windows/386): %v", err)
	}

	for _, want := range []string{
		`define x86_stdcallcc void @StdZero()`,
		`define x86_stdcallcc i32 @StdAdd(i32 %p0, i32 %p1)`,
		`define x86_stdcallcc i32 @StdMixed(i8 signext %p0, i16 zeroext %p1, i64 %p2, ptr %p3)`,
		`define x86_stdcallcc i64 @StdSmallStruct(i32 %p0, ptr byval([8 x i8]) align 4 %p1)`,
		`define x86_stdcallcc void @StdSRetStruct(ptr sret([24 x i8]) align 8 %p0, i32 %p1, ptr byval([24 x i8]) align 4 %p2)`,
		`define x86_stdcallcc i64 @WinGoCallback(ptr %p0, i32 %p1, ptr byval([8 x i8]) align 4 %p2)`,
		`call { i32, i32 } @"pkg.goImpl"(ptr %p0, i32 %p1, { i32, i32 } %cabi.param.2)`,
		`declare x86_stdcallcc i32 @WinExtApi(i32, ptr, i32)`,
		`call x86_stdcallcc i32 @StdAdd(i32 %p2, i32 %p2)`,
		`call x86_stdcallcc i32 @WinExtApi(i32`,
		`call x86_stdcallcc i32 (i32, i32) %p0(i32`,
		`call x86_stdcallcc void (ptr, i32, ptr) %p1(ptr sret([24 x i8]) align 8`,
		`ptr byval([24 x i8]) align 4`,
	} {
		if !strings.Contains(ir32, want) {
			t.Fatalf("windows/386 IR missing %q:\n%s", want, ir32)
		}
	}
	if strings.Contains(ir32, "tail call x86_stdcallcc") {
		t.Fatalf("CCStdcall must suppress tail call on windows/386:\n%s", ir32)
	}

	// Same logical CGU lowered for windows/amd64 must ignore x86_stdcallcc and
	// follow standard Win64 ABI (i64 coerced 8B struct, plain indirect ptr for 24B).
	cgu64 := buildStdcallCrossTargetCGU(8)
	if err := cgu64.Verify(); err != nil {
		t.Fatalf("cgu64.Verify: %v", err)
	}
	win64 := &target.Spec{GOOS: "windows", GOARCH: "amd64", Triple: "x86_64-pc-windows-msvc"}
	ir64, err := llvm.EmitIR(cgu64, backend.Options{Target: win64})
	if err != nil {
		t.Fatalf("EmitIR(windows/amd64): %v", err)
	}
	if strings.Contains(ir64, "x86_stdcallcc") {
		t.Fatalf("windows/amd64 must NOT emit x86_stdcallcc:\n%s", ir64)
	}
	if strings.Contains(ir64, "tail call i32 @WinExtApi") {
		t.Fatalf("CCStdcall must suppress tail call on windows/amd64:\n%s", ir64)
	}
	for _, want := range []string{
		`define void @StdZero()`,
		`define i32 @StdAdd(i32 %p0, i32 %p1)`,
		`define i32 @StdMixed(i8 %p0, i16 %p1, i64 %p2, ptr %p3)`,
		`define i64 @StdSmallStruct(i32 %p0, i64 %p1)`,
		`define void @StdSRetStruct(ptr sret([24 x i8]) align 8 %p0, i32 %p1, ptr %p2)`,
		`define i64 @WinGoCallback(ptr %p0, i32 %p1, i64 %p2)`,
		`declare i32 @WinExtApi(i32, ptr, i32)`,
		`call i32 @WinExtApi(i32`,
		`call i32 (i32, i32) %p0(i32`,
		`call void (ptr, i32, ptr) %p1(ptr sret([24 x i8]) align 8`,
	} {
		if !strings.Contains(ir64, want) {
			t.Fatalf("windows/amd64 IR missing %q:\n%s", want, ir64)
		}
	}
}

func runClangIRToASM(t *testing.T, clangPath, triple, ir string) (string, bool) {
	t.Helper()
	cmd := exec.Command(clangPath, "--target="+triple, "-O2", "-x", "ir", "-", "-S", "-o", "-")
	cmd.Stdin = strings.NewReader(ir)
	var out, stderr bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := stderr.String()
		if strings.Contains(msg, "unable to create target") ||
			strings.Contains(msg, "No available targets are compatible") ||
			strings.Contains(msg, "unsupported target") ||
			strings.Contains(msg, "unknown target") {
			return msg, false
		}
		t.Fatalf("clang --target=%s -S failed: %v\nstderr:\n%s\nIR:\n%s", triple, err, msg, ir)
	}
	return out.String(), true
}

func extractASMFunction(asm, label string) string {
	idx := strings.Index(asm, label+":")
	if idx < 0 {
		return ""
	}
	rest := asm[idx:]
	if end := strings.Index(rest, "-- End function"); end >= 0 {
		return rest[:end]
	}
	return rest
}

func TestWin32StdcallClangAssemblyCalleeCleanup(t *testing.T) {
	clangPath, err := exec.LookPath("clang")
	if err != nil {
		t.Skip("clang not found in PATH")
	}

	probeIR := "define x86_stdcallcc void @probe() { ret void }\n"
	if msg, ok := runClangIRToASM(t, clangPath, "i386-pc-windows-msvc", probeIR); !ok {
		t.Skipf("host clang lacks i386-pc-windows-msvc target support: %s", strings.TrimSpace(msg))
	}

	cgu32 := buildStdcallCrossTargetCGU(4)
	win32 := &target.Spec{GOOS: "windows", GOARCH: "386", Triple: "i386-pc-windows-msvc"}
	ir32, err := llvm.EmitIR(cgu32, backend.Options{Target: win32})
	if err != nil {
		t.Fatalf("EmitIR(windows/386): %v", err)
	}
	asm32, ok := runClangIRToASM(t, clangPath, "i386-pc-windows-msvc", ir32)
	if !ok {
		t.Skipf("host clang lacks i386-pc-windows-msvc target support: %s", strings.TrimSpace(asm32))
	}

	// Verify MSVC @N decoration and callee-cleanup `retl $N` (or `ret N`) per function.
	wantCleanups := []struct {
		label string
		retRe string
	}{
		{label: "_StdZero@0", retRe: `(?m)^\s*retl?\s*$`},
		{label: "_StdAdd@8", retRe: `(?m)^\s*retl?\s+\$?8\b`},
		{label: "_StdMixed@20", retRe: `(?m)^\s*retl?\s+\$?20\b`},
		{label: "_StdSmallStruct@12", retRe: `(?m)^\s*retl?\s+\$?12\b`},
		{label: "_StdSRetStruct@28", retRe: `(?m)^\s*retl?\s+\$?32\b`},
		{label: "_WinGoCallback@16", retRe: `(?m)^\s*retl?\s+\$?16\b`},
	}
	for _, wc := range wantCleanups {
		body := extractASMFunction(asm32, wc.label)
		if body == "" {
			t.Fatalf("i386-pc-windows-msvc ASM missing decorated label %q:\n%s", wc.label+":", asm32)
		}
		if !regexp.MustCompile(wc.retRe).MatchString(body) {
			t.Fatalf("function %s missing callee-cleanup return matching %q:\n%s", wc.label, wc.retRe, body)
		}
	}

	// Verify direct calls to decorated symbols and indirect call inside pkg.GoCaller.
	callerBody := extractASMFunction(asm32, `"_pkg.GoCaller"`)
	if callerBody == "" {
		callerBody = extractASMFunction(asm32, `_pkg.GoCaller`)
	}
	if callerBody == "" {
		t.Fatalf("i386-pc-windows-msvc ASM missing pkg.GoCaller:\n%s", asm32)
	}
	if !strings.Contains(callerBody, "_WinExtApi@12") {
		t.Fatalf("pkg.GoCaller Win32 ASM missing direct stdcall symbol _WinExtApi@12:\n%s", callerBody)
	}
	if !regexp.MustCompile(`(?m)^\s*calll?\b`).MatchString(callerBody) {
		t.Fatalf("pkg.GoCaller Win32 ASM missing call instruction:\n%s", callerBody)
	}

	// Verify Win64 assembly uses plain undecorated symbols and plain ret/retq (no callee pop).
	cgu64 := buildStdcallCrossTargetCGU(8)
	win64 := &target.Spec{GOOS: "windows", GOARCH: "amd64", Triple: "x86_64-pc-windows-msvc"}
	ir64, err := llvm.EmitIR(cgu64, backend.Options{Target: win64})
	if err != nil {
		t.Fatalf("EmitIR(windows/amd64): %v", err)
	}
	asm64, ok64 := runClangIRToASM(t, clangPath, "x86_64-pc-windows-msvc", ir64)
	if !ok64 {
		t.Skipf("host clang lacks x86_64-pc-windows-msvc target support: %s", strings.TrimSpace(asm64))
	}
	win64RetRe := regexp.MustCompile(`(?m)^\s*retq?\s*$`)
	win32PopRe := regexp.MustCompile(`(?m)^\s*retl?\s+\$?[0-9]+`)
	for _, sym := range []string{"StdZero", "StdAdd", "StdMixed", "StdSmallStruct", "StdSRetStruct", "WinGoCallback"} {
		body := extractASMFunction(asm64, sym)
		if body == "" {
			t.Fatalf("x86_64-pc-windows-msvc ASM missing undecorated label %q:\n%s", sym+":", asm64)
		}
		if strings.Contains(asm64, sym+"@") {
			t.Fatalf("x86_64-pc-windows-msvc ASM must not emit @N stdcall decoration for %s:\n%s", sym, asm64)
		}
		if !win64RetRe.MatchString(body) || win32PopRe.MatchString(body) {
			t.Fatalf("Win64 function %s expected plain retq without callee stack pop:\n%s", sym, body)
		}
	}
}
