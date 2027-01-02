package llvm

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/objpcln"
	"github.com/xgo-dev/llgo/target"
)

func TestMachineOutlinerFlagsAndCC1(t *testing.T) {
	be := &Backend{clangPath: "/usr/bin/clang"}

	for _, tc := range []struct {
		goos   string
		goarch string
		want   bool
	}{
		{"darwin", "arm64", true},
		{"darwin", "amd64", true},
		{"linux", "arm64", true},
		{"linux", "amd64", true},
		{"windows", "amd64", false},
		{"js", "wasm", false},
	} {
		spec, err := target.Resolve(tc.goos, tc.goarch, "")
		if err != nil {
			t.Fatalf("target.Resolve(%s/%s): %v", tc.goos, tc.goarch, err)
		}
		rt, err := resolveTarget(spec, spec.PtrSize())
		if err != nil {
			t.Fatalf("resolveTarget(%s/%s): %v", tc.goos, tc.goarch, err)
		}

		for _, opt := range []backend.OptLevel{backend.OptO2, backend.OptOs, backend.OptOz} {
			args, err := be.buildClangBaseArgs(rt, backend.Options{Target: spec, OptLevel: opt})
			if err != nil {
				t.Fatalf("buildClangBaseArgs(%s/%s, %v): %v", tc.goos, tc.goarch, opt, err)
			}
			wantOutl := tc.want && (opt == backend.OptOs || opt == backend.OptOz)
			gotOutl := slices.Contains(args, "-enable-machine-outliner=always")
			if gotOutl != wantOutl {
				t.Errorf("%s/%s opt=%v: enable-machine-outliner=%v, want %v (args=%v)", tc.goos, tc.goarch, opt, gotOutl, wantOutl, args)
			}
			wantRerun := tc.want && opt == backend.OptOz
			gotRerun := slices.Contains(args, "-machine-outliner-reruns=1")
			if gotRerun != wantRerun {
				t.Errorf("%s/%s opt=%v: machine-outliner-reruns=%v, want %v (args=%v)", tc.goos, tc.goarch, opt, gotRerun, wantRerun, args)
			}
			if slices.Contains(args, "-fmerge-functions") {
				t.Errorf("%s/%s opt=%v: must not pass -fmerge-functions", tc.goos, tc.goarch, opt)
			}
		}
	}
}

func TestConstDedupAndMachORO1(t *testing.T) {
	buildCGU := func() *lir.CGU {
		cgu := lir.NewCGU("example.com/cdedup", 8)
		i8T := cgu.AddType(lir.PhysI8, 1, 1)
		arr5T := cgu.AddArrayType(i8T, 5)
		arr8T := cgu.AddArrayType(i8T, 8)

		// Identical private/internal string and const static literals.
		cgu.Globals = append(cgu.Globals,
			lir.Global{Sym: "example.com/cdedup.$str.0", TypeID: arr5T, Linkage: lir.LinkPrivate, Const: true, Align: 1, Data: []byte("hello")},
			lir.Global{Sym: "example.com/cdedup.$static.1", TypeID: arr5T, Linkage: lir.LinkInternal, Const: true, Align: 1, Data: []byte("hello")},
			// Unique align-1 string literal.
			lir.Global{Sym: "example.com/cdedup.$str.2", TypeID: arr5T, Linkage: lir.LinkPrivate, Const: true, Align: 1, Data: []byte("world")},
			// Align-8 const map table (deduped at -Os/-Oz, NOT moved to __llgo_ro1).
			lir.Global{Sym: "example.com/cdedup.$mapv.0", TypeID: arr8T, Linkage: lir.LinkPrivate, Const: true, Align: 8, Data: []byte("12345678")},
			// Mutable $static: must NEVER be deduped or moved to __llgo_ro1.
			lir.Global{Sym: "example.com/cdedup.$static.mut", TypeID: arr5T, Linkage: lir.LinkInternal, Const: false, Align: 1, Data: []byte("hello")},
			// Identity-sensitive RTTI type: must NEVER be deduped.
			lir.Global{Sym: "rtti.type.example.com_cdedup.T", TypeID: arr8T, Linkage: lir.LinkInternal, Const: true, Align: 8, Data: []byte("12345678")},
			// External-linkage $str (cross-shard): must NOT be rewritten to alias.
			lir.Global{Sym: "example.com/cdedup.$str.ext", TypeID: arr5T, Linkage: lir.LinkExternal, Vis: lir.VisHidden, Const: true, Align: 1, Data: []byte("hello")},
		)
		return cgu
	}

	darwinSpec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}
	linuxSpec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	winSpec, err := target.Resolve("windows", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}

	// 1. Darwin -Oz without -g: cross-module linkonce_odr $lc$ + __TEXT,__llgo_ro1.
	irDarwinOz, err := EmitIR(buildCGU(), backend.Options{Target: darwinSpec, OptLevel: backend.OptOz, DebugInfo: false})
	if err != nil {
		t.Fatalf("EmitIR darwin -Oz: %v", err)
	}
	if n := strings.Count(irDarwinOz, `= linkonce_odr hidden unnamed_addr constant [5 x i8] c"hello", section "__TEXT,__llgo_ro1", align 1`); n != 1 {
		t.Fatalf("darwin -Oz want exactly 1 canonical $lc$ for hello in __TEXT,__llgo_ro1, got %d:\n%s", n, irDarwinOz)
	}
	for _, want := range []string{
		`@"example.com/cdedup.$str.0" = private unnamed_addr alias [5 x i8], ptr @"$lc$1.`,
		`@"example.com/cdedup.$static.1" = private unnamed_addr alias [5 x i8], ptr @"$lc$1.`,
		`= linkonce_odr hidden unnamed_addr constant [8 x i8] c"12345678", align 8`,
		`@"example.com/cdedup.$static.mut" = internal global [5 x i8] c"hello", align 1`,
		`@"rtti.type.example.com_cdedup.T" = internal constant [8 x i8] c"12345678", align 8`,
		`@"example.com/cdedup.$str.ext" = hidden unnamed_addr constant [5 x i8] c"hello", section "__TEXT,__llgo_ro1", align 1`,
	} {
		if !strings.Contains(irDarwinOz, want) {
			t.Fatalf("darwin -Oz missing %q:\n%s", want, irDarwinOz)
		}
	}

	// 2. Darwin -Oz WITH -g: intra-module private $lcp$ ONLY for duplicates (no linkonce_odr STABS bloat).
	irDarwinOzDbg, err := EmitIR(buildCGU(), backend.Options{Target: darwinSpec, OptLevel: backend.OptOz, DebugInfo: true})
	if err != nil {
		t.Fatalf("EmitIR darwin -Oz -g: %v", err)
	}
	if strings.Contains(irDarwinOzDbg, `"$lc$`) {
		t.Fatalf("darwin -Oz -g must not emit linkonce_odr $lc$ symbols:\n%s", irDarwinOzDbg)
	}
	if !strings.Contains(irDarwinOzDbg, `= private unnamed_addr constant [5 x i8] c"hello", section "__TEXT,__llgo_ro1", align 1`) {
		t.Fatalf("darwin -Oz -g missing private dedup canonical for duplicate hello:\n%s", irDarwinOzDbg)
	}
	if !strings.Contains(irDarwinOzDbg, `@"example.com/cdedup.$str.2" = private unnamed_addr constant [5 x i8] c"world", section "__TEXT,__llgo_ro1", align 1`) {
		t.Fatalf("darwin -Oz -g singleton $str.2 should emit directly without alias:\n%s", irDarwinOzDbg)
	}

	// 3. Darwin -O2: no $lc$ promotion, still uses __TEXT,__llgo_ro1 for align-1 constants.
	irDarwinO2, err := EmitIR(buildCGU(), backend.Options{Target: darwinSpec, OptLevel: backend.OptO2})
	if err != nil {
		t.Fatalf("EmitIR darwin -O2: %v", err)
	}
	if strings.Contains(irDarwinO2, `"$lc$`) || strings.Contains(irDarwinO2, `"$lcp$`) {
		t.Fatalf("darwin -O2 must not emit $lc$/$lcp$ dedup globals:\n%s", irDarwinO2)
	}
	if !strings.Contains(irDarwinO2, `@"example.com/cdedup.$str.0" = private unnamed_addr constant [5 x i8] c"hello", section "__TEXT,__llgo_ro1", align 1`) {
		t.Fatalf("darwin -O2 missing __TEXT,__llgo_ro1 on align-1 constant:\n%s", irDarwinO2)
	}

	// 4. Linux -Oz: cross-module $lc$ without Mach-O section, even with DebugInfo.
	irLinuxOz, err := EmitIR(buildCGU(), backend.Options{Target: linuxSpec, OptLevel: backend.OptOz, DebugInfo: true})
	if err != nil {
		t.Fatalf("EmitIR linux -Oz: %v", err)
	}
	if !strings.Contains(irLinuxOz, `= linkonce_odr hidden unnamed_addr constant [5 x i8] c"hello", align 1`) {
		t.Fatalf("linux -Oz missing $lc$ canonical global:\n%s", irLinuxOz)
	}
	if strings.Contains(irLinuxOz, "__llgo_ro1") {
		t.Fatalf("linux -Oz must not emit Mach-O section:\n%s", irLinuxOz)
	}

	// 5. Windows COFF -Oz: emits COMDAT group for $lc$ canonical global.
	irWinOz, err := EmitIR(buildCGU(), backend.Options{Target: winSpec, OptLevel: backend.OptOz})
	if err != nil {
		t.Fatalf("EmitIR windows -Oz: %v", err)
	}
	if !strings.Contains(irWinOz, `= comdat any`) || !strings.Contains(irWinOz, `, comdat, align 1`) {
		t.Fatalf("windows -Oz missing COFF COMDAT on $lc$ canonical global:\n%s", irWinOz)
	}
}

func TestDarwinArm64DefaultFPNonLeafAndAsyncSafeOutline(t *testing.T) {
	darwinSpec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}
	linuxSpec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}

	cgu := lir.NewCGU("example.com/fpasync", 8)
	voidT := cgu.AddType(lir.PhysVoid, 0, 1)
	i64T := cgu.AddType(lir.PhysI64, 8, 8)
	ptrT := cgu.AddType(lir.PhysPtr, 8, 8)
	fMain := cgu.InternSrcFile("/work/main.go")
	fHelp := cgu.InternSrcFile("/work/help.go")

	cgu.Globals = append(cgu.Globals, lir.Global{
		Sym:     "example.com/fpasync.counter",
		TypeID:  i64T,
		Linkage: lir.LinkInternal,
		Align:   8,
	})
	cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/fpasync.callee",
		Linkage: lir.LinkExternal,
		Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: i64T}}, Results: []lir.TypeID{i64T}},
	})
	for _, sym := range []string{"__llgo.pm.gcPop", "__llgo.pm.gcWriteBarrierCheck", "__llgo.pm.coroFreeFrame", "__llgo.pm.gcAlloc"} {
		cgu.AddFunc(lir.FuncSpec{
			Sym:     sym,
			Linkage: lir.LinkExternal,
			Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: ptrT}}},
		})
	}

	// 1. Helper without AttrPreserveFPNonLeaf (like rtti.eq.*): gets frame-pointer=non-leaf on Darwin ARM64 only.
	fnEq := cgu.AddFunc(lir.FuncSpec{
		Sym:     "rtti.eq.example.com/fpasync.T",
		Linkage: lir.LinkOnceODR,
		Vis:     lir.VisHidden,
		Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: i64T}}, Results: []lir.TypeID{i64T}},
	})
	bEq := fnEq.NewBlock()
	ex := bEq.AddValue(lir.OpParam, i64T, 0, "x")
	bEq.Set(lir.BlockRet, []lir.ValueID{ex.ID}, nil)

	// 2. AsyncUnwind + AttrUWTableSync function accessing ONLY stack alloca, static global, and swiftself:
	//    provably non-faulting -> outlinable with .loc anchors on calls.
	fnSafe := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/fpasync.SafeCall",
		Linkage: lir.LinkExternal,
		Attr:    lir.AttrUWTableSync,
		Sig: lir.FuncSig{
			Params:  []lir.ParamSpec{{TypeID: ptrT, Attr: lir.ParamSwiftSelf}},
			Results: []lir.TypeID{i64T},
		},
	})
	bSafe := fnSafe.NewBlock()
	tlsP := bSafe.AddValue(lir.OpParam, ptrT, 0, "tls")
	slot := bSafe.AddValue(lir.OpStackAlloc, ptrT, 8, "")
	gAddr := bSafe.AddValue(lir.OpSymAddr, ptrT, 0, "example.com/fpasync.counter")
	gVal := bSafe.AddValue(lir.OpLoad, i64T, 8, "", gAddr.ID)
	tlsField := bSafe.AddValue(lir.OpFieldPtr, ptrT, 16, "", tlsP.ID)
	tlsVal := bSafe.AddValue(lir.OpLoad, i64T, 8, "", tlsField.ID)
	_ = bSafe.AddValue(lir.OpStore, voidT, 8, "", slot.ID, tlsVal.ID)
	sum := bSafe.AddValue(lir.OpIAdd, i64T, 0, "", gVal.ID, tlsVal.ID)
	call := bSafe.AddValue(lir.OpCall, i64T, 0, "example.com/fpasync.callee", sum.ID)
	call.SetLoc(lir.SrcLoc{FileIdx: fMain, Line: 25})
	bSafe.Set(lir.BlockRet, []lir.ValueID{call.ID}, nil)

	// 3. AsyncUnwind + AttrUWTableSync function loading from arbitrary param pointer:
	//    potentially faulting -> MUST retain nooutline.
	fnFault := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/fpasync.FaultLoad",
		Linkage: lir.LinkExternal,
		Attr:    lir.AttrUWTableSync,
		Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: ptrT}}, Results: []lir.TypeID{i64T}},
	})
	bFault := fnFault.NewBlock()
	fp := bFault.AddValue(lir.OpParam, ptrT, 0, "p")
	fv := bFault.AddValue(lir.OpLoad, i64T, 8, "", fp.ID)
	fv.SetLoc(lir.SrcLoc{FileIdx: fMain, Line: 40})
	bFault.Set(lir.BlockRet, []lir.ValueID{fv.ID}, nil)

	// 4. Function calling inlined preserve_mostcc GC/coro glue vs __llgo.pm.gcAlloc.
	fnGlue := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/fpasync.GlueAndAlloc",
		Linkage: lir.LinkExternal,
		Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: ptrT}}},
	})
	bGlue := fnGlue.NewBlock()
	gp := bGlue.AddValue(lir.OpParam, ptrT, 0, "p")
	for _, sym := range []string{"__llgo.pm.gcPop", "__llgo.pm.gcWriteBarrierCheck", "__llgo.pm.coroFreeFrame"} {
		c := bGlue.AddValue(lir.OpCall, voidT, 0, sym, gp.ID)
		c.SetLoc(lir.SrcLoc{FileIdx: fHelp, Line: 10})
		c.SetInlSite(1)
	}
	ca := bGlue.AddValue(lir.OpCall, voidT, 0, "__llgo.pm.gcAlloc", gp.ID)
	ca.SetLoc(lir.SrcLoc{FileIdx: fHelp, Line: 20})
	ca.SetInlSite(2)
	bGlue.Set(lir.BlockRet, nil, nil)

	cgu.Debug = &lir.DebugInfo{
		Producer: "LLGo", UnitName: cgu.ID, Triple: darwinSpec.Triple,
		GOOS: "darwin", GOARCH: "arm64", AddrSize: 8, DWARFVersion: 4,
		Files: []string{"/work/main.go", "/work/help.go"},
		Subprograms: []lir.DebugSubprogram{
			{Sym: "example.com/fpasync.SafeCall", Name: "example.com/fpasync.SafeCall", IsDefined: true, Loc: lir.SrcLoc{FileIdx: fMain, Line: 20}, Line: 20},
			{Sym: "example.com/fpasync.FaultLoad", Name: "example.com/fpasync.FaultLoad", IsDefined: true, Loc: lir.SrcLoc{FileIdx: fMain, Line: 39}, Line: 39},
			{
				Sym: "example.com/fpasync.GlueAndAlloc", Name: "example.com/fpasync.GlueAndAlloc", IsDefined: true,
				Loc: lir.SrcLoc{FileIdx: fMain, Line: 50}, Line: 50,
				InlSites: []lir.DebugInlSite{
					{CalleeSym: "example.com/fpasync.glueOnlyHelper", CalleeLoc: lir.SrcLoc{FileIdx: fHelp, Line: 8}, CallLoc: lir.SrcLoc{FileIdx: fMain, Line: 51}, Parent: -1, Line: 51},
					{CalleeSym: "example.com/fpasync.allocHelper", CalleeLoc: lir.SrcLoc{FileIdx: fHelp, Line: 18}, CallLoc: lir.SrcLoc{FileIdx: fMain, Line: 52}, Parent: -1, Line: 52},
				},
			},
		},
	}

	rtDarwin, err := resolveTarget(darwinSpec, 8)
	if err != nil {
		t.Fatal(err)
	}
	irDarwin, err := emitModuleIRLineTables(cgu, rtDarwin, backend.Options{
		Target:            darwinSpec,
		OptLevel:          backend.OptOz,
		AsyncUnwind:       true,
		DisableShrinkWrap: true,
	}, irCompat{enumNoOutline: true})
	if err != nil {
		t.Fatalf("emitModuleIRLineTables darwin: %v", err)
	}

	attrByID := make(map[string]string)
	for _, line := range strings.Split(irDarwin, "\n") {
		if rest, ok := strings.CutPrefix(line, "attributes #"); ok {
			if id, body, ok := strings.Cut(rest, " = "); ok {
				attrByID["#"+id] = body
			}
		}
	}
	attrsFor := func(ir string, amap map[string]string, sym string) string {
		t.Helper()
		for _, line := range strings.Split(ir, "\n") {
			if strings.HasPrefix(line, "define ") && strings.Contains(line, `"`+sym+`"`) {
				if idx := strings.LastIndex(line, " #"); idx >= 0 {
					id := strings.Fields(line[idx+1:])[0]
					return amap[id]
				}
				return ""
			}
		}
		t.Fatalf("missing define for %s", sym)
		return ""
	}

	if got := attrsFor(irDarwin, attrByID, "rtti.eq.example.com/fpasync.T"); !strings.Contains(got, `"frame-pointer"="non-leaf"`) {
		t.Fatalf("darwin/arm64 rtti.eq missing default frame-pointer=non-leaf: %s", got)
	}
	if got := attrsFor(irDarwin, attrByID, "example.com/fpasync.SafeCall"); strings.Contains(got, "nooutline") {
		t.Fatalf("SafeCall (only stack/global/swiftself memops) should be outlinable: %s", got)
	}
	if body := ExtractFuncIR(irDarwin, "example.com/fpasync.SafeCall"); !strings.Contains(body, "asm sideeffect") {
		t.Fatalf("SafeCall missing .loc anchor before call:\n%s", body)
	}
	if got := attrsFor(irDarwin, attrByID, "example.com/fpasync.FaultLoad"); !strings.Contains(got, "nooutline") {
		t.Fatalf("FaultLoad (arbitrary pointer load under AsyncUnwind) must keep nooutline: %s", got)
	}
	if strings.Contains(irDarwin, "example.com/fpasync.glueOnlyHelper") {
		t.Fatalf("lineTableOnly unexpectedly kept inlinedAt for preserve_mostcc GC/coro glue:\n%s", irDarwin)
	}
	if !strings.Contains(irDarwin, "example.com/fpasync.allocHelper") {
		t.Fatalf("lineTableOnly missing inlinedAt for __llgo.pm.gcAlloc:\n%s", irDarwin)
	}

	// Verify Linux amd64 does NOT force frame-pointer=non-leaf on rtti.eq.*.
	irLinux, err := EmitIR(cgu, backend.Options{Target: linuxSpec, OptLevel: backend.OptO2})
	if err != nil {
		t.Fatalf("EmitIR linux: %v", err)
	}
	linuxAttrs := make(map[string]string)
	for _, line := range strings.Split(irLinux, "\n") {
		if rest, ok := strings.CutPrefix(line, "attributes #"); ok {
			if id, body, ok := strings.Cut(rest, " = "); ok {
				linuxAttrs["#"+id] = body
			}
		}
	}
	if got := attrsFor(irLinux, linuxAttrs, "rtti.eq.example.com/fpasync.T"); strings.Contains(got, `"frame-pointer"="non-leaf"`) {
		t.Fatalf("linux/amd64 rtti.eq must not force frame-pointer=non-leaf: %s", got)
	}
}

// TestLineTableOnlyInlinableGlueCallPassesLLVMVerifier guards against LLVM's
// Verifier stripping module debug info ("inlinable function call in a function
// with debug info must have a !dbg location") when a caller with a DISubprogram
// calls a same-module inlinable non-stack runtime glue helper in lineTableOnly
// mode (both line-0 synthesized __llgo.pm.* helpers and line-bearing runtime.*
// helpers defined in package runtime).
func TestLineTableOnlyInlinableGlueCallPassesLLVMVerifier(t *testing.T) {
	darwinSpec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}
	cgu := lir.NewCGU("example.com/dbgver", 8)
	voidT := cgu.AddType(lir.PhysVoid, 0, 1)
	ptrT := cgu.AddType(lir.PhysPtr, 8, 8)
	fMain := cgu.InternSrcFile("/work/main.go")
	fRT := cgu.InternSrcFile("/work/runtime_wb.go")

	cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/dbgver.sink",
		Linkage: lir.LinkExternal,
		Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: ptrT}}},
	})

	// 1. Defined inlinable __llgo.pm.gcDelCheck with line-0 DebugSubprogram.
	fnDel := cgu.AddFunc(lir.FuncSpec{
		Sym:     "__llgo.pm.gcDelCheck",
		Linkage: lir.LinkOnceODR,
		Vis:     lir.VisHidden,
		Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: ptrT}}},
	})
	bDel := fnDel.NewBlock()
	bDel.Set(lir.BlockRet, nil, nil)

	// 2. Defined inlinable runtime.gcWriteBarrier with a real source line.
	fnWB := cgu.AddFunc(lir.FuncSpec{
		Sym:     "runtime.gcWriteBarrier",
		Linkage: lir.LinkExternal,
		Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: ptrT}, {TypeID: ptrT}}},
	})
	bWB := fnWB.NewBlock()
	bWB.Set(lir.BlockRet, nil, nil)

	// 3. Caller with DebugSubprogram calling both inlinable glue helpers + sink.
	fnMain := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/dbgver.Caller",
		Linkage: lir.LinkExternal,
		Attr:    lir.AttrNoInline,
		Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: ptrT}}},
	})
	bMain := fnMain.NewBlock()
	p := bMain.AddValue(lir.OpParam, ptrT, 0, "p")
	c1 := bMain.AddValue(lir.OpCall, voidT, 0, "__llgo.pm.gcDelCheck", p.ID)
	c1.SetLoc(lir.SrcLoc{FileIdx: fMain, Line: 21})
	c2 := bMain.AddValue(lir.OpCall, voidT, 0, "runtime.gcWriteBarrier", p.ID, p.ID)
	c2.SetLoc(lir.SrcLoc{FileIdx: fMain, Line: 22})
	c3 := bMain.AddValue(lir.OpCall, voidT, 0, "example.com/dbgver.sink", p.ID)
	c3.SetLoc(lir.SrcLoc{FileIdx: fMain, Line: 23})
	bMain.Set(lir.BlockRet, nil, nil)

	cgu.Debug = &lir.DebugInfo{
		Producer: "LLGo", UnitName: cgu.ID, Triple: darwinSpec.Triple,
		GOOS: "darwin", GOARCH: "arm64", AddrSize: 8, DWARFVersion: 4,
		Files: []string{"/work/main.go", "/work/runtime_wb.go"},
		Subprograms: []lir.DebugSubprogram{
			{Sym: "__llgo.pm.gcDelCheck", Name: "__llgo.pm.gcDelCheck", IsDefined: true, Line: 0},
			{Sym: "runtime.gcWriteBarrier", Name: "runtime.gcWriteBarrier", IsDefined: true, Loc: lir.SrcLoc{FileIdx: fRT, Line: 10}, Line: 10},
			{Sym: "example.com/dbgver.Caller", Name: "example.com/dbgver.Caller", IsDefined: true, Loc: lir.SrcLoc{FileIdx: fMain, Line: 20}, Line: 20},
		},
	}

	rt, err := resolveTarget(darwinSpec, 8)
	if err != nil {
		t.Fatal(err)
	}
	be, err := New(Config{})
	if err != nil {
		t.Fatalf("llvm.New: %v", err)
	}
	defer be.Close()
	if be.ClangPath() == "" {
		return
	}
	compat := irCompat{
		legacyNoCapture: be.useLegacyNoCapture(),
		enumNoOutline:   be.useEnumNoOutline(),
	}
	irLT, err := emitModuleIRLineTables(cgu, rt, backend.Options{Target: darwinSpec, OptLevel: backend.OptOz}, compat)
	if err != nil {
		t.Fatalf("emitModuleIRLineTables: %v", err)
	}
	if strings.Contains(ExtractFuncIR(irLT, "__llgo.pm.gcDelCheck"), "!dbg") {
		t.Fatalf("lineTableOnly must omit line-0 DISubprogram on __llgo.pm.gcDelCheck:\n%s", irLT)
	}
	_, stderr, err := be.CompileIRToAsm(context.Background(), irLT, backend.Options{Target: darwinSpec, OptLevel: backend.OptOz})
	if err != nil {
		if strings.Contains(stderr, "No available targets are compatible with triple") {
			t.Skipf("clang lacks darwin/arm64 target: %s", stderr)
		}
		t.Fatalf("CompileIRToAsm failed: %v\n%s", err, stderr)
	}
	if strings.Contains(stderr, "ignoring invalid debug info") {
		t.Fatalf("LLVM stripped debug info due to invalid call location:\n%s\nIR:\n%s", stderr, irLT)
	}
	obj, _, err := be.compileWithClang(irLT, rt, backend.Options{Target: darwinSpec, OptLevel: backend.OptOz, EmitObject: true})
	if err != nil {
		t.Fatalf("compileWithClang: %v", err)
	}
	recs, err := objpcln.ExtractFromBytes(obj, objpcln.FormatMachO, 8, cgu)
	if err != nil {
		t.Fatalf("objpcln.ExtractFromBytes: %v", err)
	}
	found23 := false
	for _, r := range recs {
		if r.OrigSym == "example.com/dbgver.Caller" {
			for _, le := range r.Lines {
				if le.Line == 23 {
					found23 = true
				}
			}
		}
	}
	if !found23 {
		t.Fatalf("example.com/dbgver.Caller lost line 23 in extracted PCLN: %+v", recs)
	}
}

func TestOutlineLocAnchorsInterveningLocAndInlinedCalls(t *testing.T) {
	darwinSpec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}
	cgu := lir.NewCGU("example.com/anchor", 8)
	voidT := cgu.AddType(lir.PhysVoid, 0, 1)
	i64T := cgu.AddType(lir.PhysI64, 8, 8)
	ptrT := cgu.AddType(lir.PhysPtr, 8, 8)
	fMain := cgu.InternSrcFile("/work/main.go")
	fHelp := cgu.InternSrcFile("/work/help.go")

	cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/anchor.sink",
		Linkage: lir.LinkExternal,
		Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: i64T}}, Results: []lir.TypeID{i64T}},
	})
	cgu.AddFunc(lir.FuncSpec{
		Sym:     "runtime.ehPersonality",
		Linkage: lir.LinkExternal,
		Sig:     lir.FuncSig{Results: []lir.TypeID{i64T}},
	})

	// 1. call@L1 -> unanchored inst@L2 (OpInlineAsm) -> call@L1 must emit a
	//    fresh .loc barrier before the second call@L1 (regression for tracking
	//    lastInstLoc rather than lastAnchorLoc).
	fnInter := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/anchor.InterveningLoc",
		Linkage: lir.LinkExternal,
		Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: i64T}}, Results: []lir.TypeID{i64T}},
	})
	bInter := fnInter.NewBlock()
	ix := bInter.AddValue(lir.OpParam, i64T, 0, "x")
	ic1 := bInter.AddValue(lir.OpCall, i64T, 0, "example.com/anchor.sink", ix.ID)
	ic1.SetLoc(lir.SrcLoc{FileIdx: fMain, Line: 11})
	iasm := bInter.AddValue(lir.OpInlineAsm, voidT, 0, "nop\x00")
	iasm.SetLoc(lir.SrcLoc{FileIdx: fMain, Line: 12})
	ic3 := bInter.AddValue(lir.OpCall, i64T, 0, "example.com/anchor.sink", ic1.ID)
	ic3.SetLoc(lir.SrcLoc{FileIdx: fMain, Line: 11})
	bInter.Set(lir.BlockRet, []lir.ValueID{ic3.ID}, nil)

	// 2. call@L1 -> unanchored inst@L2 (OpInlineAsm) -> invoke@L1 must emit a
	//    fresh .loc barrier before the invoke terminator.
	fnInv := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/anchor.InterveningInvoke",
		Linkage: lir.LinkExternal,
		Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: i64T}}, Results: []lir.TypeID{i64T}},
	})
	bInv0ID := fnInv.AddBlock()
	bInvNormID := fnInv.AddBlock()
	bInvUnwID := fnInv.AddBlock()
	bInv0 := fnInv.Block(bInv0ID)
	bInvNorm := fnInv.Block(bInvNormID)
	bInvUnw := fnInv.Block(bInvUnwID)
	vx := bInv0.AddValue(lir.OpParam, i64T, 0, "x")
	vc1 := bInv0.AddValue(lir.OpCall, i64T, 0, "example.com/anchor.sink", vx.ID)
	vc1.SetLoc(lir.SrcLoc{FileIdx: fMain, Line: 21})
	vasm := bInv0.AddValue(lir.OpInlineAsm, voidT, 0, "nop\x00")
	vasm.SetLoc(lir.SrcLoc{FileIdx: fMain, Line: 22})
	vc3 := bInv0.AddValue(lir.OpCall, i64T, 0, "example.com/anchor.sink", vc1.ID)
	vc3.SetLoc(lir.SrcLoc{FileIdx: fMain, Line: 21})
	bInv0.Set(lir.BlockInvoke, []lir.ValueID{vc3.ID}, []lir.BlockID{bInvNormID, bInvUnwID})
	bInvNorm.Set(lir.BlockRet, []lir.ValueID{vc3.ID}, nil)
	lp := bInvUnw.AddValue(lir.OpLandingPad, ptrT, 0, "runtime.ehPersonality")
	_ = bInvUnw.AddValue(lir.OpResume, voidT, 0, "", lp.ID)
	bInvUnw.Set(lir.BlockUnreachable, nil, nil)

	// 3. Consecutive inlined calls at the same locID before non-ret work must reuse
	//    the post-call anchor of the first call as the pre-call barrier of the second
	//    (3 total anchors, not 4).
	fnConsecInl := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/anchor.ConsecInlined",
		Linkage: lir.LinkExternal,
		Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: i64T}}, Results: []lir.TypeID{i64T}},
	})
	bConsec := fnConsecInl.NewBlock()
	cx := bConsec.AddValue(lir.OpParam, i64T, 0, "x")
	cc1 := bConsec.AddValue(lir.OpCall, i64T, 0, "example.com/anchor.sink", cx.ID)
	cc1.SetLoc(lir.SrcLoc{FileIdx: fHelp, Line: 5})
	cc1.SetInlSite(1)
	cc2 := bConsec.AddValue(lir.OpCall, i64T, 0, "example.com/anchor.sink", cc1.ID)
	cc2.SetLoc(lir.SrcLoc{FileIdx: fHelp, Line: 5})
	cc2.SetInlSite(1)
	csum := bConsec.AddValue(lir.OpIAdd, i64T, 0, "", cc1.ID, cc2.ID)
	bConsec.Set(lir.BlockRet, []lir.ValueID{csum.ID}, nil)

	// 4. Tail-positioned inlined call directly before BlockRet skips post-call anchor
	//    so tail-call optimization is not blocked.
	fnTailInl := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/anchor.TailInlined",
		Linkage: lir.LinkExternal,
		Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: i64T}}, Results: []lir.TypeID{i64T}},
	})
	bTail := fnTailInl.NewBlock()
	tx := bTail.AddValue(lir.OpParam, i64T, 0, "x")
	tc := bTail.AddValue(lir.OpCall, i64T, 0, "example.com/anchor.sink", tx.ID)
	tc.SetLoc(lir.SrcLoc{FileIdx: fHelp, Line: 8})
	tc.SetInlSite(1)
	bTail.Set(lir.BlockRet, []lir.ValueID{tc.ID}, nil)

	cgu.Debug = &lir.DebugInfo{
		Producer: "LLGo", UnitName: cgu.ID, Triple: darwinSpec.Triple,
		GOOS: "darwin", GOARCH: "arm64", AddrSize: 8, DWARFVersion: 4,
		Files: []string{"/work/main.go", "/work/help.go"},
		Subprograms: []lir.DebugSubprogram{
			{Sym: "example.com/anchor.InterveningLoc", Name: "example.com/anchor.InterveningLoc", IsDefined: true, Loc: lir.SrcLoc{FileIdx: fMain, Line: 10}, Line: 10},
			{Sym: "example.com/anchor.InterveningInvoke", Name: "example.com/anchor.InterveningInvoke", IsDefined: true, Loc: lir.SrcLoc{FileIdx: fMain, Line: 20}, Line: 20},
			{
				Sym: "example.com/anchor.ConsecInlined", Name: "example.com/anchor.ConsecInlined", IsDefined: true,
				Loc: lir.SrcLoc{FileIdx: fMain, Line: 30}, Line: 30,
				InlSites: []lir.DebugInlSite{{
					CalleeSym: "example.com/anchor.helper",
					CalleeLoc: lir.SrcLoc{FileIdx: fHelp, Line: 4},
					CallLoc:   lir.SrcLoc{FileIdx: fMain, Line: 31},
					Parent:    -1, Line: 31,
				}},
			},
			{
				Sym: "example.com/anchor.TailInlined", Name: "example.com/anchor.TailInlined", IsDefined: true,
				Loc: lir.SrcLoc{FileIdx: fMain, Line: 40}, Line: 40,
				InlSites: []lir.DebugInlSite{{
					CalleeSym: "example.com/anchor.tailHelper",
					CalleeLoc: lir.SrcLoc{FileIdx: fHelp, Line: 7},
					CallLoc:   lir.SrcLoc{FileIdx: fMain, Line: 41},
					Parent:    -1, Line: 41,
				}},
			},
		},
	}

	rt, err := resolveTarget(darwinSpec, 8)
	if err != nil {
		t.Fatal(err)
	}
	irLT, err := emitModuleIRLineTables(cgu, rt, backend.Options{Target: darwinSpec, OptLevel: backend.OptOz}, irCompat{enumNoOutline: true})
	if err != nil {
		t.Fatalf("emitModuleIRLineTables: %v", err)
	}

	interIR := ExtractFuncIR(irLT, "example.com/anchor.InterveningLoc")
	if n := strings.Count(interIR, `asm sideeffect "/*`); n != 2 {
		t.Fatalf("InterveningLoc (call@L1 -> asm@L2 -> call@L1) want 2 .loc anchors, got %d:\n%s", n, interIR)
	}

	invIR := ExtractFuncIR(irLT, "example.com/anchor.InterveningInvoke")
	invEntry, _, ok := strings.Cut(invIR, "\nb1:")
	if !ok {
		t.Fatalf("InterveningInvoke missing b1 label:\n%s", invIR)
	}
	if n := strings.Count(invEntry, `asm sideeffect "/*`); n != 2 {
		t.Fatalf("InterveningInvoke entry (call@L1 -> asm@L2 -> invoke@L1) want 2 .loc anchors, got %d:\n%s", n, invEntry)
	}

	consecIR := ExtractFuncIR(irLT, "example.com/anchor.ConsecInlined")
	if n := strings.Count(consecIR, `asm sideeffect "/*`); n != 3 {
		t.Fatalf("ConsecInlined (2 consecutive inlined calls at same loc) want 3 .loc anchors, got %d:\n%s", n, consecIR)
	}

	tailIR := ExtractFuncIR(irLT, "example.com/anchor.TailInlined")
	if n := strings.Count(tailIR, `asm sideeffect "/*`); n != 1 {
		t.Fatalf("TailInlined (inlined call directly before ret) want 1 .loc anchor, got %d:\n%s", n, tailIR)
	}
	callIdx := strings.Index(tailIR, `call i64 @"example.com/anchor.sink"`)
	asmIdx := strings.Index(tailIR, "asm sideeffect")
	retIdx := strings.Index(tailIR, "ret i64")
	if asmIdx < 0 || callIdx < asmIdx || retIdx < callIdx || strings.Contains(tailIR[callIdx:retIdx], "asm sideeffect") {
		t.Fatalf("TailInlined must place anchor before call and nothing between call and ret:\n%s", tailIR)
	}
}
