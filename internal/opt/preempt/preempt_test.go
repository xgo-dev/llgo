package preempt_test

import (
	"bytes"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/coro"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/opt"
	"github.com/xgo-dev/llgo/internal/opt/preempt"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

func buildActiveLoopPreemptFacts(pkg *goir.Package) *ipa.ProgramFacts {
	sum := goir.ComputeSummary(pkg)
	// Add a reachable goroutine-spawn marker so IPA activates loop preemption.
	for i := range sum.Funcs {
		sum.Funcs[i].IsRoot = true
		sum.Funcs[i].RuntimeInit |= goir.UsesConcurrency | goir.UsesGoSpawn
	}
	return ipa.Analyze([]*goir.RawSummary{sum}, ipa.PlanOptions{
		EntryID:           pkg.PkgPath(),
		EnableLoopPreempt: true,
	})
}

func countPreemptChecks(fn goir.Func) int {
	n := 0
	for bi := range fn.NumBlocks() {
		b := fn.BlockAt(bi)
		for vi := range b.NumValues() {
			if b.Value(vi).Op() == goir.OpPreemptCheck {
				n++
			}
		}
	}
	return n
}

func countSuspendingPreemptChecks(fn goir.Func) int {
	n := 0
	for bi := range fn.NumBlocks() {
		b := fn.BlockAt(bi)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op() == goir.OpPreemptCheck && !v.HasFlag(goir.FlagNonBlock) {
				n++
			}
		}
	}
	return n
}

func countUnlikelyFlag(fn goir.Func) int {
	n := 0
	for bi := range fn.NumBlocks() {
		b := fn.BlockAt(bi)
		for vi := range b.NumValues() {
			if b.Value(vi).HasFlag(goir.FlagUnlikely) {
				n++
			}
		}
	}
	return n
}

// buildPureLoopPkg constructs a pure-arithmetic loop with zero initial memory
// Phis (matching tight compute loops like sum/spin loops).
func buildPureLoopPkg(pkgPath, fnName string, pol goir.FuncPolicy) *goir.Package {
	p := goir.NewPackage(pkgPath, 8, 8)
	i64T := p.AddBasicType(goir.TypeInt64)
	boolT := p.AddBasicType(goir.TypeBool)
	sig := p.AddFuncType([]goir.TypeID{i64T}, []goir.TypeID{i64T}, 0, false)

	fb := p.NewFuncBuilder(pkgPath+"."+fnName, sig)
	if pol != 0 {
		fb.SetPolicy(pol)
	}
	b0 := fb.AddBlock()
	bHdr := fb.AddBlock()
	bBody := fb.AddBlock()
	bExit := fb.AddBlock()

	_ = fb.InitMem()
	nParam := fb.Param(0)
	c0 := fb.AddConstInt(b0, i64T, 0)
	fb.SetBlock(b0, goir.Plain(bHdr))

	iPhi := fb.AddPhi(bHdr, i64T, c0)
	sPhi := fb.AddPhi(bHdr, i64T, c0)
	cond := fb.Block(bHdr).AddOp(goir.OpCmpLT, boolT, ssa.NoValue, 0, 0, 0, iPhi, nParam)
	fb.SetBlock(bHdr, goir.If(cond.ID(), bBody, bExit))

	c1 := fb.AddConstInt(bBody, i64T, 1)
	sNext := fb.Block(bBody).AddOp(goir.OpAdd, i64T, ssa.NoValue, 0, 0, 0, sPhi, iPhi)
	iNext := fb.Block(bBody).AddOp(goir.OpAdd, i64T, ssa.NoValue, 0, 0, 0, iPhi, c1)
	fb.SetBlock(bBody, goir.Plain(bHdr,
		goir.PhiIncoming{Phi: iPhi, Value: iNext.ID()},
		goir.PhiIncoming{Phi: sPhi, Value: sNext.ID()},
	))

	fb.SetBlock(bExit, goir.Ret(sPhi))
	p.AddFunc(fb)
	p.SetSummary(goir.ComputeSummary(p))
	p.Freeze()
	return p
}

func buildSpinLoopPkg(pkgPath, fnName string) *goir.Package {
	p := goir.NewPackage(pkgPath, 8, 8)
	i64T := p.AddBasicType(goir.TypeInt64)
	boolT := p.AddBasicType(goir.TypeBool)
	ptrI64 := p.AddPointerType(i64T)
	sig := p.AddFuncType([]goir.TypeID{ptrI64}, nil, 0, false)

	fb := p.NewFuncBuilder(pkgPath+"."+fnName, sig)
	b0 := fb.AddBlock()
	bHdr := fb.AddBlock()
	bBody := fb.AddBlock()
	bExit := fb.AddBlock()

	initMem := fb.InitMem()
	flagPtr := fb.Param(0)
	c0 := fb.AddConstInt(b0, i64T, 0)
	fb.SetBlock(b0, goir.Plain(bHdr))

	mPhi := fb.AddPhi(bHdr, p.MemType(), initMem)
	val := fb.Block(bHdr).AddOp(goir.OpLoad, i64T, mPhi, 0, 0, 0, flagPtr)
	cond := fb.Block(bHdr).AddOp(goir.OpCmpEQ, boolT, ssa.NoValue, 0, 0, 0, val.ID(), c0)
	fb.SetBlock(bHdr, goir.If(cond.ID(), bBody, bExit))

	fb.SetBlock(bBody, goir.Plain(bHdr, goir.PhiIncoming{Phi: mPhi, Value: mPhi}))
	fb.SetBlock(bExit, goir.Ret())
	p.AddFunc(fb)
	p.SetSummary(goir.ComputeSummary(p))
	p.Freeze()
	return p
}

func TestPreemptPureLoopAndFullLowerPipeline(t *testing.T) {
	// 1. Finite counted pure loop stays MaySuspend == false using FlagNonBlock
	//    preemptPoll and produces zero $resume coroutine split.
	finiteSrc := buildPureLoopPkg("example.com/compute", "Sum", 0)
	finiteFacts := buildActiveLoopPreemptFacts(finiteSrc)
	if !finiteFacts.LoopPreemptActive() {
		t.Fatal("expected LoopPreemptActive == true")
	}
	if finiteFacts.Func("example.com/compute.Sum").MaySuspend() {
		t.Fatal("expected IPA to keep finite counted loop Sum MaySuspend == false")
	}
	wFinite := finiteSrc.Derive()
	if err := opt.RunOn(wFinite, finiteFacts, opt.Options{CheckIR: true}); err != nil {
		t.Fatalf("opt.RunOn(finite): %v", err)
	}
	if err := coro.LowerInto(wFinite, finiteFacts, coro.Options{Mode: coro.ModeStackless}); err != nil {
		t.Fatalf("coro.LowerInto(finite): %v", err)
	}
	if err := wFinite.VerifyAndFreeze(); err != nil {
		t.Fatalf("post-coro VerifyAndFreeze(finite): %v", err)
	}
	if wFinite.Func("example.com/compute.Sum$resume").Valid() || wFinite.Func("example.com/compute.Sum$sb$resume").Valid() {
		t.Fatal("finite counted loop Sum must not synthesize Sum$resume/$sb$resume")
	}

	// 2. External spin-wait loop (`for *flag == 0 {}`) requires MaySuspend == true,
	//    suspending OpPreemptCheck, $resume synthesis, llvm.expect.i1, and
	//    runtime.preemptCheck with AttrCold|AttrNoUnwind.
	src := buildSpinLoopPkg("example.com/compute", "Spin")
	facts := buildActiveLoopPreemptFacts(src)
	if !facts.LoopPreemptActive() {
		t.Fatal("expected LoopPreemptActive == true")
	}
	if !facts.Func("example.com/compute.Spin").MaySuspend() {
		t.Fatal("expected IPA to mark spin loop function MaySuspend == true")
	}

	var diag bytes.Buffer
	work := src.Derive()
	if err := preempt.Run(work, facts, preempt.Options{Debug: 1, DiagWriter: &diag}); err != nil {
		t.Fatalf("preempt.Run: %v", err)
	}
	if !strings.Contains(diag.String(), "inserted 1 cooperative loop preemption poll") {
		t.Fatalf("unexpected debug diagnostic: %q", diag.String())
	}
	fn := work.Func("example.com/compute.Spin")
	if got := countPreemptChecks(fn); got != 1 {
		t.Fatalf("expected 1 OpPreemptCheck, got %d:\n%s", got, fn)
	}
	if got := countUnlikelyFlag(fn); got != 1 {
		t.Fatalf("expected 1 FlagUnlikely branch condition, got %d:\n%s", got, fn)
	}
	if err := work.Verify(); err != nil {
		t.Fatalf("post-preempt Verify failed: %v\n%s", err, fn)
	}

	// Idempotence: running again on the already-polled function must not insert a second poll.
	if err := preempt.Run(work, facts, preempt.Options{}); err != nil {
		t.Fatalf("second preempt.Run: %v", err)
	}
	if got := countPreemptChecks(work.Func("example.com/compute.Spin")); got != 1 {
		t.Fatalf("expected idempotent 1 OpPreemptCheck, got %d", got)
	}

	// Run full opt -> coro -> lower pipeline and verify:
	// 1. $resume is generated.
	// 2. llvm.expect.i1 cold hint is emitted.
	// 3. runtime.preemptCheck decl carries AttrCold | AttrNoUnwind.
	work2 := src.Derive()
	if err := opt.RunOn(work2, facts, opt.Options{CheckIR: true}); err != nil {
		t.Fatalf("opt.RunOn: %v", err)
	}
	if err := coro.LowerInto(work2, facts, coro.Options{Mode: coro.ModeStackless}); err != nil {
		t.Fatalf("coro.LowerInto: %v", err)
	}
	if err := work2.VerifyAndFreeze(); err != nil {
		t.Fatalf("post-coro VerifyAndFreeze: %v", err)
	}
	if !work2.Func("example.com/compute.Spin$resume").Valid() && !work2.Func("example.com/compute.Spin$sb$resume").Valid() {
		t.Fatal("expected coro lowering to synthesize Spin$resume/$sb$resume")
	}
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}
	cgu, err := lower.Run(work2, facts, lower.Options{
		Target: spec,
		GCCaps: gc.ProfilePrecise.Caps(),
	})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	mainFn := cgu.Func("example.com/compute.Spin")
	if mainFn == nil {
		t.Fatal("missing lowered Spin LIR function")
	}
	hasExpect := false
	hasFlagLoad := false
	for bi := range mainFn.NumBlocks() {
		b := mainFn.BlockAt(bi)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op == lir.OpLLVMIntrinsic && v.AuxSym == "llvm.expect.i1" {
				hasExpect = true
			}
			if v.Op == lir.OpSymAddr && v.AuxSym == preempt.SymPreemptFlag {
				hasFlagLoad = true
			}
		}
	}
	if !hasExpect || !hasFlagLoad {
		t.Fatalf("expected llvm.expect.i1 (%v) and runtime.rtPreemptFlag load (%v) in lowered Spin", hasExpect, hasFlagLoad)
	}
	pcDecl := cgu.Func("runtime.preemptCheck")
	if pcDecl == nil {
		t.Fatal("missing runtime.preemptCheck decl in CGU")
	}
	if pcDecl.Spec.Attr&(lir.AttrCold|lir.AttrNoUnwind) != lir.AttrCold|lir.AttrNoUnwind {
		t.Fatalf("expected runtime.preemptCheck AttrCold|AttrNoUnwind, got %v", pcDecl.Spec.Attr)
	}
}

func TestPreemptGuardsAndSuppression(t *testing.T) {
	// 1. Error checks on nil / frozen package.
	if err := preempt.Run(nil, nil, preempt.Options{}); err == nil {
		t.Fatal("expected error for nil package")
	}
	frozen := buildPureLoopPkg("example.com/frozen", "Loop", 0)
	if err := preempt.Run(frozen, nil, preempt.Options{}); err == nil {
		t.Fatal("expected error for frozen package")
	}

	// 2. Inactive IPA (single-goroutine binary without UsesConcurrency): zero polls.
	singlePkg := buildPureLoopPkg("example.com/single", "Loop", 0)
	singleFacts := ipa.Analyze([]*goir.RawSummary{singlePkg.Summary()}, ipa.PlanOptions{
		EntryID:           "example.com/single",
		EnableLoopPreempt: true,
	})
	if singleFacts.LoopPreemptActive() {
		t.Fatal("single-goroutine package must keep LoopPreemptActive == false")
	}
	wSingle := singlePkg.Derive()
	if err := preempt.Run(wSingle, singleFacts, preempt.Options{}); err != nil {
		t.Fatalf("preempt.Run(single): %v", err)
	}
	if got := countPreemptChecks(wSingle.Func("example.com/single.Loop")); got != 0 {
		t.Fatalf("expected 0 polls when LoopPreemptActive==false, got %d", got)
	}

	// 3. Runtime package, internal/runtime/*, //go:nosplit, and PolicyNoLoopPreempt: ZERO polls.
	cases := []struct {
		name string
		pkg  *goir.Package
		sym  string
	}{
		{"runtime", buildPureLoopPkg("runtime", "Spin", 0), "runtime.Spin"},
		{"internal_runtime_atomic", buildPureLoopPkg("internal/runtime/atomic", "Spin", 0), "internal/runtime/atomic.Spin"},
		{"internal_abi", buildPureLoopPkg("internal/abi", "Spin", 0), "internal/abi.Spin"},
		{"nosplit", buildPureLoopPkg("example.com/user", "NoSplitLoop", goir.PolicyNoSplit), "example.com/user.NoSplitLoop"},
		{"nopreempt", buildPureLoopPkg("example.com/user", "NoPreemptLoop", goir.PolicyNoLoopPreempt), "example.com/user.NoPreemptLoop"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			facts := buildActiveLoopPreemptFacts(tc.pkg)
			w := tc.pkg.Derive()
			if err := preempt.Run(w, facts, preempt.Options{}); err != nil {
				t.Fatalf("preempt.Run(%s): %v", tc.name, err)
			}
			if got := countPreemptChecks(w.Func(tc.sym)); got != 0 {
				t.Fatalf("%s must never receive preemption polls, got %d", tc.name, got)
			}
		})
	}
}

// TestPreemptSmallBoundedInnerLoopElision verifies that nested counted loops
// with proven trip count <= 1024 (including dependent triangular bounds like
// `for j := i + 1; j < 5; j++`, countdown loops, and unsigned loops) elide
// inner polls while the enclosing outer loop remains polled, whereas unbounded
// or large (> 1024) inner loops ARE polled.
func TestPreemptSmallBoundedInnerLoopElision(t *testing.T) {
	buildNested := func(innerKind goir.TypeKind, innerInit, innerBound, innerStep int64, cmpOp goir.Op, triangular bool) *goir.Package {
		p := goir.NewPackage("example.com/nested", 8, 8)
		i64T := p.AddBasicType(goir.TypeInt64)
		inT := p.AddBasicType(innerKind)
		boolT := p.AddBasicType(goir.TypeBool)
		sig := p.AddFuncType([]goir.TypeID{i64T}, []goir.TypeID{i64T}, 0, false)

		fb := p.NewFuncBuilder("example.com/nested.Kernel", sig)
		b0 := fb.AddBlock()
		bOutHdr := fb.AddBlock()
		bMidHdr := fb.AddBlock()
		bInHdr := fb.AddBlock()
		bInBody := fb.AddBlock()
		bMidLatch := fb.AddBlock()
		bOutLatch := fb.AddBlock()
		bExit := fb.AddBlock()

		_ = fb.InitMem()
		nParam := fb.Param(0)
		c0 := fb.AddConstInt(b0, i64T, 0)
		fb.SetBlock(b0, goir.Plain(bOutHdr))

		// Outer unbounded loop: for outer := 0; outer < n; outer++
		outI := fb.AddPhi(bOutHdr, i64T, c0)
		outAcc := fb.AddPhi(bOutHdr, i64T, c0)
		outCond := fb.Block(bOutHdr).AddOp(goir.OpCmpLT, boolT, ssa.NoValue, 0, 0, 0, outI, nParam)
		fb.SetBlock(bOutHdr, goir.If(outCond.ID(), bMidHdr, bExit))

		// Middle small loop: for i := 0; i < 5; i++
		mid0 := fb.AddConstInt(bOutHdr, inT, 0)
		_ = mid0
		// Note: keep constants in b0 so they dominate all blocks cleanly.
		cMidInit := fb.AddConstInt(b0, inT, 0)
		cMidBound := fb.AddConstInt(b0, inT, 5)
		cInInit := fb.AddConstInt(b0, inT, innerInit)
		cInBound := fb.AddConstInt(b0, inT, innerBound)
		cInStep := fb.AddConstInt(b0, inT, innerStep)
		cOneIn := fb.AddConstInt(b0, inT, 1)
		cOne64 := fb.AddConstInt(b0, i64T, 1)

		midI := fb.AddPhi(bMidHdr, inT, cMidInit)
		midAcc := fb.AddPhi(bMidHdr, i64T, outAcc)
		midCond := fb.Block(bMidHdr).AddOp(goir.OpCmpLT, boolT, ssa.NoValue, 0, 0, 0, midI, cMidBound)
		var initForInner ssa.ValueID
		if triangular {
			initForInner = fb.Block(bMidHdr).AddOp(goir.OpAdd, inT, ssa.NoValue, 0, 0, 0, midI, cOneIn).ID()
		} else {
			initForInner = cInInit
		}
		fb.SetBlock(bMidHdr, goir.If(midCond.ID(), bInHdr, bOutLatch))

		inJ := fb.AddPhi(bInHdr, inT, initForInner)
		inAcc := fb.AddPhi(bInHdr, i64T, midAcc)
		inCond := fb.Block(bInHdr).AddOp(cmpOp, boolT, ssa.NoValue, 0, 0, 0, inJ, cInBound)
		fb.SetBlock(bInHdr, goir.If(inCond.ID(), bInBody, bMidLatch))

		inAccNext := fb.Block(bInBody).AddOp(goir.OpAdd, i64T, ssa.NoValue, 0, 0, 0, inAcc, cOne64)
		var inJNext goir.Value
		if innerStep >= 0 {
			inJNext = fb.Block(bInBody).AddOp(goir.OpAdd, inT, ssa.NoValue, 0, 0, 0, inJ, cInStep)
		} else {
			cPos := fb.AddConstInt(bInBody, inT, -innerStep)
			inJNext = fb.Block(bInBody).AddOp(goir.OpSub, inT, ssa.NoValue, 0, 0, 0, inJ, cPos)
		}
		fb.SetBlock(bInBody, goir.Plain(bInHdr,
			goir.PhiIncoming{Phi: inJ, Value: inJNext.ID()},
			goir.PhiIncoming{Phi: inAcc, Value: inAccNext.ID()},
		))

		midINext := fb.Block(bMidLatch).AddOp(goir.OpAdd, inT, ssa.NoValue, 0, 0, 0, midI, cOneIn)
		fb.SetBlock(bMidLatch, goir.Plain(bMidHdr,
			goir.PhiIncoming{Phi: midI, Value: midINext.ID()},
			goir.PhiIncoming{Phi: midAcc, Value: inAcc},
		))

		outINext := fb.Block(bOutLatch).AddOp(goir.OpAdd, i64T, ssa.NoValue, 0, 0, 0, outI, cOne64)
		fb.SetBlock(bOutLatch, goir.Plain(bOutHdr,
			goir.PhiIncoming{Phi: outI, Value: outINext.ID()},
			goir.PhiIncoming{Phi: outAcc, Value: midAcc},
		))

		fb.SetBlock(bExit, goir.Ret(outAcc))
		p.AddFunc(fb)
		p.SetSummary(goir.ComputeSummary(p))
		p.Freeze()
		return p
	}

	cases := []struct {
		name      string
		kind      goir.TypeKind
		initVal   int64
		boundVal  int64
		step      int64
		op        goir.Op
		tri       bool
		wantPolls int
	}{
		{"nbody_triangular_5x5", goir.TypeInt64, 0, 5, 1, goir.OpCmpLT, true, 1},
		{"signed_le_50", goir.TypeInt64, 0, 50, 1, goir.OpCmpLE, false, 1},
		{"signed_ne_20", goir.TypeInt64, 0, 20, 2, goir.OpCmpNE, false, 1},
		{"signed_countdown_gt", goir.TypeInt64, 50, 0, -1, goir.OpCmpGT, false, 1},
		{"signed_countdown_ge", goir.TypeInt64, 50, 0, -1, goir.OpCmpGE, false, 1},
		{"signed_countdown_ne", goir.TypeInt64, 20, 0, -2, goir.OpCmpNE, false, 1},
		{"unsigned_lt_50", goir.TypeUint32, 0, 50, 1, goir.OpCmpLT, false, 1},
		{"unsigned_le_50", goir.TypeUint32, 0, 50, 1, goir.OpCmpLE, false, 1},
		{"unsigned_countdown_gt", goir.TypeUint32, 50, 0, -1, goir.OpCmpGT, false, 1},
		{"unsigned_countdown_ge", goir.TypeUint32, 50, 1, -1, goir.OpCmpGE, false, 1},
		{"large_inner_2000_not_elided", goir.TypeInt64, 0, 2000, 1, goir.OpCmpLT, false, 3},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pkg := buildNested(tc.kind, tc.initVal, tc.boundVal, tc.step, tc.op, tc.tri)
			facts := buildActiveLoopPreemptFacts(pkg)
			w := pkg.Derive()
			if err := preempt.Run(w, facts, preempt.Options{}); err != nil {
				t.Fatalf("preempt.Run: %v", err)
			}
			if err := w.Verify(); err != nil {
				t.Fatalf("Verify: %v", err)
			}
			got := countPreemptChecks(w.Func("example.com/nested.Kernel"))
			if got != tc.wantPolls {
				t.Fatalf("got %d polls, want %d:\n%s", got, tc.wantPolls, w.Func("example.com/nested.Kernel"))
			}
		})
	}
}

// TestPreemptIrreducibleCycle verifies that a goto-based irreducible 2-entry
// loop cycle receives a preemption poll and passes full SSA + memCheck Verify.
func TestPreemptIrreducibleCycle(t *testing.T) {
	p := goir.NewPackage("example.com/irred", 8, 8)
	boolT := p.AddBasicType(goir.TypeBool)
	i64T := p.AddBasicType(goir.TypeInt64)
	sig := p.AddFuncType([]goir.TypeID{boolT, i64T}, []goir.TypeID{i64T}, 0, false)

	fb := p.NewFuncBuilder("example.com/irred.Cycle", sig)
	b0 := fb.AddBlock()
	bA := fb.AddBlock()
	bB := fb.AddBlock()
	bExit := fb.AddBlock()

	_ = fb.InitMem()
	sel := fb.Param(0)
	lim := fb.Param(1)
	c0 := fb.AddConstInt(b0, i64T, 0)
	c1 := fb.AddConstInt(b0, i64T, 1)
	fb.SetBlock(b0, goir.If(sel, bA, bB))

	// Irreducible cycle: b0 -> bA, b0 -> bB, bA <-> bB.
	xA := fb.AddPhi(bA, i64T, c0)
	xA1 := fb.Block(bA).AddOp(goir.OpAdd, i64T, ssa.NoValue, 0, 0, 0, xA, c1)
	doneA := fb.Block(bA).AddOp(goir.OpCmpGE, boolT, ssa.NoValue, 0, 0, 0, xA1.ID(), lim)
	fb.SetBlock(bA, goir.If(doneA.ID(), bExit, bB))

	xB := fb.AddPhi(bB, i64T, c0, xA1.ID())
	xB1 := fb.Block(bB).AddOp(goir.OpAdd, i64T, ssa.NoValue, 0, 0, 0, xB, c1)
	doneB := fb.Block(bB).AddOp(goir.OpCmpGE, boolT, ssa.NoValue, 0, 0, 0, xB1.ID(), lim)
	fb.SetBlock(bB, goir.If(doneB.ID(), bExit, bA).WithEdgePhis(1, goir.PhiIncoming{Phi: xA, Value: xB1.ID()}))

	resPhi := fb.AddPhi(bExit, i64T, xA1.ID(), xB1.ID())
	fb.SetBlock(bExit, goir.Ret(resPhi))
	p.AddFunc(fb)
	p.SetSummary(goir.ComputeSummary(p))
	p.Freeze()

	facts := buildActiveLoopPreemptFacts(p)
	w := p.Derive()
	if err := preempt.Run(w, facts, preempt.Options{}); err != nil {
		t.Fatalf("preempt.Run(irred): %v", err)
	}
	if err := w.Verify(); err != nil {
		t.Fatalf("Verify(irred): %v\n%s", err, w.Func("example.com/irred.Cycle"))
	}
	if got := countPreemptChecks(w.Func("example.com/irred.Cycle")); got < 1 {
		t.Fatalf("expected >= 1 OpPreemptCheck on irreducible cycle, got %d", got)
	}
}

// TestPreemptStripMineMemAndSliceLen exercises strip-mining on a loop with an
// in-header loop-invariant OpSliceLen bound, an OpStore memory mutation inside
// the body (requiring inner memory Phi), a non-strip-mined call loop fallback,
// and SpecFacts / DerivedFuncFacts suppression.
func TestPreemptStripMineMemAndSliceLen(t *testing.T) {
	p := goir.NewPackage("example.com/smmem", 8, 8)
	i64T := p.AddBasicType(goir.TypeInt64)
	ptrI64T := p.AddPointerType(i64T)
	sliceI64T := p.AddSliceType(i64T)
	boolT := p.AddBasicType(goir.TypeBool)
	sig := p.AddFuncType([]goir.TypeID{sliceI64T}, []goir.TypeID{i64T}, 0, false)

	// 1. Strip-mined memory-storing slice loop with in-header OpSliceLen bound.
	fb := p.NewFuncBuilder("example.com/smmem.Fill", sig)
	b0 := fb.AddBlock()
	bHdr := fb.AddBlock()
	bBody := fb.AddBlock()
	bExit := fb.AddBlock()

	m0 := fb.InitMem()
	sl := fb.Param(0)
	c0 := fb.AddConstInt(b0, i64T, 0)
	c1 := fb.AddConstInt(b0, i64T, 1)
	fb.SetBlock(b0, goir.Plain(bHdr))

	mPhi := fb.AddPhi(bHdr, p.MemType(), m0)
	iPhi := fb.AddPhi(bHdr, i64T, c0)
	nLen := fb.Block(bHdr).AddOp(goir.OpSliceLen, i64T, ssa.NoValue, 0, 0, 0, sl)
	cond := fb.Block(bHdr).AddOp(goir.OpCmpLT, boolT, ssa.NoValue, 0, 0, 0, iPhi, nLen.ID())
	fb.SetBlock(bHdr, goir.If(cond.ID(), bBody, bExit))

	elemPtr := fb.Block(bBody).AddOp(goir.OpIndexAddr, ptrI64T, ssa.NoValue, 0, 0, 0, sl, iPhi)
	_, mStore := fb.Block(bBody).AddMemOp(goir.OpStore, mPhi, 0, 0, 0, nil, elemPtr.ID(), iPhi)
	iNext := fb.Block(bBody).AddOp(goir.OpAdd, i64T, ssa.NoValue, 0, 0, 0, iPhi, c1)
	fb.SetBlock(bBody, goir.Plain(bHdr,
		goir.PhiIncoming{Phi: mPhi, Value: mStore.ID()},
		goir.PhiIncoming{Phi: iPhi, Value: iNext.ID()},
	))
	fb.SetBlock(bExit, goir.Ret(iPhi))
	p.AddFunc(fb)

	// 2. Loop containing a call: MUST NOT strip-mine, MUST still poll directly.
	calleeSym := p.InternSymbol("example.com/smmem.Helper")
	helperSig := p.AddFuncType(nil, nil, 0, false)
	hfb := p.NewFuncBuilder("example.com/smmem.Helper", helperSig)
	p.AddFunc(hfb)

	cfb := p.NewFuncBuilder("example.com/smmem.CallLoop", sig)
	cb0 := cfb.AddBlock()
	cbHdr := cfb.AddBlock()
	cbBody := cfb.AddBlock()
	cbExit := cfb.AddBlock()
	cm0 := cfb.InitMem()
	csl := cfb.Param(0)
	cc0 := cfb.AddConstInt(cb0, i64T, 0)
	cc1 := cfb.AddConstInt(cb0, i64T, 1)
	cn := cfb.Block(cb0).AddOp(goir.OpSliceLen, i64T, ssa.NoValue, 0, 0, 0, csl)
	cfb.SetBlock(cb0, goir.Plain(cbHdr))

	cmPhi := cfb.AddPhi(cbHdr, p.MemType(), cm0)
	ciPhi := cfb.AddPhi(cbHdr, i64T, cc0)
	ccond := cfb.Block(cbHdr).AddOp(goir.OpCmpLT, boolT, ssa.NoValue, 0, 0, 0, ciPhi, cn.ID())
	cfb.SetBlock(cbHdr, goir.If(ccond.ID(), cbBody, cbExit))

	_, cmCall := cfb.AddCall(cbBody, cmPhi, calleeSym, nil)
	ciNext := cfb.Block(cbBody).AddOp(goir.OpAdd, i64T, ssa.NoValue, 0, 0, 0, ciPhi, cc1)
	cfb.SetBlock(cbBody, goir.Plain(cbHdr,
		goir.PhiIncoming{Phi: cmPhi, Value: cmCall},
		goir.PhiIncoming{Phi: ciPhi, Value: ciNext.ID()},
	))
	cfb.SetBlock(cbExit, goir.Ret(ciPhi))
	p.AddFunc(cfb)

	p.SetSummary(goir.ComputeSummary(p))
	p.Freeze()

	facts := buildActiveLoopPreemptFacts(p)
	w := p.Derive()
	if err := preempt.Run(w, facts, preempt.Options{}); err != nil {
		t.Fatalf("preempt.Run: %v", err)
	}
	if err := w.Verify(); err != nil {
		t.Fatalf("Verify: %v", err)
	}
	fillFn := w.Func("example.com/smmem.Fill")
	if got := countPreemptChecks(fillFn); got != 1 {
		t.Fatalf("Fill: expected 1 OpPreemptCheck, got %d", got)
	}
	if len(fillFn.Loops()) != 2 {
		t.Fatalf("Fill: expected strip-mined 2-level loop nest, got %d loops:\n%s", len(fillFn.Loops()), fillFn)
	}
	callFn := w.Func("example.com/smmem.CallLoop")
	if got := countPreemptChecks(callFn); got != 1 {
		t.Fatalf("CallLoop: expected 1 OpPreemptCheck, got %d", got)
	}
	if len(callFn.Loops()) != 1 {
		t.Fatalf("CallLoop must not be strip-mined (contains call), got %d loops", len(callFn.Loops()))
	}
	// Counted call-bearing loop must receive a strided (iv & 1023 == 0) guard
	// around the atomic rtPreemptFlag load so per-iteration overhead is zero.
	hasMaskAnd := false
	for bi := range callFn.NumBlocks() {
		b := callFn.BlockAt(bi)
		for vi := range b.NumValues() {
			if v := b.Value(vi); v.Op() == goir.OpAnd {
				hasMaskAnd = true
			}
		}
	}
	if !hasMaskAnd {
		t.Fatalf("CallLoop: expected strided OpAnd guard on counted call loop:\n%s", callFn)
	}

	// 3. SpecFacts / DerivedFuncFacts with MaySuspend=false emits non-suspending
	//    FlagNonBlock polls (zero suspending polls while preserving GC STW polls).
	wSpec := p.Derive()
	wSpec.SetDerivedFuncFacts("example.com/smmem.Fill", goir.DerivedFuncFacts{MaySuspend: false})
	specMap := map[string]ipa.FuncFacts{
		"example.com/smmem.CallLoop": ipa.FuncFactsFromDerived(goir.DerivedFuncFacts{MaySuspend: false}),
	}
	if err := preempt.Run(wSpec, facts, preempt.Options{SpecFacts: specMap}); err != nil {
		t.Fatalf("preempt.Run(spec): %v", err)
	}
	if err := wSpec.Verify(); err != nil {
		t.Fatalf("Verify(spec): %v", err)
	}
	if countSuspendingPreemptChecks(wSpec.Func("example.com/smmem.Fill")) != 0 {
		t.Fatal("DerivedFuncFacts(MaySuspend=false) must emit zero suspending polls")
	}
	if countPreemptChecks(wSpec.Func("example.com/smmem.Fill")) != 1 {
		t.Fatal("DerivedFuncFacts(MaySuspend=false) must retain non-suspending STW poll")
	}
	if countSuspendingPreemptChecks(wSpec.Func("example.com/smmem.CallLoop")) != 0 {
		t.Fatal("SpecFacts(MaySuspend=false) must emit zero suspending polls")
	}
	if countPreemptChecks(wSpec.Func("example.com/smmem.CallLoop")) != 1 {
		t.Fatal("SpecFacts(MaySuspend=false) must retain non-suspending STW poll")
	}
}

func TestPreemptTopLevelSmallElisionAndNonSuspendingMode(t *testing.T) {
	p := goir.NewPackage("example.com/modes", 8, 8)
	i64T := p.AddBasicType(goir.TypeInt64)
	u32T := p.AddBasicType(goir.TypeUint32)
	u32PtrT := p.AddPointerType(u32T)
	boolT := p.AddBasicType(goir.TypeBool)

	// 1. Top-level small bounded loop (<= 1024 trips, pure): elided -> 0 polls, MaySuspend=false.
	sig0 := p.AddFuncType(nil, []goir.TypeID{i64T}, 0, false)
	fbSmall := p.NewFuncBuilder("example.com/modes.SmallTop", sig0)
	sb0, sbHdr, sbBody, sbExit := fbSmall.AddBlock(), fbSmall.AddBlock(), fbSmall.AddBlock(), fbSmall.AddBlock()
	_ = fbSmall.InitMem()
	sc0 := fbSmall.AddConstInt(sb0, i64T, 0)
	sc1 := fbSmall.AddConstInt(sb0, i64T, 1)
	sc32 := fbSmall.AddConstInt(sb0, i64T, 32)
	fbSmall.SetBlock(sb0, goir.Plain(sbHdr))
	si := fbSmall.AddPhi(sbHdr, i64T, sc0)
	scond := fbSmall.Block(sbHdr).AddOp(goir.OpCmpLT, boolT, ssa.NoValue, 0, 0, 0, si, sc32)
	fbSmall.SetBlock(sbHdr, goir.If(scond.ID(), sbBody, sbExit))
	siNext := fbSmall.Block(sbBody).AddOp(goir.OpAdd, i64T, ssa.NoValue, 0, 0, 0, si, sc1)
	fbSmall.SetBlock(sbBody, goir.Plain(sbHdr, goir.PhiIncoming{Phi: si, Value: siNext.ID()}))
	fbSmall.SetBlock(sbExit, goir.Ret(si))
	p.AddFunc(fbSmall)

	// 2. Function with local stack alloc + dynamic finite loop: non-suspending FlagNonBlock poll.
	sigN := p.AddFuncType([]goir.TypeID{i64T}, []goir.TypeID{i64T}, 0, false)
	fbAlloc := p.NewFuncBuilder("example.com/modes.AllocLoop", sigN)
	ab0, abHdr, abBody, abExit := fbAlloc.AddBlock(), fbAlloc.AddBlock(), fbAlloc.AddBlock(), fbAlloc.AddBlock()
	am0 := fbAlloc.InitMem()
	an := fbAlloc.Param(0)
	ac0 := fbAlloc.AddConstInt(ab0, i64T, 0)
	ac1 := fbAlloc.AddConstInt(ab0, i64T, 1)
	_, am1 := fbAlloc.Block(ab0).AddMemOp(goir.OpAlloc, am0, 0, 0, i64T, []goir.TypeID{p.AddPointerType(i64T)})
	fbAlloc.SetBlock(ab0, goir.Plain(abHdr))
	_ = am1
	ai := fbAlloc.AddPhi(abHdr, i64T, ac0)
	acond := fbAlloc.Block(abHdr).AddOp(goir.OpCmpLT, boolT, ssa.NoValue, 0, 0, 0, ai, an)
	fbAlloc.SetBlock(abHdr, goir.If(acond.ID(), abBody, abExit))
	aiNext := fbAlloc.Block(abBody).AddOp(goir.OpAdd, i64T, ssa.NoValue, 0, 0, 0, ai, ac1)
	fbAlloc.SetBlock(abBody, goir.Plain(abHdr, goir.PhiIncoming{Phi: ai, Value: aiNext.ID()}))
	fbAlloc.SetBlock(abExit, goir.Ret(ai))
	p.AddFunc(fbAlloc)

	// 3. Spin loop polling a loop-invariant pointer load: MUST remain suspending even with NoEscape ptr param.
	sigSpin := p.AddFuncType([]goir.TypeID{u32PtrT}, []goir.TypeID{i64T}, 0, false)
	fbSpin := p.NewFuncBuilder("example.com/modes.SpinLoad", sigSpin)
	pb0, pbHdr, pbBody, pbExit := fbSpin.AddBlock(), fbSpin.AddBlock(), fbSpin.AddBlock(), fbSpin.AddBlock()
	pm0 := fbSpin.InitMem()
	flagPtr := fbSpin.Param(0)
	pc0 := fbSpin.AddConstInt(pb0, i64T, 0)
	pc1 := fbSpin.AddConstInt(pb0, i64T, 1)
	pzero32 := fbSpin.AddConstInt(pb0, u32T, 0)
	fbSpin.SetBlock(pb0, goir.Plain(pbHdr))
	pmPhi := fbSpin.AddPhi(pbHdr, p.MemType(), pm0)
	pi := fbSpin.AddPhi(pbHdr, i64T, pc0)
	ld, pm1 := fbSpin.Block(pbHdr).AddMemOp(goir.OpLoad, pmPhi, 0, 0, 0, []goir.TypeID{u32T}, flagPtr)
	pcond := fbSpin.Block(pbHdr).AddOp(goir.OpCmpEQ, boolT, ssa.NoValue, 0, 0, 0, ld[0].ID(), pzero32)
	fbSpin.SetBlock(pbHdr, goir.If(pcond.ID(), pbBody, pbExit))
	piNext := fbSpin.Block(pbBody).AddOp(goir.OpAdd, i64T, ssa.NoValue, 0, 0, 0, pi, pc1)
	fbSpin.SetBlock(pbBody, goir.Plain(pbHdr,
		goir.PhiIncoming{Phi: pmPhi, Value: pm1.ID()},
		goir.PhiIncoming{Phi: pi, Value: piNext.ID()},
	))
	fbSpin.SetBlock(pbExit, goir.Ret(pi))
	p.AddFunc(fbSpin)

	p.SetSummary(goir.ComputeSummary(p))
	p.Freeze()

	facts := buildActiveLoopPreemptFacts(p)
	if facts.Func("example.com/modes.SmallTop").MaySuspend() {
		t.Fatal("SmallTop must have MaySuspend == false")
	}
	if facts.Func("example.com/modes.AllocLoop").MaySuspend() {
		t.Fatal("AllocLoop must have MaySuspend == false")
	}
	if !facts.Func("example.com/modes.AllocLoop").MaySafepoint() {
		t.Fatal("AllocLoop must keep MaySafepoint == true")
	}
	if !facts.Func("example.com/modes.SpinLoad").MaySuspend() {
		t.Fatal("SpinLoad polling invariant memory must remain MaySuspend == true")
	}

	w := p.Derive()
	if err := preempt.Run(w, facts, preempt.Options{}); err != nil {
		t.Fatalf("preempt.Run: %v", err)
	}
	if err := w.Verify(); err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if got := countPreemptChecks(w.Func("example.com/modes.SmallTop")); got != 0 {
		t.Fatalf("SmallTop: expected 0 polls (elided), got %d", got)
	}
	if got := countPreemptChecks(w.Func("example.com/modes.AllocLoop")); got != 1 {
		t.Fatalf("AllocLoop: expected 1 non-suspending poll, got %d", got)
	}
	if got := countSuspendingPreemptChecks(w.Func("example.com/modes.AllocLoop")); got != 0 {
		t.Fatalf("AllocLoop: expected 0 suspending polls, got %d", got)
	}
	if got := countSuspendingPreemptChecks(w.Func("example.com/modes.SpinLoad")); got != 1 {
		t.Fatalf("SpinLoad: expected 1 suspending poll, got %d", got)
	}
}
