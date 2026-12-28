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

	// WideMulti: single-body wide frame uses __llgo.coro.ensureFrame instead of N OpCoroAllocFrame.
	wmFn := out.Func("example.com/sbtest.WideMulti")
	wmRes := out.Func("example.com/sbtest.WideMulti$sb$resume")
	if !wmRes.Valid() || !wmRes.IsWrapper() || countCallsTo(wmRes, "example.com/sbtest.WideMulti") != 1 {
		t.Fatalf("WideMulti$sb$resume expected single-body PolicyWrapper trampoline call to WideMulti")
	}
	if got := countCallsTo(wmFn, "__llgo.coro.ensureFrame"); got != 3 {
		t.Fatalf("WideMulti expected 3 __llgo.coro.ensureFrame calls, got %d", got)
	}
	if got := countOp(wmFn, goir.OpCoroAllocFrame); got != 0 {
		t.Fatalf("WideMulti expected 0 inline OpCoroAllocFrame ops, got %d", got)
	}

	// Tiny: stays dual-body ($resume does NOT call Tiny and is NOT PolicyWrapper).
	tinyRes := out.Func("example.com/sbtest.Tiny$resume")
	if !tinyRes.Valid() || tinyRes.IsWrapper() || countCallsTo(tinyRes, "example.com/sbtest.Tiny") != 0 {
		t.Fatalf("Tiny$resume expected dual-body lowering without trampoline call to Tiny")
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
