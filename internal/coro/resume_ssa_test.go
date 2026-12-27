package coro_test

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/coro"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// assertNoTrivialPhis verifies that every OpPhi in fn has at least two distinct
// non-self incoming values (i.e. zero Phi(x, x) or Phi(x, phi) redundancies)
// and returns (totalDataPhis, totalMemPhis).
func assertNoTrivialPhis(t *testing.T, fn goir.Func) (dataPhis, memPhis int) {
	t.Helper()
	for bi := range fn.NumBlocks() {
		b := fn.Block(ssa.BlockID(bi))
		for pos := range b.NumValues() {
			vid := b.ValueID(pos)
			v := fn.Value(vid)
			if v.Op() != goir.OpPhi {
				continue
			}
			var first ssa.ValueID
			distinct := 0
			for ai := range v.NumArgs() {
				arg := v.ArgID(ai)
				if arg == vid {
					continue
				}
				if distinct == 0 {
					first = arg
					distinct = 1
				} else if arg != first {
					distinct++
					break
				}
			}
			if distinct < 2 {
				t.Fatalf("%s b%d emitted trivial OpPhi %s (isMem=%v):\n%s",
					fn.Sym(), bi, v.String(), v.IsMemory(), fn.String())
			}
			if v.IsMemory() {
				memPhis++
			} else {
				dataPhis++
			}
		}
	}
	return dataPhis, memPhis
}

func TestResumeSSAPlannerEliminatesTrivialPhis(t *testing.T) {
	// (a) Diamond if/else after a suspend site: live values x and y defined before
	//     the diamond and used after the merge must NOT get trivial OpPhi(v, v)
	//     (nor trivial memory OpPhi(m, m)) in pkg.F$resume.
	t.Run("DiamondAfterSuspend_NoTrivialPhi", func(t *testing.T) {
		pkg := goir.NewPackage("demo", 8, 8)
		i64 := pkg.AddBasicType(goir.TypeInt64)
		boolT := pkg.AddBasicType(goir.TypeBool)
		uptr := pkg.AddBasicType(goir.TypeUnsafePtr)
		sig := pkg.AddFuncType([]goir.TypeID{uptr, boolT, i64}, []goir.TypeID{i64}, directive.CallConvGo, false)

		fb := pkg.NewFuncBuilder("demo.DiamondPostSuspend", sig)
		b0 := fb.NewBlock()
		bThen := fb.NewBlock()
		bElse := fb.NewBlock()
		bJoin := fb.NewBlock()

		m0 := fb.InitMem()
		ch := fb.Param(0)
		cond := fb.Param(1)
		x := fb.Param(2)

		recvRes, _ := b0.AddMemOp(goir.OpChanRecv, m0, 0, 0, 0, []goir.TypeID{i64}, ch)
		y := b0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, recvRes[0].ID(), x)
		b0.Set(goir.If(cond, bThen.BlockID(), bElse.BlockID()))

		c10 := bThen.AddConstInt(i64, 10)
		a := bThen.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, y.ID(), c10.ID())
		bThen.Set(goir.Plain(bJoin.BlockID()))

		c20 := bElse.AddConstInt(i64, 20)
		b := bElse.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, y.ID(), c20.ID())
		bElse.Set(goir.Plain(bJoin.BlockID()))

		branchPhi := bJoin.AddPhi(i64, a.ID(), b.ID())
		t1 := bJoin.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, branchPhi.ID(), x)
		res := bJoin.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, t1.ID(), y.ID())
		bJoin.Set(goir.Ret(res.ID()))
		pkg.AddFunc(fb)

		facts := makeFacts("demo", goir.FuncSummary{Sym: "demo.DiamondPostSuspend", LocalSuspend: true})
		out, err := coro.Lower(pkg, facts, coro.Options{Mode: coro.ModeStackless})
		if err != nil {
			t.Fatalf("Lower failed: %v", err)
		}
		if err := out.Verify(); err != nil {
			t.Fatalf("Verify failed: %v", err)
		}

		fRes := out.Func("demo.DiamondPostSuspend$resume")
		dataPhis, memPhis := assertNoTrivialPhis(t, fRes)
		// Exactly ONE data Phi (branchPhi = Phi(a, b)) and ZERO memory Phis!
		if dataPhis != 1 || memPhis != 0 {
			t.Fatalf("DiamondPostSuspend$resume Phis = (%d data, %d mem), want (1 data, 0 mem):\n%s",
				dataPhis, memPhis, fRes.String())
		}
	})

	// (b) Post-suspend pure loop: loop-variant (i, acc) keep their 2 non-trivial
	//     Phis while loop-invariant live values (r0, inv, n) do NOT get trivial
	//     OpPhi(v, phi) at the 2-pred loop header.
	t.Run("PostSuspendLoopInvariant_NoTrivialHeaderPhi", func(t *testing.T) {
		pkg := goir.NewPackage("demo", 8, 8)
		i64 := pkg.AddBasicType(goir.TypeInt64)
		boolT := pkg.AddBasicType(goir.TypeBool)
		uptr := pkg.AddBasicType(goir.TypeUnsafePtr)
		sig := pkg.AddFuncType([]goir.TypeID{uptr, i64, i64}, []goir.TypeID{i64}, directive.CallConvGo, false)

		fb := pkg.NewFuncBuilder("demo.PostLoopInv", sig)
		b0 := fb.NewBlock()
		bHdr := fb.NewBlock()
		bBody := fb.NewBlock()
		bExit := fb.NewBlock()

		m0 := fb.InitMem()
		ch := fb.Param(0)
		n := fb.Param(1)
		inv := fb.Param(2)

		c0 := b0.AddConstInt(i64, 0)
		c1 := b0.AddConstInt(i64, 1)
		r0, _ := b0.AddMemOp(goir.OpChanRecv, m0, 0, 0, 0, []goir.TypeID{i64}, ch)
		b0.Set(goir.Plain(bHdr.BlockID()))

		iPhi := bHdr.AddPhi(i64, c0.ID())
		accPhi := bHdr.AddPhi(i64, r0[0].ID())
		cond := bHdr.AddOp(goir.OpCmpLT, boolT, ssa.NoValue, 0, 0, 0, iPhi.ID(), n)
		bHdr.Set(goir.If(cond.ID(), bBody.BlockID(), bExit.BlockID()))

		step := bBody.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, accPhi.ID(), inv)
		accNext := bBody.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, step.ID(), r0[0].ID())
		iNext := bBody.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, iPhi.ID(), c1.ID())
		bBody.Set(goir.Plain(bHdr.BlockID(),
			goir.PhiIncoming{Phi: iPhi.ID(), Value: iNext.ID()},
			goir.PhiIncoming{Phi: accPhi.ID(), Value: accNext.ID()},
		))

		outVal := bExit.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, accPhi.ID(), inv)
		bExit.Set(goir.Ret(outVal.ID()))
		pkg.AddFunc(fb)

		facts := makeFacts("demo", goir.FuncSummary{Sym: "demo.PostLoopInv", LocalSuspend: true})
		out, err := coro.Lower(pkg, facts, coro.Options{Mode: coro.ModeStackless})
		if err != nil {
			t.Fatalf("Lower failed: %v", err)
		}
		if err := out.Verify(); err != nil {
			t.Fatalf("Verify failed: %v", err)
		}

		fRes := out.Func("demo.PostLoopInv$resume")
		dataPhis, memPhis := assertNoTrivialPhis(t, fRes)
		// Exactly 2 data Phis (iPhi, accPhi) and 0 memory Phis (loop body is pure)!
		if dataPhis != 2 || memPhis != 0 {
			t.Fatalf("PostLoopInv$resume Phis = (%d data, %d mem), want (2 data, 0 mem):\n%s",
				dataPhis, memPhis, fRes.String())
		}
	})

	// (c) Loop containing a suspend site PLUS entry suspend and post-loop diamond:
	//     genuinely distinct fast-path vs reloaded definitions at the post-suspend
	//     multi-edge merge AND loop header MUST emit exact non-trivial OpPhis, while
	//     the post-loop diamond emits zero trivial Phis and passes full Verify().
	t.Run("LoopSuspendMultiEdgeMerge_ExactNonTrivialPhis", func(t *testing.T) {
		pkg := goir.NewPackage("demo", 8, 8)
		i64 := pkg.AddBasicType(goir.TypeInt64)
		boolT := pkg.AddBasicType(goir.TypeBool)
		uptr := pkg.AddBasicType(goir.TypeUnsafePtr)
		sig := pkg.AddFuncType([]goir.TypeID{uptr, i64, i64, boolT}, []goir.TypeID{i64}, directive.CallConvGo, false)

		fb := pkg.NewFuncBuilder("demo.LoopSuspendMerge", sig)
		b0 := fb.NewBlock()
		bHdr := fb.NewBlock()
		bBody := fb.NewBlock()
		bExit := fb.NewBlock()
		bL := fb.NewBlock()
		bR := fb.NewBlock()
		bDone := fb.NewBlock()

		m0 := fb.InitMem()
		ch := fb.Param(0)
		n := fb.Param(1)
		inv := fb.Param(2)
		flag := fb.Param(3)

		c0 := b0.AddConstInt(i64, 0)
		c1 := b0.AddConstInt(i64, 1)
		// Site 1 before loop: gives bHdr 2 preds inside $resume (b0.seg1 + back-edge).
		r0, m1 := b0.AddMemOp(goir.OpChanRecv, m0, 0, 0, 0, []goir.TypeID{i64}, ch)
		b0.Set(goir.Plain(bHdr.BlockID()))

		mPhi := bHdr.AddPhi(pkg.MemType(), m1.ID())
		iPhi := bHdr.AddPhi(i64, c0.ID())
		accPhi := bHdr.AddPhi(i64, r0[0].ID())
		cond := bHdr.AddOp(goir.OpCmpLT, boolT, ssa.NoValue, 0, 0, 0, iPhi.ID(), n)
		bHdr.Set(goir.If(cond.ID(), bBody.BlockID(), bExit.BlockID()))

		// Site 2 inside loop: post-site merge joins fast-path bBody.seg0 with rnChildDone[1].
		r1, m2 := bBody.AddMemOp(goir.OpChanRecv, mPhi.ID(), 0, 0, 0, []goir.TypeID{i64}, ch)
		tSum := bBody.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, accPhi.ID(), r1[0].ID())
		accNext := bBody.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, tSum.ID(), inv)
		iNext := bBody.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, iPhi.ID(), c1.ID())
		bBody.Set(goir.Plain(bHdr.BlockID(),
			goir.PhiIncoming{Phi: mPhi.ID(), Value: m2.ID()},
			goir.PhiIncoming{Phi: iPhi.ID(), Value: iNext.ID()},
			goir.PhiIncoming{Phi: accPhi.ID(), Value: accNext.ID()},
		))

		// Post-loop diamond using accPhi and inv without redefining them.
		bExit.Set(goir.If(flag, bL.BlockID(), bR.BlockID()))
		c5 := bL.AddConstInt(i64, 5)
		lv := bL.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, accPhi.ID(), c5.ID())
		bL.Set(goir.Plain(bDone.BlockID()))
		c7 := bR.AddConstInt(i64, 7)
		rv := bR.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, accPhi.ID(), c7.ID())
		bR.Set(goir.Plain(bDone.BlockID()))

		pick := bDone.AddPhi(i64, lv.ID(), rv.ID())
		final1 := bDone.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, pick.ID(), accPhi.ID())
		final2 := bDone.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, final1.ID(), inv)
		bDone.Set(goir.Ret(final2.ID()))
		pkg.AddFunc(fb)

		facts := makeFacts("demo", goir.FuncSummary{Sym: "demo.LoopSuspendMerge", LocalSuspend: true})
		out, err := coro.Lower(pkg, facts, coro.Options{Mode: coro.ModeStackless})
		if err != nil {
			t.Fatalf("Lower failed: %v", err)
		}
		if err := out.Verify(); err != nil {
			t.Fatalf("Verify failed: %v", err)
		}

		fRes := out.Func("demo.LoopSuspendMerge$resume")
		dataPhis, memPhis := assertNoTrivialPhis(t, fRes)
		// Must have genuinely non-trivial data & memory Phis at the loop header,
		// fast-path vs resumed site-2 merge, and post-loop pick merge, with zero
		// trivial Phis anywhere in $resume.
		if dataPhis < 4 || memPhis < 2 {
			t.Fatalf("expected non-trivial loop/merge Phis, got (%d data, %d mem):\n%s",
				dataPhis, memPhis, fRes.String())
		}
		// Initial entry pkg.F retains its 100% reducible natural loop while
		// $resume cleanly lowers the two-entry (pre-loop + in-loop) resume loop.
		if len(out.Func("demo.LoopSuspendMerge").Loops()) != 1 {
			t.Fatalf("expected 1 reducible natural loop in initial LoopSuspendMerge, got %d",
				len(out.Func("demo.LoopSuspendMerge").Loops()))
		}
	})
}
