package llvm_test

import (
	"os/exec"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

func buildCABIDebugTestCGU() *lir.CGU {
	cgu := lir.NewCGU("example.com/cabidbg", 8)
	i64 := cgu.AddType(lir.PhysI64, 8, 8)
	pairT := cgu.AddStructType(16, 8, false, i64, i64)
	tripleT := cgu.AddStructType(24, 8, false, i64, i64, i64)

	fn := cgu.AddFunc(lir.FuncSpec{
		Sym: "cabi_dbg_pair",
		Sig: lir.FuncSig{
			CallConv: lir.CCC,
			Params: []lir.ParamSpec{
				{TypeID: pairT},
				{TypeID: i64, Sign: lir.SignSigned},
			},
			Results:     []lir.TypeID{tripleT},
			ResultSpecs: []lir.ResultSpec{{TypeID: tripleT}},
		},
		Linkage: lir.LinkExternal,
		Attr:    lir.AttrPreserveFP,
	})
	b0 := fn.AddBlock()
	p := fn.AddValue(b0, lir.OpParam, pairT, 0, "p")
	k := fn.AddValue(b0, lir.OpParam, i64, 1, "k")
	pA := fn.AddValue(b0, lir.OpSelectN, i64, 0, "", p)
	pB := fn.AddValue(b0, lir.OpSelectN, i64, 1, "", p)
	r0 := fn.AddValue(b0, lir.OpIAdd, i64, 0, "", pA, k)
	r1 := fn.AddValue(b0, lir.OpIAdd, i64, 0, "", pB, k)
	r2 := fn.AddValue(b0, lir.OpIAdd, i64, 0, "", pA, pB)
	z := fn.AddValue(b0, lir.OpConstZero, tripleT, 0, "")
	t0 := fn.AddValue(b0, lir.OpInsertValue, tripleT, 0, "", z, r0)
	t1 := fn.AddValue(b0, lir.OpInsertValue, tripleT, 1, "", t0, r1)
	t2 := fn.AddValue(b0, lir.OpInsertValue, tripleT, 2, "", t1, r2)
	fn.SetBlock(b0, lir.BlockRet, []ssa.ValueID{t2}, nil)

	cgu.Debug = &lir.DebugInfo{
		Producer:     "LLGo",
		UnitName:     "example.com/cabidbg",
		Triple:       "x86_64-unknown-linux-gnu",
		GOOS:         "linux",
		GOARCH:       "amd64",
		AddrSize:     8,
		DWARFVersion: 5,
		UseDWARFEH:   true,
		Subprograms: []lir.DebugSubprogram{
			{
				Sym:         "cabi_dbg_pair",
				LinkageName: "cabi_dbg_pair",
				IsDefined:   true,
				Line:        10,
				Vars: []lir.DebugVar{
					{Name: "p", TypeID: pairT, ArgIdx: 1, LocKind: lir.DebugLocValue, ValueID: p},
					{Name: "k", TypeID: i64, ArgIdx: 2, LocKind: lir.DebugLocValue, ValueID: k},
				},
			},
		},
	}
	return cgu
}

// TestParamHomeReusePreservesDebugStorage verifies C ABI parameter debug
// storage emission:
//   - At -O0 -g: dbg.declare points to the authoritative parameter home
//     (%cabi.parg.0) AND executable loads in the function body read from that
//     exact home storage (debugger write-through).
//   - At -O2 -g: dbg.value + DW_OP_LLVM_fragment tracks split register pieces
//     directly without pinning %cabi.parg.0 with dbg.declare.
func TestParamHomeReusePreservesDebugStorage(t *testing.T) {
	cgu := buildCABIDebugTestCGU()
	spec := &target.Spec{GOOS: "linux", GOARCH: "amd64", Triple: "x86_64-unknown-linux-gnu"}

	t.Run("O0", func(t *testing.T) {
		ir, err := llvm.EmitIR(cgu, backend.Options{
			Target:    spec,
			OptLevel:  backend.OptO0,
			DebugInfo: true,
		})
		if err != nil {
			t.Fatalf("EmitIR(-O0 -g): %v", err)
		}
		assertContainsAll(t, ir,
			"!llvm.dbg.cu = ",
			"!DICompileUnit(",
			"!DISubprogram(",
			"call void @llvm.dbg.declare(metadata ptr %cabi.parg.0",
			`!DILocalVariable(name: "p", arg: 1,`,
			`!DILocalVariable(name: "k", arg: 2,`,
		)
		// Hidden sret must never appear as arg: 1 or any DILocalVariable.
		if strings.Contains(ir, `name: "sret"`) {
			t.Fatalf("hidden sret leaked into DILocalVariable:\n%s", ir)
		}
		// Executable body must load from authoritative home %cabi.parg.0 (and not
		// from an unreloadable prologue %cabi.param.0 snapshot).
		if strings.Contains(ir, "%cabi.param.0 = load ") {
			t.Fatalf("-O0 -g eagerly loaded %%cabi.param.0 in prologue instead of reading authoritative home %%cabi.parg.0 at use site:\n%s", ir)
		}
		if !strings.Contains(ir, "load { i64, i64 }, ptr %cabi.parg.0") {
			t.Fatalf("-O0 -g executable body does not read declared home %%cabi.parg.0:\n%s", ir)
		}
	})

	t.Run("O2", func(t *testing.T) {
		ir, err := llvm.EmitIR(cgu, backend.Options{
			Target:    spec,
			OptLevel:  backend.OptO2,
			DebugInfo: true,
		})
		if err != nil {
			t.Fatalf("EmitIR(-O2 -g): %v", err)
		}
		assertContainsAll(t, ir,
			"!llvm.dbg.cu = ",
			"call void @llvm.dbg.value(metadata i64 %p1,",
			"DW_OP_LLVM_fragment, 0, 64",
			"call void @llvm.dbg.value(metadata i64 %p2,",
			"DW_OP_LLVM_fragment, 64, 64",
			"call void @llvm.dbg.value(metadata i64 %p3,",
		)
		if strings.Contains(ir, "call void @llvm.dbg.declare(metadata ptr %cabi.parg.0") {
			t.Fatalf("-O2 -g pinned %%cabi.parg.0 with dbg.declare instead of value-tracking pieces:\n%s", ir)
		}
	})

	t.Run("DebugDisabledZeroOverhead", func(t *testing.T) {
		ir, err := llvm.EmitIR(cgu, backend.Options{
			Target:    spec,
			OptLevel:  backend.OptO2,
			DebugInfo: false,
		})
		if err != nil {
			t.Fatalf("EmitIR(-O2 no debug): %v", err)
		}
		for _, forbidden := range []string{"!llvm.dbg.cu", "!DICompileUnit", "!DISubprogram", "@llvm.dbg.", "!dbg"} {
			if strings.Contains(ir, forbidden) {
				t.Fatalf("DebugInfo=false unexpectedly emitted %q:\n%s", forbidden, ir)
			}
		}
	})
}

func TestEmitIRDebugCompilesWithClangMultiTarget(t *testing.T) {
	if _, err := exec.LookPath("clang"); err != nil {
		t.Skip("clang not found on PATH")
	}
	cgu := buildCABIDebugTestCGU()
	be, err := llvm.New(llvm.Config{})
	if err != nil {
		t.Fatalf("llvm.New: %v", err)
	}
	defer be.Close()

	for _, tc := range []struct {
		name string
		spec *target.Spec
		opt  backend.OptLevel
	}{
		{"linux_amd64_O0", &target.Spec{GOOS: "linux", GOARCH: "amd64", Triple: "x86_64-unknown-linux-gnu"}, backend.OptO0},
		{"linux_amd64_O2", &target.Spec{GOOS: "linux", GOARCH: "amd64", Triple: "x86_64-unknown-linux-gnu"}, backend.OptO2},
		{"darwin_arm64_O0", &target.Spec{GOOS: "darwin", GOARCH: "arm64", Triple: "arm64-apple-darwin"}, backend.OptO0},
		{"darwin_arm64_O2", &target.Spec{GOOS: "darwin", GOARCH: "arm64", Triple: "arm64-apple-darwin"}, backend.OptO2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := be.CompileCGU(cgu, backend.Options{
				Target:     tc.spec,
				OptLevel:   tc.opt,
				EmitIR:     true,
				EmitObject: true,
				DebugInfo:  true,
			})
			if err != nil {
				t.Fatalf("CompileCGU(%s) failed: %v", tc.name, err)
			}
			if len(out.Object) == 0 {
				t.Fatalf("CompileCGU(%s) produced empty object", tc.name)
			}
			if !strings.Contains(out.IR, "!DICompileUnit(") {
				t.Fatalf("CompileCGU(%s) IR missing !DICompileUnit:\n%s", tc.name, out.IR)
			}
		})
	}
}

func TestEmitIRDebugRichTypesCoroInlAndPhiReload(t *testing.T) {
	cgu := lir.NewCGU("example.com/richdbg", 8)
	fMain := cgu.InternSrcFile("/src/rich/main.go")
	fHelper := cgu.InternSrcFile("/src/rich/helper.go")

	ptrT := cgu.AddType(lir.PhysPtr, 8, 8)
	i1T := cgu.AddType(lir.PhysI1, 1, 1)
	i64T := cgu.AddType(lir.PhysI64, 8, 8)
	f64T := cgu.AddType(lir.PhysF64, 8, 8)
	arr4T := cgu.AddArrayType(i64T, 4)
	big32T := cgu.AddStructType(32, 8, false, i64T, i64T, i64T, i64T)
	voidT := cgu.AddType(lir.PhysVoid, 0, 1)

	dtI64 := cgu.AddDebugType(lir.DebugType{
		Kind: lir.DebugTypeBasic, Name: "int64", SizeBytes: 8, AlignBytes: 8, Encoding: lir.DWATESigned,
	})
	dtF64 := cgu.AddDebugType(lir.DebugType{
		Kind: lir.DebugTypeBasic, Name: "float64", SizeBytes: 8, AlignBytes: 8, Encoding: lir.DWATEFloat,
	})
	dtNode := cgu.AddDebugType(lir.DebugType{Kind: lir.DebugTypeStruct, Name: "Node", SizeBytes: 16, AlignBytes: 8})
	dtNodePtr := cgu.AddDebugType(lir.DebugType{Kind: lir.DebugTypePointer, SizeBytes: 8, AlignBytes: 8, Elem: dtNode})
	cgu.SetDebugType(dtNode, lir.DebugType{
		Kind: lir.DebugTypeStruct, Name: "Node", SizeBytes: 16, AlignBytes: 8,
		Fields: []lir.DebugField{
			{Name: "Val", Type: dtI64, OffsetBytes: 0},
			{Name: "Next", Type: dtNodePtr, OffsetBytes: 8},
		},
	})
	dtArr := cgu.AddDebugType(lir.DebugType{Kind: lir.DebugTypeArray, SizeBytes: 32, AlignBytes: 8, Elem: dtI64, Count: 4})
	dtAlias := cgu.AddDebugType(lir.DebugType{Kind: lir.DebugTypeTypedef, Name: "MyArr", SizeBytes: 32, AlignBytes: 8, Elem: dtArr})

	// 1. Go-ABI function with loop OpPhi referencing OpParam (back-edge reload test at -O0),
	//    nested InlSites, DebugLocAddr local, and recursive DebugType.
	fnLoop := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/richdbg.Loop",
		Linkage: lir.LinkExternal,
		Sig: lir.FuncSig{
			Params:  []lir.ParamSpec{{TypeID: i64T}, {TypeID: ptrT}},
			Results: []lir.TypeID{i64T},
		},
	})
	b0 := fnLoop.AddBlock()
	bHead := fnLoop.AddBlock()
	bBody := fnLoop.AddBlock()
	bExit := fnLoop.AddBlock()

	pN := fnLoop.AddValue(b0, lir.OpParam, i64T, 0, "n")
	pNode := fnLoop.AddValue(b0, lir.OpParam, ptrT, 1, "node")
	slot := fnLoop.AddValue(b0, lir.OpStackAlloc, ptrT, 8, "acc")
	c0 := fnLoop.AddValue(b0, lir.OpConstInt, i64T, 0, "")
	st0 := fnLoop.AddValue(b0, lir.OpStore, voidT, 8, "", slot, c0)
	fnLoop.Value(st0).SetLoc(lir.SrcLoc{FileIdx: fMain, Line: 11, Col: 2})
	fnLoop.SetBlock(b0, lir.BlockPlain, nil, []ssa.BlockID{bHead})

	phi := fnLoop.AddValue(bHead, lir.OpPhi, i64T, 0, "")
	cond := fnLoop.AddValue(bHead, lir.OpICmp, i1T, int64(llvm.ICmpSGT), "", phi, c0)
	fnLoop.Value(cond).SetLoc(lir.SrcLoc{FileIdx: fMain, Line: 12, Col: 6})
	fnLoop.SetBlock(bHead, lir.BlockIf, []ssa.ValueID{cond}, []ssa.BlockID{bBody, bExit})

	c1 := fnLoop.AddValue(bBody, lir.OpConstInt, i64T, 1, "")
	dec := fnLoop.AddValue(bBody, lir.OpISub, i64T, 0, "", phi, c1)
	fnLoop.Value(dec).SetLoc(lir.SrcLoc{FileIdx: fHelper, Line: 5, Col: 9})
	fnLoop.Value(dec).SetInlSite(2) // nested inline site
	fnLoop.SetBlock(bBody, lir.BlockPlain, nil, []ssa.BlockID{bHead})
	fnLoop.Value(phi).SetArgs(pN, dec)

	retVal := fnLoop.AddValue(bExit, lir.OpLoad, i64T, 8, "", slot)
	fnLoop.Value(retVal).SetLoc(lir.SrcLoc{FileIdx: fMain, Line: 15, Col: 2})
	fnLoop.SetBlock(bExit, lir.BlockRet, []ssa.ValueID{retVal}, nil)
	fnLoop.Block(bExit).SetTermLoc(lir.SrcLoc{FileIdx: fMain, Line: 15, Col: 2})

	// 2. Coroutine resume function with DebugLocCoroFrame DW_OP_plus_uconst.
	fnCoro := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/richdbg.Work$resume",
		Linkage: lir.LinkInternal,
		Sig: lir.FuncSig{
			Params:  []lir.ParamSpec{{TypeID: ptrT}, {TypeID: ptrT}},
			Results: []lir.TypeID{i64T},
		},
	})
	cb0 := fnCoro.AddBlock()
	_ = fnCoro.AddValue(cb0, lir.OpParam, ptrT, 0, "tls")
	cFrame := fnCoro.AddValue(cb0, lir.OpParam, ptrT, 1, "frame")
	fp := fnCoro.AddValue(cb0, lir.OpFieldPtr, ptrT, 24, "spilled", cFrame)
	ld := fnCoro.AddValue(cb0, lir.OpLoad, i64T, 8, "", fp)
	fnCoro.Value(ld).SetLoc(lir.SrcLoc{FileIdx: fMain, Line: 30, Col: 2})
	fnCoro.SetBlock(cb0, lir.BlockRet, []ssa.ValueID{ld}, nil)

	// 3. C ABI PassIndirect (32-byte aggregate on AAPCS64 / Win64) & PassByVal (on SysV AMD64).
	fnBig := cgu.AddFunc(lir.FuncSpec{
		Sym:     "cabi_big_arg",
		Linkage: lir.LinkExternal,
		Sig: lir.FuncSig{
			CallConv: lir.CCC,
			Params:   []lir.ParamSpec{{TypeID: big32T}, {TypeID: f64T}},
			Results:  []lir.TypeID{i64T},
		},
	})
	bb0 := fnBig.AddBlock()
	pBig := fnBig.AddValue(bb0, lir.OpParam, big32T, 0, "big")
	_ = fnBig.AddValue(bb0, lir.OpParam, f64T, 1, "x")
	e0 := fnBig.AddValue(bb0, lir.OpSelectN, i64T, 0, "", pBig)
	fnBig.Value(e0).SetLoc(lir.SrcLoc{FileIdx: fMain, Line: 42, Col: 2})
	fnBig.SetBlock(bb0, lir.BlockRet, []ssa.ValueID{e0}, nil)

	cgu.Debug = &lir.DebugInfo{
		Producer:     "LLGo",
		UnitName:     cgu.ID,
		AddrSize:     8,
		DWARFVersion: 5,
		Files:        append([]string(nil), cgu.SrcFiles...),
		Types:        append([]lir.DebugType(nil), cgu.DebugTypes...),
		Subprograms: []lir.DebugSubprogram{
			{
				Sym: fnLoop.Spec.Sym, Name: "Loop", LinkageName: fnLoop.Spec.Sym,
				IsDefined: true, Loc: lir.SrcLoc{FileIdx: fMain, Line: 10, Col: 1}, Line: 10, RetDebugType: dtI64,
				Vars: []lir.DebugVar{
					{Name: "n", TypeID: i64T, DebugType: dtI64, ArgIdx: 1, LocKind: lir.DebugLocValue, ValueID: pN},
					{Name: "node", TypeID: ptrT, DebugType: dtNodePtr, ArgIdx: 2, LocKind: lir.DebugLocValue, ValueID: pNode},
					{Name: "acc", TypeID: i64T, DebugType: dtI64, ArgIdx: 0, LocKind: lir.DebugLocAddr, ValueID: slot},
					{Name: "cur", TypeID: i64T, DebugType: dtI64, ArgIdx: 0, LocKind: lir.DebugLocValue, ValueID: phi},
				},
				InlSites: []lir.DebugInlSite{
					{CalleeSym: "example.com/richdbg.outerHelper", CalleeLoc: lir.SrcLoc{FileIdx: fHelper, Line: 1}, CallLoc: lir.SrcLoc{FileIdx: fMain, Line: 13, Col: 4}, Parent: -1, Line: 13},
					{CalleeSym: "example.com/richdbg.innerHelper", CalleeLoc: lir.SrcLoc{FileIdx: fHelper, Line: 4}, CallLoc: lir.SrcLoc{FileIdx: fHelper, Line: 2, Col: 6}, Parent: 0, Line: 2},
				},
			},
			{
				Sym: fnCoro.Spec.Sym, Name: "Work$resume", LinkageName: fnCoro.Spec.Sym,
				IsDefined: true, UsesCoroFrame: true, Loc: lir.SrcLoc{FileIdx: fMain, Line: 25, Col: 1}, Line: 25,
				Vars: []lir.DebugVar{
					{Name: "spilled", TypeID: i64T, DebugType: dtI64, ArgIdx: 0, LocKind: lir.DebugLocCoroFrame, Offset: 24},
				},
			},
			{
				Sym: fnBig.Spec.Sym, Name: "cabi_big_arg", LinkageName: fnBig.Spec.Sym,
				IsDefined: true, Loc: lir.SrcLoc{FileIdx: fMain, Line: 40, Col: 1}, Line: 40,
				Vars: []lir.DebugVar{
					{Name: "big", TypeID: arr4T, DebugType: dtAlias, ArgIdx: 1, LocKind: lir.DebugLocValue, ValueID: pBig},
					{Name: "x", TypeID: f64T, DebugType: dtF64, ArgIdx: 2, LocKind: lir.DebugLocValue, ValueID: pBig + 1},
				},
			},
		},
	}

	be, err := llvm.New(llvm.Config{})
	if err != nil {
		t.Fatalf("llvm.New: %v", err)
	}
	defer be.Close()
	hasClang := be.ClangPath() != ""

	for _, tc := range []struct {
		name string
		spec *target.Spec
		opt  backend.OptLevel
		want []string
	}{
		{
			name: "arm64_O0",
			spec: &target.Spec{GOOS: "darwin", GOARCH: "arm64", Triple: "arm64-apple-darwin"},
			opt:  backend.OptO0,
			want: []string{
				"DW_TAG_structure_type", `name: "Node"`,
				"DW_TAG_typedef", `name: "MyArr"`,
				"DW_OP_plus_uconst, 24, DW_OP_deref",
				"inlinedAt: !",
				"%dbg.phi.0.1 = load i64, ptr %dbg.p.0",
				"DW_OP_deref",
			},
		},
		{
			name: "amd64_O0",
			spec: &target.Spec{GOOS: "linux", GOARCH: "amd64", Triple: "x86_64-unknown-linux-gnu"},
			opt:  backend.OptO0,
			want: []string{
				"call void @llvm.dbg.declare(metadata ptr %p0,",
				"load { i64, i64, i64, i64 }, ptr %p0",
			},
		},
		{
			name: "arm64_O2",
			spec: &target.Spec{GOOS: "darwin", GOARCH: "arm64", Triple: "arm64-apple-darwin"},
			opt:  backend.OptO2,
			want: []string{
				"DW_OP_plus_uconst, 24, DW_OP_deref",
				"call void @llvm.dbg.value(metadata ptr %p0,",
				"DW_OP_deref",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ir, err := llvm.EmitIR(cgu, backend.Options{Target: tc.spec, OptLevel: tc.opt, DebugInfo: true})
			if err != nil {
				t.Fatalf("EmitIR(%s): %v", tc.name, err)
			}
			assertContainsAll(t, ir, tc.want...)
			if hasClang {
				out, err := be.CompileCGU(cgu, backend.Options{
					Target: tc.spec, OptLevel: tc.opt, EmitObject: true, DebugInfo: true,
				})
				if err != nil {
					t.Fatalf("CompileCGU(%s) failed: %v\nIR:\n%s", tc.name, err, ir)
				}
				if len(out.Object) == 0 {
					t.Fatalf("CompileCGU(%s) returned empty object", tc.name)
				}
			}
		})
	}
}

func TestEmitIRDebugAllEncodingsPhysFallbackSwitchInvokeAndByVal(t *testing.T) {
	cgu := lir.NewCGU("example.com/alldbg", 8)
	fIdx := cgu.InternSrcFile("/src/all/all.go")

	voidT := cgu.AddType(lir.PhysVoid, 0, 1)
	i1T := cgu.AddType(lir.PhysI1, 1, 1)
	i8T := cgu.AddType(lir.PhysI8, 1, 1)
	i16T := cgu.AddType(lir.PhysI16, 2, 2)
	i32T := cgu.AddType(lir.PhysI32, 4, 4)
	i64T := cgu.AddType(lir.PhysI64, 8, 8)
	f32T := cgu.AddType(lir.PhysF32, 4, 4)
	f64T := cgu.AddType(lir.PhysF64, 8, 8)
	ptrT := cgu.AddType(lir.PhysPtr, 8, 8)
	vecT := cgu.AddVecType(i32T, 4)
	arrT := cgu.AddArrayType(i8T, 4)
	hfaT := cgu.AddStructType(16, 8, false, f64T, f64T)
	byvalT := cgu.AddStructType(72, 8, false, i64T, i64T, i64T, i64T, i64T, i64T, i64T, i64T, i64T)

	dtBool := cgu.AddDebugType(lir.DebugType{Kind: lir.DebugTypeBasic, Name: "bool", SizeBytes: 1, AlignBytes: 1, Encoding: lir.DWATEBoolean})
	dtAddr := cgu.AddDebugType(lir.DebugType{Kind: lir.DebugTypeBasic, Name: "addr", SizeBytes: 8, AlignBytes: 8, Encoding: lir.DWATEAddress})
	dtCpx := cgu.AddDebugType(lir.DebugType{Kind: lir.DebugTypeBasic, Name: "cpx", SizeBytes: 16, AlignBytes: 8, Encoding: lir.DWATEComplexFloat})
	dtU8 := cgu.AddDebugType(lir.DebugType{Kind: lir.DebugTypeBasic, Name: "uint8", SizeBytes: 1, AlignBytes: 1, Encoding: lir.DWATEUnsigned})
	dtVoidPtr := cgu.AddDebugType(lir.DebugType{Kind: lir.DebugTypePointer, SizeBytes: 8, AlignBytes: 8, Elem: 0})

	// 1. Go-ABI function exercising switch, invoke, landingpad cleanup, ParamByVal,
	//    non-hoisted DebugLocAddr (heap ptr), and PhysType fallbacks (DebugType == 0).
	fn := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/alldbg.SwitchInvoke",
		Linkage: lir.LinkExternal,
		Sig: lir.FuncSig{
			Params: []lir.ParamSpec{
				{TypeID: ptrT, LogicalType: byvalT, Attr: lir.ParamByVal, ByValSize: 72},
				{TypeID: i8T},
				{TypeID: i16T},
				{TypeID: i32T},
				{TypeID: f32T},
				{TypeID: i1T},
				{TypeID: ptrT},
			},
			Results: []lir.TypeID{i64T},
		},
	})
	b0 := fn.AddBlock()
	bC1 := fn.AddBlock()
	bNorm := fn.AddBlock()
	bLPad := fn.AddBlock()
	bDef := fn.AddBlock()

	pBV := fn.AddValue(b0, lir.OpParam, ptrT, 0, "bv")
	pI8 := fn.AddValue(b0, lir.OpParam, i8T, 1, "a8")
	pI16 := fn.AddValue(b0, lir.OpParam, i16T, 2, "a16")
	pI32 := fn.AddValue(b0, lir.OpParam, i32T, 3, "a32")
	pF32 := fn.AddValue(b0, lir.OpParam, f32T, 4, "f32")
	pI1 := fn.AddValue(b0, lir.OpParam, i1T, 5, "flag")
	pPtr := fn.AddValue(b0, lir.OpParam, ptrT, 6, "vp")
	cVec := fn.AddValue(b0, lir.OpConstZero, vecT, 0, "")
	cArr := fn.AddValue(b0, lir.OpConstZero, arrT, 0, "")
	cZero := fn.AddValue(b0, lir.OpConstInt, i64T, 0, "")
	fn.SetBlock(b0, lir.BlockSwitch, []ssa.ValueID{pI32}, []ssa.BlockID{bDef, bC1}, 1)
	fn.Block(b0).SetTermLoc(lir.SrcLoc{FileIdx: fIdx, Line: 11, Col: 2})

	heapCall := fn.AddValue(bC1, lir.OpCall, ptrT, 0, "example.com/alldbg.mayThrow", pPtr)
	fn.Value(heapCall).SetLoc(lir.SrcLoc{FileIdx: fIdx, Line: 13, Col: 4})
	fn.SetBlock(bC1, lir.BlockInvoke, []ssa.ValueID{heapCall}, []ssa.BlockID{bNorm, bLPad})

	fn.SetBlock(bNorm, lir.BlockRet, []ssa.ValueID{cZero}, nil)
	fn.Block(bNorm).SetTermLoc(lir.SrcLoc{FileIdx: fIdx, Line: 14, Col: 3})

	lp := fn.AddValue(bLPad, lir.OpLandingPad, ptrT, 0, "__gxx_personality_v0")
	fn.Value(lp).AddFlags(lir.FlagCleanup)
	_ = fn.AddValue(bLPad, lir.OpResume, voidT, 0, "", lp)
	fn.SetBlock(bLPad, lir.BlockUnreachable, nil, nil)

	fn.SetBlock(bDef, lir.BlockRet, []ssa.ValueID{cZero}, nil)

	// 2. C ABI HFA [2 x double] on arm64 to test CoerceArray float fragments.
	fnHFA := cgu.AddFunc(lir.FuncSpec{
		Sym:     "cabi_hfa2",
		Linkage: lir.LinkExternal,
		Sig: lir.FuncSig{
			CallConv: lir.CCC,
			Params:   []lir.ParamSpec{{TypeID: hfaT}},
			Results:  []lir.TypeID{f64T},
		},
	})
	hb0 := fnHFA.AddBlock()
	pHFA := fnHFA.AddValue(hb0, lir.OpParam, hfaT, 0, "pt")
	hx := fnHFA.AddValue(hb0, lir.OpSelectN, f64T, 0, "", pHFA)
	hy := fnHFA.AddValue(hb0, lir.OpSelectN, f64T, 1, "", pHFA)
	hsum := fnHFA.AddValue(hb0, lir.OpFAdd, f64T, 0, "", hx, hy)
	fnHFA.Value(hsum).SetLoc(lir.SrcLoc{FileIdx: fIdx, Line: 22, Col: 2})
	fnHFA.SetBlock(hb0, lir.BlockRet, []ssa.ValueID{hsum}, nil)

	cgu.Debug = &lir.DebugInfo{
		Producer:     "LLGo",
		UnitName:     cgu.ID,
		AddrSize:     8,
		DWARFVersion: 5,
		Files:        append([]string(nil), cgu.SrcFiles...),
		Types:        append([]lir.DebugType(nil), cgu.DebugTypes...),
		Subprograms: []lir.DebugSubprogram{
			{
				Sym: fn.Spec.Sym, Name: "SwitchInvoke", LinkageName: fn.Spec.Sym,
				IsDefined: true, Loc: lir.SrcLoc{FileIdx: fIdx, Line: 10, Col: 1}, Line: 10,
				Vars: []lir.DebugVar{
					{Name: "bv", TypeID: byvalT, ArgIdx: 1, LocKind: lir.DebugLocValue, ValueID: pBV},
					{Name: "a8", TypeID: i8T, DebugType: dtU8, ArgIdx: 2, LocKind: lir.DebugLocValue, ValueID: pI8},
					{Name: "a16", TypeID: i16T, ArgIdx: 3, LocKind: lir.DebugLocValue, ValueID: pI16},
					{Name: "a32", TypeID: i32T, ArgIdx: 4, LocKind: lir.DebugLocValue, ValueID: pI32},
					{Name: "f32", TypeID: f32T, ArgIdx: 5, LocKind: lir.DebugLocValue, ValueID: pF32},
					{Name: "flag", TypeID: i1T, DebugType: dtBool, ArgIdx: 6, LocKind: lir.DebugLocValue, ValueID: pI1},
					{Name: "vp", TypeID: ptrT, DebugType: dtVoidPtr, ArgIdx: 7, LocKind: lir.DebugLocValue, ValueID: pPtr},
					{Name: "v", TypeID: vecT, ArgIdx: 0, LocKind: lir.DebugLocValue, ValueID: cVec},
					{Name: "arr", TypeID: arrT, DebugType: dtAddr, ArgIdx: 0, LocKind: lir.DebugLocValue, ValueID: cArr},
					{Name: "hp", TypeID: i64T, DebugType: dtCpx, ArgIdx: 0, LocKind: lir.DebugLocAddr, ValueID: heapCall},
				},
			},
			{
				Sym: fnHFA.Spec.Sym, Name: "cabi_hfa2", LinkageName: fnHFA.Spec.Sym,
				IsDefined: true, Loc: lir.SrcLoc{FileIdx: fIdx, Line: 20, Col: 1}, Line: 20,
				Vars: []lir.DebugVar{
					{Name: "pt", TypeID: hfaT, ArgIdx: 1, LocKind: lir.DebugLocValue, ValueID: pHFA},
				},
			},
		},
	}

	be, err := llvm.New(llvm.Config{})
	if err != nil {
		t.Fatalf("llvm.New: %v", err)
	}
	defer be.Close()
	armSpec := &target.Spec{GOOS: "darwin", GOARCH: "arm64", Triple: "arm64-apple-darwin"}
	for _, opt := range []backend.OptLevel{backend.OptO0, backend.OptO2} {
		ir, err := llvm.EmitIR(cgu, backend.Options{Target: armSpec, OptLevel: opt, DebugInfo: true})
		if err != nil {
			t.Fatalf("EmitIR(opt=%v): %v", opt, err)
		}
		assertContainsAll(t, ir,
			"DW_ATE_boolean", "DW_ATE_address", "DW_ATE_complex_float", "DW_ATE_unsigned", "DW_ATE_float",
			"  ], !dbg !", "cleanup, !dbg !",
		)
		if opt == backend.OptO2 {
			assertContainsAll(t, ir,
				"extractvalue [2 x double] %p0, 0",
				"DW_OP_LLVM_fragment, 0, 64",
				"DW_OP_LLVM_fragment, 64, 64",
			)
		}
		if be.ClangPath() != "" {
			if _, err := be.CompileCGU(cgu, backend.Options{Target: armSpec, OptLevel: opt, EmitObject: true, DebugInfo: true}); err != nil {
				t.Fatalf("CompileCGU(opt=%v) failed: %v\nIR:\n%s", opt, err, ir)
			}
		}
	}
}

func TestEmitIRDebugNormalizesWindowsPathsInDIFile(t *testing.T) {
	cgu := lir.NewCGU("example.com/winfile", 8)
	f1 := cgu.InternSrcFile(`\src\q\helper.go`)
	f2 := cgu.InternSrcFile(`C:\work\main.go`)
	f3 := cgu.InternSrcFile(`C:\root.go`)
	i64T := cgu.AddType(lir.PhysI64, 8, 8)

	fn := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/winfile.F",
		Linkage: lir.LinkExternal,
		Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: i64T}}, Results: []lir.TypeID{i64T}},
	})
	b0 := fn.AddBlock()
	p0 := fn.AddValue(b0, lir.OpParam, i64T, 0, "x")
	fn.Value(p0).SetLoc(lir.SrcLoc{FileIdx: f2, Line: 10, Col: 1})
	fn.SetBlock(b0, lir.BlockRet, []ssa.ValueID{p0}, nil)
	fn.Block(b0).SetTermLoc(lir.SrcLoc{FileIdx: f3, Line: 11, Col: 2})

	cgu.Debug = &lir.DebugInfo{
		Producer:     "LLGo",
		UnitName:     cgu.ID,
		AddrSize:     8,
		DWARFVersion: 5,
		Files:        append([]string(nil), cgu.SrcFiles...),
		Subprograms: []lir.DebugSubprogram{
			{
				Sym: fn.Spec.Sym, Name: "F", LinkageName: fn.Spec.Sym,
				IsDefined: true, Loc: lir.SrcLoc{FileIdx: f1, Line: 9, Col: 1}, Line: 9,
				Vars: []lir.DebugVar{
					{Name: "x", TypeID: i64T, ArgIdx: 1, Loc: lir.SrcLoc{FileIdx: f2, Line: 9}, LocKind: lir.DebugLocValue, ValueID: p0},
				},
			},
		},
	}

	winSpec := &target.Spec{GOOS: "windows", GOARCH: "amd64", Triple: "x86_64-pc-windows-msvc"}
	ir, err := llvm.EmitIR(cgu, backend.Options{Target: winSpec, OptLevel: backend.OptO0, DebugInfo: true})
	if err != nil {
		t.Fatalf("EmitIR(windows): %v", err)
	}
	assertContainsAll(t, ir,
		`!DIFile(filename: "helper.go", directory: "/src/q")`,
		`!DIFile(filename: "main.go", directory: "C:/work")`,
		`!DIFile(filename: "root.go", directory: "C:/")`,
	)
}

func TestEmitIRDebugO0LocalHomesGlobalVarsAndABIRecord(t *testing.T) {
	cgu := lir.NewCGU("example.com/embdbg", 4)
	fIdx := cgu.InternSrcFile("/src/emb/c.go")
	i32T := cgu.AddType(lir.PhysI32, 4, 4)
	pairT := cgu.AddStructType(8, 4, false, i32T, i32T)
	voidT := cgu.AddType(lir.PhysVoid, 0, 1)

	dtI32 := cgu.AddDebugType(lir.DebugType{Kind: lir.DebugTypeBasic, Name: "int32", SizeBytes: 4, AlignBytes: 4, Encoding: lir.DWATESigned})
	dtPair := cgu.AddDebugType(lir.DebugType{
		Kind: lir.DebugTypeStruct, Name: "DebugPair", SizeBytes: 8, AlignBytes: 4,
		Fields: []lir.DebugField{
			{Name: "Left", Type: dtI32, OffsetBytes: 0},
			{Name: "Right", Type: dtI32, OffsetBytes: 4},
		},
	})

	cgu.Globals = append(cgu.Globals, lir.Global{
		Sym: "example.com/embdbg.DebugSink", TypeID: i32T, Linkage: lir.LinkExternal, Vis: lir.VisHidden, Align: 4,
	})

	fn := cgu.AddFunc(lir.FuncSpec{
		Sym:     "Reset_Handler",
		Linkage: lir.LinkExternal,
		Attr:    lir.AttrUsed | lir.AttrNoUnwind,
		Sig:     lir.FuncSig{CallConv: lir.CCC, Results: []lir.TypeID{}},
	})
	b0 := fn.AddBlock()
	c7 := fn.AddValue(b0, lir.OpConstInt, i32T, 7, "")
	c8 := fn.AddValue(b0, lir.OpConstInt, i32T, 8, "")
	zPair := fn.AddValue(b0, lir.OpConstZero, pairT, 0, "")
	iv0 := fn.AddValue(b0, lir.OpInsertValue, pairT, 0, "", zPair, c7)
	iv1 := fn.AddValue(b0, lir.OpInsertValue, pairT, 1, "", iv0, c8)
	fn.Value(iv1).SetLoc(lir.SrcLoc{FileIdx: fIdx, Line: 10, Col: 2})
	sum := fn.AddValue(b0, lir.OpIAdd, i32T, 0, "", c7, c8)
	fn.Value(sum).SetLoc(lir.SrcLoc{FileIdx: fIdx, Line: 11, Col: 2})
	gPtr := fn.AddValue(b0, lir.OpSymAddr, cgu.AddType(lir.PhysPtr, 4, 4), 0, "example.com/embdbg.DebugSink")
	st := fn.AddValue(b0, lir.OpStore, voidT, 4, "", gPtr, sum)
	fn.Value(st).SetLoc(lir.SrcLoc{FileIdx: fIdx, Line: 12, Col: 2})
	fn.SetBlock(b0, lir.BlockRet, nil, nil)

	cgu.Debug = &lir.DebugInfo{
		Producer: "LLGo", UnitName: cgu.ID, AddrSize: 4, DWARFVersion: 5,
		Files: append([]string(nil), cgu.SrcFiles...),
		Types: append([]lir.DebugType(nil), cgu.DebugTypes...),
		Globals: []lir.DebugGlobal{
			{Sym: "example.com/embdbg.DebugSink", Name: "DebugSink", TypeID: i32T, DebugType: dtI32, Loc: lir.SrcLoc{FileIdx: fIdx, Line: 5}},
		},
		Subprograms: []lir.DebugSubprogram{{
			Sym: "Reset_Handler", Name: "Reset_Handler", LinkageName: "Reset_Handler",
			IsDefined: true, Loc: lir.SrcLoc{FileIdx: fIdx, Line: 9}, Line: 9,
			Vars: []lir.DebugVar{
				{Name: "pair", TypeID: pairT, DebugType: dtPair, LocKind: lir.DebugLocValue, ValueID: iv1},
				{Name: "result", TypeID: i32T, DebugType: dtI32, LocKind: lir.DebugLocValue, ValueID: sum},
			},
		}},
	}

	cmSpec := &target.Spec{GOOS: "none", GOARCH: "arm", Triple: "thumbv7m-none-eabi", CPU: "cortex-m3", BuildTags: []string{"baremetal"}}
	cmSpec.Finalize()

	irO0, err := llvm.EmitIR(cgu, backend.Options{Target: cmSpec, OptLevel: backend.OptO0, DebugInfo: true})
	if err != nil {
		t.Fatalf("EmitIR(-O0 -g): %v", err)
	}
	assertContainsAll(t, irO0,
		"= alloca { i32, i32 }, align 4",
		"call void @llvm.dbg.declare(metadata ptr %dbg.l.",
		"store { i32, i32 }",
		`distinct !DIGlobalVariable(name: "DebugSink", scope: !`,
		"!DIGlobalVariableExpression(var: !",
		"globals: !",
		`@__llgo_debugger_abi_v1 = linkonce_odr constant [16 x i8] c"LLGODBG\00\01\01\04\01\00\04\01\00"`,
		"@llvm.used = appending global [2 x ptr] [ptr @__llgo_debugger_abi_v1, ptr @Reset_Handler]",
	)
	if strings.Contains(irO0, `name: "DebugSink", linkageName:`) {
		t.Fatalf("DW_LANG_C DIGlobalVariable must omit linkageName so GDB resolves DebugSink directly:\n%s", irO0)
	}

	irO2, err := llvm.EmitIR(cgu, backend.Options{Target: cmSpec, OptLevel: backend.OptO2, DebugInfo: true})
	if err != nil {
		t.Fatalf("EmitIR(-O2 -g): %v", err)
	}
	if strings.Contains(irO2, "%dbg.l.") {
		t.Fatalf("-O2 -g should not emit -O0 local stack homes:\n%s", irO2)
	}
	assertContainsAll(t, irO2, "call void @llvm.dbg.value(metadata { i32, i32 }")

	irNoDbg, err := llvm.EmitIR(cgu, backend.Options{Target: cmSpec, OptLevel: backend.OptO0, DebugInfo: false})
	if err != nil {
		t.Fatalf("EmitIR(no debug): %v", err)
	}
	if strings.Contains(irNoDbg, "__llgo_debugger_abi_v1") {
		t.Fatalf("DebugInfo=false must not emit __llgo_debugger_abi_v1:\n%s", irNoDbg)
	}
	assertContainsAll(t, irNoDbg, "@llvm.used = appending global [1 x ptr] [ptr @Reset_Handler]")
}
