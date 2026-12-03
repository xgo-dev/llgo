package ssa_test

import (
	"go/constant"
	"go/token"
	"go/types"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/ssa"
	"github.com/xgo-dev/llgo/ssa/ssatest"
	"github.com/xgo-dev/llvm"
)

func TestOpenCodedDirectDeferSlotIR(t *testing.T) {
	prog := ssatest.NewProgram(t, nil)
	pkg := prog.NewPackage("opendefer", "opendefer")

	params := types.NewTuple(types.NewParam(token.NoPos, nil, "x", types.Typ[types.Int64]))
	sig := types.NewSignatureType(nil, nil, nil, params, nil, false)
	callee := pkg.NewFunc("callee", sig, ssa.GoDecl)
	cb := callee.MakeBody(1)
	cb.Return()
	cb.EndBuild()

	attachRecover := func(fn ssa.Function, b ssa.Builder) {
		rec := fn.MakeBlock()
		fn.SetRecover(rec)
		b.SetBlock(rec)
		b.Return()
		b.SetBlock(fn.Block(0))
	}

	// SJLJ mode: direct stack slot uses { i64 } (no prev/id header) and volatile accesses.
	fn := pkg.NewFunc("sjljDirect", sig, ssa.GoDecl)
	b := fn.MakeBody(1)
	attachRecover(fn, b)
	b.Defer(ssa.DeferAlways, callee.Expr, ssa.Builder.Call, fn.Param(0))
	b.RunDefers()
	b.Return()
	b.EndBuild()

	// Second DeferAlways after an active defer gets a deferBits guard.
	fn2 := pkg.NewFunc("twoAlways", sig, ssa.GoDecl)
	b2 := fn2.MakeBody(1)
	attachRecover(fn2, b2)
	b2.Defer(ssa.DeferAlways, callee.Expr, ssa.Builder.Call, fn2.Param(0))
	b2.Defer(ssa.DeferAlways, callee.Expr, ssa.Builder.Call, b2.Const(constant.MakeInt64(99), prog.Int64()))
	b2.RunDefers()
	b2.Return()
	b2.EndBuild()

	// noSetjmp mode with single RunDefers: zero ThreadDeferSlot, zero sigsetjmp, zero indirectbr, zero switch.
	fnNoSJ := pkg.NewFunc("noSetjmpSingle", sig, ssa.GoDecl)
	bNoSJ := fnNoSJ.MakeBody(1)
	attachRecover(fnNoSJ, bNoSJ)
	fnNoSJ.SetDeferNoSetjmp(true)
	bNoSJ.Defer(ssa.DeferAlways, callee.Expr, ssa.Builder.Call, fnNoSJ.Param(0))
	bNoSJ.RunDefers()
	bNoSJ.Return()
	bNoSJ.EndBuild()

	// noSetjmp mode with two RunDefers: uses local switch instead of indirectbr/blockaddress.
	fnMulti := pkg.NewFunc("noSetjmpMulti", sig, ssa.GoDecl)
	bMulti := fnMulti.MakeBody(1)
	attachRecover(fnMulti, bMulti)
	fnMulti.SetDeferNoSetjmp(true)
	bMulti.Defer(ssa.DeferInCond, callee.Expr, ssa.Builder.Call, fnMulti.Param(0))
	bMulti.RunDefers()
	bMulti.RunDefers()
	bMulti.Return()
	bMulti.EndBuild()

	if err := llvm.VerifyModule(pkg.Module(), llvm.ReturnStatusAction); err != nil {
		t.Fatalf("VerifyModule failed: %v\n%s", err, pkg.Module().String())
	}

	ir := pkg.Module().String()
	extractFn := func(name string) string {
		idx := strings.Index(ir, "define void @"+name+"(")
		if idx < 0 {
			t.Fatalf("missing function %s in IR:\n%s", name, ir)
		}
		rest := ir[idx:]
		end := strings.Index(rest, "\n}\n")
		if end < 0 {
			return rest
		}
		return rest[:end+3]
	}

	sjljIR := extractFn("sjljDirect")
	if strings.Contains(sjljIR, "{ ptr, i64, i64 }") {
		t.Fatalf("sjljDirect still allocated linked-list node header:\n%s", sjljIR)
	}
	if !strings.Contains(sjljIR, "store volatile i64") || !strings.Contains(sjljIR, "load volatile i64") {
		t.Fatalf("sjljDirect direct stack slot must use volatile load/store across sigsetjmp:\n%s", sjljIR)
	}

	twoIR := extractFn("twoAlways")
	if !strings.Contains(twoIR, "or i64") || !strings.Contains(twoIR, "and i64") {
		t.Fatalf("twoAlways must guard subsequent DeferAlways with deferBits:\n%s", twoIR)
	}

	noSJIR := extractFn("noSetjmpSingle")
	for _, forbidden := range []string{"ThreadDeferSlot", "sigsetjmp", "setjmp", "Rethrow", "indirectbr", "blockaddress", "switch ", "volatile"} {
		if strings.Contains(noSJIR, forbidden) {
			t.Fatalf("noSetjmpSingle unexpectedly contains %q:\n%s", forbidden, noSJIR)
		}
	}
	if !strings.Contains(noSJIR, "call void @callee(i64") {
		t.Fatalf("noSetjmpSingle missing deferred call:\n%s", noSJIR)
	}

	multiIR := extractFn("noSetjmpMulti")
	for _, forbidden := range []string{"ThreadDeferSlot", "sigsetjmp", "setjmp", "Rethrow", "indirectbr", "blockaddress"} {
		if strings.Contains(multiIR, forbidden) {
			t.Fatalf("noSetjmpMulti unexpectedly contains %q:\n%s", forbidden, multiIR)
		}
	}
	if !strings.Contains(multiIR, "switch i64") {
		t.Fatalf("noSetjmpMulti expected local switch dispatch for multiple RunDefers:\n%s", multiIR)
	}
}

func TestOpenCodedDeferDynamicFallbackIR(t *testing.T) {
	prog := ssatest.NewProgram(t, nil)
	pkg := prog.NewPackage("opendeferfallback", "opendeferfallback")

	params := types.NewTuple(types.NewParam(token.NoPos, nil, "x", types.Typ[types.Int64]))
	sig := types.NewSignatureType(nil, nil, nil, params, nil, false)
	callee := pkg.NewFunc("callee", sig, ssa.GoDecl)
	cb := callee.MakeBody(1)
	cb.Return()
	cb.EndBuild()

	attachRecover := func(fn ssa.Function, b ssa.Builder) {
		rec := fn.MakeBlock()
		fn.SetRecover(rec)
		b.SetBlock(rec)
		b.Return()
		b.SetBlock(fn.Block(0))
	}

	// 1. Interleaved loop -> non-loop -> loop: once a loop defer activates the
	//    dynamic list, subsequent non-loop defers also push onto the list.
	fnInterleave := pkg.NewFunc("loopMidLoop", sig, ssa.GoDecl)
	bi := fnInterleave.MakeBody(2)
	attachRecover(fnInterleave, bi)
	bi.Jump(fnInterleave.Block(1))
	bi.SetBlock(fnInterleave.Block(1))
	bi.Defer(ssa.DeferInLoop, callee.Expr, ssa.Builder.Call, bi.Const(constant.MakeInt64(1), prog.Int64()))
	bi.Defer(ssa.DeferAlways, callee.Expr, ssa.Builder.Call, bi.Const(constant.MakeInt64(2), prog.Int64()))
	bi.Defer(ssa.DeferInLoop, callee.Expr, ssa.Builder.Call, bi.Const(constant.MakeInt64(3), prog.Int64()))
	bi.RunDefers()
	bi.Return()
	bi.EndBuild()

	// 2. 65 sequential DeferAlways + 1 DeferInCond + 1 DeferAlways: bits 0..63
	//    are used by defers #2..#65, then #66 and #67 spill to the dynamic list.
	fnOverflow := pkg.NewFunc("overflow65AlwaysPlusCond", sig, ssa.GoDecl)
	bo := fnOverflow.MakeBody(1)
	attachRecover(fnOverflow, bo)
	for i := int64(1); i <= 65; i++ {
		bo.Defer(ssa.DeferAlways, callee.Expr, ssa.Builder.Call, bo.Const(constant.MakeInt64(i), prog.Int64()))
	}
	bo.Defer(ssa.DeferInCond, callee.Expr, ssa.Builder.Call, bo.Const(constant.MakeInt64(66), prog.Int64()))
	bo.Defer(ssa.DeferAlways, callee.Expr, ssa.Builder.Call, bo.Const(constant.MakeInt64(67), prog.Int64()))
	bo.RunDefers()
	bo.Return()
	bo.EndBuild()

	if err := llvm.VerifyModule(pkg.Module(), llvm.ReturnStatusAction); err != nil {
		t.Fatalf("VerifyModule failed: %v\n%s", err, pkg.Module().String())
	}

	ir := pkg.Module().String()
	extractFn := func(name string) string {
		idx := strings.Index(ir, "define void @"+name+"(")
		if idx < 0 {
			t.Fatalf("missing function %s in IR", name)
		}
		rest := ir[idx:]
		end := strings.Index(rest, "\n}\n")
		if end < 0 {
			return rest
		}
		return rest[:end+3]
	}

	interleaveIR := extractFn("loopMidLoop")
	if got := strings.Count(interleaveIR, "{ ptr, i64, i64 }"); got < 3 {
		t.Fatalf("loopMidLoop expected all 3 defers (including middle DeferAlways) on dynamic list, found %d list node refs:\n%s", got, interleaveIR)
	}
	overflowIR := extractFn("overflow65AlwaysPlusCond")
	if !strings.Contains(overflowIR, "FreeDeferNode") {
		t.Fatalf("overflow65AlwaysPlusCond expected dynamic fallback drain:\n%s", overflowIR)
	}
}
