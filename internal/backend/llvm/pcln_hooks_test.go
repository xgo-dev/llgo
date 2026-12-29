package llvm

import (
	"bytes"
	"debug/elf"
	"debug/macho"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/objpcln"
	"github.com/xgo-dev/llgo/target"
)

func buildPCLNHookCGU() *lir.CGU {
	cgu := lir.NewCGU("runtime", 8)
	tyI1 := cgu.AddType(lir.PhysI1, 1, 1)
	tyI64 := cgu.AddType(lir.PhysI64, 8, 8)
	tyPtr := cgu.AddType(lir.PhysPtr, 8, 8)

	addRet0 := func(sym string, retTy lir.TypeID) {
		fn := cgu.AddFunc(lir.FuncSpec{
			Sym:     sym,
			Sig:     lir.FuncSig{Results: []lir.TypeID{retTy}},
			Linkage: lir.LinkExternal,
		})
		b := fn.NewBlock()
		var v *lir.Value
		if retTy == tyPtr {
			v = b.AddValue(lir.OpConstNull, retTy, 0, "")
		} else {
			v = b.AddValue(lir.OpConstInt, retTy, 0, "")
		}
		b.Set(lir.BlockRet, []lir.ValueID{v.ID}, nil)
	}
	addRet0("runtime.rtPCLNStart", tyI64)
	addRet0("runtime.rtPCLNEnd", tyI64)
	addRet0("runtime.rtPCLNExternalEnabled", tyI1)
	addRet0("runtime.rtPCLNAnchorPC", tyI64)
	addRet0("runtime.rtLoadExternalPCLN", tyPtr)

	caller := cgu.AddFunc(lir.FuncSpec{
		Sym:     "runtime.probeCaller",
		Sig:     lir.FuncSig{Results: []lir.TypeID{tyPtr}},
		Linkage: lir.LinkExternal,
	})
	cb := caller.NewBlock()
	_ = cb.AddValue(lir.OpCall, tyI1, 0, "runtime.rtPCLNExternalEnabled")
	p := cb.AddValue(lir.OpCall, tyPtr, 0, "runtime.rtLoadExternalPCLN")
	cb.Set(lir.BlockRet, []lir.ValueID{p.ID}, nil)
	return cgu
}

func TestPCLNHookIROverridesAcrossModes(t *testing.T) {
	darwinSpec := &target.Spec{GOOS: "darwin", GOARCH: "arm64"}
	darwinSpec.Finalize()
	linuxSpec := &target.Spec{GOOS: "linux", GOARCH: "amd64"}
	linuxSpec.Finalize()

	cgu := buildPCLNHookCGU()

	// Embedded mode: section bounds active, external loader disabled & folded.
	irEmb, err := EmitIR(cgu, backend.Options{Target: linuxSpec, PCLNMode: backend.PCLNEmbedded})
	if err != nil {
		t.Fatalf("EmitIR(embedded): %v", err)
	}
	for _, want := range []string{"@__start_llgo_pcln", "@__stop_llgo_pcln", "ret i1 false", "ret ptr null", "or i1 false, false"} {
		if !strings.Contains(irEmb, want) {
			t.Fatalf("embedded IR missing %q:\n%s", want, irEmb)
		}
	}

	// External mode: section bounds zeroed, external enabled, anchor PC wired.
	irExt, err := EmitIR(cgu, backend.Options{Target: darwinSpec, PCLNMode: backend.PCLNExternal})
	if err != nil {
		t.Fatalf("EmitIR(external): %v", err)
	}
	for _, want := range []string{"ret i1 true", `ptrtoint (ptr @"runtime.rtPCLNAnchor" to i64)`, `declare void @"runtime.rtPCLNAnchor"()`, "or i1 false, true"} {
		if !strings.Contains(irExt, want) {
			t.Fatalf("external IR missing %q:\n%s", want, irExt)
		}
	}
	if strings.Contains(irExt, "section$start$__DATA$__llgo_pcln") {
		t.Fatalf("external IR unexpectedly referenced embedded section start:\n%s", irExt)
	}

	// None mode: bounds zeroed, external disabled, no section or anchor decls.
	irNone, err := EmitIR(cgu, backend.Options{Target: linuxSpec, PCLNMode: backend.PCLNNone})
	if err != nil {
		t.Fatalf("EmitIR(none): %v", err)
	}
	for _, forbidden := range []string{"__start_llgo_pcln", "__stop_llgo_pcln", `"runtime.rtPCLNAnchor"`} {
		if strings.Contains(irNone, forbidden) {
			t.Fatalf("none IR unexpectedly contained %q:\n%s", forbidden, irNone)
		}
	}
}

func TestCompileCGUAcrossPCLNModes(t *testing.T) {
	be, err := New(Config{})
	if err != nil {
		t.Fatalf("llvm.New: %v", err)
	}
	defer be.Close()
	if be.ClangPath() == "" {
		t.Skip("clang not available")
	}

	spec := &target.Spec{GOOS: "darwin", GOARCH: "arm64"}
	spec.Finalize()
	cgu := lir.NewCGU("demo", 8)
	tyI64 := cgu.AddType(lir.PhysI64, 8, 8)
	fn := cgu.AddFunc(lir.FuncSpec{
		Sym:     "demo.Add",
		Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: tyI64}}, Results: []lir.TypeID{tyI64}},
		Linkage: lir.LinkExternal,
	})
	b := fn.NewBlock()
	p := b.AddValue(lir.OpParam, tyI64, 0, "")
	b.Set(lir.BlockRet, []lir.ValueID{p.ID}, nil)
	cgu.Debug = &lir.DebugInfo{
		Producer:     "LLGo",
		UnitName:     "demo",
		AddrSize:     8,
		DWARFVersion: 5,
		Subprograms: []lir.DebugSubprogram{
			{Sym: "demo.Add", LinkageName: "demo.Add", Line: 5, IsDefined: true},
		},
	}

	// 1. Embedded + DebugInfo=false: has __llgo_pcln, no __debug_info, no unit blob.
	outEmb, err := be.CompileCGU(cgu, backend.Options{Target: spec, OptLevel: backend.OptO2, EmitObject: true, DebugInfo: false, PCLNMode: backend.PCLNEmbedded})
	if err != nil {
		t.Fatalf("CompileCGU(embedded): %v", err)
	}
	mfEmb, err := macho.NewFile(bytes.NewReader(outEmb.Object))
	if err != nil {
		t.Fatal(err)
	}
	if mfEmb.Section("__llgo_pcln") == nil || mfEmb.Section("__debug_info") != nil || len(outEmb.PCLN) != 0 {
		t.Fatalf("embedded output unexpected: pclnSec=%v dbgSec=%v unitLen=%d", mfEmb.Section("__llgo_pcln") != nil, mfEmb.Section("__debug_info") != nil, len(outEmb.PCLN))
	}
	mfEmb.Close()

	// 2. External + DebugInfo=false: NO __llgo_pcln, NO __debug_info, valid non-empty unit blob!
	outExt, err := be.CompileCGU(cgu, backend.Options{Target: spec, OptLevel: backend.OptO2, EmitObject: true, DebugInfo: false, PCLNMode: backend.PCLNExternal})
	if err != nil {
		t.Fatalf("CompileCGU(external): %v", err)
	}
	mfExt, err := macho.NewFile(bytes.NewReader(outExt.Object))
	if err != nil {
		t.Fatal(err)
	}
	if mfExt.Section("__llgo_pcln") != nil || mfExt.Section("__debug_info") != nil {
		t.Fatalf("external object should have neither __llgo_pcln nor __debug_info")
	}
	mfExt.Close()
	ufs, err := objpcln.DecodeUnit(outExt.PCLN)
	if err != nil || len(ufs) != 1 || ufs[0].GoName != "demo.Add" {
		t.Fatalf("external unit = (%+v, %v), want 1 func demo.Add", ufs, err)
	}

	// 3. None + DebugInfo=false (ELF): NO llgo_pcln, NO .debug_info, NO unit blob.
	linuxSpec := &target.Spec{GOOS: "linux", GOARCH: "amd64"}
	linuxSpec.Finalize()
	outNone, err := be.CompileCGU(cgu, backend.Options{Target: linuxSpec, OptLevel: backend.OptO2, EmitObject: true, DebugInfo: false, PCLNMode: backend.PCLNNone})
	if err != nil {
		t.Fatalf("CompileCGU(none): %v", err)
	}
	efNone, err := elf.NewFile(bytes.NewReader(outNone.Object))
	if err != nil {
		t.Fatal(err)
	}
	if efNone.Section("llgo_pcln") != nil || efNone.Section(".debug_info") != nil || len(outNone.PCLN) != 0 {
		t.Fatalf("none ELF output unexpected: pclnSec=%v dbgSec=%v unitLen=%d", efNone.Section("llgo_pcln") != nil, efNone.Section(".debug_info") != nil, len(outNone.PCLN))
	}
	efNone.Close()
}

func TestEmitRuntimePanicCaptureHookAcrossTargets(t *testing.T) {
	targets := []struct {
		goos, goarch string
		wantStart    string
		wantEnd      string
		wantHook     bool
	}{
		{"darwin", "arm64", `\01section$start$__DATA$__llgo_pcln`, `\01section$end$__DATA$__llgo_pcln`, true},
		{"linux", "amd64", "@__start_llgo_pcln", "@__stop_llgo_pcln", true},
		{"windows", "amd64", `@__llgo_pcln_a`, `@__llgo_pcln_z`, true},
		{"wasip1", "wasm", "", "", false},
	}

	for _, tc := range targets {
		t.Run(tc.goos+"_"+tc.goarch, func(t *testing.T) {
			spec, err := target.Resolve(tc.goos, tc.goarch, "")
			if err != nil {
				t.Fatalf("target.Resolve: %v", err)
			}
			cgu := lir.NewCGU("runtime", spec.PtrSize())
			tyI32 := cgu.AddType(lir.PhysI32, 4, 4)
			tyPtr := cgu.AddType(lir.PhysPtr, spec.PtrSize(), spec.PtrSize())
			tyWord := cgu.AddType(lir.PhysI64, 8, 8)
			if spec.PtrSize() == 4 {
				tyWord = tyI32
			}

			addRetZero := func(sym string) {
				fn := cgu.AddFunc(lir.FuncSpec{
					Sym:     sym,
					Linkage: lir.LinkExternal,
					Sig:     lir.FuncSig{CallConv: lir.CCGo, Results: []lir.TypeID{tyWord}},
				})
				b := fn.NewBlock()
				z := b.AddValue(lir.OpConstInt, tyWord, 0, "")
				b.Set(lir.BlockRet, []lir.ValueID{z.ID}, nil)
			}
			addRetZero("runtime.rtPCLNStart")
			addRetZero("runtime.rtPCLNEnd")

			// runtime.gopanic calling _Unwind_ForcedUnwind should get capture hook;
			// runtime.ehRaiseGoexit and runtime.ehRethrow must not.
			addUnwindCaller := func(sym string) {
				fn := cgu.AddFunc(lir.FuncSpec{
					Sym:     sym,
					Linkage: lir.LinkExternal,
					Sig:     lir.FuncSig{CallConv: lir.CCGo, Params: []lir.ParamSpec{{TypeID: tyPtr}}},
				})
				b := fn.NewBlock()
				p0 := b.AddValue(lir.OpParam, tyPtr, 0, "")
				nullP := b.AddValue(lir.OpConstNull, tyPtr, 0, "")
				b.AddValue(lir.OpCall, tyI32, int64(lir.CCC), "_Unwind_ForcedUnwind", p0.ID, nullP.ID, nullP.ID)
				b.Set(lir.BlockRet, nil, nil)
			}
			addUnwindCaller("runtime.gopanic")
			addUnwindCaller("runtime.ehRaiseGoexit")
			addUnwindCaller("runtime.ehRethrow")

			ir, err := EmitIR(cgu, backend.Options{Target: spec, OptLevel: backend.OptO2})
			if err != nil {
				t.Fatalf("EmitIR: %v", err)
			}
			if tc.wantHook {
				if !strings.Contains(ir, tc.wantStart) || !strings.Contains(ir, tc.wantEnd) {
					t.Fatalf("missing PCLN bounds symbols %q / %q in IR:\n%s", tc.wantStart, tc.wantEnd, ir)
				}
				if !strings.Contains(ir, `call void @__llgo_rt_capture_panic_stack(ptr %p0)`) {
					t.Fatalf("missing capture panic stack hook in runtime.gopanic:\n%s", ir)
				}
				if cnt := strings.Count(ir, `call void @__llgo_rt_capture_panic_stack(`); cnt != 1 {
					t.Fatalf("capture panic stack hook count = %d, want 1:\n%s", cnt, ir)
				}
			} else if strings.Contains(ir, `__llgo_rt_capture_panic_stack`) {
				t.Fatalf("unexpected panic hook on %s/%s:\n%s", tc.goos, tc.goarch, ir)
			}
		})
	}
}

// TestPCLNNoOutlinePreservesInlinedColdCalls verifies that debug and line-table
// IR definitions carry LLVM's "nooutline" attribute so MachineOutliner (enabled
// by default at -O2 on Apple Clang AArch64 and at -Os/-Oz on upstream LLVM)
// cannot outline cold/minsize call sites into OUTLINED_FUNCTION_* stubs that
// drop !dbg line numbers and DW_TAG_inlined_subroutine ranges.
func TestPCLNNoOutlinePreservesInlinedColdCalls(t *testing.T) {
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatalf("resolve darwin/arm64: %v", err)
	}
	cgu := lir.NewCGU("example.com/noout", 8)
	tyPtr := cgu.AddType(lir.PhysPtr, 8, 8)
	tyVoid := cgu.AddType(lir.PhysVoid, 0, 1)
	fMain := cgu.InternSrcFile("/work/main.go")
	cgu.AddFunc(lir.FuncSpec{
		Sym:     "runtime.checkNil",
		Linkage: lir.LinkExternal,
		Sig:     lir.FuncSig{CallConv: lir.CCGo, Params: []lir.ParamSpec{{TypeID: tyPtr}}},
	})
	cgu.Debug = &lir.DebugInfo{
		Producer: "LLGo", UnitName: cgu.ID, Triple: spec.Triple,
		GOOS: spec.GOOS, GOARCH: spec.GOARCH, AddrSize: spec.PtrSize(), DWARFVersion: 4,
		Files: []string{"/work/main.go"},
	}
	for i, name := range []string{"example.com/noout.cold1", "example.com/noout.cold2"} {
		fn := cgu.AddFunc(lir.FuncSpec{
			Sym: name, Linkage: lir.LinkExternal,
			Attr: lir.AttrCold | lir.AttrOptSize | lir.AttrMinSize | lir.AttrNoInline | lir.AttrPreserveFP,
			Sig:  lir.FuncSig{CallConv: lir.CCGo},
		})
		b0 := fn.NewBlock()
		nilV := b0.AddValue(lir.OpConstNull, tyPtr, 0, "")
		call := b0.AddValue(lir.OpCall, tyVoid, 0, "runtime.checkNil", nilV.ID)
		call.SetLoc(lir.SrcLoc{FileIdx: fMain, Line: 118})
		call.SetInlSite(1)
		b0.Set(lir.BlockUnreachable, nil, nil)
		callLine := uint32(133 + i*40)
		cgu.Debug.Subprograms = append(cgu.Debug.Subprograms, lir.DebugSubprogram{
			Sym: name, Name: name, IsDefined: true,
			Loc: lir.SrcLoc{FileIdx: fMain, Line: callLine - 10}, Line: callLine - 10,
			InlSites: []lir.DebugInlSite{{
				CalleeSym: "example.com/noout.nilPanicker",
				CalleeLoc: lir.SrcLoc{FileIdx: fMain, Line: 116},
				CallLoc:   lir.SrcLoc{FileIdx: fMain, Line: callLine},
				Parent:    -1, Line: callLine,
			}},
		})
	}

	rt, err := resolveTarget(spec, cgu.AddrSize)
	if err != nil {
		t.Fatalf("resolveTarget: %v", err)
	}
	optsNoDbg := backend.Options{Target: spec, OptLevel: backend.OptO2, DebugInfo: false}
	if irPlain, err := EmitIR(cgu, optsNoDbg); err != nil {
		t.Fatalf("EmitIR(no debug): %v", err)
	} else if strings.Contains(irPlain, "nooutline") {
		t.Fatalf("non-debug EmitIR must not force nooutline:\n%s", irPlain)
	}
	if irLT, err := emitModuleIRLineTables(cgu, rt, optsNoDbg, false); err != nil {
		t.Fatalf("emitModuleIRLineTables: %v", err)
	} else if !strings.Contains(irLT, "nooutline") || strings.Contains(irLT, `"nooutline"`) {
		t.Fatalf("line-table IR missing unquoted nooutline attribute:\n%s", irLT)
	}
	if irDbg, err := EmitIR(cgu, backend.Options{Target: spec, OptLevel: backend.OptO2, DebugInfo: true}); err != nil {
		t.Fatalf("EmitIR(-g): %v", err)
	} else if !strings.Contains(irDbg, "nooutline") || strings.Contains(irDbg, `"nooutline"`) {
		t.Fatalf("-g EmitIR missing unquoted nooutline attribute:\n%s", irDbg)
	}

	be, err := New(Config{})
	if err != nil {
		t.Fatalf("llvm.New: %v", err)
	}
	defer be.Close()
	if be.ClangPath() == "" {
		return
	}
	for _, dbgInfo := range []bool{false, true} {
		out, err := be.CompileCGU(cgu, backend.Options{
			Target: spec, OptLevel: backend.OptO2, EmitObject: true, DebugInfo: dbgInfo,
		})
		if err != nil {
			if strings.Contains(err.Error(), "No available targets are compatible with triple") {
				t.Skipf("clang lacks darwin/arm64 target: %v", err)
			}
			t.Fatalf("CompileCGU(dbg=%v): %v", dbgInfo, err)
		}
		mf, err := macho.NewFile(bytes.NewReader(out.Object))
		if err != nil {
			t.Fatalf("macho.NewFile(dbg=%v): %v", dbgInfo, err)
		}
		for _, sym := range mf.Symtab.Syms {
			if strings.Contains(sym.Name, "OUTLINED_FUNCTION") {
				t.Fatalf("dbg=%v: unexpected MachineOutliner stub %q", dbgInfo, sym.Name)
			}
		}
		pclnData, err := mf.Section("__llgo_pcln_data").Data()
		if err != nil {
			t.Fatalf("read __llgo_pcln_data (dbg=%v): %v", dbgInfo, err)
		}
		if !bytes.Contains(pclnData, []byte("example.com/noout.nilPanicker")) {
			t.Fatalf("dbg=%v: __llgo_pcln_data missing inlined nilPanicker callee", dbgInfo)
		}
		_ = mf.Close()
	}
}
