package llvm

import (
	"bytes"
	"debug/elf"
	"debug/macho"
	"debug/pe"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/target"
)

func TestFormatGoFuncNameAndPCLNFlags(t *testing.T) {
	nameCases := []struct {
		cguID string
		sym   string
		want  string
	}{
		{"llgo.entry.main", "main", "runtime.main"},
		{"main", "main", "main"},
		{"main", "main.main", "main.main"},
		{"main", "(*test/mysync.WaitGroup).Add", "test/mysync.(*WaitGroup).Add"},
		{"main", "(main.Wrapper).Get", "main.Wrapper.Get"},
		{"main", "(*example.com/pkg.Box[int]).Set", "example.com/pkg.(*Box[int]).Set"},
		{"main", "main.main$func1", "main.main.func1"},
		{"main", "main.main$func1$func2", "main.main.func1.2"},
		{"main", "main.worker$resume", "main.worker"},
		{"main", "main.worker$coro", "main.worker"},
		{"main", "main.worker$rescoro", "main.worker"},
		{"main", "(*pkg/sub.T).Run$func1$resume", "pkg/sub.(*T).Run.func1"},
	}
	for _, tc := range nameCases {
		if got := formatGoFuncName(tc.cguID, tc.sym); got != tc.want {
			t.Errorf("formatGoFuncName(%q, %q) = %q, want %q", tc.cguID, tc.sym, got, tc.want)
		}
	}

	if f := classifyPCLNFlags("llgo.entry.main", "main"); f != pclnFlagMainEntry {
		t.Fatalf("entry main flags = %d, want %d", f, pclnFlagMainEntry)
	}
	for _, sym := range []string{
		"main.f$deferUnwind",
		"main.f$resumeUnwind",
		"runtime.checkNil",
		"runtime.checkBounds",
		"runtime.checkSliceBounds",
		"runtime.rtRuntimeErrorPanic",
		"runtime.ehBacktrace",
		"__llgo_rt_capture_panic_stack",
	} {
		if f := classifyPCLNFlags("main", sym); f != pclnFlagSkip {
			t.Errorf("classifyPCLNFlags(%q) = %d, want pclnFlagSkip", sym, f)
		}
	}
	if f := classifyPCLNFlags("main", "main.main"); f != 0 {
		t.Errorf("classifyPCLNFlags(main.main) = %d, want 0", f)
	}
}

func TestPCLNPayloadEncodingAndAsmHelpers(t *testing.T) {
	rec := &pclnFuncRecord{
		asmSym:  "_(*test/mysync.WaitGroup).Add",
		origSym: "(*test/mysync.WaitGroup).Add",
		goName:  "test/mysync.(*WaitGroup).Add",
		fnSize:  64,
		flags:   0,
	}
	f0 := rec.internFile("./mysync.go")
	f1 := rec.internFile("??")
	if rec.files[f0] != "mysync.go" || rec.files[f1] != "??" {
		t.Fatalf("unexpected interned files: %v", rec.files)
	}
	// Duplicate intern returns same index.
	if rec.internFile("./mysync.go") != f0 {
		t.Fatal("internFile failed to deduplicate")
	}
	// Unsorted + duplicate consecutive lines should compact cleanly.
	rec.lines = []pclnLineEntry{
		{pcOff: 16, fileIdx: f0, line: 20},
		{pcOff: 4, fileIdx: f0, line: 10},
		{pcOff: 8, fileIdx: f0, line: 10},  // consecutive duplicate -> collapsed
		{pcOff: 4, fileIdx: f1, line: 12},  // same pcOff -> overwrites earlier entry
		{pcOff: 24, fileIdx: f0, line: 20}, // consecutive duplicate -> collapsed
	}
	n0 := rec.internInlName("test/mysync.(*WaitGroup).inner")
	if rec.internInlName("test/mysync.(*WaitGroup).inner") != n0 {
		t.Fatal("internInlName failed to deduplicate")
	}
	rec.inlRanges = []pclnInlRange{
		{startOff: 4, endOff: 16, nameIdx: n0, callFileIdx: f0, callLine: 15, parentIdx: -1},
		{startOff: 8, endOff: 12, nameIdx: n0, callFileIdx: f1, callLine: 18, parentIdx: 0},
	}

	payload := encodePCLNPayload(rec)
	if len(payload) == 0 {
		t.Fatal("empty encoded payload")
	}
	if cleanPCLNFile("./a\\b.go") != "a/b.go" || cleanPCLNFile(".") != "" {
		t.Fatalf("cleanPCLNFile unexpected")
	}
}

func TestEmitRuntimePCLNHooksAcrossTargets(t *testing.T) {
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
			tyVoid := cgu.AddType(lir.PhysVoid, 0, 1)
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
			_ = tyVoid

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
				// Verify hook appears exactly once (gopanic, NOT ehRaiseGoexit).
				if cnt := strings.Count(ir, `call void @__llgo_rt_capture_panic_stack(`); cnt != 1 {
					t.Fatalf("capture panic stack hook count = %d, want 1:\n%s", cnt, ir)
				}
			} else if strings.Contains(ir, `__llgo_rt_capture_panic_stack`) {
				t.Fatalf("unexpected panic hook on %s/%s:\n%s", tc.goos, tc.goarch, ir)
			}
		})
	}
}

func buildNestedInlineTestCGU(spec *target.Spec) *lir.CGU {
	cgu := lir.NewCGU("example.com/pclntest", spec.PtrSize())
	tyVoid := cgu.AddType(lir.PhysVoid, 0, 1)
	tyI64 := cgu.AddType(lir.PhysI64, 8, 8)
	fMain := cgu.InternSrcFile("/tmp/test_pcln.go")
	fVirt := cgu.InternSrcFile("??")

	ext := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/pclntest.sink",
		Linkage: lir.LinkExternal,
		Sig:     lir.FuncSig{CallConv: lir.CCGo, Params: []lir.ParamSpec{{TypeID: tyI64}}},
	})
	_ = ext

	// Function 1: contains 2-level nested inlining + //line :1 ("??") directive.
	fn1 := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/pclntest.Caller",
		Linkage: lir.LinkExternal,
		Sig:     lir.FuncSig{CallConv: lir.CCGo, Params: []lir.ParamSpec{{TypeID: tyI64}}},
	})
	b1 := fn1.NewBlock()
	p0 := b1.AddValue(lir.OpParam, tyI64, 0, "")
	c1 := b1.AddValue(lir.OpCall, tyVoid, 0, "example.com/pclntest.sink", p0.ID)
	c1.SetLoc(lir.SrcLoc{FileIdx: fMain, Line: 52})
	c1.SetInlSite(2)
	c2 := b1.AddValue(lir.OpCall, tyVoid, 0, "example.com/pclntest.sink", p0.ID)
	c2.SetLoc(lir.SrcLoc{FileIdx: fVirt, Line: 1})
	c2b := b1.AddValue(lir.OpCall, tyVoid, 0, "(*example.com/pclntest.Box).Run", p0.ID)
	c2b.SetLoc(lir.SrcLoc{FileIdx: fMain, Line: 24})
	b1.Set(lir.BlockRet, nil, nil)
	b1.SetTermLoc(lir.SrcLoc{FileIdx: fMain, Line: 25})

	// Function 2: LinkOnceODR + NoInline (exercises COMDAT on COFF & stays live at -O2).
	fn2 := cgu.AddFunc(lir.FuncSpec{
		Sym:     "(*example.com/pclntest.Box).Run",
		Linkage: lir.LinkOnceODR,
		Attr:    lir.AttrNoInline,
		Sig:     lir.FuncSig{CallConv: lir.CCGo, Params: []lir.ParamSpec{{TypeID: tyI64}}},
	})
	b2 := fn2.NewBlock()
	q0 := b2.AddValue(lir.OpParam, tyI64, 0, "")
	c3 := b2.AddValue(lir.OpCall, tyVoid, 0, "example.com/pclntest.sink", q0.ID)
	c3.SetLoc(lir.SrcLoc{FileIdx: fMain, Line: 80})
	b2.Set(lir.BlockRet, nil, nil)
	b2.SetTermLoc(lir.SrcLoc{FileIdx: fMain, Line: 81})

	cgu.Debug = &lir.DebugInfo{
		Producer:     "LLGo NewGen",
		UnitName:     cgu.ID,
		Triple:       spec.Triple,
		GOOS:         spec.GOOS,
		GOARCH:       spec.GOARCH,
		AddrSize:     spec.PtrSize(),
		DWARFVersion: 4,
		Files:        []string{"/tmp/test_pcln.go", "??"},
		Subprograms: []lir.DebugSubprogram{
			{Sym: "example.com/pclntest.sink", Name: "example.com/pclntest.sink", IsDefined: false},
			{
				Sym:       "example.com/pclntest.Caller",
				Name:      "example.com/pclntest.Caller",
				IsDefined: true,
				Loc:       lir.SrcLoc{FileIdx: fMain, Line: 20},
				Line:      20,
				InlSites: []lir.DebugInlSite{
					{
						CalleeSym: "example.com/pclntest.mid",
						CalleeLoc: lir.SrcLoc{FileIdx: fMain, Line: 40},
						CallLoc:   lir.SrcLoc{FileIdx: fMain, Line: 22},
						Parent:    -1,
						Line:      22,
					},
					{
						CalleeSym: "example.com/pclntest.leaf",
						CalleeLoc: lir.SrcLoc{FileIdx: fMain, Line: 50},
						CallLoc:   lir.SrcLoc{FileIdx: fMain, Line: 42},
						Parent:    0,
						Line:      42,
					},
				},
			},
			{
				Sym:       "(*example.com/pclntest.Box).Run",
				Name:      "(*example.com/pclntest.Box).Run",
				IsDefined: true,
				Loc:       lir.SrcLoc{FileIdx: fMain, Line: 79},
				Line:      79,
			},
		},
	}
	return cgu
}

func TestCompileObjectWithPCLNCrossTarget(t *testing.T) {
	be, err := New(Config{})
	if err != nil {
		t.Fatalf("llvm.New: %v", err)
	}
	defer be.Close()
	if be.ClangPath() == "" {
		t.Skip("clang not available")
	}

	targets := []struct {
		goos, goarch string
		debugInfo    bool
		opt          backend.OptLevel
	}{
		{"darwin", "arm64", false, backend.OptO2},
		{"darwin", "arm64", true, backend.OptO0},
		{"darwin", "arm64", true, backend.OptO2},
		{"linux", "amd64", false, backend.OptO2},
		{"linux", "arm64", false, backend.OptO2},
		{"linux", "386", false, backend.OptO2},
		{"linux", "arm", false, backend.OptO2},
		{"linux", "riscv64", false, backend.OptO2},
		{"windows", "amd64", false, backend.OptO2},
		{"windows", "arm64", false, backend.OptO2},
		{"wasip1", "wasm", false, backend.OptO2},
	}

	for _, tc := range targets {
		name := tc.goos + "_" + tc.goarch
		if tc.debugInfo {
			name += "_dbg"
		}
		if tc.opt == backend.OptO0 {
			name += "_O0"
		}
		t.Run(name, func(t *testing.T) {
			spec, err := target.Resolve(tc.goos, tc.goarch, "")
			if err != nil {
				t.Fatalf("target.Resolve: %v", err)
			}
			cgu := buildNestedInlineTestCGU(spec)
			out, err := be.CompileCGU(cgu, backend.Options{
				Target:     spec,
				OptLevel:   tc.opt,
				EmitObject: true,
				DebugInfo:  tc.debugInfo,
			})
			if err != nil {
				if strings.Contains(err.Error(), "No available targets are compatible with triple") {
					t.Skipf("clang lacks target %s (%s): %v", name, spec.Triple, err)
				}
				t.Fatalf("CompileCGU(%s): %v", name, err)
			}
			if len(out.Object) == 0 {
				t.Fatalf("CompileCGU(%s) returned empty object", name)
			}
			if tc.goos == "wasip1" {
				return
			}

			objPath := filepath.Join(t.TempDir(), "out.o")
			if err := os.WriteFile(objPath, out.Object, 0o600); err != nil {
				t.Fatalf("write obj: %v", err)
			}
			switch tc.goos {
			case "darwin":
				mf, err := macho.Open(objPath)
				if err != nil {
					t.Fatalf("macho.Open: %v", err)
				}
				defer mf.Close()
				sec := mf.Section("__llgo_pcln")
				if sec == nil || sec.Size < 48 {
					t.Fatalf("darwin missing/short __llgo_pcln section: %+v", sec)
				}
				hasDwarf := mf.Section("__debug_info") != nil
				if tc.debugInfo && !hasDwarf {
					t.Fatal("darwin DebugInfo=true unexpectedly stripped __debug_info")
				}
				if !tc.debugInfo && hasDwarf {
					t.Fatal("darwin DebugInfo=false unexpectedly kept __debug_info")
				}
			case "linux":
				ef, err := elf.Open(objPath)
				if err != nil {
					t.Fatalf("elf.Open: %v", err)
				}
				defer ef.Close()
				pclnCount := 0
				for _, s := range ef.Sections {
					if s.Name == "llgo_pcln" && s.Size > 0 {
						pclnCount++
					}
					if !tc.debugInfo && strings.HasPrefix(s.Name, ".debug_") && s.Name != ".debug_frame" {
						t.Fatalf("linux DebugInfo=false unexpectedly kept %s", s.Name)
					}
				}
				if pclnCount < 2 {
					t.Fatalf("linux expected >=2 llgo_pcln sections, got %d", pclnCount)
				}
			case "windows":
				pf, err := pe.Open(objPath)
				if err != nil {
					t.Fatalf("pe.Open: %v", err)
				}
				defer pf.Close()
				pclnCount := 0
				for _, s := range pf.Sections {
					if s.Name == ".llgo_pcln$m" && s.Size > 0 {
						pclnCount++
					}
					if !tc.debugInfo && strings.HasPrefix(s.Name, ".debug_") {
						t.Fatalf("windows DebugInfo=false unexpectedly kept %s", s.Name)
					}
				}
				if pclnCount < 2 {
					t.Fatalf("windows expected >=2 .llgo_pcln$m sections, got %d", pclnCount)
				}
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
		Producer: "LLGo NewGen", UnitName: cgu.ID, Triple: spec.Triple,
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
	} else if strings.Contains(irPlain, `"nooutline"`) {
		t.Fatalf("non-debug EmitIR must not force nooutline:\n%s", irPlain)
	}
	if irLT, err := emitModuleIRLineTables(cgu, rt, optsNoDbg, false); err != nil {
		t.Fatalf("emitModuleIRLineTables: %v", err)
	} else if !strings.Contains(irLT, `"nooutline"`) {
		t.Fatalf("line-table IR missing nooutline attribute:\n%s", irLT)
	}
	if irDbg, err := EmitIR(cgu, backend.Options{Target: spec, OptLevel: backend.OptO2, DebugInfo: true}); err != nil {
		t.Fatalf("EmitIR(-g): %v", err)
	} else if !strings.Contains(irDbg, `"nooutline"`) {
		t.Fatalf("-g EmitIR missing nooutline attribute:\n%s", irDbg)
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
