package llvm

import (
	"bytes"
	"debug/macho"
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/objpcln"
	"github.com/xgo-dev/llgo/target"
)

func TestEmitMinSizeUnnamedAddrAndELFSections(t *testing.T) {
	cgu := lir.NewCGU("example.com/sizeir", 8)
	voidT := cgu.AddType(lir.PhysVoid, 0, 1)
	i8T := cgu.AddType(lir.PhysI8, 1, 1)
	arr4T := cgu.AddArrayType(i8T, 4)

	// Immutable byte-payload globals that SHOULD get unnamed_addr.
	for _, sym := range []string{
		"rtti.name.0123456789abcdef01234567",
		"rtti.type.Foo$gcdata",
		"example.com/sizeir.S$strdata",
		"example.com/sizeir.$str.0",
	} {
		cgu.Globals = append(cgu.Globals, lir.Global{
			Sym:     sym,
			TypeID:  arr4T,
			Linkage: lir.LinkOnceODR,
			Vis:     lir.VisHidden,
			Const:   true,
			Align:   1,
			Data:    []byte("abcd"),
		})
	}
	// Identity-sensitive RTTI globals that MUST NOT get unnamed_addr.
	for _, sym := range []string{
		"rtti.type.example.com_sizeir.T",
		"rtti.itab.I.T",
	} {
		cgu.Globals = append(cgu.Globals, lir.Global{
			Sym:     sym,
			TypeID:  arr4T,
			Linkage: lir.LinkOnceODR,
			Vis:     lir.VisHidden,
			Const:   true,
			Align:   8,
			Data:    []byte("wxyz"),
		})
	}

	fn := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/sizeir.Small",
		Linkage: lir.LinkInternal,
		Vis:     lir.VisHidden,
		Attr:    lir.AttrCold | lir.AttrOptSize | lir.AttrMinSize | lir.AttrNoUnwind,
		Sig:     lir.FuncSig{Results: nil},
	})
	b0 := fn.AddBlock()
	_ = voidT
	fn.SetBlock(b0, lir.BlockRet, nil, nil)

	darwinSpec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}
	ir, err := EmitIR(cgu, backend.Options{Target: darwinSpec, OptLevel: backend.OptO2})
	if err != nil {
		t.Fatalf("EmitIR: %v", err)
	}

	for _, want := range []string{
		`@"rtti.name.0123456789abcdef01234567" = linkonce_odr hidden unnamed_addr constant`,
		`@"rtti.type.Foo$gcdata" = linkonce_odr hidden unnamed_addr constant`,
		`@"example.com/sizeir.S$strdata" = linkonce_odr hidden unnamed_addr constant`,
		`@"example.com/sizeir.$str.0" = linkonce_odr hidden unnamed_addr constant`,
		`@"rtti.type.example.com_sizeir.T" = linkonce_odr hidden constant`,
		`@"rtti.itab.I.T" = linkonce_odr hidden constant`,
	} {
		if !strings.Contains(ir, want) {
			t.Fatalf("missing %q in emitted IR:\n%s", want, ir)
		}
	}
	if !strings.Contains(ir, "optsize") || !strings.Contains(ir, "minsize") || !strings.Contains(ir, "cold") || !strings.Contains(ir, "nounwind") {
		t.Fatalf("missing size/cold/nounwind attrs on Small:\n%s", ir)
	}

	// Verify ELF targets pass -ffunction-sections -fdata-sections and Darwin does not.
	be := &Backend{}
	linuxSpec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	rtLinux, err := resolveTarget(linuxSpec, 8)
	if err != nil {
		t.Fatal(err)
	}
	elfArgs, err := be.buildClangBaseArgs(rtLinux, backend.Options{Target: linuxSpec, OptLevel: backend.OptO2})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(elfArgs, "-ffunction-sections") || !slices.Contains(elfArgs, "-fdata-sections") {
		t.Fatalf("ELF clang args missing section flags: %v", elfArgs)
	}

	rtDarwin, err := resolveTarget(darwinSpec, 8)
	if err != nil {
		t.Fatal(err)
	}
	darwinArgs, err := be.buildClangBaseArgs(rtDarwin, backend.Options{Target: darwinSpec, OptLevel: backend.OptO2})
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(darwinArgs, "-ffunction-sections") || slices.Contains(darwinArgs, "-fdata-sections") {
		t.Fatalf("Darwin clang args should not include ELF section flags: %v", darwinArgs)
	}
	if slices.Contains(darwinArgs, "-enable-machine-outliner=always") {
		t.Fatalf("Darwin -O2 args must not force MachineOutliner: %v", darwinArgs)
	}
	if slices.Contains(darwinArgs, "-fmerge-functions") {
		t.Fatalf("Darwin -O2 args must not enable -fmerge-functions: %v", darwinArgs)
	}
	darwinOsArgs, err := be.buildClangBaseArgs(rtDarwin, backend.Options{Target: darwinSpec, OptLevel: backend.OptOs})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(darwinOsArgs, "-enable-machine-outliner=always") {
		t.Fatalf("Darwin arm64 -Os args missing -enable-machine-outliner=always: %v", darwinOsArgs)
	}
	if slices.Contains(darwinOsArgs, "-fmerge-functions") {
		t.Fatalf("Darwin arm64 -Os args must not enable -fmerge-functions: %v", darwinOsArgs)
	}
	darwinOzArgs, err := be.buildClangBaseArgs(rtDarwin, backend.Options{Target: darwinSpec, OptLevel: backend.OptOz})
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(darwinOzArgs, "-fmerge-functions") {
		t.Fatalf("Darwin arm64 -Oz args must not enable -fmerge-functions: %v", darwinOzArgs)
	}
}

func TestEmitFramePointerNonLeafSelectiveNoOutlineAndLineTableInlStrip(t *testing.T) {
	darwinSpec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}
	cgu := lir.NewCGU("example.com/osir", 8)
	voidT := cgu.AddType(lir.PhysVoid, 0, 1)
	i64T := cgu.AddType(lir.PhysI64, 8, 8)
	ptrT := cgu.AddType(lir.PhysPtr, 8, 8)
	fMain := cgu.InternSrcFile("/work/main.go")
	fHelp := cgu.InternSrcFile("/work/help.go")

	cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/osir.extCall",
		Linkage: lir.LinkExternal,
		Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: i64T}}, Results: []lir.TypeID{i64T}},
	})
	cgu.AddFunc(lir.FuncSpec{
		Sym:     "runtime.gcWriteBarrier",
		Linkage: lir.LinkExternal,
		Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: ptrT}, {TypeID: ptrT}}},
	})
	cgu.AddFunc(lir.FuncSpec{
		Sym:     "runtime.gopanic",
		Linkage: lir.LinkExternal,
		Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: ptrT}}},
	})

	// 1. Normal returning function with an inlined pure arithmetic op + inlined gcWriteBarrier
	//    (neither should emit inlinedAt in lineTableOnly, and function should NOT force nooutline at -Os).
	fnLeaf := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/osir.NormalLeaf",
		Linkage: lir.LinkExternal,
		Attr:    lir.AttrPreserveFPNonLeaf,
		Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: i64T}, {TypeID: ptrT}}, Results: []lir.TypeID{i64T}},
	})
	b0 := fnLeaf.NewBlock()
	argX := b0.AddValue(lir.OpParam, i64T, 0, "x")
	argPtr := b0.AddValue(lir.OpParam, ptrT, 1, "p")
	c1 := b0.AddValue(lir.OpConstInt, i64T, 1, "")
	add := b0.AddValue(lir.OpIAdd, i64T, 0, "", argX.ID, c1.ID)
	add.SetLoc(lir.SrcLoc{FileIdx: fHelp, Line: 7})
	add.SetInlSite(1)
	wb := b0.AddValue(lir.OpCall, voidT, 0, "runtime.gcWriteBarrier", argPtr.ID, argPtr.ID)
	wb.AddFlags(lir.FlagNoUnwind)
	wb.SetLoc(lir.SrcLoc{FileIdx: fHelp, Line: 8})
	wb.SetInlSite(1)
	b0.Set(lir.BlockRet, []lir.ValueID{add.ID}, nil)

	// 2. Function with an inlined real external call: MUST retain inlinedAt in lineTableOnly
	//    and MUST keep nooutline at -Os to protect DW_TAG_inlined_subroutine ranges.
	fnInlCall := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/osir.WithInlCall",
		Linkage: lir.LinkExternal,
		Attr:    lir.AttrPreserveFPNonLeaf,
		Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: i64T}}, Results: []lir.TypeID{i64T}},
	})
	bc := fnInlCall.NewBlock()
	px := bc.AddValue(lir.OpParam, i64T, 0, "x")
	call := bc.AddValue(lir.OpCall, i64T, 0, "example.com/osir.extCall", px.ID)
	call.SetLoc(lir.SrcLoc{FileIdx: fHelp, Line: 22})
	call.SetInlSite(1)
	bc.Set(lir.BlockRet, []lir.ValueID{call.ID}, nil)

	// 3. Direct gopanic caller: MUST keep nooutline at -Os.
	fnPanic := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/osir.DirectPanic",
		Linkage: lir.LinkExternal,
		Attr:    lir.AttrPreserveFP,
		Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: ptrT}}},
	})
	bp := fnPanic.NewBlock()
	pp := bp.AddValue(lir.OpParam, ptrT, 0, "e")
	pc := bp.AddValue(lir.OpCall, voidT, 0, "runtime.gopanic", pp.ID)
	pc.SetLoc(lir.SrcLoc{FileIdx: fMain, Line: 44})
	bp.Set(lir.BlockRet, nil, nil)

	cgu.Debug = &lir.DebugInfo{
		Producer: "LLGo", UnitName: cgu.ID, Triple: darwinSpec.Triple,
		GOOS: "darwin", GOARCH: "arm64", AddrSize: 8, DWARFVersion: 4,
		Files: []string{"/work/main.go", "/work/help.go"},
		Subprograms: []lir.DebugSubprogram{
			{
				Sym: fnLeaf.Spec.Sym, Name: fnLeaf.Spec.Sym, IsDefined: true,
				Loc: lir.SrcLoc{FileIdx: fMain, Line: 10}, Line: 10,
				InlSites: []lir.DebugInlSite{{
					CalleeSym: "example.com/osir.leafHelper",
					CalleeLoc: lir.SrcLoc{FileIdx: fHelp, Line: 5},
					CallLoc:   lir.SrcLoc{FileIdx: fMain, Line: 12},
					Parent:    -1, Line: 12,
				}},
			},
			{
				Sym: fnInlCall.Spec.Sym, Name: fnInlCall.Spec.Sym, IsDefined: true,
				Loc: lir.SrcLoc{FileIdx: fMain, Line: 20}, Line: 20,
				InlSites: []lir.DebugInlSite{{
					CalleeSym: "example.com/osir.callHelper",
					CalleeLoc: lir.SrcLoc{FileIdx: fHelp, Line: 20},
					CallLoc:   lir.SrcLoc{FileIdx: fMain, Line: 25},
					Parent:    -1, Line: 25,
				}},
			},
			{
				Sym: fnPanic.Spec.Sym, Name: fnPanic.Spec.Sym, IsDefined: true,
				Loc: lir.SrcLoc{FileIdx: fMain, Line: 40}, Line: 40,
			},
		},
	}

	rt, err := resolveTarget(darwinSpec, 8)
	if err != nil {
		t.Fatal(err)
	}
	irLT, err := emitModuleIRLineTables(cgu, rt, backend.Options{Target: darwinSpec, OptLevel: backend.OptOs}, irCompat{enumNoOutline: true})
	if err != nil {
		t.Fatalf("emitModuleIRLineTables(-Os): %v", err)
	}
	if !strings.Contains(irLT, `"frame-pointer"="non-leaf"`) || !strings.Contains(irLT, `"frame-pointer"="all"`) {
		t.Fatalf("expected both frame-pointer=non-leaf and frame-pointer=all:\n%s", irLT)
	}
	// Pure inlined leafHelper (add + gcWriteBarrier only) must not emit DISubprogram in lineTableOnly.
	if strings.Contains(irLT, "example.com/osir.leafHelper") {
		t.Fatalf("lineTableOnly unexpectedly emitted inlinedAt metadata for non-call leafHelper:\n%s", irLT)
	}
	// Inlined real external call must retain callHelper inlinedAt chain.
	if !strings.Contains(irLT, "example.com/osir.callHelper") {
		t.Fatalf("lineTableOnly missing inlinedAt metadata for real callHelper:\n%s", irLT)
	}
	// Under -Os lineTableOnly on Darwin ARM64 (outliner target), zero-byte .loc
	// anchors protect stack-visible calls and inlined ranges without forcing
	// function-level nooutline. Full -g DebugInfo mode still preserves nooutline.
	attrByID := make(map[string]string)
	for _, line := range strings.Split(irLT, "\n") {
		if strings.HasPrefix(line, "attributes #") {
			if eq := strings.Index(line, " = "); eq > 0 {
				attrByID[line[len("attributes "):eq]] = line[eq+3:]
			}
		}
	}
	checkNoOutline := func(ir string, attrs map[string]string, sym string, want bool) {
		t.Helper()
		for _, line := range strings.Split(ir, "\n") {
			if strings.HasPrefix(line, "define ") && strings.Contains(line, `"`+sym+`"`) {
				idx := strings.Index(line, " #")
				if idx < 0 {
					t.Fatalf("missing attr group on %s: %s", sym, line)
				}
				rest := line[idx+1:]
				if sp := strings.IndexByte(rest, ' '); sp > 0 {
					rest = rest[:sp]
				}
				got := strings.Contains(attrs[rest], "nooutline")
				if got != want {
					t.Fatalf("%s nooutline = %v, want %v (attrs %s = %s)", sym, got, want, rest, attrs[rest])
				}
				return
			}
		}
		t.Fatalf("missing definition for %s", sym)
	}
	checkNoOutline(irLT, attrByID, "example.com/osir.NormalLeaf", false)
	checkNoOutline(irLT, attrByID, "example.com/osir.WithInlCall", false)
	checkNoOutline(irLT, attrByID, "example.com/osir.DirectPanic", false)

	leafIR := ExtractFuncIR(irLT, "example.com/osir.NormalLeaf")
	if strings.Contains(leafIR, "asm sideeffect") {
		t.Fatalf("NormalLeaf must not emit .loc anchors:\n%s", leafIR)
	}
	inlIR := ExtractFuncIR(irLT, "example.com/osir.WithInlCall")
	if n := strings.Count(inlIR, "asm sideeffect"); n != 1 {
		t.Fatalf("WithInlCall (inlined call directly before ret) must emit 1 pre-call .loc anchor without blocking tail-call position, got %d:\n%s", n, inlIR)
	}
	panicIR := ExtractFuncIR(irLT, "example.com/osir.DirectPanic")
	if !strings.Contains(panicIR, "asm sideeffect") {
		t.Fatalf("DirectPanic must emit .loc anchor before gopanic:\n%s", panicIR)
	}

	irDbg, err := EmitIR(cgu, backend.Options{Target: darwinSpec, OptLevel: backend.OptOs, DebugInfo: true})
	if err != nil {
		t.Fatalf("EmitIR(-Os -g): %v", err)
	}
	dbgAttrs := make(map[string]string)
	for _, line := range strings.Split(irDbg, "\n") {
		if strings.HasPrefix(line, "attributes #") {
			if eq := strings.Index(line, " = "); eq > 0 {
				dbgAttrs[line[len("attributes "):eq]] = line[eq+3:]
			}
		}
	}
	checkNoOutline(irDbg, dbgAttrs, "example.com/osir.NormalLeaf", false)
	checkNoOutline(irDbg, dbgAttrs, "example.com/osir.WithInlCall", true)
	checkNoOutline(irDbg, dbgAttrs, "example.com/osir.DirectPanic", true)
}

func TestEmitOsNoOutlinePreservesStackVisibleCallsAndTraps(t *testing.T) {
	darwinSpec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}
	cgu := lir.NewCGU("example.com/oscall", 8)
	voidT := cgu.AddType(lir.PhysVoid, 0, 1)
	i64T := cgu.AddType(lir.PhysI64, 8, 8)
	ptrT := cgu.AddType(lir.PhysPtr, 8, 8)
	fMain := cgu.InternSrcFile("/work/main.go")

	cgu.AddFunc(lir.FuncSpec{
		Sym:     "runtime.gcWriteBarrier",
		Linkage: lir.LinkExternal,
		Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: ptrT}, {TypeID: ptrT}}},
	})
	cgu.AddFunc(lir.FuncSpec{
		Sym:     "runtime.gcAllocNoScan",
		Linkage: lir.LinkExternal,
		Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: i64T}}, Results: []lir.TypeID{ptrT}},
	})
	cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/oscall.record",
		Linkage: lir.LinkExternal,
		Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: i64T}, {TypeID: i64T}, {TypeID: i64T}}, Results: []lir.TypeID{i64T}},
	})

	// 1. Pure leaf function (arithmetic + non-stack runtime glue + normal load):
	//    MUST stay outlinable (no nooutline) under -Os/-Oz.
	fnLeaf := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/oscall.NormalLeaf",
		Linkage: lir.LinkExternal,
		Attr:    lir.AttrPreserveFPNonLeaf,
		Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: i64T}, {TypeID: ptrT}}, Results: []lir.TypeID{i64T}},
	})
	bLeaf := fnLeaf.NewBlock()
	lx := bLeaf.AddValue(lir.OpParam, i64T, 0, "x")
	lp := bLeaf.AddValue(lir.OpParam, ptrT, 1, "p")
	ld := bLeaf.AddValue(lir.OpLoad, i64T, 0, "", lp.ID)
	add := bLeaf.AddValue(lir.OpIAdd, i64T, 0, "", lx.ID, ld.ID)
	wb := bLeaf.AddValue(lir.OpCall, voidT, 0, "runtime.gcWriteBarrier", lp.ID, lp.ID)
	wb.AddFlags(lir.FlagNoUnwind)
	bLeaf.Set(lir.BlockRet, []lir.ValueID{add.ID}, nil)

	// 2. Non-inlined direct call to runtime.gcAllocNoScan (even with FlagNoUnwind):
	//    MUST receive nooutline under -Os/-Oz to preserve MemProfile line numbers.
	fnAlloc := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/oscall.DirectAlloc",
		Linkage: lir.LinkExternal,
		Attr:    lir.AttrPreserveFPNonLeaf,
		Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: i64T}}, Results: []lir.TypeID{ptrT}},
	})
	bAlloc := fnAlloc.NewBlock()
	sz := bAlloc.AddValue(lir.OpParam, i64T, 0, "n")
	ac := bAlloc.AddValue(lir.OpCall, ptrT, 0, "runtime.gcAllocNoScan", sz.ID)
	ac.AddFlags(lir.FlagNoUnwind)
	ac.SetLoc(lir.SrcLoc{FileIdx: fMain, Line: 20})
	bAlloc.Set(lir.BlockRet, []lir.ValueID{ac.ID}, nil)

	// 3. Two non-inlined direct user callers with repeated constant args (the exact
	//    AArch64 MachineOutliner pattern that strips DebugLoc from bl _OUTLINED_FUNCTION_N).
	addRepeatedDirectCaller := func(sym string, startLine uint32) {
		fn := cgu.AddFunc(lir.FuncSpec{
			Sym:     sym,
			Linkage: lir.LinkExternal,
			Attr:    lir.AttrPreserveFPNonLeaf | lir.AttrNoInline,
			Sig:     lir.FuncSig{Results: []lir.TypeID{i64T}},
		})
		b := fn.NewBlock()
		c100 := b.AddValue(lir.OpConstInt, i64T, 100, "")
		c200 := b.AddValue(lir.OpConstInt, i64T, 200, "")
		c300 := b.AddValue(lir.OpConstInt, i64T, 300, "")
		r1 := b.AddValue(lir.OpCall, i64T, 0, "example.com/oscall.record", c100.ID, c200.ID, c300.ID)
		r1.SetLoc(lir.SrcLoc{FileIdx: fMain, Line: startLine})
		c101 := b.AddValue(lir.OpConstInt, i64T, 101, "")
		c201 := b.AddValue(lir.OpConstInt, i64T, 201, "")
		c301 := b.AddValue(lir.OpConstInt, i64T, 301, "")
		r2 := b.AddValue(lir.OpCall, i64T, 0, "example.com/oscall.record", c101.ID, c201.ID, c301.ID)
		r2.SetLoc(lir.SrcLoc{FileIdx: fMain, Line: startLine + 1})
		sum := b.AddValue(lir.OpIAdd, i64T, 0, "", r1.ID, r2.ID)
		b.Set(lir.BlockRet, []lir.ValueID{sum.ID}, nil)
	}
	addRepeatedDirectCaller("example.com/oscall.DirectUserA", 31)
	addRepeatedDirectCaller("example.com/oscall.DirectUserB", 51)

	// 4. Non-inlined OpCallIndirect: MUST receive nooutline under -Os/-Oz.
	fnIndirect := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/oscall.IndirectCall",
		Linkage: lir.LinkExternal,
		Attr:    lir.AttrPreserveFPNonLeaf,
		Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: ptrT}, {TypeID: i64T}}, Results: []lir.TypeID{i64T}},
	})
	bInd := fnIndirect.NewBlock()
	fp := bInd.AddValue(lir.OpParam, ptrT, 0, "fn")
	arg := bInd.AddValue(lir.OpParam, i64T, 1, "x")
	ic := bInd.AddValue(lir.OpCallIndirect, i64T, 0, "", fp.ID, arg.ID)
	ic.SetLoc(lir.SrcLoc{FileIdx: fMain, Line: 70})
	bInd.Set(lir.BlockRet, []lir.ValueID{ic.ID}, nil)

	// 5. Synchronous trap intrinsic (llvm.trap): MUST receive nooutline under -Os/-Oz.
	fnTrap := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/oscall.TrapLeaf",
		Linkage: lir.LinkExternal,
		Attr:    lir.AttrPreserveFPNonLeaf,
		Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: i64T}}, Results: []lir.TypeID{i64T}},
	})
	bTrap := fnTrap.NewBlock()
	tx := bTrap.AddValue(lir.OpParam, i64T, 0, "x")
	tr := bTrap.AddValue(lir.OpLLVMIntrinsic, voidT, 0, "llvm.trap")
	tr.SetLoc(lir.SrcLoc{FileIdx: fMain, Line: 80})
	bTrap.Set(lir.BlockRet, []lir.ValueID{tx.ID}, nil)

	// 6. Async-faulting load (SetPanicOnFault / AttrUWTableAsync): MUST receive nooutline.
	fnAsyncLoad := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/oscall.AsyncFaultLoad",
		Linkage: lir.LinkExternal,
		Attr:    lir.AttrPreserveFPNonLeaf | lir.AttrUWTableAsync,
		Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: ptrT}}, Results: []lir.TypeID{i64T}},
	})
	bAsync := fnAsyncLoad.NewBlock()
	ap := bAsync.AddValue(lir.OpParam, ptrT, 0, "p")
	av := bAsync.AddValue(lir.OpLoad, i64T, 0, "", ap.ID)
	av.SetLoc(lir.SrcLoc{FileIdx: fMain, Line: 90})
	bAsync.Set(lir.BlockRet, []lir.ValueID{av.ID}, nil)

	cgu.Debug = &lir.DebugInfo{
		Producer: "LLGo", UnitName: cgu.ID, Triple: darwinSpec.Triple,
		GOOS: "darwin", GOARCH: "arm64", AddrSize: 8, DWARFVersion: 4,
		Files: []string{"/work/main.go"},
		Subprograms: []lir.DebugSubprogram{
			{Sym: "example.com/oscall.NormalLeaf", Name: "example.com/oscall.NormalLeaf", IsDefined: true, Loc: lir.SrcLoc{FileIdx: fMain, Line: 10}, Line: 10},
			{Sym: "example.com/oscall.DirectAlloc", Name: "example.com/oscall.DirectAlloc", IsDefined: true, Loc: lir.SrcLoc{FileIdx: fMain, Line: 19}, Line: 19},
			{Sym: "example.com/oscall.DirectUserA", Name: "example.com/oscall.DirectUserA", IsDefined: true, Loc: lir.SrcLoc{FileIdx: fMain, Line: 30}, Line: 30},
			{Sym: "example.com/oscall.DirectUserB", Name: "example.com/oscall.DirectUserB", IsDefined: true, Loc: lir.SrcLoc{FileIdx: fMain, Line: 50}, Line: 50},
			{Sym: "example.com/oscall.IndirectCall", Name: "example.com/oscall.IndirectCall", IsDefined: true, Loc: lir.SrcLoc{FileIdx: fMain, Line: 69}, Line: 69},
			{Sym: "example.com/oscall.TrapLeaf", Name: "example.com/oscall.TrapLeaf", IsDefined: true, Loc: lir.SrcLoc{FileIdx: fMain, Line: 79}, Line: 79},
			{Sym: "example.com/oscall.AsyncFaultLoad", Name: "example.com/oscall.AsyncFaultLoad", IsDefined: true, Loc: lir.SrcLoc{FileIdx: fMain, Line: 89}, Line: 89},
		},
	}

	rt, err := resolveTarget(darwinSpec, 8)
	if err != nil {
		t.Fatal(err)
	}
	for _, opt := range []backend.OptLevel{backend.OptOs, backend.OptOz} {
		irLT, err := emitModuleIRLineTables(cgu, rt, backend.Options{Target: darwinSpec, OptLevel: opt}, irCompat{enumNoOutline: true})
		if err != nil {
			t.Fatalf("emitModuleIRLineTables(opt=%v): %v", opt, err)
		}
		attrByID := make(map[string]string)
		for _, line := range strings.Split(irLT, "\n") {
			if strings.HasPrefix(line, "attributes #") {
				if eq := strings.Index(line, " = "); eq > 0 {
					attrByID[line[len("attributes "):eq]] = line[eq+3:]
				}
			}
		}
		checkNoOutline := func(sym string, want bool) {
			t.Helper()
			for _, line := range strings.Split(irLT, "\n") {
				if strings.HasPrefix(line, "define ") && strings.Contains(line, `"`+sym+`"`) {
					idx := strings.Index(line, " #")
					if idx < 0 {
						t.Fatalf("opt=%v: missing attr group on %s: %s", opt, sym, line)
					}
					rest := line[idx+1:]
					if sp := strings.IndexByte(rest, ' '); sp > 0 {
						rest = rest[:sp]
					}
					got := strings.Contains(attrByID[rest], "nooutline")
					if got != want {
						t.Fatalf("opt=%v: %s nooutline = %v, want %v (attrs %s = %s)", opt, sym, got, want, rest, attrByID[rest])
					}
					return
				}
			}
			t.Fatalf("opt=%v: missing definition for %s", opt, sym)
		}
		checkNoOutline("example.com/oscall.NormalLeaf", false)
		checkNoOutline("example.com/oscall.DirectAlloc", false)
		checkNoOutline("example.com/oscall.DirectUserA", false)
		checkNoOutline("example.com/oscall.DirectUserB", false)
		checkNoOutline("example.com/oscall.IndirectCall", false)
		checkNoOutline("example.com/oscall.TrapLeaf", true)
		checkNoOutline("example.com/oscall.AsyncFaultLoad", true)

		for _, sym := range []string{
			"example.com/oscall.DirectAlloc",
			"example.com/oscall.DirectUserA",
			"example.com/oscall.DirectUserB",
			"example.com/oscall.IndirectCall",
		} {
			body := ExtractFuncIR(irLT, sym)
			if !strings.Contains(body, "asm sideeffect") {
				t.Fatalf("opt=%v: %s missing .loc anchor:\n%s", opt, sym, body)
			}
		}
	}

	// Verify clang -Oz on darwin/arm64 outlines repeated call sequences while
	// preserving exact DWARF .debug_line attribution (lines 31/32 and 51/52)
	// via zero-byte .loc anchors.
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
	irOz, err := emitModuleIRLineTables(cgu, rt, backend.Options{Target: darwinSpec, OptLevel: backend.OptOz}, compat)
	if err != nil {
		t.Fatalf("emitModuleIRLineTables(-Oz): %v", err)
	}
	obj, _, err := be.compileWithClang(irOz, rt, backend.Options{
		Target:     darwinSpec,
		OptLevel:   backend.OptOz,
		EmitObject: true,
		DebugInfo:  false,
	})
	if err != nil {
		if strings.Contains(err.Error(), "No available targets are compatible with triple") {
			t.Skipf("clang lacks darwin/arm64 target: %v", err)
		}
		t.Fatalf("compileWithClang(-Oz): %v", err)
	}
	mf, err := macho.NewFile(bytes.NewReader(obj))
	if err != nil {
		t.Fatalf("macho.NewFile: %v", err)
	}
	defer mf.Close()
	hasOutlined := false
	for _, sym := range mf.Symtab.Syms {
		if strings.Contains(sym.Name, "OUTLINED_FUNCTION") {
			hasOutlined = true
			break
		}
	}
	if !hasOutlined {
		t.Fatalf("darwin/arm64 -Oz failed to outline repeated call sequences into OUTLINED_FUNCTION")
	}
	recs, err := objpcln.ExtractFromBytes(obj, objpcln.FormatMachO, 8, cgu)
	if err != nil {
		t.Fatalf("objpcln.ExtractFromBytes: %v", err)
	}
	linesByFunc := make(map[string]map[uint32]bool)
	for _, r := range recs {
		m := make(map[uint32]bool)
		for _, le := range r.Lines {
			m[le.Line] = true
		}
		linesByFunc[r.OrigSym] = m
	}
	for sym, wantLines := range map[string][]uint32{
		"example.com/oscall.DirectUserA": {31, 32},
		"example.com/oscall.DirectUserB": {51, 52},
	} {
		got := linesByFunc[sym]
		for _, wl := range wantLines {
			if !got[wl] {
				t.Fatalf("%s missing exact source line %d after outlining; got lines=%v", sym, wl, got)
			}
		}
	}
}

func TestOsOutlinesNoDbgAndSBResumeWithoutMergeFunctions(t *testing.T) {
	darwinSpec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}
	cgu := lir.NewCGU("example.com/mfsafe", 8)
	i64T := cgu.AddType(lir.PhysI64, 8, 8)
	i32T := cgu.AddType(lir.PhysI32, 4, 4)
	ptrT := cgu.AddType(lir.PhysPtr, 8, 8)
	fMain := cgu.InternSrcFile("/work/main.go")

	cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/mfsafe.sink",
		Linkage: lir.LinkExternal,
		Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: i64T}}, Results: []lir.TypeID{i64T}},
	})
	addIdentical := func(sym string, attr lir.FuncAttr) {
		fn := cgu.AddFunc(lir.FuncSpec{
			Sym:     sym,
			Linkage: lir.LinkExternal,
			Attr:    attr,
			Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: i64T}}, Results: []lir.TypeID{i64T}},
		})
		b := fn.NewBlock()
		x := b.AddValue(lir.OpParam, i64T, 0, "x")
		c1 := b.AddValue(lir.OpConstInt, i64T, 7, "")
		a := b.AddValue(lir.OpIAdd, i64T, 0, "", x.ID, c1.ID)
		r := b.AddValue(lir.OpCall, i64T, 0, "example.com/mfsafe.sink", a.ID)
		r.SetLoc(lir.SrcLoc{FileIdx: fMain, Line: 10})
		b.Set(lir.BlockRet, []lir.ValueID{r.ID}, nil)
	}
	addIdentical("example.com/mfsafe.PlainA", lir.AttrPreserveFPNonLeaf)
	addIdentical("example.com/mfsafe.PlainB", lir.AttrPreserveFPNonLeaf)

	// Synthesized function with no DebugSubprogram and a $sb$resume trampoline:
	// neither should force nooutline under -Os.
	fnNoDbg := cgu.AddFunc(lir.FuncSpec{
		Sym:     "rtti.eq.example.com/mfsafe.T",
		Linkage: lir.LinkOnceODR,
		Vis:     lir.VisHidden,
		Attr:    lir.AttrPreserveFPNonLeaf,
		Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: ptrT}}, Results: []lir.TypeID{i64T}},
	})
	bn := fnNoDbg.NewBlock()
	np := bn.AddValue(lir.OpParam, ptrT, 0, "p")
	nl := bn.AddValue(lir.OpLoad, i64T, 8, "", np.ID)
	bn.Set(lir.BlockRet, []lir.ValueID{nl.ID}, nil)

	fnSB := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/mfsafe.Owner$sb$resume",
		Linkage: lir.LinkInternal,
		Vis:     lir.VisHidden,
		Attr:    lir.AttrPreserveFPNonLeaf | lir.AttrWrapper,
		Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: i64T}}, Results: []lir.TypeID{i32T}},
	})
	bs := fnSB.NewBlock()
	sx := bs.AddValue(lir.OpParam, i64T, 0, "x")
	_ = bs.AddValue(lir.OpCall, i64T, 0, "example.com/mfsafe.sink", sx.ID)
	z := bs.AddValue(lir.OpConstInt, i32T, 0, "")
	bs.Set(lir.BlockRet, []lir.ValueID{z.ID}, nil)

	cgu.Debug = &lir.DebugInfo{
		Producer: "LLGo", UnitName: cgu.ID, Triple: darwinSpec.Triple,
		GOOS: "darwin", GOARCH: "arm64", AddrSize: 8, DWARFVersion: 4,
		Files: []string{"/work/main.go"},
		Subprograms: []lir.DebugSubprogram{
			{Sym: "example.com/mfsafe.PlainA", Name: "example.com/mfsafe.PlainA", IsDefined: true, Loc: lir.SrcLoc{FileIdx: fMain, Line: 30}, Line: 30},
			{Sym: "example.com/mfsafe.PlainB", Name: "example.com/mfsafe.PlainB", IsDefined: true, Loc: lir.SrcLoc{FileIdx: fMain, Line: 40}, Line: 40},
			{Sym: "example.com/mfsafe.Owner$sb$resume", Name: "example.com/mfsafe.Owner", IsDefined: true, Loc: lir.SrcLoc{FileIdx: fMain, Line: 50}, Line: 50},
		},
	}

	rt, err := resolveTarget(darwinSpec, 8)
	if err != nil {
		t.Fatal(err)
	}
	b := &Backend{}
	for _, opt := range []backend.OptLevel{backend.OptOs, backend.OptOz} {
		args, err := b.buildClangBaseArgs(rt, backend.Options{Target: darwinSpec, OptLevel: opt})
		if err != nil {
			t.Fatalf("buildClangBaseArgs(%v): %v", opt, err)
		}
		for _, a := range args {
			if a == "-fmerge-functions" {
				t.Fatalf("buildClangBaseArgs(%v) must not enable -fmerge-functions (breaks distinct user panic frames): %v", opt, args)
			}
		}
	}
	irOs, err := emitModuleIRLineTables(cgu, rt, backend.Options{Target: darwinSpec, OptLevel: backend.OptOs}, irCompat{enumNoOutline: true})
	if err != nil {
		t.Fatalf("emitModuleIRLineTables(-Os): %v", err)
	}
	attrByID := make(map[string]string)
	for _, line := range strings.Split(irOs, "\n") {
		if rest, ok := strings.CutPrefix(line, "attributes #"); ok {
			if id, body, ok := strings.Cut(rest, " = "); ok {
				attrByID["#"+id] = body
			}
		}
	}
	for _, sym := range []string{"rtti.eq.example.com/mfsafe.T", "example.com/mfsafe.Owner$sb$resume"} {
		for _, line := range strings.Split(irOs, "\n") {
			if strings.HasPrefix(line, "define ") && strings.Contains(line, `"`+sym+`"`) {
				if idx := strings.LastIndex(line, " #"); idx >= 0 {
					id := strings.Fields(line[idx+1:])[0]
					if strings.Contains(attrByID[id], "nooutline") {
						t.Fatalf("%s must remain outlinable under -Os, got attrs %s = %s", sym, id, attrByID[id])
					}
				}
			}
		}
	}
}
