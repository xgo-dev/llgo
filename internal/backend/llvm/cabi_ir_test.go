package llvm_test

import (
	"bytes"
	"os/exec"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/backend/llvm/cabi"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

// TestAutoDeclaredVariadicCCallPreservesFixedPrefix verifies the P1 counterexample:
// an OpCall with CallSig{CallConv: CCC, Variadic: true, Params: [i32]} passing
// 2 i32 args without an explicit lir.Func declaration MUST emit:
//   - declare void @take(i32, ...)
//   - call void (i32, ...) @take(i32 ..., i32 ...)
//
// rather than inferring a non-variadic declare void @take(i32, i32).
func TestAutoDeclaredVariadicCCallPreservesFixedPrefix(t *testing.T) {
	cgu := lir.NewCGU("demo.autovar", 8)
	voidT := cgu.AddType(lir.PhysVoid, 0, 1)
	i32T := cgu.AddType(lir.PhysI32, 4, 4)
	f32T := cgu.AddType(lir.PhysF32, 4, 4)
	ptrT := cgu.AddType(lir.PhysPtr, 8, 8)

	fn := cgu.AddFunc(lir.FuncSpec{
		Sym: "demo.Caller",
		Sig: lir.FuncSig{
			Params: []lir.ParamSpec{{TypeID: i32T}, {TypeID: i32T}, {TypeID: f32T}, {TypeID: ptrT}},
		},
	})
	b0 := fn.AddBlock()
	a := fn.AddValue(b0, lir.OpParam, i32T, 0, "")
	b := fn.AddValue(b0, lir.OpParam, i32T, 1, "")
	f := fn.AddValue(b0, lir.OpParam, f32T, 2, "")
	fp := fn.AddValue(b0, lir.OpParam, ptrT, 3, "")

	// Exact minimal counterexample: CCC, Variadic: true, 1 fixed i32 param, 2 i32 actual args.
	c1 := fn.AddValue(b0, lir.OpCall, voidT, int64(lir.CCC), "take", a, b)
	fn.SetCallSig(c1, lir.FuncSig{
		CallConv: lir.CCC,
		Variadic: true,
		Params:   []lir.ParamSpec{{TypeID: i32T}},
	})

	// Second call to the same auto-declared variadic symbol with 3 args (including unpromoted f32 fallback).
	c2 := fn.AddValue(b0, lir.OpCall, voidT, int64(lir.CCC), "take", a, b, f)
	fn.SetCallSig(c2, lir.FuncSig{
		CallConv: lir.CCC,
		Variadic: true,
		Params:   []lir.ParamSpec{{TypeID: i32T}},
	})

	// Indirect variadic C call with fixed i32 prefix and variadic f32 arg.
	c3 := fn.AddValue(b0, lir.OpCallIndirect, i32T, int64(lir.CCC), "", fp, a, f)
	fn.SetCallSig(c3, lir.FuncSig{
		CallConv: lir.CCC,
		Variadic: true,
		Params:   []lir.ParamSpec{{TypeID: i32T}},
		Results:  []lir.TypeID{i32T},
	})

	// Non-CABI (CCGo) auto-declared variadic call must also preserve fixed prefix.
	c4 := fn.AddValue(b0, lir.OpCall, voidT, int64(lir.CCGo), "take_go", a, b)
	fn.SetCallSig(c4, lir.FuncSig{
		CallConv: lir.CCGo,
		Variadic: true,
		Params:   []lir.ParamSpec{{TypeID: i32T}},
	})
	_ = c3
	_ = c4
	fn.SetBlock(b0, lir.BlockRet, nil, nil)

	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}

	linuxAMD64 := &target.Spec{GOOS: "linux", GOARCH: "amd64", Triple: "x86_64-unknown-linux-gnu"}
	ir, err := llvm.EmitIR(cgu, backend.Options{Target: linuxAMD64})
	if err != nil {
		t.Fatalf("EmitIR: %v", err)
	}

	for _, want := range []string{
		`declare void @take(i32, ...)`,
		`call void (i32, ...) @take(i32 %p0, i32 %p1)`,
		`fpext float %p2 to double`,
		`call i32 (i32, ...) %p3(i32 %p0, double `,
		`declare void @take_go(i32, ...)`,
		`call void (i32, ...) @take_go(i32 %p0, i32 %p1)`,
	} {
		if !strings.Contains(ir, want) {
			t.Fatalf("emitted IR missing %q:\n%s", want, ir)
		}
	}
	if strings.Contains(ir, `declare void @take(i32, i32)`) {
		t.Fatalf("auto-declared variadic C call must not lose its variadic prefix:\n%s", ir)
	}

	be, err := llvm.New(llvm.Config{})
	if err != nil {
		t.Fatalf("llvm.New: %v", err)
	}
	defer be.Close()
	if be.ClangPath() != "" {
		if _, err := be.CompileIR(ir, backend.Options{
			Target:     linuxAMD64,
			OptLevel:   backend.OptO0,
			EmitObject: true,
		}); err != nil {
			t.Fatalf("clang rejected auto-variadic IR:\n%v\nIR:\n%s", err, ir)
		}
	}
}

// TestEmitCABIInvokeSplitBlocksAndPhiRewrite verifies BlockInvoke calling C ABI
// functions returning RetCoerce (Vec3) and HiddenSRet (S24) emits synthetic
// normal-continuation split blocks and rewrites Phi predecessor labels ONLY on
// the normal edge (never on the unwind edge).
func TestEmitCABIInvokeSplitBlocksAndPhiRewrite(t *testing.T) {
	cgu := lir.NewCGU("demo.cabi_invoke", 8)
	i32T := cgu.AddType(lir.PhysI32, 4, 4)
	i64T := cgu.AddType(lir.PhysI64, 8, 8)
	f32T := cgu.AddType(lir.PhysF32, 4, 4)
	ptrT := cgu.AddType(lir.PhysPtr, 8, 8)
	voidT := cgu.AddType(lir.PhysVoid, 0, 1)
	vec3T := cgu.AddStructType(12, 4, false, f32T, f32T, f32T)
	s24T := cgu.AddStructType(24, 8, false, i64T, i64T, i64T)

	cgu.AddFunc(lir.FuncSpec{
		Sym: "c_ret_vec3",
		Sig: lir.FuncSig{
			CallConv: lir.CCC,
			Params:   []lir.ParamSpec{{TypeID: vec3T}},
			Results:  []lir.TypeID{vec3T},
		},
	})
	cgu.AddFunc(lir.FuncSpec{
		Sym: "c_ret_s24",
		Sig: lir.FuncSig{
			CallConv: lir.CCC,
			Params:   []lir.ParamSpec{{TypeID: s24T}},
			Results:  []lir.TypeID{s24T},
		},
	})

	fn := cgu.AddFunc(lir.FuncSpec{
		Sym: "demo.InvokeCABI",
		Sig: lir.FuncSig{
			Params:  []lir.ParamSpec{{TypeID: vec3T}, {TypeID: s24T}},
			Results: []lir.TypeID{i32T},
		},
	})
	b0 := fn.AddBlock()
	bMid := fn.AddBlock()
	bDone := fn.AddBlock()
	bUnw := fn.AddBlock()

	vArg := fn.AddValue(b0, lir.OpParam, vec3T, 0, "")
	sArg := fn.AddValue(b0, lir.OpParam, s24T, 1, "")
	c1 := fn.AddValue(b0, lir.OpCall, vec3T, int64(lir.CCC), "c_ret_vec3", vArg)
	fn.SetBlock(b0, lir.BlockInvoke, []ssa.ValueID{c1}, []ssa.BlockID{bMid, bUnw})

	// bMid uses Phi from b0 (normal edge -> must reference entry.cabi.<c1>!),
	// then invokes c_ret_s24 (HiddenSRet).
	phiV := fn.AddValue(bMid, lir.OpPhi, vec3T, 0, "", c1)
	_ = phiV
	c2 := fn.AddValue(bMid, lir.OpCall, s24T, int64(lir.CCC), "c_ret_s24", sArg)
	fn.SetBlock(bMid, lir.BlockInvoke, []ssa.ValueID{c2}, []ssa.BlockID{bDone, bUnw})

	// bDone uses Phi from bMid (normal edge -> must reference b1.cabi.<c2>!).
	phiS := fn.AddValue(bDone, lir.OpPhi, s24T, 0, "", c2)
	_ = phiS
	okRet := fn.AddValue(bDone, lir.OpConstInt, i32T, 1, "")
	fn.SetBlock(bDone, lir.BlockRet, []ssa.ValueID{okRet}, nil)

	// bUnw has TWO invoke predecessors (b0 and bMid): its Phi MUST keep raw
	// %entry and %b1 labels (NEVER the normal-continuation split labels!).
	cZero := fn.AddValue(b0, lir.OpConstInt, i32T, 10, "")
	cOne := fn.AddValue(bMid, lir.OpConstInt, i32T, 20, "")
	unwPhi := fn.AddValue(bUnw, lir.OpPhi, i32T, 0, "", cZero, cOne)
	lp := fn.AddValue(bUnw, lir.OpLandingPad, ptrT, 0, "__gxx_personality_v0")
	_ = lp
	_ = voidT
	fn.SetBlock(bUnw, lir.BlockRet, []ssa.ValueID{unwPhi}, nil)

	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}

	linuxAMD64 := &target.Spec{GOOS: "linux", GOARCH: "amd64", Triple: "x86_64-unknown-linux-gnu"}
	ir, err := llvm.EmitIR(cgu, backend.Options{Target: linuxAMD64})
	if err != nil {
		t.Fatalf("EmitIR: %v", err)
	}

	for _, want := range []string{
		`invoke { <2 x float>, float } @c_ret_vec3(`,
		`to label %entry.cabi.`,
		`invoke void @c_ret_s24(ptr sret([24 x i8]) align 8`,
		`to label %b1.cabi.`,
		`[ 10, %entry ], [ 20, %b1 ]`,
	} {
		if !strings.Contains(ir, want) {
			t.Fatalf("emitted invoke IR missing %q:\n%s", want, ir)
		}
	}

	be, err := llvm.New(llvm.Config{})
	if err != nil {
		t.Fatalf("llvm.New: %v", err)
	}
	defer be.Close()
	if be.ClangPath() != "" {
		if _, err := be.CompileIR(ir, backend.Options{
			Target:     linuxAMD64,
			OptLevel:   backend.OptO0,
			EmitObject: true,
		}); err != nil {
			t.Fatalf("clang rejected invoke split-block IR:\n%v\nIR:\n%s", err, ir)
		}
	}
}

// TestEmitCABIPaddedSignedLargeAndWin32StdcallASM tests full Stage 7 LLVM IR
// emission for padded structs vs real [4]byte fields, signed/unsigned narrow
// scalars, >64B structs, and Windows i686 __stdcall symbol decoration & retl $N
// stack cleanup verified with live clang assembly.
func TestEmitCABIPaddedSignedLargeAndWin32StdcallASM(t *testing.T) {
	// 1. SysV AMD64: PadFD vs RealPadFD + signext/zeroext + S72 (>64B).
	cgu64 := lir.NewCGU("demo.cabi64", 8)
	i8T := cgu64.AddType(lir.PhysI8, 1, 1)
	i64T := cgu64.AddType(lir.PhysI64, 8, 8)
	f32T := cgu64.AddType(lir.PhysF32, 4, 4)
	f64T := cgu64.AddType(lir.PhysF64, 8, 8)
	ptrT := cgu64.AddType(lir.PhysPtr, 8, 8)
	arr4T := cgu64.AddArrayType(i8T, 4)
	arr9T := cgu64.AddArrayType(i64T, 9)
	padFDT := cgu64.AddStructTypeWithPadding(16, 8, true, []lir.TypeID{f32T, arr4T, f64T}, []bool{false, true, false})
	realPadFDT := cgu64.AddStructType(16, 8, true, f32T, arr4T, f64T)
	s72T := cgu64.AddStructType(72, 8, false, arr9T)

	fnPad := cgu64.AddFunc(lir.FuncSpec{
		Sym: "c_echo_pad",
		Sig: lir.FuncSig{CallConv: lir.CCC, Params: []lir.ParamSpec{{TypeID: padFDT}}, Results: []lir.TypeID{padFDT}},
	})
	pb := fnPad.AddBlock()
	pp := fnPad.AddValue(pb, lir.OpParam, padFDT, 0, "")
	fnPad.SetBlock(pb, lir.BlockRet, []ssa.ValueID{pp}, nil)

	fnReal := cgu64.AddFunc(lir.FuncSpec{
		Sym: "c_echo_real",
		Sig: lir.FuncSig{CallConv: lir.CCC, Params: []lir.ParamSpec{{TypeID: realPadFDT}}, Results: []lir.TypeID{realPadFDT}},
	})
	rb := fnReal.AddBlock()
	rp := fnReal.AddValue(rb, lir.OpParam, realPadFDT, 0, "")
	fnReal.SetBlock(rb, lir.BlockRet, []ssa.ValueID{rp}, nil)

	fnExt := cgu64.AddFunc(lir.FuncSpec{
		Sym: "c_echo_schar",
		Sig: lir.FuncSig{
			CallConv:    lir.CCC,
			Params:      []lir.ParamSpec{{TypeID: i8T, Sign: lir.SignSigned}, {TypeID: i8T, Sign: lir.SignUnsigned}},
			Results:     []lir.TypeID{i8T},
			ResultSpecs: []lir.ResultSpec{{TypeID: i8T, Sign: lir.SignSigned}},
		},
	})
	eb := fnExt.AddBlock()
	ep0 := fnExt.AddValue(eb, lir.OpParam, i8T, 0, "")
	_ = fnExt.AddValue(eb, lir.OpParam, i8T, 1, "")
	fnExt.SetBlock(eb, lir.BlockRet, []ssa.ValueID{ep0}, nil)

	fnS72 := cgu64.AddFunc(lir.FuncSpec{
		Sym: "c_echo_s72",
		Sig: lir.FuncSig{
			CallConv: lir.CCC,
			Params: []lir.ParamSpec{
				{TypeID: ptrT, LogicalType: s72T, Attr: lir.ParamSRet, ByValSize: 72},
				{TypeID: ptrT, LogicalType: s72T, Attr: lir.ParamByVal, ByValSize: 72},
			},
		},
	})
	s72b := fnS72.AddBlock()
	_ = fnS72.AddValue(s72b, lir.OpParam, ptrT, 0, "")
	_ = fnS72.AddValue(s72b, lir.OpParam, ptrT, 1, "")
	fnS72.SetBlock(s72b, lir.BlockRet, nil, nil)

	linuxAMD64 := &target.Spec{GOOS: "linux", GOARCH: "amd64", Triple: "x86_64-unknown-linux-gnu"}
	ir64, err := llvm.EmitIR(cgu64, backend.Options{Target: linuxAMD64})
	if err != nil {
		t.Fatalf("EmitIR(linux/amd64): %v", err)
	}
	for _, want := range []string{
		`define { float, double } @c_echo_pad(float %p0, double %p1)`,
		`define { i64, double } @c_echo_real(i64 %p0, double %p1)`,
		`define signext i8 @c_echo_schar(i8 signext %p0, i8 zeroext %p1)`,
		`define void @c_echo_s72(ptr sret([72 x i8]) align 8 %p0, ptr byval([72 x i8]) align 8 %p1)`,
	} {
		if !strings.Contains(ir64, want) {
			t.Fatalf("linux/amd64 IR missing %q:\n%s", want, ir64)
		}
	}

	// 2. Windows i686 __stdcall: verify LLVM IR + live Clang Win32 assembly!
	cgu32 := lir.NewCGU("demo.win32std", 4)
	i8_32 := cgu32.AddType(lir.PhysI8, 1, 1)
	i32_32 := cgu32.AddType(lir.PhysI32, 4, 4)
	i64_32 := cgu32.AddType(lir.PhysI64, 8, 8)
	f32_32 := cgu32.AddType(lir.PhysF32, 4, 4)
	f64_32 := cgu32.AddType(lir.PhysF64, 8, 8)
	arr4_32 := cgu32.AddArrayType(i8_32, 4)
	s8_32 := cgu32.AddStructType(8, 4, false, i32_32, i32_32)
	pad_32 := cgu32.AddStructTypeWithPadding(16, 8, true, []lir.TypeID{f32_32, arr4_32, f64_32}, []bool{false, true, false})
	s24_32 := cgu32.AddStructType(24, 8, false, i64_32, i64_32, i64_32)

	fAdd := cgu32.AddFunc(lir.FuncSpec{
		Sym: "WinAddStd",
		Sig: lir.FuncSig{CallConv: lir.CCStdcall, Params: []lir.ParamSpec{{TypeID: i32_32}, {TypeID: i32_32}}, Results: []lir.TypeID{i32_32}},
	})
	ab := fAdd.AddBlock()
	aa := fAdd.AddValue(ab, lir.OpParam, i32_32, 0, "")
	abv := fAdd.AddValue(ab, lir.OpParam, i32_32, 1, "")
	asum := fAdd.AddValue(ab, lir.OpIAdd, i32_32, 0, "", aa, abv)
	fAdd.SetBlock(ab, lir.BlockRet, []ssa.ValueID{asum}, nil)

	fS8 := cgu32.AddFunc(lir.FuncSpec{
		Sym: "WinEchoS8",
		Sig: lir.FuncSig{CallConv: lir.CCStdcall, Params: []lir.ParamSpec{{TypeID: i32_32}, {TypeID: s8_32}}, Results: []lir.TypeID{s8_32}},
	})
	s8b := fS8.AddBlock()
	_ = fS8.AddValue(s8b, lir.OpParam, i32_32, 0, "")
	s8p := fS8.AddValue(s8b, lir.OpParam, s8_32, 1, "")
	fS8.SetBlock(s8b, lir.BlockRet, []ssa.ValueID{s8p}, nil)

	fPad := cgu32.AddFunc(lir.FuncSpec{
		Sym: "WinPadStd",
		Sig: lir.FuncSig{CallConv: lir.CCStdcall, Params: []lir.ParamSpec{{TypeID: i32_32}, {TypeID: pad_32}}, Results: []lir.TypeID{i32_32}},
	})
	padb := fPad.AddBlock()
	padk := fPad.AddValue(padb, lir.OpParam, i32_32, 0, "")
	_ = fPad.AddValue(padb, lir.OpParam, pad_32, 1, "")
	fPad.SetBlock(padb, lir.BlockRet, []ssa.ValueID{padk}, nil)

	fS24 := cgu32.AddFunc(lir.FuncSpec{
		Sym: "WinEchoS24",
		Sig: lir.FuncSig{CallConv: lir.CCStdcall, Params: []lir.ParamSpec{{TypeID: s24_32}}, Results: []lir.TypeID{s24_32}},
	})
	s24b := fS24.AddBlock()
	s24p := fS24.AddValue(s24b, lir.OpParam, s24_32, 0, "")
	fS24.SetBlock(s24b, lir.BlockRet, []ssa.ValueID{s24p}, nil)

	win32 := &target.Spec{GOOS: "windows", GOARCH: "386", Triple: "i686-pc-windows-msvc"}
	ir32, err := llvm.EmitIR(cgu32, backend.Options{Target: win32})
	if err != nil {
		t.Fatalf("EmitIR(windows/386): %v", err)
	}
	for _, want := range []string{
		`define x86_stdcallcc i32 @WinAddStd(i32 %p0, i32 %p1)`,
		`define x86_stdcallcc i64 @WinEchoS8(i32 %p0, ptr byval([8 x i8]) align 4 %p1)`,
		`define x86_stdcallcc i32 @WinPadStd(i32 %p0, ptr byval([16 x i8]) align 4 %p1)`,
		`define x86_stdcallcc void @WinEchoS24(ptr sret([24 x i8]) align 8 %p0, ptr byval([24 x i8]) align 4 %p1)`,
	} {
		if !strings.Contains(ir32, want) {
			t.Fatalf("windows/386 IR missing %q:\n%s", want, ir32)
		}
	}

	if clangPath, err := exec.LookPath("clang"); err == nil {
		cmd := exec.Command(clangPath, "--target=i686-pc-windows-msvc", "-O2", "-x", "ir", "-", "-S", "-o", "-")
		cmd.Stdin = strings.NewReader(ir32)
		var out, stderr bytes.Buffer
		cmd.Stdout = &out
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			t.Fatalf("clang i686-pc-windows-msvc -S failed: %v\n%s\nIR:\n%s", err, stderr.String(), ir32)
		}
		asm := out.String()
		for _, want := range []string{
			`_WinAddStd@8:`,
			`retl	$8`,
			`_WinEchoS8@12:`,
			`retl	$12`,
			`_WinPadStd@20:`,
			`retl	$20`,
			`_WinEchoS24@24:`,
			`retl	$28`,
		} {
			if !strings.Contains(asm, want) {
				t.Fatalf("Win32 stdcall ASM missing %q:\n%s", want, asm)
			}
		}
	}
}

// TestEmitCABIEdgeCasesIndirectMemcpyMultiRetAndEmptyStruct covers:
//   - PassIndirect with IsLIRPtr==true (S72 on arm64-darwin -> llvm.memcpy)
//   - PassIndirect with IsLIRPtr==false (S24 on arm64-darwin -> stack store)
//   - PassIgnore (zero-sized struct param) and RetVoid (zero-sized struct return)
//   - Multi-return RetCoerce (2 x i64) and HiddenSRet (3 x i64) on CCC
//   - Undeclared variadic fallback when two call sites pass different arg counts
//   - Variadic i1 -> zext i32 promotion fallback
func TestEmitCABIEdgeCasesIndirectMemcpyMultiRetAndEmptyStruct(t *testing.T) {
	cgu := lir.NewCGU("demo.cabiedge", 8)
	voidT := cgu.AddType(lir.PhysVoid, 0, 1)
	i1T := cgu.AddType(lir.PhysI1, 1, 1)
	i32T := cgu.AddType(lir.PhysI32, 4, 4)
	i64T := cgu.AddType(lir.PhysI64, 8, 8)
	ptrT := cgu.AddType(lir.PhysPtr, 8, 8)
	arr9T := cgu.AddArrayType(i64T, 9)
	emptyT := cgu.AddStructType(0, 1, false)
	s24T := cgu.AddStructType(24, 8, false, i64T, i64T, i64T)
	s72T := cgu.AddStructType(72, 8, false, arr9T)
	pairT := cgu.AddStructType(16, 8, false, i64T, i64T)

	// Multi-return RetCoerce definition (2 x i64 -> [2 x i64] on arm64-darwin).
	fPair := cgu.AddFunc(lir.FuncSpec{
		Sym: "c_ret_pair",
		Sig: lir.FuncSig{
			CallConv: lir.CCC,
			Params:   []lir.ParamSpec{{TypeID: emptyT}, {TypeID: i64T}},
			Results:  []lir.TypeID{i64T, i64T},
		},
	})
	pb := fPair.AddBlock()
	_ = fPair.AddValue(pb, lir.OpParam, emptyT, 0, "")
	px := fPair.AddValue(pb, lir.OpParam, i64T, 1, "")
	fPair.SetBlock(pb, lir.BlockRet, []ssa.ValueID{px, px}, nil)

	// Multi-return HiddenSRet definition (3 x i64 -> sret([24 x i8])).
	fTrip := cgu.AddFunc(lir.FuncSpec{
		Sym: "c_ret_triple",
		Sig: lir.FuncSig{
			CallConv: lir.CCC,
			Params:   []lir.ParamSpec{{TypeID: i64T}},
			Results:  []lir.TypeID{i64T, i64T, i64T},
		},
	})
	tb := fTrip.AddBlock()
	tx := fTrip.AddValue(tb, lir.OpParam, i64T, 0, "")
	fTrip.SetBlock(tb, lir.BlockRet, []ssa.ValueID{tx, tx, tx}, nil)

	// Zero-sized struct return.
	fEmpty := cgu.AddFunc(lir.FuncSpec{
		Sym: "c_ret_empty",
		Sig: lir.FuncSig{CallConv: lir.CCC, Params: []lir.ParamSpec{{TypeID: emptyT}}, Results: []lir.TypeID{emptyT}},
	})
	eb := fEmpty.AddBlock()
	ep := fEmpty.AddValue(eb, lir.OpParam, emptyT, 0, "")
	fEmpty.SetBlock(eb, lir.BlockRet, []ssa.ValueID{ep}, nil)

	// External declarations for S24 and S72 PassIndirect.
	cgu.AddFunc(lir.FuncSpec{
		Sym: "c_take_s24_s72",
		Sig: lir.FuncSig{
			CallConv: lir.CCC,
			Params: []lir.ParamSpec{
				{TypeID: s24T},
				{TypeID: ptrT, LogicalType: s72T, Attr: lir.ParamByVal, ByValSize: 72},
			},
			Results: []lir.TypeID{i32T},
		},
	})

	// Caller exercising all edge cases.
	fCaller := cgu.AddFunc(lir.FuncSpec{
		Sym: "demo.EdgeCaller",
		Sig: lir.FuncSig{
			Params: []lir.ParamSpec{{TypeID: s24T}, {TypeID: ptrT}, {TypeID: i64T}, {TypeID: i1T}},
		},
	})
	cb := fCaller.AddBlock()
	ps24 := fCaller.AddValue(cb, lir.OpParam, s24T, 0, "")
	ps72 := fCaller.AddValue(cb, lir.OpParam, ptrT, 1, "")
	pk := fCaller.AddValue(cb, lir.OpParam, i64T, 2, "")
	pbool := fCaller.AddValue(cb, lir.OpParam, i1T, 3, "")
	zEmpty := fCaller.AddValue(cb, lir.OpConstZero, emptyT, 0, "")
	_ = fCaller.AddValue(cb, lir.OpCall, pairT, int64(lir.CCC), "c_ret_pair", zEmpty, pk)
	_ = fCaller.AddValue(cb, lir.OpCall, s24T, int64(lir.CCC), "c_ret_triple", pk)
	_ = fCaller.AddValue(cb, lir.OpCall, emptyT, int64(lir.CCC), "c_ret_empty", zEmpty)
	_ = fCaller.AddValue(cb, lir.OpCall, i32T, int64(lir.CCC), "c_take_s24_s72", ps24, ps72)
	// Variadic auto-call with i1 arg -> zext i1 to i32.
	vcall := fCaller.AddValue(cb, lir.OpCall, voidT, int64(lir.CCC), "c_va_bool", pk, pbool)
	fCaller.SetCallSig(vcall, lir.FuncSig{CallConv: lir.CCC, Variadic: true, Params: []lir.ParamSpec{{TypeID: i64T}}})
	// Two untyped auto-calls to same symbol with different arities -> fallback to (...).
	_ = fCaller.AddValue(cb, lir.OpCall, voidT, int64(lir.CCC), "c_untyped_va", pk)
	_ = fCaller.AddValue(cb, lir.OpCall, voidT, int64(lir.CCC), "c_untyped_va", pk, pk)
	fCaller.SetBlock(cb, lir.BlockRet, nil, nil)

	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}

	arm64Darwin := &target.Spec{GOOS: "darwin", GOARCH: "arm64", Triple: "arm64-apple-macosx14.0.0"}
	ir, err := llvm.EmitIR(cgu, backend.Options{Target: arm64Darwin})
	if err != nil {
		t.Fatalf("EmitIR(arm64-darwin): %v", err)
	}
	for _, want := range []string{
		`define [2 x i64] @c_ret_pair(i64 %p0)`,
		`define void @c_ret_triple(ptr sret([24 x i8]) align 8 %p0, i64 %p1)`,
		`define void @c_ret_empty()`,
		`call void @"llvm.memcpy.p0.p0.i64"(`,
		`zext i1 %p3 to i32`,
		`declare void @c_untyped_va(...)`,
	} {
		if !strings.Contains(ir, want) {
			t.Fatalf("arm64-darwin edge IR missing %q:\n%s", want, ir)
		}
	}

	be, err := llvm.New(llvm.Config{})
	if err != nil {
		t.Fatalf("llvm.New: %v", err)
	}
	defer be.Close()
	if be.ClangPath() != "" {
		if _, err := be.CompileIR(ir, backend.Options{
			Target:     arm64Darwin,
			OptLevel:   backend.OptO0,
			EmitObject: true,
		}); err != nil {
			t.Fatalf("clang rejected arm64-darwin edge IR:\n%v\nIR:\n%s", err, ir)
		}
	}
}

type customWinVectorClassifier struct{}

func (customWinVectorClassifier) Name() string { return "custom-win-vectorcall" }

func (customWinVectorClassifier) Matches(t cabi.Target, cc lir.CallConv) bool {
	return t.Family == cabi.FamilyWin64 && cc == lir.CCC
}

func (customWinVectorClassifier) ScalarExt(_ cabi.Target, kind lir.PhysKind, _ lir.IntSign) cabi.ExtAttr {
	if kind == lir.PhysI1 {
		return cabi.ExtZeroExt
	}
	return cabi.ExtNone
}

func (customWinVectorClassifier) ClassifyReturn(_ cabi.Target, ty cabi.Type) cabi.RetPlan {
	if elem, cnt, ok := cabi.ClassifyHFA(ty, 4); ok {
		return cabi.RetPlan{
			Kind:          cabi.RetCoerce,
			CoerceTypes:   []cabi.CoerceType{cabi.CoerceArrayOf(elem, int64(cnt))},
			CoerceOffsets: []int64{0},
			Size:          ty.Size,
			Align:         max(ty.Align, 1),
		}
	}
	return cabi.RetPlan{Kind: cabi.RetSRet, Size: ty.Size, Align: max(ty.Align, 1)}
}

func (customWinVectorClassifier) NewState(_ cabi.Target, _ bool) cabi.CallState { return nil }

func (customWinVectorClassifier) ClassifyParam(_ cabi.Target, ty cabi.Type, _ cabi.CallState) cabi.ParamPlan {
	if elem, cnt, ok := cabi.ClassifyHFA(ty, 4); ok {
		return cabi.ParamPlan{
			Kind:          cabi.PassCoerce,
			CoerceTypes:   []cabi.CoerceType{cabi.CoerceArrayOf(elem, int64(cnt))},
			CoerceOffsets: []int64{0},
			Size:          ty.Size,
			Align:         max(ty.Align, 1),
		}
	}
	return cabi.ParamPlan{Kind: cabi.PassIndirect, Size: ty.Size, Align: max(ty.Align, 1)}
}

func TestEmitIRWithCustomCABIRegistryAndStdcallSpecRules(t *testing.T) {
	cgu := lir.NewCGU("demo.customreg", 8)
	f32T := cgu.AddType(lir.PhysF32, 4, 4)
	i32T := cgu.AddType(lir.PhysI32, 4, 4)
	vec3T := cgu.AddStructType(12, 4, false, f32T, f32T, f32T)

	fn := cgu.AddFunc(lir.FuncSpec{
		Sym: "demo.EchoVec3",
		Sig: lir.FuncSig{
			CallConv: lir.CCC,
			Params:   []lir.ParamSpec{{TypeID: vec3T}},
			Results:  []lir.TypeID{vec3T},
		},
	})
	b0 := fn.AddBlock()
	p0 := fn.AddValue(b0, lir.OpParam, vec3T, 0, "")
	res := fn.AddValue(b0, lir.OpCall, vec3T, int64(lir.CCC), "ext.vec_helper", p0)
	fn.SetBlock(b0, lir.BlockRet, []ssa.ValueID{res}, nil)

	fnStd := cgu.AddFunc(lir.FuncSpec{
		Sym: "demo.StdWin64",
		Sig: lir.FuncSig{
			CallConv: lir.CCStdcall,
			Params:   []lir.ParamSpec{{TypeID: i32T}},
			Results:  []lir.TypeID{i32T},
		},
	})
	sb0 := fnStd.AddBlock()
	sp0 := fnStd.AddValue(sb0, lir.OpParam, i32T, 0, "")
	stdCall := fnStd.AddValue(sb0, lir.OpCall, i32T, int64(lir.CCStdcall), "ext.std_helper", sp0)
	fnStd.Value(stdCall).AddFlags(llvm.FlagTail)
	fnStd.SetBlock(sb0, lir.BlockRet, []ssa.ValueID{stdCall}, nil)

	win64 := &target.Spec{GOOS: "windows", GOARCH: "amd64", Triple: "x86_64-pc-windows-msvc"}
	defaultIR, err := llvm.EmitIR(cgu, backend.Options{Target: win64})
	if err != nil {
		t.Fatalf("EmitIR(default): %v", err)
	}
	assertContainsAll(t, defaultIR,
		`define void @"demo.EchoVec3"(ptr sret([12 x i8]) align 4 %p0, ptr %p1)`,
		`declare void @"ext.vec_helper"(ptr sret([12 x i8]) align 4, ptr)`,
		`define i32 @"demo.StdWin64"(i32 %p0)`,
		`  %v2 = call i32 @"ext.std_helper"(i32 %p0)`,
	)
	if strings.Contains(defaultIR, "x86_stdcallcc") || strings.Contains(defaultIR, `tail call i32 @"ext.std_helper"`) {
		t.Fatalf("unexpected stdcall emission on Win64:\n%s", defaultIR)
	}

	customReg := cabi.DefaultRegistry().Clone()
	customReg.RegisterLLVMCallConv(cabi.LLVMCallConvRule{
		CallConv:       lir.CCC,
		DefaultKeyword: "x86_vectorcallcc",
	})
	customReg.RegisterClassifier(customWinVectorClassifier{})
	customIR, err := llvm.EmitIRWithCABIRegistry(cgu, backend.Options{Target: win64}, customReg)
	if err != nil {
		t.Fatalf("EmitIRWithCABIRegistry(custom): %v", err)
	}
	assertContainsAll(t, customIR,
		`define x86_vectorcallcc [3 x float] @"demo.EchoVec3"([3 x float] %p0)`,
		`declare x86_vectorcallcc [3 x float] @"ext.vec_helper"([3 x float])`,
		`call x86_vectorcallcc [3 x float] @"ext.vec_helper"([3 x float]`,
	)
}
