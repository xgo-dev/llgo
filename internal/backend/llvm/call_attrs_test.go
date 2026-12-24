package llvm_test

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

func TestEmitExternalCallAttrsStdcallSRetByValAndIndirect(t *testing.T) {
	cgu := lir.NewCGU("demo.callattrs", 4)
	voidT := cgu.AddType(lir.PhysVoid, 0, 1)
	ptrT := cgu.AddType(lir.PhysPtr, 4, 4)
	i32T := cgu.AddType(lir.PhysI32, 4, 4)

	// Defined function with SRet([72 x i8]) at index 0 + ByVal([128 x i8]) at index 1 + CCStdcall.
	definedSig := lir.FuncSig{
		CallConv: lir.CCStdcall,
		Params: []lir.ParamSpec{
			{TypeID: ptrT, Attr: lir.ParamSRet, ByValSize: 72},
			{TypeID: ptrT, Attr: lir.ParamByVal, ByValSize: 128},
			{TypeID: i32T},
		},
	}
	fDef := cgu.AddFunc(lir.FuncSpec{Sym: "demo.DefinedSRet", Sig: definedSig})
	db0 := fDef.AddBlock()
	_ = fDef.AddValue(db0, lir.OpParam, ptrT, 0, "")
	_ = fDef.AddValue(db0, lir.OpParam, ptrT, 1, "")
	_ = fDef.AddValue(db0, lir.OpParam, i32T, 2, "")
	fDef.SetBlock(db0, lir.BlockRet, nil, nil)

	// Caller invoking:
	//  1. External UNDECLARED (callee == nil) OpCall with CCStdcall + sret([72 x i8]) + byval([128 x i8]).
	//  2. External UNDECLARED OpCall with CCStdcall (via AuxInt only).
	//  3. OpCallIndirect with CCStdcall + sret([72 x i8]) + byval([128 x i8]) via SetCallSig.
	fCall := cgu.AddFunc(lir.FuncSpec{
		Sym: "demo.Caller",
		Sig: lir.FuncSig{
			Params: []lir.ParamSpec{{TypeID: ptrT}, {TypeID: i32T}},
		},
	})
	cb0 := fCall.AddBlock()
	fnPtr := fCall.AddValue(cb0, lir.OpParam, ptrT, 0, "")
	x := fCall.AddValue(cb0, lir.OpParam, i32T, 1, "")
	sretBuf := fCall.AddValue(cb0, lir.OpStackAlloc, ptrT, 72, "")
	byvalBuf := fCall.AddValue(cb0, lir.OpStackAlloc, ptrT, 128, "")

	c1 := fCall.AddValue(cb0, lir.OpCall, voidT, int64(lir.CCStdcall), "ext.win_sret_fn", sretBuf, byvalBuf, x)
	fCall.SetCallSig(c1, definedSig)

	c2 := fCall.AddValue(cb0, lir.OpCall, i32T, int64(lir.CCStdcall), "ext.win_stdcall_i32", x)
	_ = c2

	c3 := fCall.AddValue(cb0, lir.OpCallIndirect, voidT, int64(lir.CCStdcall), "", fnPtr, sretBuf, byvalBuf, x)
	fCall.SetCallSig(c3, definedSig)

	fCall.SetBlock(cb0, lir.BlockRet, nil, nil)

	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}

	win32 := &target.Spec{GOOS: "windows", GOARCH: "386", Triple: "i686-pc-windows-msvc"}
	ir, err := llvm.EmitIR(cgu, backend.Options{Target: win32})
	if err != nil {
		t.Fatalf("EmitIR: %v", err)
	}

	for _, want := range []string{
		`define x86_stdcallcc void @"demo.DefinedSRet"(ptr sret([72 x i8]) %p0, ptr byval([128 x i8]) %p1, i32 %p2)`,
		`declare x86_stdcallcc void @"ext.win_sret_fn"(ptr sret([72 x i8]), ptr byval([128 x i8]), i32)`,
		`declare x86_stdcallcc i32 @"ext.win_stdcall_i32"(i32)`,
		`call x86_stdcallcc void @"ext.win_sret_fn"(ptr sret([72 x i8])`,
		`call x86_stdcallcc i32 @"ext.win_stdcall_i32"(i32`,
		`call x86_stdcallcc void (ptr, ptr, i32) %p0(ptr sret([72 x i8])`,
	} {
		if !strings.Contains(ir, want) {
			t.Fatalf("emitted IR missing %q:\n%s", want, ir)
		}
	}
	if strings.Contains(ir, "sret(i8)") || strings.Contains(ir, "byval(i8)") {
		t.Fatalf("must not emit sret(i8)/byval(i8) when ByValSize > 0:\n%s", ir)
	}

	// Verify LLVM 22 accepts the emitted IR verbatim when clang is installed.
	be, err := llvm.New(llvm.Config{})
	if err != nil {
		t.Fatalf("llvm.New: %v", err)
	}
	defer be.Close()
	if be.ClangPath() != "" {
		out, err := be.CompileIR(ir, backend.Options{
			Target:     win32,
			OptLevel:   backend.OptO0,
			EmitObject: true,
		})
		if err != nil {
			t.Fatalf("clang rejected i686-pc-windows-msvc IR:\n%v\nIR:\n%s", err, ir)
		}
		if len(out.Object) == 0 {
			t.Fatal("expected non-empty compiled .o")
		}
	}
}

func TestEmitFCmpUNEAtomicRMWAndCleanupLandingPad(t *testing.T) {
	cgu := lir.NewCGU("demo.batch3ir", 8)
	voidT := cgu.AddType(lir.PhysVoid, 0, 1)
	ptrT := cgu.AddType(lir.PhysPtr, 8, 8)
	i1T := cgu.AddType(lir.PhysI1, 1, 1)
	i64T := cgu.AddType(lir.PhysI64, 8, 8)
	f64T := cgu.AddType(lir.PhysF64, 8, 8)

	f := cgu.AddFunc(lir.FuncSpec{
		Sym: "demo.Batch3Ops",
		Sig: lir.FuncSig{
			Params:  []lir.ParamSpec{{TypeID: ptrT}, {TypeID: f64T}, {TypeID: f64T}},
			Results: []lir.TypeID{i1T},
		},
	})
	b0 := f.AddBlock()
	bCont := f.AddBlock()
	bClean := f.AddBlock()

	p := f.AddValue(b0, lir.OpParam, ptrT, 0, "")
	a := f.AddValue(b0, lir.OpParam, f64T, 1, "")
	b := f.AddValue(b0, lir.OpParam, f64T, 2, "")
	c1 := f.AddValue(b0, lir.OpConstInt, i64T, 1, "")
	_ = f.AddValue(b0, lir.OpAtomicRMW, i64T, lir.PackAtomicRMW(lir.RMWAdd, lir.OrderAcqRel), "", p, c1)
	ne := f.AddValue(b0, lir.OpFCmp, i1T, lir.FCmpUNE, "", a, b)
	call := f.AddValue(b0, lir.OpCall, voidT, 0, "ext.may_panic")
	f.SetBlock(b0, lir.BlockInvoke, []ssa.ValueID{call}, []ssa.BlockID{bCont, bClean})

	f.SetBlock(bCont, lir.BlockRet, []ssa.ValueID{ne}, nil)

	lp := f.AddValue(bClean, lir.OpLandingPad, ptrT, 0, "__llgo_eh_personality")
	f.Value(lp).AddFlags(lir.FlagCleanup)
	pop := f.AddValue(bClean, lir.OpCall, voidT, 0, "runtime.gcPop", p, p)
	f.Value(pop).AddFlags(lir.FlagNoUnwind)
	_ = f.AddValue(bClean, lir.OpResume, voidT, 0, "", lp)
	f.SetBlock(bClean, lir.BlockUnreachable, nil, nil)

	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}

	host := hostTargetSpec()
	ir, err := llvm.EmitIR(cgu, backend.Options{Target: host})
	if err != nil {
		t.Fatalf("EmitIR: %v", err)
	}
	for _, want := range []string{
		"atomicrmw add ptr %p0, i64 1 acq_rel",
		"fcmp une double %p1, %p2",
		"landingpad { ptr, i32 }\n          cleanup",
		"resume { ptr, i32 }",
	} {
		if !strings.Contains(ir, want) {
			t.Fatalf("emitted IR missing %q:\n%s", want, ir)
		}
	}

	be, err := llvm.New(llvm.Config{})
	if err != nil {
		t.Fatalf("llvm.New: %v", err)
	}
	defer be.Close()
	if be.ClangPath() != "" {
		out, err := be.CompileIR(ir, backend.Options{
			Target:     host,
			OptLevel:   backend.OptO0,
			EmitObject: true,
		})
		if err != nil {
			t.Fatalf("clang rejected Batch3Ops IR:\n%v\nIR:\n%s", err, ir)
		}
		if len(out.Object) == 0 {
			t.Fatal("expected non-empty compiled .o")
		}
	}
}
