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

func TestAutoDeclaredCalls32BitRelocsAndMiscOps(t *testing.T) {
	// 1. 32-bit target (linux/386) Rel32 + AbsPtr + Global.Section + Function SectionAttr.
	cgu32 := lir.NewCGU("reloc32.cgu", 4)
	i8 := cgu32.AddType(lir.PhysI8, 1, 1)
	i32 := cgu32.AddType(lir.PhysI32, 4, 4)
	ptrT := cgu32.AddType(lir.PhysPtr, 4, 4)
	arr8 := cgu32.AddArrayType(i8, 8)
	cgu32.Globals = append(cgu32.Globals,
		lir.Global{
			Sym:     "g32.target",
			TypeID:  i32,
			Linkage: lir.LinkInternal,
			Align:   4,
		},
		lir.Global{
			Sym:     "g32.table",
			TypeID:  arr8,
			Linkage: lir.LinkInternal,
			Const:   true,
			Align:   4,
			Section: ".rodata.llgo",
			Data:    make([]byte, 8),
			Relocs: []lir.Reloc{
				{Offset: 0, Sym: "g32.target", Kind: llvm.RelocRel32},
				{Offset: 4, Sym: "g32.target", Addend: 2, Kind: llvm.RelocAbsPtr},
			},
		},
	)
	fn32 := cgu32.AddFunc(lir.FuncSpec{
		Sym:     "g32.fn",
		Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: i32}}, Results: []lir.TypeID{ptrT}},
		Section: lir.SectionAttr{Kind: 3, Name: ".text.custom"},
	})
	b32 := fn32.AddBlock()
	n32 := fn32.AddValue(b32, lir.OpParam, i32, 0, "")
	dynAlloc := fn32.AddValue(b32, lir.OpStackAlloc, ptrT, 0, "", n32)
	fn32.SetValueFlags(dynAlloc, llvm.EncodeAlignFlag(16))
	fn32.SetBlock(b32, lir.BlockRet, []ssa.ValueID{dynAlloc}, nil)

	ir32, err := llvm.EmitIR(cgu32, backend.Options{
		Target: &target.Spec{GOOS: "linux", GOARCH: "386"},
	})
	if err != nil {
		t.Fatalf("EmitIR(32-bit) failed: %v", err)
	}
	assertContainsAll(t, ir32,
		`i32 sub (i32 ptrtoint (ptr @"g32.target" to i32), i32 ptrtoint (ptr @"g32.table" to i32))`,
		`ptr getelementptr (i8, ptr @"g32.target", i32 2)`,
		`section ".rodata.llgo"`,
		`section ".text.custom"`,
		`alloca i8, i32 %p0, align 16`,
	)

	// 2. Undeclared external calls (fixed + variadic mismatch), tail/nounwind call flags,
	//    overflow + trap HW intrinsics, and OpResume from non-landingpad ptr.
	cgu := lir.NewCGU("auto.cgu", 8)
	voidT := cgu.AddType(lir.PhysVoid, 0, 1)
	i1 := cgu.AddType(lir.PhysI1, 1, 1)
	i64 := cgu.AddType(lir.PhysI64, 8, 8)
	ptr64 := cgu.AddType(lir.PhysPtr, 8, 8)
	ovPair := cgu.AddStructType(16, 8, false, i64, i1)

	fn := cgu.AddFunc(lir.FuncSpec{
		Sym: "pkg.AutoAndMisc",
		Sig: lir.FuncSig{
			Params:  []lir.ParamSpec{{TypeID: i64}, {TypeID: ptr64}},
			Results: []lir.TypeID{i64},
		},
	})
	b0 := fn.AddBlock()
	bTrap := fn.AddBlock()
	bOk := fn.AddBlock()

	x := fn.AddValue(b0, lir.OpParam, i64, 0, "")
	p := fn.AddValue(b0, lir.OpParam, ptr64, 1, "")
	ov := fn.AddValue(b0, lir.OpHWIntrinsic, ovPair, int64(llvm.HWSAddOverflow), "", x, x)
	sum := fn.AddValue(b0, lir.OpSelectN, i64, 0, "", ov)
	flag := fn.AddValue(b0, lir.OpSelectN, i1, 1, "", ov)
	fn.SetBlock(b0, lir.BlockIf, []ssa.ValueID{flag}, []ssa.BlockID{bTrap, bOk})

	_ = fn.AddValue(bTrap, lir.OpHWIntrinsic, voidT, int64(llvm.HWTrap), "")
	_ = fn.AddValue(bTrap, lir.OpResume, voidT, 0, "", p)
	fn.SetBlock(bTrap, lir.BlockUnreachable, nil, nil)

	_ = fn.AddValue(bOk, lir.OpCall, voidT, 0, "ext.AutoVar", p)
	_ = fn.AddValue(bOk, lir.OpCall, voidT, 0, "ext.AutoVar", p, sum)
	res := fn.AddValue(bOk, lir.OpCall, i64, 0, "ext.AutoFixed", sum)
	fn.SetValueFlags(res, llvm.FlagTail|llvm.FlagNoUnwind)
	fn.SetBlock(bOk, lir.BlockRet, []ssa.ValueID{res}, nil)

	ir, err := llvm.EmitIR(cgu, backend.Options{
		Target: hostTargetSpec(),
	})
	if err != nil {
		t.Fatalf("EmitIR(auto/misc) failed: %v", err)
	}
	assertContainsAll(t, ir,
		`call { i64, i1 } @"llvm.sadd.with.overflow.i64"(i64 %p0, i64 %p0)`,
		`call void @"llvm.trap"()`,
		`insertvalue { ptr, i32 } poison, ptr %p1, 0`,
		`resume { ptr, i32 }`,
		`call void (ptr) @"ext.AutoVar"(ptr %p1)`,
		`call void (ptr, i64) @"ext.AutoVar"(ptr %p1, i64`,
		`tail call i64 @"ext.AutoFixed"(i64`,
		`nounwind`,
		`declare i64 @"ext.AutoFixed"(i64)`,
		`declare void @"ext.AutoVar"(...)`,
	)

	// Compile with real clang when available to verify LLVM 22 accepts all of it!
	b, err := llvm.New(llvm.Config{})
	if err != nil {
		t.Fatalf("llvm.New: %v", err)
	}
	defer b.Close()
	if b.ClangPath() != "" && (b.ClangMajorVersion() == 0 || b.ClangMajorVersion() >= 16) {
		if _, err := b.CompileCGU(cgu, backend.Options{
			Target:     hostTargetSpec(),
			OptLevel:   backend.OptO1,
			EmitObject: true,
		}); err != nil {
			t.Fatalf("clang rejected auto/misc IR: %v\n--- IR ---\n%s", err, ir)
		}
	}
}

func TestEmitIRAllZeroLargeGlobalSkipsByteExpansion(t *testing.T) {
	cgu := lir.NewCGU("demo.zero", 8)
	i8T := cgu.AddType(lir.PhysI8, 1, 1)
	const bssLen = 2 << 20 // 2 MiB all-zero data
	arrT := cgu.AddArrayType(i8T, bssLen)
	cgu.Globals = append(cgu.Globals, lir.Global{
		Sym:     "demo.zero.bss",
		TypeID:  arrT,
		Linkage: lir.LinkInternal,
		Align:   8,
		Data:    make([]byte, bssLen),
	})
	ir, err := llvm.EmitIR(cgu, backend.Options{
		Target: &target.Spec{GOOS: "linux", GOARCH: "amd64"},
	})
	if err != nil {
		t.Fatalf("EmitIR failed: %v", err)
	}
	if !strings.Contains(ir, `@"demo.zero.bss" = internal global [2097152 x i8] zeroinitializer, align 8`) {
		t.Fatalf("expected compact zeroinitializer emission, got:\n%s", ir)
	}
	if len(ir) > 4096 {
		t.Fatalf("expected tiny IR for zeroinitializer global, got %d bytes", len(ir))
	}
}

func TestEmitWeakODRLinkage(t *testing.T) {
	cgu := lir.NewCGU("weakodr.cgu", 8)
	i64 := cgu.AddType(lir.PhysI64, 8, 8)

	cgu.Globals = append(cgu.Globals,
		lir.Global{
			Sym:     "rtti.type.default",
			TypeID:  i64,
			Linkage: lir.LinkWeakODR,
			Vis:     lir.VisDefault,
			Const:   true,
			Align:   8,
		},
		lir.Global{
			Sym:     "rtti.type.hidden",
			TypeID:  i64,
			Linkage: lir.LinkWeakODR,
			Vis:     lir.VisHidden,
			Const:   true,
			Align:   8,
		},
	)

	fnHidden := cgu.AddFunc(lir.FuncSpec{
		Sym:     "rtti.eq.hidden",
		Linkage: lir.LinkWeakODR,
		Vis:     lir.VisHidden,
		Sig:     lir.FuncSig{Results: []lir.TypeID{i64}},
	})
	bh := fnHidden.AddBlock()
	ch := fnHidden.AddValue(bh, lir.OpConstInt, i64, 1, "")
	fnHidden.SetBlock(bh, lir.BlockRet, []ssa.ValueID{ch}, nil)

	fnDefault := cgu.AddFunc(lir.FuncSpec{
		Sym:     "rtti.hash.default",
		Linkage: lir.LinkWeakODR,
		Vis:     lir.VisDefault,
		Sig:     lir.FuncSig{Results: []lir.TypeID{i64}},
	})
	bd := fnDefault.AddBlock()
	cd := fnDefault.AddValue(bd, lir.OpConstInt, i64, 2, "")
	fnDefault.SetBlock(bd, lir.BlockRet, []ssa.ValueID{cd}, nil)

	cgu.AddFunc(lir.FuncSpec{
		Sym:     "rtti.eq.decl",
		Linkage: lir.LinkExternal,
		Vis:     lir.VisHidden,
		Sig:     lir.FuncSig{Results: []lir.TypeID{i64}},
	})

	linuxSpec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatalf("target.Resolve(linux/amd64): %v", err)
	}
	irLinux, err := llvm.EmitIR(cgu, backend.Options{
		Target: linuxSpec,
	})
	if err != nil {
		t.Fatalf("EmitIR(weak_odr, linux) failed: %v", err)
	}
	assertContainsAll(t, irLinux,
		`@"rtti.type.default" = weak_odr constant i64 zeroinitializer, align 8`,
		`@"rtti.type.hidden" = weak_odr hidden constant i64 zeroinitializer, align 8`,
		`define weak_odr hidden i64 @"rtti.eq.hidden"()`,
		`define weak_odr i64 @"rtti.hash.default"()`,
		`declare hidden i64 @"rtti.eq.decl"()`,
	)
	if strings.Contains(irLinux, "extern_weak") {
		t.Fatalf("unexpected extern_weak in weak_odr IR:\n%s", irLinux)
	}

	winSpec, err := target.Resolve("windows", "amd64", "")
	if err != nil {
		t.Fatalf("target.Resolve(windows/amd64): %v", err)
	}
	irWin, err := llvm.EmitIR(cgu, backend.Options{
		Target: winSpec,
	})
	if err != nil {
		t.Fatalf("EmitIR(weak_odr, windows) failed: %v", err)
	}
	assertContainsAll(t, irWin,
		`$"rtti.type.default" = comdat any`,
		`$"rtti.type.hidden" = comdat any`,
		`$"rtti.eq.hidden" = comdat any`,
		`$"rtti.hash.default" = comdat any`,
		`@"rtti.type.default" = weak_odr constant i64 zeroinitializer, comdat, align 8`,
		`@"rtti.type.hidden" = weak_odr hidden constant i64 zeroinitializer, comdat, align 8`,
		`define weak_odr hidden i64 @"rtti.eq.hidden"() #0 comdat {`,
		`define weak_odr i64 @"rtti.hash.default"() #0 comdat {`,
		`declare hidden i64 @"rtti.eq.decl"()`,
	)
	if strings.Contains(irWin, "extern_weak") {
		t.Fatalf("unexpected extern_weak in windows weak_odr IR:\n%s", irWin)
	}

	b, err := llvm.New(llvm.Config{})
	if err != nil {
		t.Fatalf("llvm.New: %v", err)
	}
	defer b.Close()
	if b.ClangPath() != "" && (b.ClangMajorVersion() == 0 || b.ClangMajorVersion() >= 16) {
		if _, err := b.CompileCGU(cgu, backend.Options{
			Target:     hostTargetSpec(),
			OptLevel:   backend.OptO2,
			EmitObject: true,
		}); err != nil {
			t.Fatalf("clang rejected weak_odr IR: %v\n--- IR ---\n%s", err, irLinux)
		}
	}
}

func TestEndToEndClangCompilesAllFeatureCGUsForWindowsAMD64(t *testing.T) {
	b, err := llvm.New(llvm.Config{})
	if err != nil {
		t.Fatalf("llvm.New: %v", err)
	}
	defer b.Close()
	if b.ClangPath() == "" {
		t.Skip("clang not found; skipping cross-target Windows COFF verification")
	}
	if maj := b.ClangMajorVersion(); maj > 0 && maj < 16 {
		t.Skipf("clang major version %d (%q) is below minimum supported LLVM 16; skipping", maj, b.ClangVersion())
	}

	winSpec := &target.Spec{GOOS: "windows", GOARCH: "amd64"}
	suites := []struct {
		name string
		cgu  *lir.CGU
	}{
		{"arith_casts", buildArithmeticAndCastsCGU(8)},
		{"cfg_switch_phi_multiret", buildControlFlowAndMultiRetCGU(8)},
		{"structs_gep_bulkmem", buildStructsGEPAndBulkMemCGU(8)},
		{"globals_tls_relocs", buildGlobalsTLSAndRelocsCGU(8)},
		{"cc_attrs_eh", buildCallingConvAttrsAndEHCGU(8)},
		{"atomics_intrinsics_asm", buildAtomicsSIMDIntrinsicsAsmCGU(8)},
	}
	for _, s := range suites {
		for _, optLvl := range []backend.OptLevel{backend.OptO0, backend.OptO2} {
			t.Run(s.name, func(t *testing.T) {
				out, err := b.CompileCGU(s.cgu, backend.Options{
					Target:     winSpec,
					OptLevel:   optLvl,
					EmitIR:     true,
					EmitObject: true,
				})
				if err != nil {
					t.Fatalf("clang compile windows/amd64 (%s, opt=%d) failed: %v", s.name, optLvl, err)
				}
				if len(out.Object) == 0 {
					t.Fatalf("empty COFF object output for %s", s.name)
				}
			})
		}
	}
}

func TestEmitOptNoneAndExtTLSGlobals(t *testing.T) {
	cgu := lir.NewCGU("optnone_tls.cgu", 8)
	ptrT := cgu.AddType(lir.PhysPtr, 8, 8)
	i64T := cgu.AddType(lir.PhysI64, 8, 8)

	cgu.Globals = append(cgu.Globals,
		lir.Global{
			Sym:        "runtime.gTLSM",
			TypeID:     i64T,
			Linkage:    lir.LinkExternal,
			Vis:        lir.VisDefault,
			TLSModel:   lir.TLSInitialExec,
			ExternDecl: true,
			Align:      8,
		},
		lir.Global{
			Sym:        "runtime.gActivePanic",
			TypeID:     i64T,
			Linkage:    lir.LinkExternal,
			Vis:        lir.VisHidden,
			TLSModel:   lir.TLSInitialExec,
			ExternDecl: true,
			Align:      8,
		},
	)

	fn := cgu.AddFunc(lir.FuncSpec{
		Sym:     "demo.bigInit",
		Linkage: lir.LinkExternal,
		Attr:    lir.AttrOptNone | lir.AttrAlwaysInline | lir.AttrInlineHint | lir.AttrCold,
		Sig:     lir.FuncSig{Results: []lir.TypeID{i64T}},
	})
	b0 := fn.AddBlock()
	p1 := fn.AddValue(b0, lir.OpSymAddr, ptrT, 0, "runtime.gTLSM")
	p2 := fn.AddValue(b0, lir.OpSymAddr, ptrT, 0, "runtime.gActivePanic")
	v1 := fn.AddValue(b0, lir.OpLoad, i64T, 8, "", p1)
	v2 := fn.AddValue(b0, lir.OpLoad, i64T, 8, "", p2)
	sum := fn.AddValue(b0, lir.OpIAdd, i64T, 0, "", v1, v2)
	fn.SetBlock(b0, lir.BlockRet, []ssa.ValueID{sum}, nil)

	// Companion non-optnone functions verify alwaysinline and inlinehint remain intact.
	fnInline := cgu.AddFunc(lir.FuncSpec{
		Sym:     "demo.fastHelper",
		Linkage: lir.LinkInternal,
		Attr:    lir.AttrAlwaysInline | lir.AttrInlineHint,
		Sig:     lir.FuncSig{Results: []lir.TypeID{i64T}},
	})
	bi := fnInline.AddBlock()
	ci := fnInline.AddValue(bi, lir.OpConstInt, i64T, 1, "")
	fnInline.SetBlock(bi, lir.BlockRet, []ssa.ValueID{ci}, nil)

	for _, opt := range []backend.OptLevel{backend.OptO2, backend.OptOs, backend.OptOz} {
		ir, err := llvm.EmitIR(cgu, backend.Options{
			Target:   hostTargetSpec(),
			OptLevel: opt,
		})
		if err != nil {
			t.Fatalf("EmitIR(opt=%v) failed: %v", opt, err)
		}
		assertContainsAll(t, ir,
			`@"runtime.gTLSM" = external thread_local(initialexec) global i64, align 8`,
			`@"runtime.gActivePanic" = external hidden thread_local(initialexec) global i64, align 8`,
			`noinline optnone`,
		)
		for _, line := range strings.Split(ir, "\n") {
			if strings.Contains(line, "optnone") {
				for _, forbidden := range []string{"alwaysinline", "inlinehint", "optsize", "minsize"} {
					if strings.Contains(line, forbidden) {
						t.Fatalf("opt=%v: optnone attr group must not contain %q: %s", opt, forbidden, line)
					}
				}
			}
		}
	}

	b, err := llvm.New(llvm.Config{})
	if err != nil {
		t.Fatalf("llvm.New: %v", err)
	}
	defer b.Close()
	if b.ClangPath() != "" && (b.ClangMajorVersion() == 0 || b.ClangMajorVersion() >= 16) {
		for _, opt := range []backend.OptLevel{backend.OptO2, backend.OptOz} {
			if _, err := b.CompileCGU(cgu, backend.Options{
				Target:     hostTargetSpec(),
				OptLevel:   opt,
				EmitObject: true,
			}); err != nil {
				t.Fatalf("clang rejected optnone+extTLS IR at %v: %v", opt, err)
			}
		}
	}
}

func TestEmitNoTailCallsAndNoInlineCallFlag(t *testing.T) {
	cgu := lir.NewCGU("framepreserve.cgu", 8)
	voidT := cgu.AddType(lir.PhysVoid, 0, 1)
	ptrT := cgu.AddType(lir.PhysPtr, 8, 8)

	callee := cgu.AddFunc(lir.FuncSpec{
		Sym:  "demo.Target",
		Attr: lir.AttrNoInline | lir.AttrNoTailCalls,
		Sig:  lir.FuncSig{},
	})
	cb := callee.AddBlock()
	callee.SetBlock(cb, lir.BlockRet, nil, nil)

	caller := cgu.AddFunc(lir.FuncSpec{
		Sym:  "demo.PreserveCaller",
		Attr: lir.AttrPreserveFP | lir.AttrNoTailCalls,
		Sig:  lir.FuncSig{Params: []lir.ParamSpec{{TypeID: ptrT}}},
	})
	b0 := caller.AddBlock()
	b1 := caller.AddBlock()
	bClean := caller.AddBlock()
	fnPtr := caller.AddValue(b0, lir.OpParam, ptrT, 0, "")
	cDirect := caller.AddValue(b0, lir.OpCall, voidT, 0, "demo.Target")
	caller.Value(cDirect).AddFlags(lir.FlagNoInline)
	cInd := caller.AddValue(b0, lir.OpCallIndirect, voidT, 0, "", fnPtr)
	caller.Value(cInd).AddFlags(lir.FlagNoInline)
	caller.SetBlock(b0, lir.BlockInvoke, []ssa.ValueID{cInd}, []ssa.BlockID{b1, bClean})

	caller.SetBlock(b1, lir.BlockRet, nil, nil)

	lp := caller.AddValue(bClean, lir.OpLandingPad, ptrT, 0, "__llgo_eh_personality")
	caller.Value(lp).AddFlags(lir.FlagCleanup)
	_ = caller.AddValue(bClean, lir.OpResume, voidT, 0, "", lp)
	caller.SetBlock(bClean, lir.BlockUnreachable, nil, nil)

	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}

	host := hostTargetSpec()
	ir, err := llvm.EmitIR(cgu, backend.Options{Target: host})
	if err != nil {
		t.Fatalf("EmitIR: %v", err)
	}
	assertContainsAll(t, ir,
		`"disable-tail-calls"="true"`,
		`call void @"demo.Target"() noinline`,
		`invoke void () %p0() noinline`,
	)

	be, err := llvm.New(llvm.Config{})
	if err != nil {
		t.Fatalf("llvm.New: %v", err)
	}
	defer be.Close()
	if be.ClangPath() != "" && (be.ClangMajorVersion() == 0 || be.ClangMajorVersion() >= 16) {
		if _, err := be.CompileCGU(cgu, backend.Options{
			Target:     host,
			OptLevel:   backend.OptO2,
			EmitObject: true,
		}); err != nil {
			t.Fatalf("clang rejected frame-preservation IR: %v\nIR:\n%s", err, ir)
		}
	}
}

func TestWasm32StackSlotAlignment(t *testing.T) {
	cgu := lir.NewCGU("slots", 4)
	ptr := cgu.AddType(lir.PhysPtr, 4, 4)
	fn := cgu.AddFunc(lir.FuncSpec{Sym: "pkg.slots"})
	b := fn.AddBlock()
	for _, size := range []int64{4, 8, 32, 48} {
		fn.AddValue(b, lir.OpStackAlloc, ptr, size, "")
	}
	slot := fn.AddValue(b, lir.OpStackAlloc, ptr, 16, "")
	fn.SetValueFlags(slot, lir.EncodeAlignFlag(16))
	fn.SetBlock(b, lir.BlockRet, nil, nil)

	for _, tc := range []struct{ goos, goarch, align string }{
		{"wasip1", "wasm", "8"},
		{"js", "wasm", "8"},
		{"linux", "386", "4"},
	} {
		t.Run(tc.goos, func(t *testing.T) {
			spec, err := target.Resolve(tc.goos, tc.goarch, "")
			if err != nil {
				t.Fatal(err)
			}
			ir, err := llvm.EmitIR(cgu, backend.Options{Target: spec})
			if err != nil {
				t.Fatal(err)
			}
			assertContainsAll(t, ir,
				"alloca [4 x i8], align 4",
				"alloca [8 x i8], align "+tc.align,
				"alloca [32 x i8], align "+tc.align,
				"alloca [48 x i8], align "+tc.align,
				"alloca [16 x i8], align 16",
			)
		})
	}
}
