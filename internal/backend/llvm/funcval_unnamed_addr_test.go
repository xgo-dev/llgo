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

func TestEmitFuncValUnnamedAddrAndCOFFComdatAndO2DCE(t *testing.T) {
	cgu := lir.NewCGU("example.com/fvalir", 8)
	ptrT := cgu.AddType(lir.PhysPtr, 8, 8)
	i64T := cgu.AddType(lir.PhysI64, 8, 8)

	// 1. Read-only UnnamedAddr $fval pointing to internal helper `foldMe`.
	cgu.Globals = append(cgu.Globals, lir.Global{
		Sym:         "example.com/fvalir.foldMe$fval",
		TypeID:      ptrT,
		Linkage:     lir.LinkOnceODR,
		Vis:         lir.VisHidden,
		Const:       true,
		UnnamedAddr: true,
		Align:       8,
		Data:        make([]byte, 8),
		Relocs:      []lir.Reloc{{Offset: 0, Sym: "example.com/fvalir.foldMe", Kind: lir.RelocAbsPtr}},
	})

	// Internal target function returning 42.
	foldFn := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/fvalir.foldMe",
		Linkage: lir.LinkInternal,
		Vis:     lir.VisHidden,
		Attr:    lir.AttrNoUnwind,
		Sig:     lir.FuncSig{Results: []lir.TypeID{i64T}},
	})
	bf := foldFn.AddBlock()
	c42 := foldFn.AddValue(bf, lir.OpConstInt, i64T, 42, "")
	foldFn.SetBlock(bf, lir.BlockRet, []ssa.ValueID{c42}, nil)

	// Caller loads code pointer from foldMe$fval and calls it indirectly.
	// Because foldMe$fval is linkonce_odr hidden unnamed_addr constant, LLVM -O2
	// devirtualizes + inlines the call AND completely deletes foldMe$fval!
	caller := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/fvalir.Caller",
		Linkage: lir.LinkExternal,
		Attr:    lir.AttrNoUnwind,
		Sig:     lir.FuncSig{Results: []lir.TypeID{i64T}},
	})
	bc := caller.AddBlock()
	fvAddr := caller.AddValue(bc, lir.OpSymAddr, ptrT, 0, "example.com/fvalir.foldMe$fval")
	codePtr := caller.AddValue(bc, lir.OpLoad, ptrT, 8, "", fvAddr)
	res := caller.AddValue(bc, lir.OpCallIndirect, i64T, int64(lir.CCGo), "", codePtr)
	caller.SetCallSig(res, lir.FuncSig{CallConv: lir.CCGo, Results: []lir.TypeID{i64T}})
	caller.SetBlock(bc, lir.BlockRet, []ssa.ValueID{res}, nil)

	// Add enough sibling functions so ShardCGU splits into >= 2 code shards.
	for i := range 6 {
		sf := cgu.AddFunc(lir.FuncSpec{
			Sym:     "example.com/fvalir.Sib" + string(rune('A'+i)),
			Linkage: lir.LinkExternal,
			Attr:    lir.AttrNoUnwind,
			Sig:     lir.FuncSig{Results: []lir.TypeID{i64T}},
		})
		bs := sf.AddBlock()
		cv := sf.AddValue(bs, lir.OpConstInt, i64T, int64(i+1), "")
		sf.SetBlock(bs, lir.BlockRet, []ssa.ValueID{cv}, nil)
	}

	shards, err := lir.ShardCGU(cgu, lir.ShardOptions{
		TargetShardWeight: 1,
		SoloFuncWeight:    1000,
		MinFuncsToShard:   2,
		FixedBuckets:      2,
	})
	if err != nil {
		t.Fatalf("ShardCGU: %v", err)
	}
	if len(shards) < 2 {
		t.Fatalf("expected >= 2 shards, got %d", len(shards))
	}

	var callerShard *lir.CGU
	for _, sc := range shards {
		if f := sc.Func("example.com/fvalir.Caller"); f != nil && f.NumBlocks() > 0 {
			callerShard = sc
			break
		}
	}
	if callerShard == nil {
		t.Fatal("missing shard owning Caller")
	}

	// Verify exact LLVM IR syntax on Darwin, Linux ELF, and Windows COFF!
	darwinSpec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}
	winSpec, err := target.Resolve("windows", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	linSpec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}

	irDarwin, err := llvm.EmitIR(callerShard, backend.Options{Target: darwinSpec, OptLevel: backend.OptO2})
	if err != nil {
		t.Fatalf("EmitIR(darwin): %v", err)
	}
	const wantDarwin = `@"example.com/fvalir.foldMe$fval" = linkonce_odr hidden unnamed_addr constant ptr @"example.com/fvalir.foldMe", align 8`
	if !strings.Contains(irDarwin, wantDarwin) {
		t.Fatalf("Darwin IR missing %q:\n%s", wantDarwin, irDarwin)
	}
	if strings.Contains(irDarwin, "weak_odr") {
		t.Fatalf("sharded $fval unexpectedly promoted to weak_odr:\n%s", irDarwin)
	}

	irLinux, err := llvm.EmitIR(callerShard, backend.Options{Target: linSpec, OptLevel: backend.OptO2})
	if err != nil {
		t.Fatalf("EmitIR(linux): %v", err)
	}
	if !strings.Contains(irLinux, wantDarwin) {
		t.Fatalf("Linux ELF IR missing %q:\n%s", wantDarwin, irLinux)
	}

	irWin, err := llvm.EmitIR(callerShard, backend.Options{Target: winSpec, OptLevel: backend.OptO2})
	if err != nil {
		t.Fatalf("EmitIR(windows): %v", err)
	}
	assertContainsAll(t, irWin,
		`$"example.com/fvalir.foldMe$fval" = comdat any`,
		`@"example.com/fvalir.foldMe$fval" = linkonce_odr hidden unnamed_addr constant ptr @"example.com/fvalir.foldMe", comdat, align 8`,
	)

	// Verify real LLVM -O2 COMPLETELY DELETES foldMe$fval when the indirect call is folded!
	clangPath, errC := exec.LookPath("clang")
	if errC != nil {
		t.Skip("clang unavailable for -O2 GlobalDCE verification")
	}
	// Use host-compatible spec for real clang -O2 -S -emit-llvm check.
	hostSpec, err := target.Resolve("", "", "")
	if err != nil {
		t.Fatalf("target.Resolve host: %v", err)
	}
	irHost, err := llvm.EmitIR(callerShard, backend.Options{Target: hostSpec, OptLevel: backend.OptO2})
	if err != nil {
		t.Fatalf("EmitIR(host): %v", err)
	}
	tmpDir := t.TempDir()
	inLL := filepath.Join(tmpDir, "in.ll")
	optLL := filepath.Join(tmpDir, "opt.ll")
	if err := os.WriteFile(inLL, []byte(irHost), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(clangPath, "-x", "ir", "-O2", "-S", "-emit-llvm", "-Wno-override-module", inLL, "-o", optLL)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("clang -O2 -S -emit-llvm failed: %v\n%s\n--- IR ---\n%s", err, string(out), irHost)
	}
	optBytes, err := os.ReadFile(optLL)
	if err != nil {
		t.Fatal(err)
	}
	optIR := string(optBytes)
	if strings.Contains(optIR, `foldMe$fval`) {
		t.Fatalf("LLVM -O2 failed to DCE folded $fval global:\n%s", optIR)
	}

	// Verify UnnamedAddr on a non-const global emits `unnamed_addr global`.
	cguMut := lir.NewCGU("example.com/mutua", 8)
	i64Mut := cguMut.AddType(lir.PhysI64, 8, 8)
	cguMut.Globals = append(cguMut.Globals, lir.Global{
		Sym:         "example.com/mutua.G",
		TypeID:      i64Mut,
		Linkage:     lir.LinkInternal,
		Vis:         lir.VisHidden,
		UnnamedAddr: true,
		Align:       8,
	})
	irMut, err := llvm.EmitIR(cguMut, backend.Options{Target: darwinSpec})
	if err != nil {
		t.Fatalf("EmitIR(mutua): %v", err)
	}
	if !strings.Contains(irMut, `@"example.com/mutua.G" = internal unnamed_addr global i64 zeroinitializer, align 8`) {
		t.Fatalf("missing unnamed_addr global in IR:\n%s", irMut)
	}
}
