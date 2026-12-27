package coro_test

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/coro"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// TestSuspendCheckTaggedFlagUnlikely verifies that both the initial entry
// function and its synthesized $resume function tag the tls.suspFrame != nil
// branch condition with goir.FlagUnlikely so LIR/LLVM keep suspend blocks cold.
func TestSuspendCheckTaggedFlagUnlikely(t *testing.T) {
	pkg := goir.NewPackage("example.com/corohint", 8, 8)
	i64T := pkg.AddBasicType(goir.TypeInt64)
	sigCallee := pkg.AddFuncType([]goir.TypeID{i64T}, []goir.TypeID{i64T}, directive.CallConvGo, false)
	calleeSym := pkg.InternSymbol("example.com/corohint.Yield")

	// External suspending callee.
	pkg.NewFunc("example.com/corohint.Yield", sigCallee)

	// Caller invoking Yield twice so both initial entry and $resume emit a
	// tls.suspFrame != nil suspend check.
	fb := pkg.NewFuncBuilder("example.com/corohint.Work", sigCallee)
	b0 := fb.NewBlock()
	r1, m1 := b0.AddCall(fb.InitMem(), calleeSym, []goir.TypeID{i64T}, fb.Param(0))
	r2, _ := b0.AddCall(m1.ID(), calleeSym, []goir.TypeID{i64T}, r1[0].ID())
	b0.Set(goir.Ret(r2[0].ID()))
	pkg.AddFunc(fb)

	facts := makeFacts("example.com/corohint",
		goir.FuncSummary{Sym: "example.com/corohint.Yield", LocalSuspend: true},
		goir.FuncSummary{Sym: "example.com/corohint.Work", DirectCalls: []string{"example.com/corohint.Yield"}},
	)
	if err := coro.LowerInto(pkg, facts, coro.Options{Mode: coro.ModeStackless}); err != nil {
		t.Fatalf("coro.LowerInto: %v", err)
	}

	for _, sym := range []string{"example.com/corohint.Work", "example.com/corohint.Work$resume"} {
		fn := pkg.Func(sym)
		if !fn.Valid() {
			t.Fatalf("missing lowered function %s", sym)
		}
		suspBranches := 0
		for bi := range fn.NumBlocks() {
			b := fn.Block(ssa.BlockID(bi))
			if b.Kind() != goir.BlockIf || b.NumSuccs() < 2 {
				continue
			}
			succTrue := fn.Block(b.Succ(0))
			if !blockHasOp(fn, succTrue, goir.OpCoroSuspend) {
				continue
			}
			suspBranches++
			cond := fn.Value(b.Control(0))
			if !cond.HasFlag(goir.FlagUnlikely) {
				t.Fatalf("%s block b%d suspend condition %s missing goir.FlagUnlikely", sym, bi, cond.ID())
			}
		}
		if suspBranches == 0 {
			t.Fatalf("%s: expected at least one OpCoroSuspend branch", sym)
		}
	}
}
