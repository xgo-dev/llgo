// Formal Verification (Group 8 - Real Stage 6 Lowering Shadow-Frame Balance):
// Connects the production Stage 6 pipeline (`lower.Run`) directly to the real
// `*lir.Func` shadow-frame LIFO balance checker (`verifyLIRShadowFrameBalance`
// in defer_formal_test.go), verifying exact 2-operand `(tls, frame)`
// `runtime.gcPush*` / `runtime.gcPop` balance across:
//   - Normal returns, open-coded defer drains (`OpDeferPush` / `OpDeferRun`),
//     explicit panic (`BlockExit` -> `runtime.gopanic`), exceptional unwind
//     landing pads (`BlockInvoke` / `OpLandingPad`), recovered returns, and
//     uncaught unwind re-throws (`OpResume`).
//   - Cold-branch-only shrink-wrapping (safepoint-free hot entry and hot branch
//     emit zero `gcPush`/`gcPop`/`tlsPtr`, while the cold branch maintains exact
//     LIFO shadow-frame balance across every exit edge).
package lower_test

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// TestFormalGroup8_RealLowerRunShadowFrameBalance runs real Stage 6 lowering
// (`lower.Run`) under ProfilePrecise and validates the emitted `*lir.Func`
// directly with `verifyLIRShadowFrameBalance`.
func TestFormalGroup8_RealLowerRunShadowFrameBalance(t *testing.T) {
	t.Run("DeferPanicAndSafepoint_NormalAndUnwindBalance", func(t *testing.T) {
		pkg := goir.NewPackage("formal.shadow.deferpanic", 8, 8)
		boolT := pkg.AddBasicType(goir.TypeBool)
		i64T := pkg.AddBasicType(goir.TypeInt64)
		ptrI64 := pkg.AddPointerType(i64T)
		anyT := pkg.AddInterfaceType("any", nil)

		voidSig := pkg.AddFuncType(nil, nil, directive.CallConvGo, false)
		pkg.NewFunc("callee.MayPanic", voidSig)
		pkg.NewFunc("demo.defer0", voidSig)
		symMayPanic := pkg.AddSymbol("callee.MayPanic")
		symDefer0 := pkg.AddSymbol("demo.defer0")

		sig := pkg.AddFuncType([]goir.TypeID{boolT, ptrI64}, []goir.TypeID{i64T}, directive.CallConvGo, false)
		fb := pkg.NewFuncBuilder("formal.shadow.deferpanic.Run", sig)
		b0 := fb.NewBlock()
		bPanic := fb.NewBlock()
		bNorm := fb.NewBlock()
		m0 := fb.InitMem()
		doPanic := fb.Param(0)
		p := fb.Param(1)

		// Push defer, call safepoint callee (while p remains live across normal path),
		// then branch to either explicit panic (BlockExit) or normal OpDeferRun + load.
		_, m1 := b0.AddMemOp(goir.OpDeferPush, m0, 0, symDefer0, 0, nil)
		_, m2 := b0.AddCall(m1.ID(), symMayPanic, nil)
		b0.Set(goir.If(doPanic, bPanic.BlockID(), bNorm.BlockID()))

		panicPayload := bPanic.AddOp(goir.OpConstZero, anyT, ssa.NoValue, 0, 0, 0)
		bPanic.Set(goir.Exit(panicPayload.ID()))

		_, m3 := bNorm.AddMemOp(goir.OpDeferRun, m2.ID(), 0, 0, 0, nil)
		loaded, _ := bNorm.AddMemOp(goir.OpLoad, m3.ID(), 0, 0, 0, []goir.TypeID{i64T}, p)
		bNorm.Set(goir.Ret(loaded[0].ID()))

		pkg.AddFunc(fb)
		pkg.Freeze()

		cgu, err := lower.Run(pkg, nil, lower.Options{
			GCCaps: gc.ProfilePrecise.Caps(),
		})
		if err != nil {
			t.Fatalf("lower.Run failed: %v", err)
		}
		if err := cgu.Verify(); err != nil {
			t.Fatalf("CGU.Verify failed: %v", err)
		}
		f := cgu.Func("formal.shadow.deferpanic.Run")
		if f == nil {
			t.Fatal("missing lowered formal.shadow.deferpanic.Run")
		}

		rootedCalls := map[string]bool{
			"callee.MayPanic": true,
			"demo.defer0":     true,
			"runtime.gopanic": true,
		}
		if err := verifyLIRShadowFrameBalance(f, rootedCalls); err != nil {
			t.Fatalf("real lower.Run defer+panic func failed verifyLIRShadowFrameBalance: %v", err)
		}
		if got := countCallSym(f, "runtime.gcPush1"); got != 1 {
			t.Fatalf("expected 1 runtime.gcPush1, got %d", got)
		}
		if got := countCallSym(f, "runtime.tlsPtr"); got != 1 {
			t.Fatalf("expected 1 hoisted runtime.tlsPtr, got %d", got)
		}
		if got := countCallSym(f, "runtime.gcPop"); got < 3 {
			t.Fatalf("expected >= 3 runtime.gcPop (normal ret, recovered ret, OpResume), got %d", got)
		}
		if countBlockKind(f, lir.BlockInvoke) < 2 || countOp(f, lir.OpLandingPad) < 2 || countOp(f, lir.OpResume) < 1 {
			t.Fatalf("expected BlockInvoke/OpLandingPad for both call and panic plus OpResume, got invoke=%d lpad=%d resume=%d",
				countBlockKind(f, lir.BlockInvoke), countOp(f, lir.OpLandingPad), countOp(f, lir.OpResume))
		}
	})

	t.Run("ColdBranchOnlySafepoint_ShrinkWrapBalance", func(t *testing.T) {
		pkg := goir.NewPackage("formal.shadow.cold", 8, 8)
		boolT := pkg.AddBasicType(goir.TypeBool)
		i64T := pkg.AddBasicType(goir.TypeInt64)
		ptrI64 := pkg.AddPointerType(i64T)
		voidSig := pkg.AddFuncType(nil, nil, directive.CallConvGo, false)
		pkg.NewFunc("slow.Alloc", voidSig)
		symSlow := pkg.AddSymbol("slow.Alloc")

		sig := pkg.AddFuncType([]goir.TypeID{boolT, ptrI64}, []goir.TypeID{i64T}, directive.CallConvGo, false)
		fb := pkg.NewFuncBuilder("formal.shadow.cold.ShrinkWrapped", sig)
		b0 := fb.NewBlock()
		bHot := fb.NewBlock()
		bCold := fb.NewBlock()
		bJoin := fb.NewBlock()
		m0 := fb.InitMem()
		fast := fb.Param(0)
		p := fb.Param(1)

		b0.Set(goir.If(fast, bHot.BlockID(), bCold.BlockID()))

		hotZero := bHot.AddConstInt(i64T, 0)
		bHot.Set(goir.Plain(bJoin.BlockID()))

		_, mCold := bCold.AddCall(m0, symSlow, nil)
		coldVal, _ := bCold.AddMemOp(goir.OpLoad, mCold.ID(), 0, 0, 0, []goir.TypeID{i64T}, p)
		bCold.Set(goir.Plain(bJoin.BlockID()))

		resPhi := bJoin.AddPhi(i64T, hotZero.ID(), coldVal[0].ID())
		bJoin.Set(goir.Ret(resPhi.ID()))

		pkg.AddFunc(fb)
		pkg.Freeze()

		cgu, err := lower.Run(pkg, nil, lower.Options{
			GCCaps: gc.ProfilePrecise.Caps(),
		})
		if err != nil {
			t.Fatalf("lower.Run failed: %v", err)
		}
		if err := cgu.Verify(); err != nil {
			t.Fatalf("CGU.Verify failed: %v", err)
		}
		f := cgu.Func("formal.shadow.cold.ShrinkWrapped")
		if f == nil {
			t.Fatal("missing lowered formal.shadow.cold.ShrinkWrapped")
		}

		if err := verifyLIRShadowFrameBalance(f, map[string]bool{"slow.Alloc": true}); err != nil {
			t.Fatalf("real lower.Run cold-branch func failed verifyLIRShadowFrameBalance: %v", err)
		}

		entry := f.EntryBlock()
		hotBlk := f.Block(entry).Succ(0)
		coldBlk := f.Block(entry).Succ(1)
		if blockHasCallPrefix(f, entry, "runtime.gcPush") || blockHasCallPrefix(f, entry, "runtime.gcPop") || blockHasCallPrefix(f, entry, "runtime.tlsPtr") {
			t.Fatal("hot entry block must emit zero gcPush/gcPop/tlsPtr when only cold branch has a safepoint")
		}
		if blockHasCallPrefix(f, hotBlk, "runtime.gcPush") || blockHasCallPrefix(f, hotBlk, "runtime.gcPop") || blockHasCallPrefix(f, hotBlk, "runtime.tlsPtr") {
			t.Fatal("hot branch must emit zero gcPush/gcPop/tlsPtr")
		}
		if !blockHasCallPrefix(f, coldBlk, "runtime.gcPush1") {
			t.Fatal("cold branch must contain shrink-wrapped runtime.gcPush1")
		}
		if f.Block(coldBlk).Kind() != lir.BlockPlain {
			t.Fatalf("cold branch unwinding call in !HasDefer func must stay plain OpCall (BlockPlain), got %v", f.Block(coldBlk).Kind())
		}
		if countBlockKind(f, lir.BlockInvoke) != 0 || countOp(f, lir.OpLandingPad) != 0 || countOp(f, lir.OpResume) != 0 {
			t.Fatalf("cold branch !HasDefer func must emit 0 BlockInvoke/OpLandingPad/OpResume, got invoke=%d lpad=%d resume=%d",
				countBlockKind(f, lir.BlockInvoke), countOp(f, lir.OpLandingPad), countOp(f, lir.OpResume))
		}
		if !blockHasCallPrefix(f, coldBlk, "runtime.gcPop") {
			t.Fatal("cold branch must emit balanced runtime.gcPop on normal region exit")
		}
	})
}
