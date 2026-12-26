package llvm_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

// TestLandingPadSelectorPreserved verifies that emitLandingPad extracts field 1
// (the i32 EH selector) and keeps it live across landingpad entry on both defer
// and cleanup pads, and compiles cleanly at -O0..-O3 with 16 live pointer PHIs
// entering a shared landingpad (guarding against LLVM AArch64 -O0 RegAllocFast
// dropping a PHI reload when live-in $x1 is dead).
func TestLandingPadSelectorPreserved(t *testing.T) {
	cgu := lir.NewCGU("eh_selector_test", 8)
	voidT := cgu.AddType(lir.PhysVoid, 0, 1)
	i32T := cgu.AddType(lir.PhysI32, 4, 4)
	i64T := cgu.AddType(lir.PhysI64, 8, 8)
	ptrT := cgu.AddType(lir.PhysPtr, 8, 8)
	lpPairT := cgu.AddStructType(16, 8, false, ptrT, i32T)

	fn := cgu.AddFunc(lir.FuncSpec{
		Sym: "pkg.Defer16Phis",
		Sig: lir.FuncSig{
			Params: []lir.ParamSpec{{TypeID: ptrT}},
		},
	})
	b0 := fn.AddBlock()
	bMid := fn.AddBlock()
	bDone := fn.AddBlock()
	bLPad := fn.AddBlock()

	slot := fn.AddValue(b0, lir.OpParam, ptrT, 0, "")
	const nPhi = 16
	aVals := make([]ssa.ValueID, nPhi)
	for i := range nPhi {
		idx := fn.AddValue(b0, lir.OpConstInt, i64T, int64(i), "")
		aVals[i] = fn.AddValue(b0, lir.OpCall, ptrT, 0, "ext.mk", idx)
		fn.Value(aVals[i]).AddFlags(lir.FlagNoUnwind)
	}
	inv0 := fn.AddValue(b0, lir.OpCall, voidT, 0, "ext.mayThrow")
	fn.SetBlock(b0, lir.BlockInvoke, []ssa.ValueID{inv0}, []ssa.BlockID{bMid, bLPad})

	bVals := make([]ssa.ValueID, nPhi)
	for i := range nPhi {
		idx := fn.AddValue(bMid, lir.OpConstInt, i64T, int64(i+100), "")
		bVals[i] = fn.AddValue(bMid, lir.OpCall, ptrT, 0, "ext.mk", idx)
		fn.Value(bVals[i]).AddFlags(lir.FlagNoUnwind)
	}
	inv1 := fn.AddValue(bMid, lir.OpCall, voidT, 0, "ext.mayThrow")
	fn.SetBlock(bMid, lir.BlockInvoke, []ssa.ValueID{inv1}, []ssa.BlockID{bDone, bLPad})

	fn.SetBlock(bDone, lir.BlockRet, nil, nil)

	phis := make([]ssa.ValueID, nPhi)
	for i := range nPhi {
		phis[i] = fn.AddValue(bLPad, lir.OpPhi, ptrT, 0, "", aVals[i], bVals[i])
	}
	lp := fn.AddValue(bLPad, lir.OpLandingPad, ptrT, 0, "__llgo_eh_personality")
	ent := fn.AddValue(bLPad, lir.OpCall, voidT, 0, "__llgo_eh_enter_lpad", slot, lp)
	fn.Value(ent).AddFlags(lir.FlagNoUnwind)
	for i := range nPhi {
		u := fn.AddValue(bLPad, lir.OpCall, voidT, 0, "ext.use", phis[i])
		fn.Value(u).AddFlags(lir.FlagNoUnwind)
	}
	_ = fn.AddValue(bLPad, lir.OpResume, voidT, 0, "", lp)
	fn.SetBlock(bLPad, lir.BlockUnreachable, nil, nil)

	// Explicit { ptr, i32 } cleanup landingpad form.
	fnClean := cgu.AddFunc(lir.FuncSpec{
		Sym: "pkg.CleanupPair",
		Sig: lir.FuncSig{},
	})
	c0 := fnClean.AddBlock()
	cOk := fnClean.AddBlock()
	cLPad := fnClean.AddBlock()
	cinv := fnClean.AddValue(c0, lir.OpCall, voidT, 0, "ext.mayThrow")
	fnClean.SetBlock(c0, lir.BlockInvoke, []ssa.ValueID{cinv}, []ssa.BlockID{cOk, cLPad})
	fnClean.SetBlock(cOk, lir.BlockRet, nil, nil)
	clp := fnClean.AddValue(cLPad, lir.OpLandingPad, lpPairT, 0, "__llgo_eh_personality")
	fnClean.Value(clp).AddFlags(lir.FlagCleanup)
	_ = fnClean.AddValue(cLPad, lir.OpResume, voidT, 0, "", clp)
	fnClean.SetBlock(cLPad, lir.BlockUnreachable, nil, nil)

	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}

	host := hostTargetSpec()
	for _, spec := range []*target.Spec{
		{GOOS: "darwin", GOARCH: "arm64"},
		{GOOS: "linux", GOARCH: "arm64"},
		{GOOS: "linux", GOARCH: "amd64"},
		{GOOS: "windows", GOARCH: "amd64"},
	} {
		ir, err := llvm.EmitIR(cgu, backend.Options{Target: spec})
		if err != nil {
			t.Fatalf("EmitIR(%s/%s): %v", spec.GOOS, spec.GOARCH, err)
		}
		if got := strings.Count(ir, " = extractvalue { ptr, i32 } "); got < 3 {
			t.Fatalf("%s/%s: expected >=3 extractvalue instructions (field 0 + field 1 on Defer16Phis and field 1 on CleanupPair), got %d:\n%s",
				spec.GOOS, spec.GOARCH, got, ir)
		}
		if got := strings.Count(ir, ` = call i32 asm "", "=r,0"(i32 `); got != 2 {
			t.Fatalf("%s/%s: expected 2 landingpad selector ties (defer + cleanup), got %d:\n%s",
				spec.GOOS, spec.GOARCH, got, ir)
		}
		if got := strings.Count(ir, ") nounwind willreturn memory(none)"); got != 2 {
			t.Fatalf("%s/%s: expected 2 pure nounwind willreturn memory(none) selector ties, got %d:\n%s",
				spec.GOOS, spec.GOARCH, got, ir)
		}
	}

	be, err := llvm.New(llvm.Config{})
	if err != nil {
		t.Fatalf("llvm.New: %v", err)
	}
	defer be.Close()
	if be.ClangPath() == "" {
		return
	}
	hostIR, err := llvm.EmitIR(cgu, backend.Options{Target: host})
	if err != nil {
		t.Fatalf("EmitIR(host): %v", err)
	}
	for _, opt := range []backend.OptLevel{backend.OptO0, backend.OptO1, backend.OptO2, backend.OptO3} {
		out, err := be.CompileIR(hostIR, backend.Options{
			Target:     host,
			OptLevel:   opt,
			EmitObject: true,
		})
		if err != nil {
			t.Fatalf("CompileIR(%s): %v\nIR:\n%s", fmt.Sprint(opt), err, hostIR)
		}
		if len(out.Object) == 0 {
			t.Fatalf("CompileIR(%s): empty object output", fmt.Sprint(opt))
		}
	}
}
