package coro_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/coro"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func TestSingleBodyLoweringSingleAcyclicAndMultiSite(t *testing.T) {
	pkg := goir.NewPackage("example.com/sbtest", 8, 8)
	i64T := pkg.AddBasicType(goir.TypeInt64)
	sigVoid := pkg.AddFuncType(nil, nil, directive.CallConvGo, false)
	sigOne := pkg.AddFuncType([]goir.TypeID{i64T}, []goir.TypeID{i64T}, directive.CallConvGo, false)

	yieldSym := pkg.AddSymbol("example.com/sbtest.yield")
	pkg.AddFunc(pkg.NewFuncBuilder("example.com/sbtest.yield", sigVoid))

	// 1. Single-site acyclic medium function (>= 32 insts): single-body with
	//    direct OpCoroAllocFrame (no __llgo.coro.ensureFrame) and tiny $resume.
	fb1 := pkg.NewFuncBuilder("example.com/sbtest.SingleAcyclic", sigOne)
	b0 := fb1.NewBlock()
	acc := fb1.Param(0)
	for i := range 36 {
		c := b0.AddConstInt(i64T, int64(i+1))
		acc = b0.AddOp(goir.OpAdd, i64T, ssa.NoValue, 0, 0, 0, acc, c.ID()).ID()
	}
	_, m1 := b0.AddCall(fb1.InitMem(), yieldSym, nil)
	c2 := b0.AddConstInt(i64T, 7)
	acc = b0.AddOp(goir.OpAdd, i64T, ssa.NoValue, 0, 0, 0, acc, c2.ID()).ID()
	_ = m1
	b0.Set(goir.Ret(acc))
	pkg.AddFunc(fb1)

	// 2. Multi-site wide-frame function (> 18 phi words across 3 sites):
	//    single-body using __llgo.coro.ensureFrame helper + shared epilogue.
	wideParams := make([]goir.TypeID, 22)
	for i := range wideParams {
		wideParams[i] = i64T
	}
	sigWide := pkg.AddFuncType(wideParams, []goir.TypeID{i64T}, directive.CallConvGo, false)
	fbW := pkg.NewFuncBuilder("example.com/sbtest.WideMulti", sigWide)
	bw := fbW.NewBlock()
	mW := fbW.InitMem()
	vals := make([]ssa.ValueID, len(wideParams))
	for i := range vals {
		vals[i] = fbW.Param(i)
	}
	for s := range 3 {
		for i := range vals {
			c := bw.AddConstInt(i64T, int64(s*10+i+1))
			vals[i] = bw.AddOp(goir.OpAdd, i64T, ssa.NoValue, 0, 0, 0, vals[i], c.ID()).ID()
		}
		_, mNext := bw.AddCall(mW, yieldSym, nil)
		mW = mNext.ID()
	}
	sum := vals[0]
	for i := 1; i < len(vals); i++ {
		sum = bw.AddOp(goir.OpAdd, i64T, ssa.NoValue, 0, 0, 0, sum, vals[i]).ID()
	}
	bw.Set(goir.Ret(sum))
	pkg.AddFunc(fbW)

	// 3. Tiny function (< 32 insts) stays dual-body (no single-body trampoline).
	fbTiny := pkg.NewFuncBuilder("example.com/sbtest.Tiny", sigOne)
	bt := fbTiny.NewBlock()
	_, _ = bt.AddCall(fbTiny.InitMem(), yieldSym, nil)
	bt.Set(goir.Ret(fbTiny.Param(0)))
	pkg.AddFunc(fbTiny)

	pkg.Freeze()

	facts := makeFacts("example.com/sbtest",
		goir.FuncSummary{Sym: "example.com/sbtest.yield", LocalSuspend: true},
		goir.FuncSummary{Sym: "example.com/sbtest.SingleAcyclic", LocalSuspend: true},
		goir.FuncSummary{Sym: "example.com/sbtest.WideMulti", LocalSuspend: true},
		goir.FuncSummary{Sym: "example.com/sbtest.Tiny", LocalSuspend: true},
	)
	layouts := make(map[string]*coro.FrameLayout)
	out, err := coro.Lower(pkg, facts, coro.Options{Mode: coro.ModeStackless, Layouts: layouts})
	if err != nil {
		t.Fatalf("coro.Lower: %v", err)
	}
	for _, sym := range []string{"example.com/sbtest.SingleAcyclic", "example.com/sbtest.WideMulti", "example.com/sbtest.Tiny"} {
		ro, err := coro.AnalyzeFrame(pkg, pkg.Func(sym), facts, coro.Options{Mode: coro.ModeStackless})
		if err != nil || ro == nil {
			t.Fatalf("AnalyzeFrame(%s): fl=%v err=%v", sym, ro, err)
		}
		lo := layouts[sym]
		if lo == nil || ro.ResumeSym() != lo.ResumeSym() || ro.IsSingleBody() != lo.IsSingleBody() {
			t.Fatalf("AnalyzeFrame(%s) parity mismatch: ro=(%q, sb=%v) lower=(%q, sb=%v)",
				sym, ro.ResumeSym(), ro.IsSingleBody(), lo.ResumeSym(), lo.IsSingleBody())
		}
	}

	// SingleAcyclic: single-body trampoline calling SingleAcyclic, direct OpCoroAllocFrame.
	saFn := out.Func("example.com/sbtest.SingleAcyclic")
	saRes := out.Func("example.com/sbtest.SingleAcyclic$sb$resume")
	if !saRes.Valid() || !saRes.IsWrapper() || countCallsTo(saRes, "example.com/sbtest.SingleAcyclic") != 1 {
		t.Fatalf("SingleAcyclic$sb$resume expected single-body PolicyWrapper trampoline call to SingleAcyclic")
	}
	if countOp(saFn, goir.OpCoroAllocFrame) != 1 || countCallsTo(saFn, "__llgo.coro.ensureFrame") != 0 {
		t.Fatalf("SingleAcyclic expected direct OpCoroAllocFrame=1 and ensureFrame=0, got alloc=%d ensure=%d",
			countOp(saFn, goir.OpCoroAllocFrame), countCallsTo(saFn, "__llgo.coro.ensureFrame"))
	}

	// WideMulti: single-body wide frame uses O(S+V) saveBuf hub with 1 shared __llgo.coro.ensureFrame.
	wmFn := out.Func("example.com/sbtest.WideMulti")
	wmRes := out.Func("example.com/sbtest.WideMulti$sb$resume")
	if !wmRes.Valid() || !wmRes.IsWrapper() || countCallsTo(wmRes, "example.com/sbtest.WideMulti") != 1 {
		t.Fatalf("WideMulti$sb$resume expected single-body PolicyWrapper trampoline call to WideMulti")
	}
	if got := countCallsTo(wmFn, "__llgo.coro.ensureFrame"); got != 1 {
		t.Fatalf("WideMulti expected 1 __llgo.coro.ensureFrame call (O(S+V) shared hub), got %d", got)
	}
	if got := countOp(wmFn, goir.OpCoroAllocFrame); got != 0 {
		t.Fatalf("WideMulti expected 0 inline OpCoroAllocFrame ops, got %d", got)
	}

	// Tiny: stays dual-body ($resume does NOT call Tiny and is NOT PolicyWrapper).
	tinyRes := out.Func("example.com/sbtest.Tiny$resume")
	if !tinyRes.Valid() || tinyRes.IsWrapper() || countCallsTo(tinyRes, "example.com/sbtest.Tiny") != 0 {
		t.Fatalf("Tiny$resume expected dual-body lowering without trampoline call to Tiny")
	}

	// Under OptimizeSize (-Os/-Oz), even tiny acyclic functions route to
	// single-body lowering (no <32-inst dual-body floor).
	layoutsOs := make(map[string]*coro.FrameLayout)
	outOs, err := coro.Lower(pkg, facts, coro.Options{Mode: coro.ModeStackless, OptimizeSize: true, Layouts: layoutsOs})
	if err != nil {
		t.Fatalf("coro.Lower(-Os): %v", err)
	}
	tinyResOs := outOs.Func("example.com/sbtest.Tiny$sb$resume")
	if !tinyResOs.Valid() || !tinyResOs.IsWrapper() || countCallsTo(tinyResOs, "example.com/sbtest.Tiny") != 1 {
		t.Fatalf("Tiny(-Os) expected single-body $sb$resume trampoline calling Tiny")
	}
	if !layoutsOs["example.com/sbtest.Tiny"].IsSingleBody() {
		t.Fatalf("Tiny(-Os) layout expected IsSingleBody() == true")
	}
}

func TestSingleBodyNamedResultDeferRecovery(t *testing.T) {
	pkg := goir.NewPackage("example.com/sbdefer", 8, 8)
	i64T := pkg.AddBasicType(goir.TypeInt64)
	ptrI64T := pkg.AddPointerType(i64T)
	sigVoid := pkg.AddFuncType(nil, nil, directive.CallConvGo, false)
	sigFn := pkg.AddFuncType([]goir.TypeID{i64T}, []goir.TypeID{i64T}, directive.CallConvGo, false)

	yieldSym := pkg.AddSymbol("example.com/sbdefer.yield")
	pkg.AddFunc(pkg.NewFuncBuilder("example.com/sbdefer.yield", sigVoid))

	extDefSym := pkg.AddSymbol("example.com/ext.Cleanup")
	pkg.AddFunc(pkg.NewFuncBuilder("example.com/ext.Cleanup", sigVoid))

	fb := pkg.NewFuncBuilder("example.com/sbdefer.NamedDefer", sigFn)
	b0 := fb.NewBlock()
	resAlloc, m1 := b0.AddMemOp(goir.OpAlloc, fb.InitMem(), 0, 0, i64T, []goir.TypeID{ptrI64T})
	fb.SetResultSlots([]ssa.ValueID{resAlloc[0].ID()})
	_, m2 := b0.AddMemOp(goir.OpDeferPush, m1.ID(), 0, extDefSym, 0, nil)
	acc := fb.Param(0)
	for i := range 52 {
		c := b0.AddConstInt(i64T, int64(i+1))
		acc = b0.AddOp(goir.OpAdd, i64T, ssa.NoValue, 0, 0, 0, acc, c.ID()).ID()
	}
	_, m3 := b0.AddMemOp(goir.OpStore, m2.ID(), 0, 0, 0, nil, resAlloc[0].ID(), acc)
	_, m4 := b0.AddCall(m3.ID(), yieldSym, nil)
	_, m5 := b0.AddMemOp(goir.OpDeferRun, m4.ID(), 0, 0, 0, nil)
	loaded, _ := b0.AddMemOp(goir.OpLoad, m5.ID(), 0, 0, 0, []goir.TypeID{i64T}, resAlloc[0].ID())
	b0.Set(goir.Ret(loaded[0].ID()))
	pkg.AddFunc(fb)
	pkg.Freeze()

	facts := makeFacts("example.com/sbdefer",
		goir.FuncSummary{Sym: "example.com/sbdefer.yield", LocalSuspend: true},
		goir.FuncSummary{Sym: "example.com/sbdefer.NamedDefer", LocalSuspend: true},
	)
	layouts := make(map[string]*coro.FrameLayout)
	out, err := coro.Lower(pkg, facts, coro.Options{Mode: coro.ModeStackless, Layouts: layouts})
	if err != nil {
		t.Fatalf("coro.Lower: %v", err)
	}
	for _, sym := range []string{"example.com/sbdefer.NamedDefer"} {
		ro, err := coro.AnalyzeFrame(pkg, pkg.Func(sym), facts, coro.Options{Mode: coro.ModeStackless})
		if err != nil || ro == nil {
			t.Fatalf("AnalyzeFrame(%s): fl=%v err=%v", sym, ro, err)
		}
		lo := layouts[sym]
		if lo == nil || ro.ResumeSym() != lo.ResumeSym() || ro.IsSingleBody() != lo.IsSingleBody() {
			t.Fatalf("AnalyzeFrame(%s) parity mismatch: ro=(%q, sb=%v) lower=(%q, sb=%v)",
				sym, ro.ResumeSym(), ro.IsSingleBody(), lo.ResumeSym(), lo.IsSingleBody())
		}
	}

	fn := out.Func("example.com/sbdefer.NamedDefer")
	resFn := out.Func("example.com/sbdefer.NamedDefer$sb$resume")
	if !resFn.Valid() || !resFn.IsWrapper() || countCallsTo(resFn, "example.com/sbdefer.NamedDefer") != 1 {
		t.Fatalf("NamedDefer$sb$resume expected single-body PolicyWrapper trampoline call to NamedDefer")
	}
	meta, ok := out.CoroFrameMeta("example.com/sbdefer.NamedDefer")
	if !ok || len(meta.ResultSlotOffsets) != 1 || meta.ResultSlotOffsets[0] < meta.HeaderBytes {
		t.Fatalf("NamedDefer missing valid CoroFrameMeta.ResultSlotOffsets: ok=%v meta=%+v", ok, meta)
	}
	// Verify b0 allocates a pointer cell (**int64) for the named result slot.
	b0Out := fn.BlockAt(0)
	foundCell := false
	for vi := range b0Out.NumValues() {
		v := b0Out.Value(vi)
		if v.Op() == goir.OpAlloc {
			elem := out.Type(v.AuxType())
			if elem.Valid() && elem.Kind() == goir.TypePointer && elem.Elem().Kind() == goir.TypeInt64 {
				foundCell = true
				break
			}
		}
	}
	if !foundCell {
		t.Fatalf("NamedDefer b0 missing OpAlloc(*int64) named-result pointer cell")
	}
	if !strings.Contains(fmt.Sprint(resFn), "NamedDefer$sb$resume") {
		t.Fatalf("NamedDefer$sb$resume missing self resumePC check")
	}
}

func TestSingleBodyAndDualBodyDollarSBCollisionDisambiguation(t *testing.T) {
	for _, fFirst := range []bool{true, false} {
		name := "F_then_F$sb"
		if !fFirst {
			name = "F$sb_then_F"
		}
		t.Run(name, func(t *testing.T) {
			pkg := goir.NewPackage("example.com/col", 8, 8)
			i64T := pkg.AddBasicType(goir.TypeInt64)
			sigVoid := pkg.AddFuncType(nil, nil, directive.CallConvGo, false)
			sigOne := pkg.AddFuncType([]goir.TypeID{i64T}, []goir.TypeID{i64T}, directive.CallConvGo, false)
			yieldSym := pkg.AddSymbol("example.com/col.yield")
			pkg.AddFunc(pkg.NewFuncBuilder("example.com/col.yield", sigVoid))

			addBigF := func() {
				fb := pkg.NewFuncBuilder("example.com/col.F", sigOne)
				b := fb.NewBlock()
				acc := fb.Param(0)
				for i := range 40 {
					c := b.AddConstInt(i64T, int64(i+1))
					acc = b.AddOp(goir.OpAdd, i64T, ssa.NoValue, 0, 0, 0, acc, c.ID()).ID()
				}
				_, _ = b.AddCall(fb.InitMem(), yieldSym, nil)
				b.Set(goir.Ret(acc))
				pkg.AddFunc(fb)
			}
			addTinyFSB := func() {
				fb := pkg.NewFuncBuilder("example.com/col.F$sb", sigOne)
				b := fb.NewBlock()
				_, _ = b.AddCall(fb.InitMem(), yieldSym, nil)
				b.Set(goir.Ret(fb.Param(0)))
				pkg.AddFunc(fb)
			}
			if fFirst {
				addBigF()
				addTinyFSB()
			} else {
				addTinyFSB()
				addBigF()
			}
			pkg.Freeze()

			facts := makeFacts("example.com/col",
				goir.FuncSummary{Sym: "example.com/col.yield", LocalSuspend: true},
				goir.FuncSummary{Sym: "example.com/col.F", LocalSuspend: true},
				goir.FuncSummary{Sym: "example.com/col.F$sb", LocalSuspend: true},
			)
			layouts := make(map[string]*coro.FrameLayout)
			out, err := coro.Lower(pkg, facts, coro.Options{Mode: coro.ModeStackless, Layouts: layouts})
			if err != nil {
				t.Fatalf("coro.Lower collision failed: %v", err)
			}
			loF := layouts["example.com/col.F"]
			loFSB := layouts["example.com/col.F$sb"]
			if loF == nil || loFSB == nil || loF.ResumeSym() == loFSB.ResumeSym() {
				t.Fatalf("expected distinct non-nil resume syms: F=%v F$sb=%v", loF, loFSB)
			}
			if !loF.IsSingleBody() || loFSB.IsSingleBody() {
				t.Fatalf("unexpected single-body flags: F=%v F$sb=%v", loF.IsSingleBody(), loFSB.IsSingleBody())
			}
			mF, okF := out.CoroFrameMetaByResume(loF.ResumeSym())
			mSB, okSB := out.CoroFrameMetaByResume(loFSB.ResumeSym())
			if !okF || mF.OrigSym != "example.com/col.F" || !mF.IsSingleBody {
				t.Fatalf("CoroFrameMetaByResume(%q) = (%+v, %v)", loF.ResumeSym(), mF, okF)
			}
			if !okSB || mSB.OrigSym != "example.com/col.F$sb" || mSB.IsSingleBody {
				t.Fatalf("CoroFrameMetaByResume(%q) = (%+v, %v)", loFSB.ResumeSym(), mSB, okSB)
			}
			for _, sym := range []string{"example.com/col.F", "example.com/col.F$sb"} {
				ro, err := coro.AnalyzeFrame(pkg, pkg.Func(sym), facts, coro.Options{Mode: coro.ModeStackless})
				if err != nil || ro == nil || ro.ResumeSym() != layouts[sym].ResumeSym() || ro.IsSingleBody() != layouts[sym].IsSingleBody() {
					t.Fatalf("AnalyzeFrame(%s) mismatch: ro=%+v lower=%+v err=%v", sym, ro, layouts[sym], err)
				}
			}
		})
	}
}

func TestUnmarkedUserDeferUnwindOmitsDeferUnwindFrameFlag(t *testing.T) {
	pkg := goir.NewPackage("example.com/unwflag", 8, 8)
	i64T := pkg.AddBasicType(goir.TypeInt64)
	sigVoid := pkg.AddFuncType(nil, nil, directive.CallConvGo, false)
	sigOne := pkg.AddFuncType([]goir.TypeID{i64T}, []goir.TypeID{i64T}, directive.CallConvGo, false)
	yieldSym := pkg.AddSymbol("example.com/unwflag.yield")
	pkg.AddFunc(pkg.NewFuncBuilder("example.com/unwflag.yield", sigVoid))

	addSusp := func(sym string, pol goir.FuncPolicy) {
		fb := pkg.NewFuncBuilder(sym, sigOne)
		if pol != 0 {
			fb.SetPolicy(pol)
		}
		b := fb.NewBlock()
		_, _ = b.AddCall(fb.InitMem(), yieldSym, nil)
		c1 := b.AddConstInt(i64T, 1)
		sum := b.AddOp(goir.OpAdd, i64T, ssa.NoValue, 0, 0, 0, fb.Param(0), c1.ID()).ID()
		b.Set(goir.Ret(sum))
		pkg.AddFunc(fb)
	}
	// Unmarked user function linknamed with "$deferUnwind" suffix (no PolicyWrapper).
	addSusp("example.com/unwflag.User$deferUnwind", 0)
	// Genuine compiler-synthesized deferUnwind helper (carries PolicyWrapper).
	addSusp("example.com/unwflag.Real$deferUnwind", goir.PolicyWrapper|goir.PolicyNoInline)
	pkg.Freeze()

	facts := makeFacts("example.com/unwflag",
		goir.FuncSummary{Sym: "example.com/unwflag.yield", LocalSuspend: true},
		goir.FuncSummary{Sym: "example.com/unwflag.User$deferUnwind", LocalSuspend: true},
		goir.FuncSummary{Sym: "example.com/unwflag.Real$deferUnwind", LocalSuspend: true},
	)
	out, err := coro.Lower(pkg, facts, coro.Options{Mode: coro.ModeStackless})
	if err != nil {
		t.Fatalf("coro.Lower: %v", err)
	}
	hasDeferUnwindFlag := func(sym string) bool {
		fn := out.Func(sym)
		for bi := range fn.NumBlocks() {
			b := fn.BlockAt(bi)
			for vi := range b.NumValues() {
				v := b.Value(vi)
				if v.Op() == goir.OpStore && v.NumArgs() >= 2 {
					dst, val := v.Arg(0), v.Arg(1)
					if dst.Op() == goir.OpFieldAddr && dst.AuxInt() == 3 && val.Op() == goir.OpConstInt &&
						(uint32(val.AuxInt())&coro.FrameHeaderFlagDeferUnwind) != 0 {
						return true
					}
				}
			}
		}
		return false
	}
	if hasDeferUnwindFlag("example.com/unwflag.User$deferUnwind") {
		t.Fatal("unmarked user User$deferUnwind must NOT receive FrameHeaderFlagDeferUnwind")
	}
	if !hasDeferUnwindFlag("example.com/unwflag.Real$deferUnwind") {
		t.Fatal("synthesized PolicyWrapper Real$deferUnwind must receive FrameHeaderFlagDeferUnwind")
	}
}

// TestAllocateResumeSymDeterministicIdempotentAndGlobalSafe verifies that
// FrameAnalyzer.Analyze and LowerInto allocate identical, deterministic,
// order-independent resume symbols across:
//  1. repeated Analyze(F) calls (strict idempotence),
//  2. colliding F and F$c1 analyzed in either order,
//  3. a //go:linkname global occupying F$sb$resume in LLVM's shared namespace,
//  4. a colliding F$deferUnwind$resume forcing F$deferUnwind$c1$resume.
func TestAllocateResumeSymDeterministicIdempotentAndGlobalSafe(t *testing.T) {
	pkg := goir.NewPackage("example.com/detres", 8, 8)
	i64T := pkg.AddBasicType(goir.TypeInt64)
	sig := pkg.AddFuncType([]goir.TypeID{i64T}, []goir.TypeID{i64T}, directive.CallConvGo, false)
	suspSig := pkg.AddFuncType(nil, nil, directive.CallConvGo, false)
	suspSym := pkg.AddSymbol("example.com/detres.park")
	pkg.AddFunc(pkg.NewFuncBuilder("example.com/detres.park", suspSig))

	// Global data symbol colliding directly with F's default single-body resume.
	pkg.AddGlobal(goir.Global{Sym: "example.com/detres.F$sb$resume", TypeID: i64T})
	// Colliding user function occupying U$deferUnwind$resume.
	fbColl := pkg.NewFuncBuilder("example.com/detres.U$deferUnwind$resume", suspSig)
	fbColl.NewBlock().Set(goir.Ret())
	pkg.AddFunc(fbColl)

	addSingleBody := func(sym string, pol goir.FuncPolicy) {
		fb := pkg.NewFuncBuilder(sym, sig)
		if pol != 0 {
			fb.SetPolicy(pol)
		}
		b0 := fb.NewBlock()
		acc := fb.Param(0)
		m := fb.InitMem()
		for range 36 {
			c1 := b0.AddConstInt(i64T, 1).ID()
			acc = b0.AddOp(goir.OpAdd, i64T, ssa.NoValue, 0, 0, 0, acc, c1).ID()
		}
		_, mv := b0.AddMemOp(goir.OpCall, m, 0, suspSym, 0, nil)
		_ = mv
		b0.Set(goir.Ret(acc))
		pkg.AddFunc(fb)
	}
	addSingleBody("example.com/detres.F", 0)
	addSingleBody("example.com/detres.F$c1", 0)

	// Synthesized defer-unwind helper colliding with U$deferUnwind$resume
	// (2 suspend calls so it is not elided as tail-passthrough).
	fbUnw := pkg.NewFuncBuilder("example.com/detres.U$deferUnwind", suspSig)
	fbUnw.SetPolicy(goir.PolicyWrapper | goir.PolicyNoInline)
	ub := fbUnw.NewBlock()
	_, mUnw := ub.AddMemOp(goir.OpCall, fbUnw.InitMem(), 0, suspSym, 0, nil)
	_, _ = ub.AddMemOp(goir.OpCall, mUnw.ID(), 0, suspSym, 0, nil)
	ub.Set(goir.Ret())
	pkg.AddFunc(fbUnw)
	pkg.Freeze()

	facts := makeFacts("example.com/detres",
		goir.FuncSummary{Sym: "example.com/detres.park", LocalSuspend: true},
		goir.FuncSummary{Sym: "example.com/detres.F", LocalSuspend: true},
		goir.FuncSummary{Sym: "example.com/detres.F$c1", LocalSuspend: true},
		goir.FuncSummary{Sym: "example.com/detres.U$deferUnwind", LocalSuspend: true},
	)
	opts := coro.Options{Mode: coro.ModeStackless}

	// Order A: F twice, then F$c1, then U$deferUnwind.
	faA := coro.NewFrameAnalyzer(pkg, facts, opts)
	fA1, err := faA.Analyze(pkg.Func("example.com/detres.F"))
	if err != nil {
		t.Fatal(err)
	}
	fA2, err := faA.Analyze(pkg.Func("example.com/detres.F"))
	if err != nil {
		t.Fatal(err)
	}
	if fA1 == nil || fA2 == nil || fA1.ResumeSym() != fA2.ResumeSym() {
		t.Fatalf("Analyze(F) not idempotent: %v vs %v", fA1, fA2)
	}
	if fA1.ResumeSym() != "example.com/detres.F$c2$sb$resume" {
		t.Fatalf("F ResumeSym = %q, want example.com/detres.F$c2$sb$resume (skipping global F$sb$resume and owner F$c1)", fA1.ResumeSym())
	}
	fc1A, err := faA.Analyze(pkg.Func("example.com/detres.F$c1"))
	if err != nil {
		t.Fatal(err)
	}
	if fc1A == nil || fc1A.ResumeSym() != "example.com/detres.F$c1$sb$resume" {
		t.Fatalf("F$c1 ResumeSym = %v, want example.com/detres.F$c1$sb$resume", fc1A)
	}
	unwA, err := faA.Analyze(pkg.Func("example.com/detres.U$deferUnwind"))
	if err != nil {
		t.Fatal(err)
	}
	if unwA == nil || unwA.ResumeSym() != "example.com/detres.U$deferUnwind$c1$resume" {
		t.Fatalf("U$deferUnwind ResumeSym = %v, want example.com/detres.U$deferUnwind$c1$resume", unwA)
	}

	// Order B: reverse order (F$c1 first, then F) must return identical symbols.
	faB := coro.NewFrameAnalyzer(pkg, facts, opts)
	fc1B, err := faB.Analyze(pkg.Func("example.com/detres.F$c1"))
	if err != nil {
		t.Fatal(err)
	}
	fB, err := faB.Analyze(pkg.Func("example.com/detres.F"))
	if err != nil {
		t.Fatal(err)
	}
	if fB.ResumeSym() != fA1.ResumeSym() || fc1B.ResumeSym() != fc1A.ResumeSym() {
		t.Fatalf("order-dependent ResumeSym: orderA=(%q,%q) orderB=(%q,%q)",
			fA1.ResumeSym(), fc1A.ResumeSym(), fB.ResumeSym(), fc1B.ResumeSym())
	}

	// Lower must match FrameAnalyzer byte-for-byte with zero AddFunc collisions.
	out, err := coro.Lower(pkg, facts, opts)
	if err != nil {
		t.Fatalf("coro.Lower: %v", err)
	}
	for _, want := range []struct{ owner, res string }{
		{"example.com/detres.F", fA1.ResumeSym()},
		{"example.com/detres.F$c1", fc1A.ResumeSym()},
		{"example.com/detres.U$deferUnwind", unwA.ResumeSym()},
	} {
		meta, ok := out.CoroFrameMeta(want.owner)
		if !ok || meta.ResumeSym != want.res || !out.Func(want.res).Valid() {
			t.Fatalf("Lower mismatch for %s: meta=(%+v, ok=%v), want ResumeSym=%q", want.owner, meta, ok, want.res)
		}
	}

	// Verify colliding user function occupying F$deferUnwind$resumeUnwind is
	// preserved untouched and coro.Lower allocates F$deferUnwind$c1$resumeUnwind.
	pkgRU := goir.NewPackage("example.com/rucoll", 8, 8)
	ruVoidSig := pkgRU.AddFuncType(nil, nil, directive.CallConvGo, false)
	ruI64T := pkgRU.AddBasicType(goir.TypeInt64)
	ruSentinelSig := pkgRU.AddFuncType(nil, []goir.TypeID{ruI64T}, directive.CallConvGo, false)
	ruParkSym := pkgRU.AddSymbol("example.com/rucoll.park")
	pkgRU.AddFunc(pkgRU.NewFuncBuilder("example.com/rucoll.park", ruVoidSig))
	ruCleanSym := pkgRU.AddSymbol("example.com/rucoll.clean")
	fbClean := pkgRU.NewFuncBuilder("example.com/rucoll.clean", ruVoidSig)
	cb := fbClean.NewBlock()
	_, _ = cb.AddMemOp(goir.OpCall, fbClean.InitMem(), 0, ruParkSym, 0, nil)
	cb.Set(goir.Ret())
	pkgRU.AddFunc(fbClean)

	// User-defined function with colliding name "example.com/rucoll.F$deferUnwind$resumeUnwind".
	fbUserRU := pkgRU.NewFuncBuilder("example.com/rucoll.F$deferUnwind$resumeUnwind", ruSentinelSig)
	ubUser := fbUserRU.NewBlock()
	ubUser.Set(goir.Ret(ubUser.AddConstInt(ruI64T, 0x55aa).ID()))
	pkgRU.AddFunc(fbUserRU)

	fbF := pkgRU.NewFuncBuilder("example.com/rucoll.F", ruVoidSig)
	bf := fbF.NewBlock()
	_, mf1 := bf.AddMemOp(goir.OpDeferPush, fbF.InitMem(), 0, ruCleanSym, 0, nil)
	_, mf2 := bf.AddMemOp(goir.OpDeferPush, mf1.ID(), 0, ruCleanSym, 0, nil)
	_, mf3 := bf.AddMemOp(goir.OpCall, mf2.ID(), 0, ruParkSym, 0, nil)
	_, _ = bf.AddMemOp(goir.OpDeferRun, mf3.ID(), 0, 0, 0, nil)
	bf.Set(goir.Ret())
	pkgRU.AddFunc(fbF)
	pkgRU.Freeze()

	ruFacts := makeFacts("example.com/rucoll",
		goir.FuncSummary{Sym: "example.com/rucoll.park", LocalSuspend: true},
		goir.FuncSummary{Sym: "example.com/rucoll.clean", LocalSuspend: true},
		goir.FuncSummary{Sym: "example.com/rucoll.F", LocalSuspend: true},
	)
	outRU, err := coro.Lower(pkgRU, ruFacts, opts)
	if err != nil {
		t.Fatalf("coro.Lower(rucoll): %v", err)
	}
	keptUser := outRU.Func("example.com/rucoll.F$deferUnwind$resumeUnwind")
	if !keptUser.Valid() || keptUser.IsCoroResumeUnwind() || keptUser.Sig().NumResults() != 1 {
		t.Fatalf("user F$deferUnwind$resumeUnwind was clobbered: valid=%v isCoroRU=%v numRes=%d",
			keptUser.Valid(), keptUser.IsCoroResumeUnwind(), keptUser.Sig().NumResults())
	}
	renRU := outRU.Func("example.com/rucoll.F$deferUnwind$c1$resumeUnwind")
	if !renRU.Valid() || !renRU.IsCoroResumeUnwind() {
		t.Fatalf("expected renamed example.com/rucoll.F$deferUnwind$c1$resumeUnwind with PolicyCoroResumeUnwind, got valid=%v", renRU.Valid())
	}
}

func TestO2SuspendFreeFastPathAndLargeLoopResumePolicy(t *testing.T) {
	pkg := goir.NewPackage("example.com/o2coro", 8, 8)
	i64T := pkg.AddBasicType(goir.TypeInt64)
	boolT := pkg.AddBasicType(goir.TypeBool)
	sigVoid := pkg.AddFuncType(nil, nil, directive.CallConvGo, false)
	sigFast := pkg.AddFuncType([]goir.TypeID{i64T, boolT}, []goir.TypeID{i64T}, directive.CallConvGo, false)
	yieldSym := pkg.AddSymbol("example.com/o2coro.yield")
	pkg.AddFunc(pkg.NewFuncBuilder("example.com/o2coro.yield", sigVoid))

	// 1. Compact fast-path function (<= 64 insts, <= 3 sites):
	//    dual-body under -O2, single-body under -Os/-Oz.
	fbFast := pkg.NewFuncBuilder("example.com/o2coro.CompactFastOrSuspend", sigFast)
	bf0 := fbFast.NewBlock()
	bfFast := fbFast.NewBlock()
	bfSlow := fbFast.NewBlock()
	bf0.Set(goir.If(fbFast.Param(1), bfFast.BlockID(), bfSlow.BlockID()))
	bfFast.Set(goir.Ret(fbFast.Param(0)))
	acc := fbFast.Param(0)
	for i := range 20 {
		c := bfSlow.AddConstInt(i64T, int64(i+1))
		acc = bfSlow.AddOp(goir.OpAdd, i64T, ssa.NoValue, 0, 0, 0, acc, c.ID()).ID()
	}
	_, _ = bfSlow.AddCall(fbFast.InitMem(), yieldSym, nil)
	bfSlow.Set(goir.Ret(acc))
	pkg.AddFunc(fbFast)

	// 2. Large fast-path function (> 72 post-suspend insts): single-body under both -O2 and -Os.
	fbLargeFast := pkg.NewFuncBuilder("example.com/o2coro.LargeFastOrSuspend", sigFast)
	blf0 := fbLargeFast.NewBlock()
	blfFast := fbLargeFast.NewBlock()
	blfSlow := fbLargeFast.NewBlock()
	blf0.Set(goir.If(fbLargeFast.Param(1), blfFast.BlockID(), blfSlow.BlockID()))
	blfFast.Set(goir.Ret(fbLargeFast.Param(0)))
	_, _ = blfSlow.AddCall(fbLargeFast.InitMem(), yieldSym, nil)
	lacc := fbLargeFast.Param(0)
	for i := range 40 {
		c := blfSlow.AddConstInt(i64T, int64(i+1))
		lacc = blfSlow.AddOp(goir.OpAdd, i64T, ssa.NoValue, 0, 0, 0, lacc, c.ID()).ID()
	}
	blfSlow.Set(goir.Ret(lacc))
	pkg.AddFunc(fbLargeFast)

	// 3. Compact hot loop-suspending function (<= 48 insts, <= 3 sites):
	//    dual-body + ResumeOptHot under -O2, single-body under -Os/-Oz.
	fbSmallLoop := pkg.NewFuncBuilder("example.com/o2coro.CompactHotLoop", sigFast)
	bs0 := fbSmallLoop.NewBlock()
	bsHdr := fbSmallLoop.NewBlock()
	bsBody := fbSmallLoop.NewBlock()
	bsExit := fbSmallLoop.NewBlock()
	sc0 := bs0.AddConstInt(i64T, 0)
	sc1 := bs0.AddConstInt(i64T, 1)
	bs0.Set(goir.Plain(bsHdr.BlockID()))
	smPhi := bsHdr.AddPhi(pkg.MemType(), fbSmallLoop.InitMem())
	siPhi := bsHdr.AddPhi(i64T, sc0.ID())
	saPhi := bsHdr.AddPhi(i64T, sc0.ID())
	sCond := bsHdr.AddOp(goir.OpCmpLT, boolT, ssa.NoValue, 0, 0, 0, siPhi.ID(), fbSmallLoop.Param(0))
	bsHdr.Set(goir.If(sCond.ID(), bsBody.BlockID(), bsExit.BlockID()))
	smCur := smPhi.ID()
	sCur := saPhi.ID()
	for j := range 12 {
		c := bsBody.AddConstInt(i64T, int64(j+1))
		sCur = bsBody.AddOp(goir.OpAdd, i64T, ssa.NoValue, 0, 0, 0, sCur, c.ID()).ID()
	}
	_, smNext := bsBody.AddCall(smCur, yieldSym, nil)
	siNext := bsBody.AddOp(goir.OpAdd, i64T, ssa.NoValue, 0, 0, 0, siPhi.ID(), sc1.ID())
	bsBody.Set(goir.Plain(bsHdr.BlockID(),
		goir.PhiIncoming{Phi: smPhi.ID(), Value: smNext.ID()},
		goir.PhiIncoming{Phi: siPhi.ID(), Value: siNext.ID()},
		goir.PhiIncoming{Phi: saPhi.ID(), Value: sCur},
	))
	bsExit.Set(goir.Ret(saPhi.ID()))
	pkg.AddFunc(fbSmallLoop)

	// 4. Large loop-suspending function (> 48 insts and > 3 sites):
	//    single-body under both -O2 and -Os (no full-body $resume duplication).
	fbLoop := pkg.NewFuncBuilder("example.com/o2coro.LargeLoop", sigFast)
	bl0 := fbLoop.NewBlock()
	blHdr := fbLoop.NewBlock()
	blBody := fbLoop.NewBlock()
	blExit := fbLoop.NewBlock()
	c0 := bl0.AddConstInt(i64T, 0)
	c1 := bl0.AddConstInt(i64T, 1)
	bl0.Set(goir.Plain(blHdr.BlockID()))
	mPhi := blHdr.AddPhi(pkg.MemType(), fbLoop.InitMem())
	iPhi := blHdr.AddPhi(i64T, c0.ID())
	aPhi := blHdr.AddPhi(i64T, c0.ID())
	cond := blHdr.AddOp(goir.OpCmpLT, boolT, ssa.NoValue, 0, 0, 0, iPhi.ID(), fbLoop.Param(0))
	blHdr.Set(goir.If(cond.ID(), blBody.BlockID(), blExit.BlockID()))
	mCur := mPhi.ID()
	cur := aPhi.ID()
	for s := range 4 {
		for j := range 20 {
			c := blBody.AddConstInt(i64T, int64(s*20+j+1))
			cur = blBody.AddOp(goir.OpAdd, i64T, ssa.NoValue, 0, 0, 0, cur, c.ID()).ID()
		}
		_, mNext := blBody.AddCall(mCur, yieldSym, nil)
		mCur = mNext.ID()
	}
	iNext := blBody.AddOp(goir.OpAdd, i64T, ssa.NoValue, 0, 0, 0, iPhi.ID(), c1.ID())
	blBody.Set(goir.Plain(blHdr.BlockID(),
		goir.PhiIncoming{Phi: mPhi.ID(), Value: mCur},
		goir.PhiIncoming{Phi: iPhi.ID(), Value: iNext.ID()},
		goir.PhiIncoming{Phi: aPhi.ID(), Value: cur},
	))
	blExit.Set(goir.Ret(aPhi.ID()))
	pkg.AddFunc(fbLoop)
	pkg.Freeze()

	facts := makeFacts("example.com/o2coro",
		goir.FuncSummary{Sym: "example.com/o2coro.yield", LocalSuspend: true},
		goir.FuncSummary{Sym: "example.com/o2coro.CompactFastOrSuspend", LocalSuspend: true},
		goir.FuncSummary{Sym: "example.com/o2coro.LargeFastOrSuspend", LocalSuspend: true},
		goir.FuncSummary{Sym: "example.com/o2coro.CompactHotLoop", LocalSuspend: true},
		goir.FuncSummary{Sym: "example.com/o2coro.LargeLoop", LocalSuspend: true},
	)

	layoutsO2 := make(map[string]*coro.FrameLayout)
	if _, err := coro.Lower(pkg, facts, coro.Options{Mode: coro.ModeStackless, OptimizeSize: false, Layouts: layoutsO2}); err != nil {
		t.Fatalf("coro.Lower(-O2): %v", err)
	}
	if layoutsO2["example.com/o2coro.CompactFastOrSuspend"].IsSingleBody() {
		t.Fatal("-O2 compact suspend-free fast-path function must stay dual-body")
	}
	if !layoutsO2["example.com/o2coro.LargeFastOrSuspend"].IsSingleBody() {
		t.Fatal("-O2 large fast-path function must use single-body")
	}
	slO2 := layoutsO2["example.com/o2coro.CompactHotLoop"]
	if slO2.IsSingleBody() {
		t.Fatal("-O2 compact hot loop-suspending function must stay dual-body")
	}
	if slO2.ResumeOpt() != coro.ResumeOptHot {
		t.Fatalf("-O2 compact hot loop-suspending $resume must be ResumeOptHot, got %s", slO2.ResumeOpt())
	}
	if !layoutsO2["example.com/o2coro.LargeLoop"].IsSingleBody() {
		t.Fatal("-O2 large loop-suspending function must use single-body")
	}

	layoutsOs := make(map[string]*coro.FrameLayout)
	if _, err := coro.Lower(pkg, facts, coro.Options{Mode: coro.ModeStackless, OptimizeSize: true, Layouts: layoutsOs}); err != nil {
		t.Fatalf("coro.Lower(-Os): %v", err)
	}
	if !layoutsOs["example.com/o2coro.CompactFastOrSuspend"].IsSingleBody() {
		t.Fatal("-Os suspend-free fast-path function must use single-body")
	}
	if !layoutsOs["example.com/o2coro.CompactHotLoop"].IsSingleBody() {
		t.Fatal("-Os compact loop-suspending function (>20 insts) must use single-body")
	}
	if !layoutsOs["example.com/o2coro.LargeLoop"].IsSingleBody() {
		t.Fatal("-Os large loop-suspending function must use single-body")
	}

	layoutsO0 := make(map[string]*coro.FrameLayout)
	if _, err := coro.Lower(pkg, facts, coro.Options{Mode: coro.ModeStackless, DisableOpt: true, Layouts: layoutsO0}); err != nil {
		t.Fatalf("coro.Lower(-O0): %v", err)
	}
	for _, sym := range []string{
		"example.com/o2coro.CompactFastOrSuspend",
		"example.com/o2coro.LargeFastOrSuspend",
		"example.com/o2coro.CompactHotLoop",
		"example.com/o2coro.LargeLoop",
	} {
		if layoutsO0[sym].IsSingleBody() {
			t.Fatalf("-O0 (%s) must stay dual-body to avoid FastISel stack-frame bloat", sym)
		}
	}
}
