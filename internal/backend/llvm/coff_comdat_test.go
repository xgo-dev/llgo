package llvm_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

func buildCOFFComdatTestCGU(id, useSym string) *lir.CGU {
	cgu := lir.NewCGU(id, 8)
	voidT := cgu.AddType(lir.PhysVoid, 0, 1)
	i8 := cgu.AddType(lir.PhysI8, 1, 1)
	i64 := cgu.AddType(lir.PhysI64, 8, 8)
	ptrT := cgu.AddType(lir.PhysPtr, 8, 8)
	arr4 := cgu.AddArrayType(i8, 4)
	useArr := cgu.AddArrayType(ptrT, 5)

	// 1. LinkOnceODR globals (quoted + simple identifier) and LinkWeakODR global.
	cgu.Globals = append(cgu.Globals,
		lir.Global{
			Sym:     "rtti.type.string.abc",
			TypeID:  arr4,
			Linkage: lir.LinkOnceODR,
			Vis:     lir.VisHidden,
			Const:   true,
			Align:   8,
			Data:    []byte("test"),
		},
		lir.Global{
			Sym:     "rtti.type.string.abc$gcdata",
			TypeID:  cgu.AddArrayType(i8, 1),
			Linkage: lir.LinkOnceODR,
			Vis:     lir.VisHidden,
			Const:   true,
			Align:   1,
			Data:    []byte{1},
		},
		lir.Global{
			Sym:     "rtti.eqval.string.abc",
			TypeID:  ptrT,
			Linkage: lir.LinkOnceODR,
			Vis:     lir.VisHidden,
			Const:   true,
			Align:   8,
			Data:    make([]byte, 8),
			Relocs:  []lir.Reloc{{Offset: 0, Sym: "rtti.eq.string.abc", Kind: lir.RelocAbsPtr}},
		},
		lir.Global{
			Sym:     "simple_odr",
			TypeID:  i64,
			Linkage: lir.LinkWeakODR,
			Const:   true,
			Align:   8,
			Data:    make([]byte, 8),
		},
		// Non-ODR and external-decl globals must NOT emit comdat.
		lir.Global{
			Sym:        "ext.decl.only",
			TypeID:     i64,
			Linkage:    lir.LinkOnceODR,
			ExternDecl: true,
		},
		lir.Global{
			Sym:     useSym,
			TypeID:  useArr,
			Linkage: lir.LinkExternal,
			Const:   true,
			Align:   8,
			Data:    make([]byte, 40),
			Relocs: []lir.Reloc{
				{Offset: 0, Sym: "rtti.type.string.abc", Kind: lir.RelocAbsPtr},
				{Offset: 8, Sym: "rtti.type.string.abc$gcdata", Kind: lir.RelocAbsPtr},
				{Offset: 16, Sym: "rtti.eqval.string.abc", Kind: lir.RelocAbsPtr},
				{Offset: 24, Sym: "simple_odr", Kind: lir.RelocAbsPtr},
				{Offset: 32, Sym: "generic.Inst[int]", Kind: lir.RelocAbsPtr},
			},
		},
	)

	// 2. LinkOnceODR function with section + attributes.
	eqFn := cgu.AddFunc(lir.FuncSpec{
		Sym:     "rtti.eq.string.abc",
		Sig:     lir.FuncSig{Results: []lir.TypeID{i64}},
		Linkage: lir.LinkOnceODR,
		Vis:     lir.VisHidden,
		Attr:    lir.AttrNoUnwind,
		Section: lir.SectionAttr{Kind: 1},
	})
	bEq := eqFn.AddBlock()
	c1 := eqFn.AddValue(bEq, lir.OpConstInt, i64, 1, "")
	eqFn.SetBlock(bEq, lir.BlockRet, []ssa.ValueID{c1}, nil)

	// 3. LinkWeakODR function with EH personality.
	genFn := cgu.AddFunc(lir.FuncSpec{
		Sym:     "generic.Inst[int]",
		Sig:     lir.FuncSig{Results: []lir.TypeID{i64}},
		Linkage: lir.LinkWeakODR,
	})
	bGen := genFn.AddBlock()
	bNorm := genFn.AddBlock()
	bLPad := genFn.AddBlock()
	cal := genFn.AddValue(bGen, lir.OpCall, i64, 0, "ext.callee")
	genFn.SetBlock(bGen, lir.BlockInvoke, []ssa.ValueID{cal}, []ssa.BlockID{bNorm, bLPad})
	genFn.SetBlock(bNorm, lir.BlockRet, []ssa.ValueID{cal}, nil)
	lp := genFn.AddValue(bLPad, lir.OpLandingPad, ptrT, 0, "__gxx_personality_v0")
	genFn.Value(lp).AddFlags(lir.FlagCleanup)
	_ = genFn.AddValue(bLPad, lir.OpResume, voidT, 0, "", lp)
	genFn.SetBlock(bLPad, lir.BlockUnreachable, nil, nil)

	// 4. Bodyless declaration must NOT emit comdat.
	cgu.AddFunc(lir.FuncSpec{
		Sym:     "ext.callee",
		Sig:     lir.FuncSig{Results: []lir.TypeID{i64}},
		Linkage: lir.LinkExternal,
	})
	return cgu
}

func TestWindowsCOFFComdatDeduplicatesODRGlobalsAndFuncs(t *testing.T) {
	winSpec, err := target.Resolve("windows", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	linSpec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}

	cguA := buildCOFFComdatTestCGU("pkg.a", "pkg.a.$use")
	cguB := buildCOFFComdatTestCGU("pkg.b", "pkg.b.$use")

	irA, err := llvm.EmitIR(cguA, backend.Options{Target: winSpec})
	if err != nil {
		t.Fatalf("EmitIR(windows/amd64 A): %v", err)
	}
	irB, err := llvm.EmitIR(cguB, backend.Options{Target: winSpec})
	if err != nil {
		t.Fatalf("EmitIR(windows/amd64 B): %v", err)
	}

	assertContainsAll(t, irA,
		`$"rtti.type.string.abc" = comdat any`,
		`$"rtti.type.string.abc$gcdata" = comdat any`,
		`$"rtti.eqval.string.abc" = comdat any`,
		`$"rtti.eq.string.abc" = comdat any`,
		`$"generic.Inst[int]" = comdat any`,
		`$simple_odr = comdat any`,
		`@"rtti.type.string.abc" = linkonce_odr hidden constant [4 x i8] c"test", comdat, align 8`,
		`@simple_odr = weak_odr constant i64 zeroinitializer, comdat, align 8`,
		`define linkonce_odr hidden i64 @"rtti.eq.string.abc"() #0 section ".text$startup" comdat`,
		`define weak_odr i64 @"generic.Inst[int]"() #1 comdat personality ptr @__gxx_personality_v0`,
	)
	if strings.Contains(irA, `$"ext.decl.only" = comdat`) || strings.Contains(irA, `$"pkg.a.$use" = comdat`) {
		t.Fatalf("non-ODR or extern-decl global unexpectedly emitted comdat:\n%s", irA)
	}

	// Non-COFF targets must NOT emit COFF comdat declarations.
	irLin, err := llvm.EmitIR(cguA, backend.Options{Target: linSpec})
	if err != nil {
		t.Fatalf("EmitIR(linux/amd64): %v", err)
	}
	if strings.Contains(irLin, "comdat") {
		t.Fatalf("linux/amd64 IR unexpectedly emitted COFF comdat:\n%s", irLin)
	}

	// Windows COFF CGU with no ODR symbols must emit zero comdat declarations.
	cguPlain := lir.NewCGU("pkg.plain", 8)
	i64Plain := cguPlain.AddType(lir.PhysI64, 8, 8)
	cguPlain.Globals = append(cguPlain.Globals, lir.Global{
		Sym:     "pkg.plain.X",
		TypeID:  i64Plain,
		Linkage: lir.LinkExternal,
		Align:   8,
	})
	irPlain, err := llvm.EmitIR(cguPlain, backend.Options{Target: winSpec})
	if err != nil {
		t.Fatalf("EmitIR(windows/amd64 plain): %v", err)
	}
	if strings.Contains(irPlain, "comdat") {
		t.Fatalf("plain windows/amd64 CGU unexpectedly emitted comdat:\n%s", irPlain)
	}

	// End-to-end COFF object compilation and lld-link deduplication check when tools exist.
	clangPath, errC := exec.LookPath("clang")
	lldLinkPath, errL := exec.LookPath("lld-link")
	if errC != nil || errL != nil {
		return
	}
	tmpDir := t.TempDir()
	objA := filepath.Join(tmpDir, "a.obj")
	objB := filepath.Join(tmpDir, "b.obj")
	for _, item := range []struct {
		ir  string
		ll  string
		obj string
	}{
		{irA, filepath.Join(tmpDir, "a.ll"), objA},
		{irB, filepath.Join(tmpDir, "b.ll"), objB},
	} {
		if err := os.WriteFile(item.ll, []byte(item.ir), 0o600); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(clangPath, "-x", "ir", "-O2", "-Wno-override-module", "--target=x86_64-pc-windows-msvc", "-c", item.ll, "-o", item.obj)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("clang windows/amd64 failed: %v\n%s\n--- IR ---\n%s", err, string(out), item.ir)
		}
	}
	// Provide stub definitions for ext.callee and __gxx_personality_v0 so lld-link completes cleanly.
	stubLL := filepath.Join(tmpDir, "stub.ll")
	stubObj := filepath.Join(tmpDir, "stub.obj")
	stubIR := `target triple = "x86_64-pc-windows-msvc"
define i64 @"ext.callee"() { ret i64 0 }
define i32 @__gxx_personality_v0(...) { ret i32 0 }
`
	if err := os.WriteFile(stubLL, []byte(stubIR), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(clangPath, "-x", "ir", "-O2", "-Wno-override-module", "--target=x86_64-pc-windows-msvc", "-c", stubLL, "-o", stubObj).CombinedOutput(); err != nil {
		t.Fatalf("clang stub failed: %v\n%s", err, string(out))
	}
	dllOut := filepath.Join(tmpDir, "dedup.dll")
	cmd := exec.Command(lldLinkPath, "/nodefaultlib", "/noentry", "/dll", "/out:"+dllOut, objA, objB, stubObj)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("lld-link duplicate ODR COFF symbols failed: %v\n%s", err, string(out))
	}
}

// TestWindowsNoUnwindEmitsUWTable verifies that defined AttrNoUnwind functions
// on Windows targets retain both `nounwind` and `uwtable(sync)` so LLVM emits
// Win64 .pdata/.xdata (.seh_proc) unwind metadata required by RtlVirtualUnwind.
func TestWindowsNoUnwindEmitsUWTable(t *testing.T) {
	spec, err := target.Resolve("windows", "amd64", "")
	if err != nil {
		t.Fatalf("target.Resolve(windows/amd64): %v", err)
	}
	cgu := lir.NewCGU("win.uwtable", 8)
	i64T := cgu.AddType(lir.PhysI64, 8, 8)
	fn := cgu.AddFunc(lir.FuncSpec{
		Sym:     "runtime.winNoUnwindHelper",
		Sig:     lir.FuncSig{CallConv: lir.CCGo, Results: []lir.TypeID{i64T}},
		Linkage: lir.LinkExternal,
		Vis:     lir.VisHidden,
		Attr:    lir.AttrNoInline | lir.AttrNoUnwind | lir.AttrPreserveFP,
	})
	b := fn.AddBlock()
	z := fn.AddValue(b, lir.OpConstInt, i64T, 0, "")
	fn.SetBlock(b, lir.BlockRet, []ssa.ValueID{z}, nil)

	ir, err := llvm.EmitIR(cgu, backend.Options{Target: spec, OptLevel: backend.OptO2})
	if err != nil {
		t.Fatalf("EmitIR(windows/amd64): %v", err)
	}
	if !strings.Contains(ir, "nounwind") || !strings.Contains(ir, "uwtable(sync)") {
		t.Fatalf("windows/amd64 AttrNoUnwind function missing nounwind or uwtable(sync):\n%s", ir)
	}

	// Verify clang emits .seh_proc for the nounwind + uwtable(sync) function.
	if clangPath, errC := exec.LookPath("clang"); errC == nil {
		tmpDir := t.TempDir()
		llPath := filepath.Join(tmpDir, "uw.ll")
		asmPath := filepath.Join(tmpDir, "uw.s")
		if err := os.WriteFile(llPath, []byte(ir), 0o600); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command(clangPath, "-x", "ir", "-O2", "-Wno-override-module", "--target=x86_64-pc-windows-msvc", "-S", llPath, "-o", asmPath).CombinedOutput(); err != nil {
			t.Fatalf("clang -S windows/amd64 failed: %v\n%s", err, string(out))
		}
		asmBytes, err := os.ReadFile(asmPath)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(asmBytes), ".seh_proc") {
			t.Fatalf("windows/amd64 asm for nounwind+uwtable(sync) missing .seh_proc:\n%s", string(asmBytes))
		}
	}
}
