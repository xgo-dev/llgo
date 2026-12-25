package inline_test

import (
	"bytes"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/opt/inline"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// TestInlineRunGuardsCrossPkgWithIPAAndPreservesUintptrEscapes verifies:
//  1. inline.Run rejects frozen packages (opt.Run owns Derive/Freeze).
//  2. Cross-package callees NOT recorded in IPA facts.InlineCandidate are NEVER
//     inlined (preserving SliceHash soundness).
//  3. Cross-package callees recorded with matching InlineBodyHash ARE expanded.
//  4. Callees carrying PolicyUintptrEscapes (//go:uintptrescapes) are NEVER
//     inlined, preserving the call site for Stage 4 escape / Stage 6 KeepAlive.
func TestInlineRunGuardsCrossPkgWithIPAAndPreservesUintptrEscapes(t *testing.T) {
	q := goir.NewPackage("example.com/q", 8, 8)
	qI64 := q.AddBasicType(goir.TypeInt64)
	qSig := q.AddFuncType(nil, []goir.TypeID{qI64}, directive.CallConvGo, false)
	qFB := q.NewFuncBuilder("example.com/q.Const", qSig)
	qb := qFB.AddBlock()
	qc := qFB.AddConstInt(qb, qI64, 7)
	qFB.SetBlock(qb, goir.Ret(qc))
	qConst := q.AddFunc(qFB)
	q.Freeze()

	p := goir.NewPackage("example.com/p", 8, 8)
	pI64 := p.AddBasicType(goir.TypeInt64)
	pUptr := p.AddBasicType(goir.TypeUintptr)
	pSig := p.AddFuncType(nil, []goir.TypeID{pI64}, directive.CallConvGo, false)
	escSig := p.AddFuncType([]goir.TypeID{pUptr}, []goir.TypeID{pUptr}, directive.CallConvGo, false)

	// Same-package //go:uintptrescapes helper MUST NOT be inlined.
	escFB := p.NewFuncBuilder("example.com/p.Syscall", escSig)
	escFB.AddPolicy(goir.PolicyUintptrEscapes)
	eb := escFB.AddBlock()
	ep0 := escFB.Param(0)
	escFB.SetBlock(eb, goir.Ret(ep0))
	_ = p.AddFunc(escFB)

	symEsc := p.AddSymbol("example.com/p.Syscall")
	escCallerFB := p.NewFuncBuilder("example.com/p.CallSyscall", escSig)
	ecb := escCallerFB.AddBlock()
	ecmem := escCallerFB.InitMem()
	ecp0 := escCallerFB.Param(0)
	ecRes, _ := escCallerFB.AddCall(ecb, ecmem, symEsc, []goir.TypeID{pUptr}, ecp0)
	escCallerFB.SetBlock(ecb, goir.Ret(ecRes[0]))
	_ = p.AddFunc(escCallerFB)

	symQ := p.AddSymbol("example.com/q.Const")
	pFB := p.NewFuncBuilder("example.com/p.Caller", pSig)
	pb := pFB.AddBlock()
	pmem := pFB.InitMem()
	res, _ := pFB.AddCall(pb, pmem, symQ, []goir.TypeID{pI64})
	pFB.SetBlock(pb, goir.Ret(res[0]))
	_ = p.AddFunc(pFB)
	p.Freeze()

	if err := inline.Run(p, nil, inline.Options{}); err == nil {
		t.Fatal("inline.Run must reject a frozen package (opt.Run owns Derive/Freeze)")
	}

	readQ := func(sym string) (goir.Func, bool) {
		f := q.Func(sym)
		return f, f.Valid()
	}

	// Without IPA candidate registration, cross-package q.Const MUST NOT be inlined.
	workNoFacts := p.Derive()
	if err := inline.Run(workNoFacts, nil, inline.Options{ReadBody: readQ}); err != nil {
		t.Fatalf("inline.Run without facts failed: %v", err)
	}
	workNoFacts.Freeze()
	if !strings.Contains(workNoFacts.Func("example.com/p.Caller").String(), "example.com/q.Const") {
		t.Fatal("cross-package q.Const must NOT be inlined when absent from IPA InlineCandidate")
	}

	// With IPA candidate registration + matching body hash, q.Const IS inlined,
	// while PolicyUintptrEscapes callee p.Syscall is strictly preserved.
	var salt [32]byte
	facts := ipa.NewFactsFromSummaries([]*goir.RawSummary{
		{
			PkgPath: "example.com/p",
			Funcs:   []goir.FuncSummary{{Sym: "example.com/p.Caller", DirectCalls: []string{"example.com/q.Const"}}},
		},
		{
			PkgPath: "example.com/q",
			Funcs: []goir.FuncSummary{{
				Sym:             "example.com/q.Const",
				InlineCandidate: true,
				InlineBodyHash:  goir.FuncBodyHash(qConst),
			}},
		},
	}, salt)

	work := p.Derive()
	if err := inline.Run(work, facts, inline.Options{ReadBody: readQ}); err != nil {
		t.Fatalf("inline.Run failed: %v", err)
	}
	if work.IsFrozen() {
		t.Fatal("inline.Run must leave working package mutable for subsequent Stage 4 passes")
	}
	work.Freeze()

	dump := work.Func("example.com/p.Caller").String()
	if strings.Contains(dump, "example.com/q.Const") || !strings.Contains(dump, "ConstInt <int64> [7]") {
		t.Fatalf("expected q.Const inlined into p.Caller:\n%s", dump)
	}
	escDump := work.Func("example.com/p.CallSyscall").String()
	if !strings.Contains(escDump, "Call <(uintptr,mem)> [example.com/p.Syscall]") {
		t.Fatalf("PolicyUintptrEscapes call must NOT be inlined:\n%s", escDump)
	}
}

func TestInlineMultiBlockDiamondCalleeAndMemMerge(t *testing.T) {
	p := goir.NewPackage("example.com/diamond", 8, 8)
	i64 := p.AddBasicType(goir.TypeInt64)
	boolT := p.AddBasicType(goir.TypeBool)

	extSig := p.AddFuncType([]goir.TypeID{i64}, []goir.TypeID{i64}, directive.CallConvGo, false)
	p.NewFunc("example.com/diamond.SideEffect", extSig)
	p.NewFunc("example.com/diamond.After", extSig)
	symSide := p.AddSymbol("example.com/diamond.SideEffect")
	symAfter := p.AddSymbol("example.com/diamond.After")

	// Multi-block diamond callee:
	//   if x > 0 { return SideEffect(x) } else { return x + 1 }
	// Branch 1 modifies memory; branch 2 is pure! Caller then calls After(res).
	calleeSig := p.AddFuncType([]goir.TypeID{i64}, []goir.TypeID{i64}, directive.CallConvGo, false)
	cfb := p.NewFuncBuilder("example.com/diamond.Choose", calleeSig)
	cb0 := cfb.NewBlock()
	cbPos := cfb.NewBlock()
	cbNeg := cfb.NewBlock()
	cm0 := cfb.InitMem()
	cx := cfb.Param(0)
	c0 := cb0.AddConstInt(i64, 0)
	c1 := cb0.AddConstInt(i64, 1)
	gt := cb0.AddOp(goir.OpCmpGT, boolT, 0, 0, 0, 0, cx, c0.ID())
	cb0.Set(goir.If(gt.ID(), cbPos.BlockID(), cbNeg.BlockID()))

	sideRes, _ := cbPos.AddCall(cm0, symSide, []goir.TypeID{i64}, cx)
	cbPos.Set(goir.Ret(sideRes[0].ID()))

	plus1 := cbNeg.AddOp(goir.OpAdd, i64, 0, 0, 0, 0, cx, c1.ID())
	cbNeg.Set(goir.Ret(plus1.ID()))
	_ = p.AddFunc(cfb)

	// Multi-block callee with internal unmerged memory join before BlockRet
	// (tests IDF synthetic memory Phi insertion).
	symChoose := p.AddSymbol("example.com/diamond.Choose")
	jfb := p.NewFuncBuilder("example.com/diamond.UnmergedMemJoin", calleeSig)
	jb0 := jfb.NewBlock()
	jbL := jfb.NewBlock()
	jbR := jfb.NewBlock()
	jbJoin := jfb.NewBlock()
	jm0 := jfb.InitMem()
	jx := jfb.Param(0)
	jc0 := jb0.AddConstInt(i64, 0)
	jgt := jb0.AddOp(goir.OpCmpGT, boolT, 0, 0, 0, 0, jx, jc0.ID())
	jb0.Set(goir.If(jgt.ID(), jbL.BlockID(), jbR.BlockID()))
	jSide, _ := jbL.AddCall(jm0, symSide, []goir.TypeID{i64}, jx)
	jbL.Set(goir.Plain(jbJoin.BlockID()))
	jbR.Set(goir.Plain(jbJoin.BlockID()))
	// jbJoin intentionally has ONLY a data Phi and NO memory Phi!
	jPhi := jbJoin.AddPhi(i64, jSide[0].ID(), jx)
	jbJoin.Set(goir.Ret(jPhi.ID()))
	_ = p.AddFunc(jfb)
	symUnmerged := p.AddSymbol("example.com/diamond.UnmergedMemJoin")

	// Caller calling Choose(x), then UnmergedMemJoin(res1), then After(res2).
	fb := p.NewFuncBuilder("example.com/diamond.Caller", calleeSig)
	b0 := fb.NewBlock()
	r1, m1 := b0.AddCall(fb.InitMem(), symChoose, []goir.TypeID{i64}, fb.Param(0))
	r2, m2 := b0.AddCall(m1.ID(), symUnmerged, []goir.TypeID{i64}, r1[0].ID())
	r3, _ := b0.AddCall(m2.ID(), symAfter, []goir.TypeID{i64}, r2[0].ID())
	b0.Set(goir.Ret(r3[0].ID()))
	_ = p.AddFunc(fb)
	p.Freeze()

	var diag bytes.Buffer
	work := p.Derive()
	if err := inline.Run(work, nil, inline.Options{Cache: &ssa.Cache{}, Debug: 1, DiagWriter: &diag}); err != nil {
		t.Fatalf("inline.Run failed: %v", err)
	}
	if err := work.Verify(); err != nil {
		t.Fatalf("work.Verify failed after multi-block diamond inline: %v\n%s", err, work.Func("example.com/diamond.Caller").String())
	}

	dump := work.Func("example.com/diamond.Caller").String()
	if strings.Contains(dump, "example.com/diamond.Choose") || strings.Contains(dump, "example.com/diamond.UnmergedMemJoin") {
		t.Fatalf("expected both multi-block callees to be inlined:\n%s", dump)
	}
	if !strings.Contains(dump, "Phi <mem>") || !strings.Contains(dump, "Phi <int64>") {
		t.Fatalf("expected merge Phi nodes for memory and result:\n%s", dump)
	}
	if !strings.Contains(dump, "example.com/diamond.SideEffect") || !strings.Contains(dump, "example.com/diamond.After") {
		t.Fatalf("expected SideEffect and After calls preserved:\n%s", dump)
	}
	if !strings.Contains(diag.String(), "inlining call to") {
		t.Fatalf("expected inline diagnostic output, got %q", diag.String())
	}
}

func TestInlineCrossPackageMultiBlockCallee(t *testing.T) {
	q := goir.NewPackage("example.com/qmulti", 8, 8)
	qi64 := q.AddBasicType(goir.TypeInt64)
	qbool := q.AddBasicType(goir.TypeBool)
	qSig := q.AddFuncType([]goir.TypeID{qi64, qi64}, []goir.TypeID{qi64}, directive.CallConvGo, false)
	qfb := q.NewFuncBuilder("example.com/qmulti.Max", qSig)
	qb0 := qfb.NewBlock()
	qbA := qfb.NewBlock()
	qbB := qfb.NewBlock()
	qa, qb := qfb.Param(0), qfb.Param(1)
	qgt := qb0.AddOp(goir.OpCmpGT, qbool, 0, 0, 0, 0, qa, qb)
	qb0.Set(goir.If(qgt.ID(), qbA.BlockID(), qbB.BlockID()))
	qbA.Set(goir.Ret(qa))
	qbB.Set(goir.Ret(qb))
	qMax := q.AddFunc(qfb)
	q.Freeze()

	p := goir.NewPackage("example.com/pmulti", 8, 8)
	pi64 := p.AddBasicType(goir.TypeInt64)
	pSig := p.AddFuncType([]goir.TypeID{pi64, pi64}, []goir.TypeID{pi64}, directive.CallConvGo, false)
	symMax := p.AddSymbol("example.com/qmulti.Max")
	pfb := p.NewFuncBuilder("example.com/pmulti.Run", pSig)
	pb0 := pfb.NewBlock()
	res, _ := pb0.AddCall(pfb.InitMem(), symMax, []goir.TypeID{pi64}, pfb.Param(0), pfb.Param(1))
	pfb.SetBlock(pb0.BlockID(), goir.Ret(res[0].ID()))
	_ = p.AddFunc(pfb)
	p.Freeze()

	var salt [32]byte
	facts := ipa.NewFactsFromSummaries([]*goir.RawSummary{
		{
			PkgPath: "example.com/pmulti",
			Funcs:   []goir.FuncSummary{{Sym: "example.com/pmulti.Run", DirectCalls: []string{"example.com/qmulti.Max"}}},
		},
		{
			PkgPath: "example.com/qmulti",
			Funcs: []goir.FuncSummary{{
				Sym:             "example.com/qmulti.Max",
				InlineCandidate: true,
				InlineBodyHash:  goir.FuncBodyHash(qMax),
			}},
		},
	}, salt)

	work := p.Derive()
	err := inline.Run(work, facts, inline.Options{
		ReadBody: func(sym string) (goir.Func, bool) {
			f := q.Func(sym)
			return f, f.Valid()
		},
	})
	if err != nil {
		t.Fatalf("cross-package multi-block inline.Run failed: %v", err)
	}
	if err := work.Verify(); err != nil {
		t.Fatalf("work.Verify failed after cross-pkg multi-block inline: %v\n%s", err, work.Func("example.com/pmulti.Run").String())
	}
	dump := work.Func("example.com/pmulti.Run").String()
	if strings.Contains(dump, "example.com/qmulti.Max") || !strings.Contains(dump, "CmpGT") || !strings.Contains(dump, "Phi <int64>") {
		t.Fatalf("expected cross-package diamond qmulti.Max inlined:\n%s", dump)
	}
}

func TestInlineCostBudgetLoopBonusPGOAndGuards(t *testing.T) {
	p := goir.NewPackage("example.com/budget", 8, 8)
	i64 := p.AddBasicType(goir.TypeInt64)
	boolT := p.AddBasicType(goir.TypeBool)
	sig := p.AddFuncType([]goir.TypeID{i64}, []goir.TypeID{i64}, directive.CallConvGo, false)

	// Helper with cost ~12 (exceeds tight MaxCost=8 for cold call, fits loop/PGO bonus!).
	hfb := p.NewFuncBuilder("example.com/budget.Medium", sig)
	hb0 := hfb.NewBlock()
	cur := hfb.Param(0)
	c1 := hb0.AddConstInt(i64, 1)
	for range 10 {
		cur = hb0.AddOp(goir.OpAdd, i64, 0, 0, 0, 0, cur, c1.ID()).ID()
	}
	hb0.Set(goir.Ret(cur))
	medFn := p.AddFunc(hfb)
	if cost := inline.ComputeCost(medFn); cost <= 8 {
		t.Fatalf("expected Medium cost > 8, got %d", cost)
	}

	// //go:noinline callee MUST NOT be inlined.
	nfb := p.NewFuncBuilder("example.com/budget.NoInl", sig)
	nfb.AddPolicy(goir.PolicyNoInline)
	nb0 := nfb.NewBlock()
	nb0.Set(goir.Ret(nfb.Param(0)))
	_ = p.AddFunc(nfb)

	// Recursive callee MUST NOT inline itself.
	symRec := p.AddSymbol("example.com/budget.SelfRec")
	rfb := p.NewFuncBuilder("example.com/budget.SelfRec", sig)
	rb0 := rfb.NewBlock()
	rRes, _ := rb0.AddCall(rfb.InitMem(), symRec, []goir.TypeID{i64}, rfb.Param(0))
	rb0.Set(goir.Ret(rRes[0].ID()))
	_ = p.AddFunc(rfb)

	symMed := p.AddSymbol("example.com/budget.Medium")
	symNoInl := p.AddSymbol("example.com/budget.NoInl")

	// Cold caller (outside loop, no PGO): Medium NOT inlined under MaxCost=8, NoInl NOT inlined.
	coldFB := p.NewFuncBuilder("example.com/budget.ColdCaller", sig)
	cb0 := coldFB.NewBlock()
	cr1, cm1 := cb0.AddCall(coldFB.InitMem(), symMed, []goir.TypeID{i64}, coldFB.Param(0))
	cr2, _ := cb0.AddCall(cm1.ID(), symNoInl, []goir.TypeID{i64}, cr1[0].ID())
	cb0.Set(goir.Ret(cr2[0].ID()))
	_ = p.AddFunc(coldFB)

	// Loop caller: Medium IS inlined inside the loop due to loop-depth bonus!
	loopFB := p.NewFuncBuilder("example.com/budget.LoopCaller", sig)
	lb0 := loopFB.NewBlock()
	lbHead := loopFB.NewBlock()
	lbBody := loopFB.NewBlock()
	lbExit := loopFB.NewBlock()
	lm0 := loopFB.InitMem()
	lc0 := lb0.AddConstInt(i64, 0)
	lc1 := lb0.AddConstInt(i64, 1)
	lb0.Set(goir.Plain(lbHead.BlockID()))

	iPhi := lbHead.AddPhi(i64, lc0.ID())
	accPhi := lbHead.AddPhi(i64, lc0.ID())
	memPhi := lbHead.AddPhi(p.MemType(), lm0)
	lcond := lbHead.AddOp(goir.OpCmpLT, boolT, 0, 0, 0, 0, iPhi.ID(), loopFB.Param(0))
	lbHead.Set(goir.If(lcond.ID(), lbBody.BlockID(), lbExit.BlockID()))

	lr, lmNext := lbBody.AddCall(memPhi.ID(), symMed, []goir.TypeID{i64}, accPhi.ID())
	iNext := lbBody.AddOp(goir.OpAdd, i64, 0, 0, 0, 0, iPhi.ID(), lc1.ID())
	lbBody.Set(goir.Plain(lbHead.BlockID(),
		goir.PhiIncoming{Phi: iPhi.ID(), Value: iNext.ID()},
		goir.PhiIncoming{Phi: accPhi.ID(), Value: lr[0].ID()},
		goir.PhiIncoming{Phi: memPhi.ID(), Value: lmNext.ID()},
	))
	lbExit.Set(goir.Ret(accPhi.ID()))
	_ = p.AddFunc(loopFB)

	// PGO hot caller (outside loop, boosted by HotEdges): Medium IS inlined!
	pgoFB := p.NewFuncBuilder("example.com/budget.PGOHotCaller", sig)
	pb0 := pgoFB.NewBlock()
	pr, _ := pb0.AddCall(pgoFB.InitMem(), symMed, []goir.TypeID{i64}, pgoFB.Param(0))
	pb0.Set(goir.Ret(pr[0].ID()))
	_ = p.AddFunc(pgoFB)
	p.Freeze()

	work := p.Derive()
	err := inline.Run(work, nil, inline.Options{
		MaxCost: 8,
		HotEdges: map[string]uint64{
			"example.com/budget.PGOHotCaller->example.com/budget.Medium": 1000,
		},
		Cache: &ssa.Cache{},
	})
	if err != nil {
		t.Fatalf("inline.Run failed: %v", err)
	}
	if err := work.Verify(); err != nil {
		t.Fatalf("work.Verify failed: %v", err)
	}

	coldDump := work.Func("example.com/budget.ColdCaller").String()
	if !strings.Contains(coldDump, "example.com/budget.Medium") || !strings.Contains(coldDump, "example.com/budget.NoInl") {
		t.Fatalf("ColdCaller must preserve Medium (over budget) and NoInl:\n%s", coldDump)
	}
	if work.OwnsFunc(work.Func("example.com/budget.ColdCaller")) {
		t.Fatal("untouched ColdCaller must remain zero-cloned")
	}
	if !strings.Contains(work.Func("example.com/budget.SelfRec").String(), "example.com/budget.SelfRec") {
		t.Fatal("SelfRec must not inline itself")
	}
	if strings.Contains(work.Func("example.com/budget.LoopCaller").String(), "example.com/budget.Medium") {
		t.Fatalf("LoopCaller should inline Medium via loop-depth bonus:\n%s", work.Func("example.com/budget.LoopCaller").String())
	}
	if strings.Contains(work.Func("example.com/budget.PGOHotCaller").String(), "example.com/budget.Medium") {
		t.Fatalf("PGOHotCaller should inline Medium via PGO HotEdges:\n%s", work.Func("example.com/budget.PGOHotCaller").String())
	}
}

func TestInlineRejectsUnreachableOnlyBlockRet(t *testing.T) {
	p := goir.NewPackage("example.com/unreachret", 8, 8)
	i64 := p.AddBasicType(goir.TypeInt64)
	sig := p.AddFuncType([]goir.TypeID{i64}, []goir.TypeID{i64}, directive.CallConvGo, false)

	// Callee whose entry block b0 unconditionally panics (BlockExit), while dead
	// unreachable b1 has BlockRet. ComputeCost must reject it and inline.Run must
	// skip it rather than returning singleRetBlk == 0 (caller's entry block).
	cfb := p.NewFuncBuilder("example.com/unreachret.AlwaysPanic", sig)
	cb0 := cfb.NewBlock()
	cbDead := cfb.NewBlock()
	cx := cfb.Param(0)
	cb0.Set(goir.Exit(cx))
	cDead := cbDead.AddConstInt(i64, 99)
	cbDead.Set(goir.Ret(cDead.ID()))
	panicFn := p.AddFunc(cfb)

	if cost := inline.ComputeCost(panicFn); cost >= 0 {
		t.Fatalf("ComputeCost must reject callee with only unreachable BlockRet, got %d", cost)
	}

	symPanic := p.AddSymbol("example.com/unreachret.AlwaysPanic")
	fb := p.NewFuncBuilder("example.com/unreachret.Caller", sig)
	b0 := fb.NewBlock()
	res, _ := b0.AddCall(fb.InitMem(), symPanic, []goir.TypeID{i64}, fb.Param(0))
	b0.Set(goir.Ret(res[0].ID()))
	_ = p.AddFunc(fb)
	p.Freeze()

	work := p.Derive()
	if err := inline.Run(work, nil, inline.Options{Cache: &ssa.Cache{}}); err != nil {
		t.Fatalf("inline.Run failed: %v", err)
	}
	if err := work.Verify(); err != nil {
		t.Fatalf("work.Verify failed: %v", err)
	}
	if !strings.Contains(work.Func("example.com/unreachret.Caller").String(), "example.com/unreachret.AlwaysPanic") {
		t.Fatalf("callee with no reachable BlockRet must NOT be inlined:\n%s",
			work.Func("example.com/unreachret.Caller").String())
	}
}

func TestInlineMemoizesCrossPkgCalleeLookup(t *testing.T) {
	q := goir.NewPackage("example.com/qmemo", 8, 8)
	qi64 := q.AddBasicType(goir.TypeInt64)
	qSig := q.AddFuncType([]goir.TypeID{qi64}, []goir.TypeID{qi64}, directive.CallConvGo, false)
	qfb := q.NewFuncBuilder("example.com/qmemo.Inc", qSig)
	qb0 := qfb.NewBlock()
	qc1 := qb0.AddConstInt(qi64, 1)
	qSum := qb0.AddOp(goir.OpAdd, qi64, 0, 0, 0, 0, qfb.Param(0), qc1.ID())
	qb0.Set(goir.Ret(qSum.ID()))
	qInc := q.AddFunc(qfb)
	q.Freeze()

	p := goir.NewPackage("example.com/pmemo", 8, 8)
	pi64 := p.AddBasicType(goir.TypeInt64)
	pSig := p.AddFuncType([]goir.TypeID{pi64}, []goir.TypeID{pi64}, directive.CallConvGo, false)
	symInc := p.AddSymbol("example.com/qmemo.Inc")

	// Two callers making 4 total calls to example.com/qmemo.Inc.
	for _, name := range []string{"example.com/pmemo.CallerA", "example.com/pmemo.CallerB"} {
		fb := p.NewFuncBuilder(name, pSig)
		b0 := fb.NewBlock()
		r1, m1 := b0.AddCall(fb.InitMem(), symInc, []goir.TypeID{pi64}, fb.Param(0))
		r2, _ := b0.AddCall(m1.ID(), symInc, []goir.TypeID{pi64}, r1[0].ID())
		b0.Set(goir.Ret(r2[0].ID()))
		_ = p.AddFunc(fb)
	}
	p.Freeze()

	var salt [32]byte
	facts := ipa.NewFactsFromSummaries([]*goir.RawSummary{
		{
			PkgPath: "example.com/pmemo",
			Funcs: []goir.FuncSummary{
				{Sym: "example.com/pmemo.CallerA", DirectCalls: []string{"example.com/qmemo.Inc"}},
				{Sym: "example.com/pmemo.CallerB", DirectCalls: []string{"example.com/qmemo.Inc"}},
			},
		},
		{
			PkgPath: "example.com/qmemo",
			Funcs: []goir.FuncSummary{{
				Sym:             "example.com/qmemo.Inc",
				InlineCandidate: true,
				InlineBodyHash:  goir.FuncBodyHash(qInc),
			}},
		},
	}, salt)

	readCalls := 0
	work := p.Derive()
	err := inline.Run(work, facts, inline.Options{
		ReadBody: func(sym string) (goir.Func, bool) {
			readCalls++
			f := q.Func(sym)
			return f, f.Valid()
		},
	})
	if err != nil {
		t.Fatalf("inline.Run failed: %v", err)
	}
	if err := work.Verify(); err != nil {
		t.Fatalf("work.Verify failed: %v", err)
	}
	if readCalls != 1 {
		t.Fatalf("expected ReadBody to be memoized to 1 call across 4 call sites, got %d", readCalls)
	}
	for _, name := range []string{"example.com/pmemo.CallerA", "example.com/pmemo.CallerB"} {
		if strings.Contains(work.Func(name).String(), "example.com/qmemo.Inc") {
			t.Fatalf("expected %s to inline all calls to qmemo.Inc:\n%s", name, work.Func(name).String())
		}
	}
}

func TestInlineThinForwardingWrapper(t *testing.T) {
	p := goir.NewPackage("example.com/wrap", 8, 8)
	ptrT := p.AddBasicType(goir.TypeUnsafePtr)
	i64 := p.AddBasicType(goir.TypeInt64)
	boolT := p.AddBasicType(goir.TypeBool)

	// Build a medium-sized (> DefaultMaxCost=80) intra-package helper.
	sig2 := p.AddFuncType([]goir.TypeID{ptrT, ptrT, i64}, []goir.TypeID{ptrT, boolT}, directive.CallConvGo, false)
	fb2 := p.NewFuncBuilder("example.com/wrap.lookupImpl", sig2)
	b2 := fb2.NewBlock()
	acc := fb2.Param(2)
	c1 := b2.AddConstInt(i64, 1)
	for range 120 {
		acc = b2.AddOp(goir.OpXor, i64, 0, 0, 0, 0, acc, c1.ID()).ID()
	}
	ok := b2.AddOp(goir.OpCmpNE, boolT, 0, 0, 0, 0, acc, c1.ID())
	b2.Set(goir.Ret(fb2.Param(0), ok.ID()))
	_ = p.AddFunc(fb2)

	// Thin forwarding wrapper (arbitrary Go symbol name, zero hardcoding):
	// single block, 1 direct call forwarding params, returns first result.
	sig1 := p.AddFuncType([]goir.TypeID{ptrT, ptrT, i64}, []goir.TypeID{ptrT}, directive.CallConvGo, false)
	fb1 := p.NewFuncBuilder("example.com/wrap.PublicLookup", sig1)
	b1 := fb1.NewBlock()
	sImpl := p.AddSymbol("example.com/wrap.lookupImpl")
	res, _ := b1.AddCall(fb1.InitMem(), sImpl, []goir.TypeID{ptrT, boolT}, fb1.Param(0), fb1.Param(1), fb1.Param(2))
	b1.Set(goir.Ret(res[0].ID()))
	_ = p.AddFunc(fb1)

	// Non-wrapper caller (>10 non-plumbing ops before calling lookupImpl) must
	// NOT get the thin-wrapper budget boost under DefaultMaxCost.
	fbNonWrap := p.NewFuncBuilder("example.com/wrap.HeavyCaller", sig1)
	bn := fbNonWrap.NewBlock()
	k := fbNonWrap.Param(2)
	nc1 := bn.AddConstInt(i64, 1)
	for range 12 {
		k = bn.AddOp(goir.OpAdd, i64, 0, 0, 0, 0, k, nc1.ID()).ID()
	}
	nRes, _ := bn.AddCall(fbNonWrap.InitMem(), sImpl, []goir.TypeID{ptrT, boolT}, fbNonWrap.Param(0), fbNonWrap.Param(1), k)
	bn.Set(goir.Ret(nRes[0].ID()))
	_ = p.AddFunc(fbNonWrap)

	// Non-wrapper caller with local allocation/store must NOT qualify as a thin
	// forwarding wrapper even when it is the sole caller of its medium callee.
	fbAllocCallee := p.NewFuncBuilder("example.com/wrap.allocCalleeImpl", sig2)
	bac := fbAllocCallee.NewBlock()
	aacc := fbAllocCallee.Param(2)
	ac1 := bac.AddConstInt(i64, 1)
	for range 120 {
		aacc = bac.AddOp(goir.OpXor, i64, 0, 0, 0, 0, aacc, ac1.ID()).ID()
	}
	aok := bac.AddOp(goir.OpCmpNE, boolT, 0, 0, 0, 0, aacc, ac1.ID())
	bac.Set(goir.Ret(fbAllocCallee.Param(0), aok.ID()))
	_ = p.AddFunc(fbAllocCallee)

	sAllocCallee := p.AddSymbol("example.com/wrap.allocCalleeImpl")
	fbAllocCaller := p.NewFuncBuilder("example.com/wrap.AllocAndComputeCaller", sig1)
	ba := fbAllocCaller.NewBlock()
	loc, m1 := ba.AddMemOp(goir.OpHeapAlloc, fbAllocCaller.InitMem(), 0, 0, i64, []goir.TypeID{ptrT})
	_, m2 := ba.AddMemOp(goir.OpStore, m1.ID(), 0, 0, 0, nil, loc[0].ID(), fbAllocCaller.Param(2))
	aRes, _ := ba.AddCall(m2.ID(), sAllocCallee, []goir.TypeID{ptrT, boolT}, fbAllocCaller.Param(0), fbAllocCaller.Param(1), fbAllocCaller.Param(2))
	ba.Set(goir.Ret(aRes[0].ID()))
	_ = p.AddFunc(fbAllocCaller)

	// Shared medium helper called by 3 thin wrappers must stay capped at
	// DefaultMaxCost to avoid multi-caller code-size bloat.
	fbShared := p.NewFuncBuilder("example.com/wrap.sharedImpl", sig2)
	bs := fbShared.NewBlock()
	sacc := fbShared.Param(2)
	sc1 := bs.AddConstInt(i64, 1)
	for range 120 {
		sacc = bs.AddOp(goir.OpXor, i64, 0, 0, 0, 0, sacc, sc1.ID()).ID()
	}
	sok := bs.AddOp(goir.OpCmpNE, boolT, 0, 0, 0, 0, sacc, sc1.ID())
	bs.Set(goir.Ret(fbShared.Param(0), sok.ID()))
	_ = p.AddFunc(fbShared)

	sShared := p.AddSymbol("example.com/wrap.sharedImpl")
	for _, wName := range []string{"example.com/wrap.WrapA", "example.com/wrap.WrapB", "example.com/wrap.WrapC"} {
		wfb := p.NewFuncBuilder(wName, sig1)
		wb := wfb.NewBlock()
		wRes, _ := wb.AddCall(wfb.InitMem(), sShared, []goir.TypeID{ptrT, boolT}, wfb.Param(0), wfb.Param(1), wfb.Param(2))
		wb.Set(goir.Ret(wRes[0].ID()))
		_ = p.AddFunc(wfb)
	}
	p.Freeze()

	facts := ipa.NewFactsFromSummaries([]*goir.RawSummary{p.Summary()}, [32]byte{1})

	// Must fire in production configuration (MaxCost == DefaultMaxCost, matching
	// opt.DefaultPasses()) as well as zero-value Options{}.
	for _, tc := range []struct {
		name    string
		maxCost int32
	}{
		{"DefaultMaxCost", inline.DefaultMaxCost},
		{"ZeroOptions", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			work := p.Derive()
			if err := inline.Run(work, facts, inline.Options{MaxCost: tc.maxCost}); err != nil {
				t.Fatalf("inline.Run: %v", err)
			}
			if err := work.Verify(); err != nil {
				t.Fatalf("work.Verify: %v", err)
			}
			if strings.Contains(work.Func("example.com/wrap.PublicLookup").String(), "example.com/wrap.lookupImpl") {
				t.Fatalf("expected thin wrapper PublicLookup to inline lookupImpl under MaxCost=%d:\n%s",
					tc.maxCost, work.Func("example.com/wrap.PublicLookup").String())
			}
			if !strings.Contains(work.Func("example.com/wrap.HeavyCaller").String(), "example.com/wrap.lookupImpl") {
				t.Fatalf("non-wrapper HeavyCaller must NOT inline 120-cost lookupImpl under MaxCost=%d:\n%s",
					tc.maxCost, work.Func("example.com/wrap.HeavyCaller").String())
			}
			if !strings.Contains(work.Func("example.com/wrap.AllocAndComputeCaller").String(), "example.com/wrap.allocCalleeImpl") {
				t.Fatalf("allocating caller must NOT qualify as thin forwarding wrapper under MaxCost=%d:\n%s",
					tc.maxCost, work.Func("example.com/wrap.AllocAndComputeCaller").String())
			}
			if !strings.Contains(work.Func("example.com/wrap.WrapA").String(), "example.com/wrap.sharedImpl") {
				t.Fatalf("multi-caller (>2) sharedImpl must NOT be duplicated across thin wrappers:\n%s",
					work.Func("example.com/wrap.WrapA").String())
			}
		})
	}

	// Very tight explicit MaxCost scales the wrapper budget (4*15=60 < 120).
	tight := p.Derive()
	if err := inline.Run(tight, facts, inline.Options{MaxCost: 4}); err != nil {
		t.Fatalf("inline.Run tight: %v", err)
	}
	if err := tight.Verify(); err != nil {
		t.Fatalf("tight.Verify: %v", err)
	}
	if !strings.Contains(tight.Func("example.com/wrap.PublicLookup").String(), "example.com/wrap.lookupImpl") {
		t.Fatalf("tight MaxCost=4 must prevent inlining 120-cost lookupImpl:\n%s",
			tight.Func("example.com/wrap.PublicLookup").String())
	}
}
