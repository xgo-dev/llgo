package preempt_test

import (
	"testing"

	"github.com/xgo-dev/llgo/internal/coro"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/opt"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// TestPreemptInlinePreservesNoSplitAndBytealgSuppression verifies that
// inlining does not inline a small //go:nosplit or internal/bytealg loop into
// an eligible caller (which would otherwise inject a poll into the suppressed
// loop), while still allowing loop-free //go:nosplit helpers to inline.
func TestPreemptInlinePreservesNoSplitAndBytealgSuppression(t *testing.T) {
	// Cross-package suppressed callee: internal/bytealg.TinyScan (small loop).
	bytealgPkg := buildPureLoopPkg("internal/bytealg", "TinyScan", goir.PolicyNoLoopPreempt, "")
	bytealgSum := goir.ComputeSummary(bytealgPkg)
	if fs, ok := bytealgSum.Func("internal/bytealg.TinyScan"); !ok || !fs.SuppressLoopPreempt || !fs.InlineCandidate {
		t.Fatalf("expected internal/bytealg.TinyScan to be a suppressed InlineCandidate, got ok=%v fs=%+v", ok, fs)
	}

	// User package with:
	// 1. NoSplitLoop (//go:nosplit loop, small enough to inline if unguarded)
	// 2. NoSplitLeaf (//go:nosplit loop-free helper -> should still inline)
	// 3. Caller (eligible non-suppressed caller calling all 3)
	p := goir.NewPackage("example.com/inlpreempt", 8, 8)
	i64T := p.AddBasicType(goir.TypeInt64)
	boolT := p.AddBasicType(goir.TypeBool)
	sig := p.AddFuncType([]goir.TypeID{i64T}, []goir.TypeID{i64T}, 0, false)

	fbNS := p.NewFuncBuilder("example.com/inlpreempt.NoSplitLoop", sig)
	fbNS.SetPolicy(goir.PolicyNoSplit | goir.PolicyNoLoopPreempt)
	b0, bHdr, bBody, bExit := fbNS.AddBlock(), fbNS.AddBlock(), fbNS.AddBlock(), fbNS.AddBlock()
	_ = fbNS.InitMem()
	nP := fbNS.Param(0)
	c0 := fbNS.AddConstInt(b0, i64T, 0)
	c1 := fbNS.AddConstInt(b0, i64T, 1)
	fbNS.SetBlock(b0, goir.Plain(bHdr))
	iPhi := fbNS.AddPhi(bHdr, i64T, c0)
	cond := fbNS.Block(bHdr).AddOp(goir.OpCmpLT, boolT, ssa.NoValue, 0, 0, 0, iPhi, nP)
	fbNS.SetBlock(bHdr, goir.If(cond.ID(), bBody, bExit))
	iNext := fbNS.Block(bBody).AddOp(goir.OpAdd, i64T, ssa.NoValue, 0, 0, 0, iPhi, c1)
	fbNS.SetBlock(bBody, goir.Plain(bHdr, goir.PhiIncoming{Phi: iPhi, Value: iNext.ID()}))
	fbNS.SetBlock(bExit, goir.Ret(iPhi))
	p.AddFunc(fbNS)

	fbLeaf := p.NewFuncBuilder("example.com/inlpreempt.NoSplitLeaf", sig)
	fbLeaf.SetPolicy(goir.PolicyNoSplit | goir.PolicyNoLoopPreempt)
	lb0 := fbLeaf.AddBlock()
	_ = fbLeaf.InitMem()
	lc1 := fbLeaf.AddConstInt(lb0, i64T, 1)
	lRes := fbLeaf.Block(lb0).AddOp(goir.OpAdd, i64T, ssa.NoValue, 0, 0, 0, fbLeaf.Param(0), lc1)
	fbLeaf.SetBlock(lb0, goir.Ret(lRes.ID()))
	p.AddFunc(fbLeaf)

	symNS := p.InternSymbol("example.com/inlpreempt.NoSplitLoop")
	symLeaf := p.InternSymbol("example.com/inlpreempt.NoSplitLeaf")
	symBytealg := p.InternSymbol("internal/bytealg.TinyScan")

	fbCaller := p.NewFuncBuilder("example.com/inlpreempt.Caller", sig)
	cb0 := fbCaller.AddBlock()
	cm0 := fbCaller.InitMem()
	r1, cm1 := fbCaller.AddCall(cb0, cm0, symNS, []goir.TypeID{i64T}, fbCaller.Param(0))
	r2, cm2 := fbCaller.AddCall(cb0, cm1, symBytealg, []goir.TypeID{i64T}, r1[0])
	r3, _ := fbCaller.AddCall(cb0, cm2, symLeaf, []goir.TypeID{i64T}, r2[0])
	fbCaller.SetBlock(cb0, goir.Ret(r3[0]))
	p.AddFunc(fbCaller)

	userSum := goir.ComputeSummary(p)
	for i := range userSum.Funcs {
		if userSum.Funcs[i].Sym == "example.com/inlpreempt.Caller" {
			userSum.Funcs[i].IsRoot = true
			userSum.Funcs[i].RuntimeInit |= goir.UsesConcurrency | goir.UsesGoSpawn
		}
	}
	p.SetSummary(userSum)
	p.Freeze()

	facts := ipa.Analyze([]*goir.RawSummary{bytealgSum, userSum}, ipa.PlanOptions{
		EntryID:           "example.com/inlpreempt",
		EnableLoopPreempt: true,
	})
	if !facts.LoopPreemptActive() {
		t.Fatal("expected LoopPreemptActive == true")
	}

	work := p.Derive()
	err := opt.RunOn(work, facts, opt.Options{
		CheckIR: true,
		ReadBody: func(sym string) (goir.Func, bool) {
			if sym == "internal/bytealg.TinyScan" {
				return bytealgPkg.Func(sym), true
			}
			return goir.Func{}, false
		},
	})
	if err != nil {
		t.Fatalf("opt.RunOn: %v", err)
	}

	callerFn := work.Func("example.com/inlpreempt.Caller")
	if got := countPreemptChecks(callerFn); got != 0 {
		t.Fatalf("Caller must not receive polls from suppressed callees, got %d:\n%s", got, callerFn)
	}
	if callerFn.HasLoops() {
		t.Fatalf("Caller must not inline suppressed loops from NoSplitLoop or internal/bytealg.TinyScan:\n%s", callerFn)
	}
	hasLeafCall := false
	for bi := range callerFn.NumBlocks() {
		b := callerFn.BlockAt(bi)
		for vi := range b.NumValues() {
			if v := b.Value(vi); v.Op() == goir.OpCall && v.SymName() == "example.com/inlpreempt.NoSplitLeaf" {
				hasLeafCall = true
			}
		}
	}
	if hasLeafCall {
		t.Fatalf("loop-free //go:nosplit helper NoSplitLeaf should still be inlined:\n%s", callerFn)
	}
}

// TestPreemptDeadAndElidedLoopsSkipCoroSplit verifies that functions whose only
// loops are constant-unreachable, statically small-bounded (<= 1024), or
// non-suspending stack-pressure loops do not become MaySuspend and produce zero
// coroutine $resume functions during coro lowering.
func TestPreemptDeadAndElidedLoopsSkipCoroSplit(t *testing.T) {
	p := goir.NewPackage("example.com/deadloop", 8, 8)
	i64T := p.AddBasicType(goir.TypeInt64)
	boolT := p.AddBasicType(goir.TypeBool)
	sig := p.AddFuncType([]goir.TypeID{i64T}, []goir.TypeID{i64T}, 0, false)

	// 1. Constant-unreachable loop (`if false { for {} }`): 0 polls, no $resume.
	fbDead := p.NewFuncBuilder("example.com/deadloop.DeadLoop", sig)
	d0, dHdr, dBody, dExit := fbDead.AddBlock(), fbDead.AddBlock(), fbDead.AddBlock(), fbDead.AddBlock()
	_ = fbDead.InitMem()
	cFalse := fbDead.AddConstInt(d0, boolT, 0)
	dc0 := fbDead.AddConstInt(d0, i64T, 0)
	dc1 := fbDead.AddConstInt(d0, i64T, 1)
	fbDead.SetBlock(d0, goir.If(cFalse, dHdr, dExit))
	di := fbDead.AddPhi(dHdr, i64T, dc0)
	dcond := fbDead.Block(dHdr).AddOp(goir.OpCmpLT, boolT, ssa.NoValue, 0, 0, 0, di, fbDead.Param(0))
	fbDead.SetBlock(dHdr, goir.If(dcond.ID(), dBody, dExit))
	diNext := fbDead.Block(dBody).AddOp(goir.OpAdd, i64T, ssa.NoValue, 0, 0, 0, di, dc1)
	fbDead.SetBlock(dBody, goir.Plain(dHdr, goir.PhiIncoming{Phi: di, Value: diNext.ID()}))
	fbDead.SetBlock(dExit, goir.Ret(fbDead.Param(0)))
	p.AddFunc(fbDead)

	// 2. Small statically bounded loop (`for i := 0; i < 16; i++`): 0 polls, no $resume.
	fbSmall := p.NewFuncBuilder("example.com/deadloop.SmallLoop", sig)
	s0, sHdr, sBody, sExit := fbSmall.AddBlock(), fbSmall.AddBlock(), fbSmall.AddBlock(), fbSmall.AddBlock()
	_ = fbSmall.InitMem()
	sc0 := fbSmall.AddConstInt(s0, i64T, 0)
	sc1 := fbSmall.AddConstInt(s0, i64T, 1)
	sc16 := fbSmall.AddConstInt(s0, i64T, 16)
	fbSmall.SetBlock(s0, goir.Plain(sHdr))
	si := fbSmall.AddPhi(sHdr, i64T, sc0)
	scond := fbSmall.Block(sHdr).AddOp(goir.OpCmpLT, boolT, ssa.NoValue, 0, 0, 0, si, sc16)
	fbSmall.SetBlock(sHdr, goir.If(scond.ID(), sBody, sExit))
	siNext := fbSmall.Block(sBody).AddOp(goir.OpAdd, i64T, ssa.NoValue, 0, 0, 0, si, sc1)
	fbSmall.SetBlock(sBody, goir.Plain(sHdr, goir.PhiIncoming{Phi: si, Value: siNext.ID()}))
	fbSmall.SetBlock(sExit, goir.Ret(si))
	p.AddFunc(fbSmall)

	p.SetSummary(goir.ComputeSummary(p))
	p.Freeze()

	facts := buildActiveLoopPreemptFacts(p)
	for _, sym := range []string{"example.com/deadloop.DeadLoop", "example.com/deadloop.SmallLoop"} {
		if facts.Func(sym).MaySuspend() {
			t.Fatalf("%s must have MaySuspend == false", sym)
		}
	}

	work := p.Derive()
	if err := opt.RunOn(work, facts, opt.Options{CheckIR: true}); err != nil {
		t.Fatalf("opt.RunOn: %v", err)
	}
	if err := coro.LowerInto(work, facts, coro.Options{Mode: coro.ModeStackless}); err != nil {
		t.Fatalf("coro.LowerInto: %v", err)
	}
	if err := work.VerifyAndFreeze(); err != nil {
		t.Fatalf("VerifyAndFreeze: %v", err)
	}
	for _, sym := range []string{"example.com/deadloop.DeadLoop", "example.com/deadloop.SmallLoop"} {
		if got := countPreemptChecks(work.Func(sym)); got != 0 {
			t.Fatalf("%s: expected 0 polls, got %d", sym, got)
		}
		if work.Func(sym + "$resume").Valid() {
			t.Fatalf("%s must not be coroutine-split into %s$resume", sym, sym)
		}
	}
}
