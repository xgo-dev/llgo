package llvm

import (
	"bytes"
	"debug/elf"
	"debug/macho"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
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
	if strings.Contains(irExt, "section$start$__TEXT$__llgo_pcln") || strings.Contains(irExt, "section$start$__DATA$__llgo_pcln") {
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
		{"darwin", "arm64", `\01section$start$__TEXT$__llgo_pcln`, `\01section$end$__TEXT$__llgo_pcln`, true},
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
	if irLT, err := emitModuleIRLineTables(cgu, rt, optsNoDbg, irCompat{}); err != nil {
		t.Fatalf("emitModuleIRLineTables: %v", err)
	} else if !strings.Contains(irLT, `"nooutline"`) {
		t.Fatalf("line-table IR (LLVM <= 22) missing quoted \"nooutline\" attribute:\n%s", irLT)
	}
	if irLT23, err := emitModuleIRLineTables(cgu, rt, optsNoDbg, irCompat{enumNoOutline: true}); err != nil {
		t.Fatalf("emitModuleIRLineTables(llvm23): %v", err)
	} else if !strings.Contains(irLT23, "nooutline") || strings.Contains(irLT23, `"nooutline"`) {
		t.Fatalf("line-table IR (LLVM 23+) missing unquoted nooutline attribute:\n%s", irLT23)
	}
	if irDbg, err := EmitIR(cgu, backend.Options{Target: spec, OptLevel: backend.OptO2, DebugInfo: true}); err != nil {
		t.Fatalf("EmitIR(-g): %v", err)
	} else if !strings.Contains(irDbg, `"nooutline"`) {
		t.Fatalf("-g EmitIR missing quoted \"nooutline\" attribute:\n%s", irDbg)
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
		var pclnStr []byte
		if sec := mf.Section("__llgo_pcln_str"); sec != nil {
			pclnStr, err = sec.Data()
			if err != nil {
				t.Fatalf("read __llgo_pcln_str (dbg=%v): %v", dbgInfo, err)
			}
		}
		poolStrs, err := objpcln.DecodeCompactPoolStrings(pclnData, pclnStr)
		if err != nil {
			t.Fatalf("decode compact PCLN pool (dbg=%v): %v", dbgInfo, err)
		}
		if !slices.Contains(poolStrs, "example.com/noout.nilPanicker") {
			t.Fatalf("dbg=%v: __llgo_pcln_data compact pool missing inlined nilPanicker callee; pool=%v", dbgInfo, poolStrs)
		}
		_ = mf.Close()
	}
}

// TestPCLNBoundsBarrierPreservesCOFFScanLoopAtO2 verifies that rtPCLNStart and
// rtPCLNEnd hide their zero-sized section boundary globals behind a zero-cost
// inline-asm optimization barrier so LLVM -O2 IPSCCP/GlobalOpt cannot fold
// same-module [rtPCLNStart(), rtPCLNEnd()) scans to UB/nil (especially on
// Windows amd64 COFF where @__llgo_pcln_a/@__llgo_pcln_z are internal constant
// [0 x i8] zeroinitializer globals) while keeping lld-link /OPT:REF /OPT:ICF
// section merging valid.
func TestPCLNBoundsBarrierPreservesCOFFScanLoopAtO2(t *testing.T) {
	for _, tc := range []struct {
		goos, goarch string
		wantInt      string
	}{
		{"darwin", "arm64", "i64"},
		{"linux", "amd64", "i64"},
		{"linux", "386", "i32"},
		{"windows", "amd64", "i64"},
		{"windows", "arm64", "i64"},
	} {
		spec, err := target.Resolve(tc.goos, tc.goarch, "")
		if err != nil {
			t.Fatalf("target.Resolve(%s/%s): %v", tc.goos, tc.goarch, err)
		}
		cgu := lir.NewCGU("runtime", spec.PtrSize())
		tyWord := cgu.AddType(lir.PhysI64, 8, 8)
		if spec.PtrSize() == 4 {
			tyWord = cgu.AddType(lir.PhysI32, 4, 4)
		}
		for _, sym := range []string{"runtime.rtPCLNStart", "runtime.rtPCLNEnd"} {
			fn := cgu.AddFunc(lir.FuncSpec{
				Sym:     sym,
				Linkage: lir.LinkExternal,
				Attr:    lir.AttrNoInline,
				Sig:     lir.FuncSig{CallConv: lir.CCGo, Results: []lir.TypeID{tyWord}},
			})
			b := fn.NewBlock()
			z := b.AddValue(lir.OpConstInt, tyWord, 0, "")
			b.Set(lir.BlockRet, []lir.ValueID{z.ID}, nil)
		}
		ir, err := EmitIR(cgu, backend.Options{Target: spec, OptLevel: backend.OptO2, PCLNMode: backend.PCLNEmbedded})
		if err != nil {
			t.Fatalf("EmitIR(%s/%s): %v", tc.goos, tc.goarch, err)
		}
		wantAsm := `call ` + tc.wantInt + ` asm sideeffect "", "=r,0"(` + tc.wantInt + ` ptrtoint`
		if cnt := strings.Count(ir, wantAsm); cnt != 2 {
			t.Fatalf("%s/%s: inline-asm barrier count = %d, want 2:\n%s", tc.goos, tc.goarch, cnt, ir)
		}
	}

	be, err := New(Config{})
	if err != nil {
		t.Fatalf("llvm.New: %v", err)
	}
	defer be.Close()
	if be.ClangPath() == "" {
		t.Skip("clang not available")
	}

	winSpec, err := target.Resolve("windows", "amd64", "")
	if err != nil {
		t.Fatalf("target.Resolve(windows/amd64): %v", err)
	}
	cgu := lir.NewCGU("runtime", 8)
	tyI64 := cgu.AddType(lir.PhysI64, 8, 8)
	tyPtr := cgu.AddType(lir.PhysPtr, 8, 8)
	tyI1 := cgu.AddType(lir.PhysI1, 1, 1)

	for _, sym := range []string{"runtime.rtPCLNStart", "runtime.rtPCLNEnd"} {
		fn := cgu.AddFunc(lir.FuncSpec{
			Sym:     sym,
			Linkage: lir.LinkExternal,
			Attr:    lir.AttrNoInline,
			Sig:     lir.FuncSig{CallConv: lir.CCGo, Results: []lir.TypeID{tyI64}},
		})
		b := fn.NewBlock()
		z := b.AddValue(lir.OpConstInt, tyI64, 0, "")
		b.Set(lir.BlockRet, []lir.ValueID{z.ID}, nil)
	}

	// Same-module scanner: for p := rtPCLNStart(); p+24 <= rtPCLNEnd(); p += 24 { if *(*uint64)(p) == key { return p } }
	scan := cgu.AddFunc(lir.FuncSpec{
		Sym:     "runtime.scanPCLNBoundsProbe",
		Linkage: lir.LinkExternal,
		Sig:     lir.FuncSig{CallConv: lir.CCGo, Params: []lir.ParamSpec{{TypeID: tyI64}}, Results: []lir.TypeID{tyI64}},
	})
	bEntry := scan.NewBlock()
	bHead := scan.NewBlock()
	bBody := scan.NewBlock()
	bNext := scan.NewBlock()
	bRet := scan.NewBlock()
	bHit := scan.NewBlock()

	key := bEntry.AddValue(lir.OpParam, tyI64, 0, "")
	startV := bEntry.AddValue(lir.OpCall, tyI64, 0, "runtime.rtPCLNStart")
	endV := bEntry.AddValue(lir.OpCall, tyI64, 0, "runtime.rtPCLNEnd")
	c24 := bEntry.AddValue(lir.OpConstInt, tyI64, 24, "")
	c0 := bEntry.AddValue(lir.OpConstInt, tyI64, 0, "")
	bEntry.Set(lir.BlockPlain, nil, []lir.BlockID{bHead.BlockID()})

	pPhi := bHead.AddValue(lir.OpPhi, tyI64, 0, "")
	pEnd := bHead.AddValue(lir.OpIAdd, tyI64, 0, "", pPhi.ID, c24.ID)
	cond := bHead.AddValue(lir.OpICmp, tyI1, lir.ICmpULE, "", pEnd.ID, endV.ID)
	bHead.Set(lir.BlockIf, []lir.ValueID{cond.ID}, []lir.BlockID{bBody.BlockID(), bRet.BlockID()})

	ptrV := bBody.AddValue(lir.OpIntToPtr, tyPtr, 0, "", pPhi.ID)
	valV := bBody.AddValue(lir.OpLoad, tyI64, 0, "", ptrV.ID)
	eqV := bBody.AddValue(lir.OpICmp, tyI1, lir.ICmpEQ, "", valV.ID, key.ID)
	bBody.Set(lir.BlockIf, []lir.ValueID{eqV.ID}, []lir.BlockID{bHit.BlockID(), bNext.BlockID()})

	bNext.Set(lir.BlockPlain, nil, []lir.BlockID{bHead.BlockID()})
	pPhi.SetArgs(startV.ID, pEnd.ID)

	bHit.Set(lir.BlockRet, []lir.ValueID{pPhi.ID}, nil)
	bRet.Set(lir.BlockRet, []lir.ValueID{c0.ID}, nil)

	ir, err := EmitIR(cgu, backend.Options{Target: winSpec, OptLevel: backend.OptO2, PCLNMode: backend.PCLNEmbedded})
	if err != nil {
		t.Fatalf("EmitIR(win64): %v", err)
	}
	tmpDir := t.TempDir()
	llPath := filepath.Join(tmpDir, "scan.ll")
	if err := os.WriteFile(llPath, []byte(ir), 0644); err != nil {
		t.Fatal(err)
	}
	asmPath := filepath.Join(tmpDir, "scan.s")
	cmd := exec.Command(be.ClangPath(), "-x", "ir", "-S", "-O2", "--target=x86_64-pc-windows-msvc", llPath, "-o", asmPath)
	if out, err := cmd.CombinedOutput(); err != nil {
		if strings.Contains(string(out), "No available targets") {
			t.Skipf("clang lacks x86_64-pc-windows-msvc target: %s", string(out))
		}
		t.Fatalf("clang -S -O2 win64 failed: %v\n%s", err, string(out))
	}
	asmBytes, err := os.ReadFile(asmPath)
	if err != nil {
		t.Fatal(err)
	}
	asmText := string(asmBytes)
	scanStart := strings.Index(asmText, "runtime.scanPCLNBoundsProbe:")
	if scanStart < 0 {
		t.Fatalf("missing runtime.scanPCLNBoundsProbe in win64 asm:\n%s", asmText)
	}
	scanAsm := asmText[scanStart:]
	for _, want := range []string{"runtime.rtPCLNStart", "runtime.rtPCLNEnd", "cmpq"} {
		if !strings.Contains(scanAsm, want) {
			t.Fatalf("win64 -O2 scanPCLNBoundsProbe lost %q (IPSCCP folded 0-byte section bound?):\n%s", want, scanAsm)
		}
	}

	lldLink, err := exec.LookPath("lld-link")
	if err != nil {
		return
	}
	objPath := filepath.Join(tmpDir, "scan.obj")
	if out, err := exec.Command(be.ClangPath(), "-x", "ir", "-c", "-O2", "--target=x86_64-pc-windows-msvc", llPath, "-o", objPath).CombinedOutput(); err != nil {
		t.Fatalf("clang -c -O2 win64 failed: %v\n%s", err, string(out))
	}
	// Provide a sibling read-only .llgo_pcln$m entry and entry point to verify
	// lld-link /OPT:REF /OPT:ICF merges .llgo_pcln$a/$m/$z cleanly.
	midLL := `target triple = "x86_64-pc-windows-msvc"
@entry_m = internal constant [3 x i32] [i32 42, i32 16, i32 0], section ".llgo_pcln$m", align 4
@llvm.used = appending global [1 x ptr] [ptr @entry_m], section "llvm.metadata"
declare i64 @"runtime.scanPCLNBoundsProbe"(i64)
define i32 @mainCRTStartup() {
  %r = call i64 @"runtime.scanPCLNBoundsProbe"(i64 42)
  %t = trunc i64 %r to i32
  ret i32 %t
}
`
	midLLPath := filepath.Join(tmpDir, "mid.ll")
	midObjPath := filepath.Join(tmpDir, "mid.obj")
	if err := os.WriteFile(midLLPath, []byte(midLL), 0644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(be.ClangPath(), "-x", "ir", "-c", "-O2", "--target=x86_64-pc-windows-msvc", midLLPath, "-o", midObjPath).CombinedOutput(); err != nil {
		t.Fatalf("clang -c mid.ll failed: %v\n%s", err, string(out))
	}
	for i, optFlag := range []string{"/OPT:REF,ICF", "/OPT:REF,NOICF"} {
		exePath := filepath.Join(tmpDir, "probe_"+string(rune('0'+i))+".exe")
		linkOut, err := exec.Command(lldLink, "/ENTRY:mainCRTStartup", "/SUBSYSTEM:CONSOLE", "/NODEFAULTLIB", optFlag, "/OUT:"+exePath, objPath, midObjPath).CombinedOutput()
		if err != nil {
			t.Fatalf("lld-link %s failed on COFF .llgo_pcln$a/$m/$z: %v\n%s", optFlag, err, string(linkOut))
		}
	}
}

// TestPCLNNoMergePreservesDistinctPanicCallLocationsAtOs verifies that debug
// and line-table IR attaches LLVM's `nomerge` attribute to runtime panic/trap
// and stack-introspection call sites so SimplifyCFG/BranchFolding under -Os/-O2
// cannot merge two distinct panic branches into a single call with a line-0
// merged debug location (regression guard for GOROOT fixedbugs/issue5856.go).
func TestPCLNNoMergePreservesDistinctPanicCallLocationsAtOs(t *testing.T) {
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}
	cgu := lir.NewCGU("example.com/nomerge", 8)
	tyI1 := cgu.AddType(lir.PhysI1, 1, 1)
	tyPtr := cgu.AddType(lir.PhysPtr, 8, 8)
	tyVoid := cgu.AddType(lir.PhysVoid, 0, 1)
	fMain := cgu.InternSrcFile("/work/issue5856.go")

	cgu.AddFunc(lir.FuncSpec{
		Sym:     "runtime.gopanic",
		Linkage: lir.LinkExternal,
		Attr:    lir.AttrCold | lir.AttrNoReturn,
		Sig:     lir.FuncSig{CallConv: lir.CCGo, Params: []lir.ParamSpec{{TypeID: tyPtr}}},
	})
	fn := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/nomerge.TwoPanics",
		Linkage: lir.LinkExternal,
		Sig:     lir.FuncSig{CallConv: lir.CCGo, Params: []lir.ParamSpec{{TypeID: tyI1}, {TypeID: tyPtr}, {TypeID: tyPtr}}},
	})
	b0 := fn.NewBlock()
	b1 := fn.NewBlock()
	b2 := fn.NewBlock()
	cond := b0.AddValue(lir.OpParam, tyI1, 0, "")
	argA := b0.AddValue(lir.OpParam, tyPtr, 1, "")
	argB := b0.AddValue(lir.OpParam, tyPtr, 2, "")
	b0.Set(lir.BlockIf, []lir.ValueID{cond.ID}, []lir.BlockID{b1.BlockID(), b2.BlockID()})

	c1 := b1.AddValue(lir.OpCall, tyVoid, 0, "runtime.gopanic", argA.ID)
	c1.AddFlags(lir.FlagCold)
	c1.SetLoc(lir.SrcLoc{FileIdx: fMain, Line: 28})
	c1.SetInlSite(1)
	b1.Set(lir.BlockUnreachable, nil, nil)

	c2 := b2.AddValue(lir.OpCall, tyVoid, 0, "runtime.gopanic", argB.ID)
	c2.AddFlags(lir.FlagCold)
	c2.SetLoc(lir.SrcLoc{FileIdx: fMain, Line: 18})
	b2.Set(lir.BlockUnreachable, nil, nil)

	cgu.Debug = &lir.DebugInfo{
		Producer: "LLGo", UnitName: cgu.ID, Triple: spec.Triple,
		GOOS: spec.GOOS, GOARCH: spec.GOARCH, AddrSize: 8, DWARFVersion: 4,
		Files: []string{"/work/issue5856.go"},
		Subprograms: []lir.DebugSubprogram{{
			Sym: "example.com/nomerge.TwoPanics", Name: "example.com/nomerge.TwoPanics",
			IsDefined: true, Loc: lir.SrcLoc{FileIdx: fMain, Line: 16}, Line: 16,
			InlSites: []lir.DebugInlSite{{
				CalleeSym: "example.com/nomerge.f",
				CalleeLoc: lir.SrcLoc{FileIdx: fMain, Line: 23},
				CallLoc:   lir.SrcLoc{FileIdx: fMain, Line: 17},
				Parent:    -1, Line: 17,
			}},
		}},
	}

	rt, err := resolveTarget(spec, 8)
	if err != nil {
		t.Fatalf("resolveTarget: %v", err)
	}
	irPlain, err := EmitIR(cgu, backend.Options{Target: spec, OptLevel: backend.OptOs})
	if err != nil {
		t.Fatalf("EmitIR(plain): %v", err)
	}
	if strings.Contains(irPlain, " nomerge") {
		t.Fatalf("non-debug EmitIR must not emit nomerge:\n%s", irPlain)
	}

	irLT, err := emitModuleIRLineTables(cgu, rt, backend.Options{Target: spec, OptLevel: backend.OptOs}, irCompat{})
	if err != nil {
		t.Fatalf("emitModuleIRLineTables: %v", err)
	}
	if cnt := strings.Count(irLT, " nomerge"); cnt != 2 {
		t.Fatalf("line-table IR nomerge count = %d, want 2:\n%s", cnt, irLT)
	}

	be, err := New(Config{})
	if err != nil {
		t.Fatalf("llvm.New: %v", err)
	}
	defer be.Close()
	if be.ClangPath() == "" {
		return
	}
	tmpDir := t.TempDir()
	llPath := filepath.Join(tmpDir, "nomerge.ll")
	asmPath := filepath.Join(tmpDir, "nomerge.s")
	if err := os.WriteFile(llPath, []byte(irLT), 0644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(be.ClangPath(), "-x", "ir", "-S", "-Os", "--target="+rt.triple, llPath, "-o", asmPath).CombinedOutput(); err != nil {
		if strings.Contains(string(out), "No available targets") {
			t.Skipf("clang lacks target %s: %s", rt.triple, string(out))
		}
		t.Fatalf("clang -S -Os failed: %v\n%s", err, string(out))
	}
	asmBytes, err := os.ReadFile(asmPath)
	if err != nil {
		t.Fatal(err)
	}
	if cnt := strings.Count(string(asmBytes), "runtime.gopanic"); cnt < 2 {
		t.Fatalf("clang -Os merged distinct runtime.gopanic call sites (count=%d, want >= 2):\n%s", cnt, string(asmBytes))
	}
}

func TestUseEnumNoOutlineMatrix(t *testing.T) {
	cases := []struct {
		name string
		be   *Backend
		want bool
	}{
		{"nil_backend", nil, false},
		{"empty_clang", &Backend{clangMajor: 23}, false},
		{"llvm18", &Backend{clangPath: "clang", clangMajor: 18}, false},
		{"llvm21", &Backend{clangPath: "clang", clangMajor: 21}, false},
		{"llvm22", &Backend{clangPath: "clang", clangMajor: 22}, false},
		{"llvm23", &Backend{clangPath: "clang", clangMajor: 23}, true},
		{"llvm24", &Backend{clangPath: "clang", clangMajor: 24}, true},
		{"apple_clang21", &Backend{clangPath: "clang", clangMajor: 21, clangIsApple: true}, false},
		{"apple_clang23", &Backend{clangPath: "clang", clangMajor: 23, clangIsApple: true}, false},
	}
	for _, tc := range cases {
		if got := tc.be.useEnumNoOutline(); got != tc.want {
			t.Errorf("%s: useEnumNoOutline() = %v, want %v", tc.name, got, tc.want)
		}
	}
}
