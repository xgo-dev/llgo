package ehlocal_test

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/coro"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/opt"
	"github.com/xgo-dev/llgo/internal/opt/ehlocal"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

type testTypes struct {
	i64     goir.TypeID
	i64Ptr  goir.TypeID
	boolT   goir.TypeID
	anyT    goir.TypeID
	anyPtr  goir.TypeID
	fnVoid  goir.TypeID
	voidSig goir.TypeID
}

func makeTestTypes(p *goir.Package) testTypes {
	i64 := p.AddBasicType(goir.TypeInt64)
	boolT := p.AddBasicType(goir.TypeBool)
	anyT := p.AddInterfaceType("", nil)
	fnVoid := p.AddFuncType(nil, nil, directive.CallConvGo, false)
	return testTypes{
		i64:     i64,
		i64Ptr:  p.AddPointerType(i64),
		boolT:   boolT,
		anyT:    anyT,
		anyPtr:  p.AddPointerType(anyT),
		fnVoid:  fnVoid,
		voidSig: fnVoid,
	}
}

func countOp(fn goir.Func, op goir.Op) int {
	n := 0
	for bi := range fn.NumBlocks() {
		b := fn.BlockAt(bi)
		for vi := range b.NumValues() {
			if b.Value(vi).Op() == op {
				n++
			}
		}
	}
	return n
}

func hasCallSym(fn goir.Func, sym string) bool {
	for bi := range fn.NumBlocks() {
		b := fn.BlockAt(bi)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if (v.Op() == goir.OpCall || v.Op() == goir.OpIntrinsic) && v.SymName() == sym {
				return true
			}
		}
	}
	return false
}

// buildSimpleRecoverDefer adds `func D(out *int64)` that calls recover(), and
// when r != nil stores 99 into *out (or optionally repanics on flag).
func buildSimpleRecoverDefer(p *goir.Package, tt testTypes, sym string, repanicOnCond bool) goir.SymID {
	sig := p.AddFuncType([]goir.TypeID{tt.i64Ptr}, nil, directive.CallConvGo, false)
	fb := p.NewFuncBuilder(sym, sig)
	b0 := fb.AddBlock()
	bRec := fb.AddBlock()
	bRet := fb.AddBlock()
	m0 := fb.InitMem()
	outP := fb.Param(0)

	recRes, m1 := fb.Block(b0).AddMemOp(goir.OpRecover, m0, 0, 0, 0, []goir.TypeID{tt.anyT})
	nilAny := fb.AddConstNil(b0, tt.anyT)
	isNonNil := fb.Block(b0).AddOp(goir.OpCmpNE, tt.boolT, ssa.NoValue, 0, 0, 0, recRes[0].ID(), nilAny)
	fb.SetBlock(b0, goir.If(isNonNil.ID(), bRec, bRet))

	if repanicOnCond {
		bStore := fb.AddBlock()
		bRepanic := fb.AddBlock()
		taRes, mTa := fb.Block(bRec).AddMemOp(goir.OpTypeAssert, m1.ID(), 0, 0, tt.i64, []goir.TypeID{tt.i64, tt.boolT}, recRes[0].ID())
		fb.SetBlock(bRec, goir.If(taRes[1].ID(), bStore, bRepanic))

		_, mSt := fb.Block(bStore).AddMemOp(goir.OpStore, mTa.ID(), 0, 0, 0, nil, outP, taRes[0].ID())
		_ = mSt
		fb.SetBlock(bStore, goir.Plain(bRet))

		_, _ = fb.Block(bRepanic).AddMemOp(goir.OpPanic, mTa.ID(), 0, 0, 0, nil, recRes[0].ID())
		fb.SetBlock(bRepanic, goir.Exit(recRes[0].ID()))
	} else {
		c99 := fb.AddConstInt(bRec, tt.i64, 99)
		_, _ = fb.Block(bRec).AddMemOp(goir.OpStore, m1.ID(), 0, 0, 0, nil, outP, c99)
		fb.SetBlock(bRec, goir.Plain(bRet))
	}

	fb.SetBlock(bRet, goir.Ret())
	_ = p.AddFunc(fb)
	return p.InternSymbol(sym)
}

func runEhLocalAndLower(t *testing.T, p *goir.Package, facts *ipa.ProgramFacts, stats *ehlocal.Stats) (*goir.Package, *lir.CGU) {
	t.Helper()
	p.Freeze()
	work := p.Derive()
	if err := ehlocal.Run(work, facts, ehlocal.Options{Stats: stats}); err != nil {
		t.Fatalf("ehlocal.Run: %v", err)
	}
	if err := work.VerifyAndFreeze(); err != nil {
		t.Fatalf("work.VerifyAndFreeze: %v", err)
	}
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}
	cgu, err := lower.Run(work, facts, lower.Options{Target: spec})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	return work, cgu
}

func TestLocalPanicDevirtAndDeferElision(t *testing.T) {
	p := goir.NewPackage("example.com/eh1", 8, 8)
	tt := makeTestTypes(p)
	symD := buildSimpleRecoverDefer(p, tt, "example.com/eh1.recD", false)

	sig := p.AddFuncType([]goir.TypeID{tt.i64}, []goir.TypeID{tt.i64}, directive.CallConvGo, false)
	fb := p.NewFuncBuilder("example.com/eh1.Local", sig)
	b0 := fb.AddBlock()
	bPanic := fb.AddBlock()
	bNorm := fb.AddBlock()

	m0 := fb.InitMem()
	x := fb.Param(0)
	slotRes, m1 := fb.Block(b0).AddMemOp(goir.OpAlloc, m0, 0, 0, tt.i64, []goir.TypeID{tt.i64Ptr})
	fb.SetResultSlots([]ssa.ValueID{slotRes[0].ID()})
	_, m2 := fb.Block(b0).AddMemOp(goir.OpDeferPush, m1.ID(), 0, symD, 0, nil, slotRes[0].ID())
	c0 := fb.AddConstInt(b0, tt.i64, 0)
	lt := fb.Block(b0).AddOp(goir.OpCmpLT, tt.boolT, ssa.NoValue, 0, 0, 0, x, c0)
	fb.SetBlock(b0, goir.If(lt.ID(), bPanic, bNorm))

	// bPanic: panic(int64(7)) (statically non-nil concrete OpMakeIface)
	c7 := fb.AddConstInt(bPanic, tt.i64, 7)
	boxRes, mBox := fb.Block(bPanic).AddMemOp(goir.OpMakeIface, m2.ID(), 0, 0, tt.i64, []goir.TypeID{tt.anyT}, c7)
	_, _ = fb.Block(bPanic).AddMemOp(goir.OpPanic, mBox.ID(), 0, 0, 0, nil, boxRes[0].ID())
	fb.SetBlock(bPanic, goir.Exit(boxRes[0].ID()))

	// bNorm: *slot = x; DeferRun; return *slot
	_, mSt := fb.Block(bNorm).AddMemOp(goir.OpStore, m2.ID(), 0, 0, 0, nil, slotRes[0].ID(), x)
	_, mDr := fb.Block(bNorm).AddMemOp(goir.OpDeferRun, mSt.ID(), 0, 0, 0, nil)
	ldRes, _ := fb.Block(bNorm).AddMemOp(goir.OpLoad, mDr.ID(), 0, 0, 0, []goir.TypeID{tt.i64}, slotRes[0].ID())
	fb.SetBlock(bNorm, goir.Ret(ldRes[0].ID()))
	_ = p.AddFunc(fb)

	var st ehlocal.Stats
	out, cgu := runEhLocalAndLower(t, p, nil, &st)
	if st.FuncsRewritten != 1 || st.PanicSitesDevirt != 1 || st.DefersElided != 1 || st.DeferRunsElided != 1 {
		t.Fatalf("unexpected stats: %+v", st)
	}
	fn := out.Func("example.com/eh1.Local")
	if countOp(fn, goir.OpPanic) != 0 || countOp(fn, goir.OpDeferPush) != 0 || countOp(fn, goir.OpDeferRun) != 0 || countOp(fn, goir.OpRecover) != 0 {
		t.Fatalf("expected all panic/defer/recover ops elided:\n%s", fn)
	}
	if hasCallSym(fn, ehlocal.SymPanicNilError) {
		t.Fatalf("concrete non-nil OpMakeIface should not call ehPanicNilError:\n%s", fn)
	}
	// Verify LIR has zero gopanic calls and zero landingpads.
	for _, lf := range cgu.Funcs {
		if lf.Spec.Sym != "example.com/eh1.Local" {
			continue
		}
		for bi := range lf.NumBlocks() {
			b := lf.Block(ssa.BlockID(bi))
			for vi := range b.NumValues() {
				v := lf.Value(b.ValueID(vi))
				if v.Op == lir.OpLandingPad || (v.Op == lir.OpCall && v.AuxSym == "runtime.gopanic") {
					t.Fatalf("unexpected EH op in lowered Local: %v", v.Op)
				}
			}
		}
	}
}

func TestPanicNilAndDynamicAnyNormalization(t *testing.T) {
	p := goir.NewPackage("example.com/ehnil", 8, 8)
	tt := makeTestTypes(p)
	symD := buildSimpleRecoverDefer(p, tt, "example.com/ehnil.recD", false)

	// 1. Static panic(nil) -> direct runtime.ehPanicNilError call.
	sigNil := p.AddFuncType(nil, []goir.TypeID{tt.i64}, directive.CallConvGo, false)
	fb1 := p.NewFuncBuilder("example.com/ehnil.StaticNil", sigNil)
	b0 := fb1.AddBlock()
	slot1, m1 := fb1.Block(b0).AddMemOp(goir.OpAlloc, fb1.InitMem(), 0, 0, tt.i64, []goir.TypeID{tt.i64Ptr})
	fb1.SetResultSlots([]ssa.ValueID{slot1[0].ID()})
	_, m2 := fb1.Block(b0).AddMemOp(goir.OpDeferPush, m1.ID(), 0, symD, 0, nil, slot1[0].ID())
	nilAny := fb1.AddConstNil(b0, tt.anyT)
	_, _ = fb1.Block(b0).AddMemOp(goir.OpPanic, m2.ID(), 0, 0, 0, nil, nilAny)
	fb1.SetBlock(b0, goir.Exit(nilAny))
	_ = p.AddFunc(fb1)

	// 2. Dynamic panic(v any) -> runtime nil check branching to runtime.ehPanicNilError.
	sigDyn := p.AddFuncType([]goir.TypeID{tt.anyT}, []goir.TypeID{tt.i64}, directive.CallConvGo, false)
	fb2 := p.NewFuncBuilder("example.com/ehnil.DynAny", sigDyn)
	db0 := fb2.AddBlock()
	slot2, dm1 := fb2.Block(db0).AddMemOp(goir.OpAlloc, fb2.InitMem(), 0, 0, tt.i64, []goir.TypeID{tt.i64Ptr})
	fb2.SetResultSlots([]ssa.ValueID{slot2[0].ID()})
	_, dm2 := fb2.Block(db0).AddMemOp(goir.OpDeferPush, dm1.ID(), 0, symD, 0, nil, slot2[0].ID())
	argAny := fb2.Param(0)
	_, _ = fb2.Block(db0).AddMemOp(goir.OpPanic, dm2.ID(), 0, 0, 0, nil, argAny)
	fb2.SetBlock(db0, goir.Exit(argAny))
	_ = p.AddFunc(fb2)

	var st ehlocal.Stats
	out, _ := runEhLocalAndLower(t, p, nil, &st)
	if st.FuncsRewritten != 2 || st.PanicSitesDevirt != 2 {
		t.Fatalf("unexpected stats: %+v", st)
	}
	if !hasCallSym(out.Func("example.com/ehnil.StaticNil"), ehlocal.SymPanicNilError) {
		t.Fatalf("StaticNil missing ehPanicNilError:\n%s", out.Func("example.com/ehnil.StaticNil"))
	}
	if !hasCallSym(out.Func("example.com/ehnil.DynAny"), ehlocal.SymPanicNilError) {
		t.Fatalf("DynAny missing ehPanicNilError:\n%s", out.Func("example.com/ehnil.DynAny"))
	}
}

func TestPanicHelperSplicingAndExternalDeferDisarm(t *testing.T) {
	p := goir.NewPackage("example.com/ehhelp", 8, 8)
	tt := makeTestTypes(p)
	symD := buildSimpleRecoverDefer(p, tt, "example.com/ehhelp.recRepanic", true)

	// External potentially-panicking decl.
	extSig := p.AddFuncType(nil, nil, directive.CallConvGo, false)
	extFB := p.NewFuncBuilder("example.com/ext.MayPanic", extSig)
	_ = p.AddFunc(extFB)
	symExt := p.InternSymbol("example.com/ext.MayPanic")

	// Small always-panicking helper: func fail(x int64) { panic(x) }
	helpSig := p.AddFuncType([]goir.TypeID{tt.i64}, nil, directive.CallConvGo, false)
	hfb := p.NewFuncBuilder("example.com/ehhelp.fail", helpSig)
	hb0 := hfb.AddBlock()
	hm0 := hfb.InitMem()
	hx := hfb.Param(0)
	hbox, hm1 := hfb.Block(hb0).AddMemOp(goir.OpMakeIface, hm0, 0, 0, tt.i64, []goir.TypeID{tt.anyT}, hx)
	_, _ = hfb.Block(hb0).AddMemOp(goir.OpPanic, hm1.ID(), 0, 0, 0, nil, hbox[0].ID())
	hfb.SetBlock(hb0, goir.Exit(hbox[0].ID()))
	_ = p.AddFunc(hfb)
	symFail := p.InternSymbol("example.com/ehhelp.fail")

	// Caller with BOTH external call and local helper panic.
	sig := p.AddFuncType([]goir.TypeID{tt.i64}, []goir.TypeID{tt.i64}, directive.CallConvGo, false)
	fb := p.NewFuncBuilder("example.com/ehhelp.Parse", sig)
	b0 := fb.AddBlock()
	bFail := fb.AddBlock()
	bExt := fb.AddBlock()

	m0 := fb.InitMem()
	x := fb.Param(0)
	slot, m1 := fb.Block(b0).AddMemOp(goir.OpAlloc, m0, 0, 0, tt.i64, []goir.TypeID{tt.i64Ptr})
	fb.SetResultSlots([]ssa.ValueID{slot[0].ID()})
	_, m2 := fb.Block(b0).AddMemOp(goir.OpDeferPush, m1.ID(), 0, symD, 0, nil, slot[0].ID())
	c0 := fb.AddConstInt(b0, tt.i64, 0)
	lt := fb.Block(b0).AddOp(goir.OpCmpLT, tt.boolT, ssa.NoValue, 0, 0, 0, x, c0)
	fb.SetBlock(b0, goir.If(lt.ID(), bFail, bExt))

	_, mF := fb.AddCall(bFail, m2.ID(), symFail, nil, x)
	fb.SetBlock(bFail, goir.Plain(bExt))

	mPhi := fb.AddPhi(bExt, p.MemType(), m2.ID(), mF)
	_, mE := fb.AddCall(bExt, mPhi, symExt, nil)
	_, mDr := fb.Block(bExt).AddMemOp(goir.OpDeferRun, mE, 0, 0, 0, nil)
	ld, _ := fb.Block(bExt).AddMemOp(goir.OpLoad, mDr.ID(), 0, 0, 0, []goir.TypeID{tt.i64}, slot[0].ID())
	fb.SetBlock(bExt, goir.Ret(ld[0].ID()))
	_ = p.AddFunc(fb)

	var st ehlocal.Stats
	out, _ := runEhLocalAndLower(t, p, nil, &st)
	if st.FuncsRewritten != 1 || st.HelperSitesDevirt != 1 || st.DefersElided != 0 || st.DeferRunsElided != 1 {
		t.Fatalf("unexpected stats: %+v", st)
	}
	fn := out.Func("example.com/ehhelp.Parse")
	if countOp(fn, goir.OpDeferPush) != 1 {
		t.Fatalf("OpDeferPush must be kept for external call:\n%s", fn)
	}
	if countOp(fn, goir.OpDeferRun) != 0 {
		t.Fatalf("no-op OpDeferRun should be elided:\n%s", fn)
	}
	if !hasCallSym(fn, ehlocal.SymDisarmDefer) {
		t.Fatalf("expected disarmDefer before local handler:\n%s", fn)
	}
	// Repanic branch inside D must remain a real OpPanic.
	if countOp(fn, goir.OpPanic) != 1 {
		t.Fatalf("expected 1 preserved repanic OpPanic in handler, got %d:\n%s", countOp(fn, goir.OpPanic), fn)
	}
}

func TestMultiDeferOuterAndInnerLIFO(t *testing.T) {
	p := goir.NewPackage("example.com/ehlifo", 8, 8)
	tt := makeTestTypes(p)
	symD := buildSimpleRecoverDefer(p, tt, "example.com/ehlifo.recD", false)

	// Pure non-panicking defer target: func touch(p *int64) { *p = 1 }
	tSig := p.AddFuncType([]goir.TypeID{tt.i64Ptr}, nil, directive.CallConvGo, false)
	tfb := p.NewFuncBuilder("example.com/ehlifo.touch", tSig)
	tb0 := tfb.AddBlock()
	c1 := tfb.AddConstInt(tb0, tt.i64, 1)
	_, _ = tfb.Block(tb0).AddMemOp(goir.OpStore, tfb.InitMem(), 0, 0, 0, nil, tfb.Param(0), c1)
	tfb.SetBlock(tb0, goir.Ret())
	_ = p.AddFunc(tfb)
	symTouch := p.InternSymbol("example.com/ehlifo.touch")

	// Caller: outer defer touch(a); defer recD(out); inner defer touch(b); panic(7)
	sig := p.AddFuncType(nil, []goir.TypeID{tt.i64}, directive.CallConvGo, false)
	fb := p.NewFuncBuilder("example.com/ehlifo.Multi", sig)
	b0 := fb.AddBlock()
	slotOut, m1 := fb.Block(b0).AddMemOp(goir.OpAlloc, fb.InitMem(), 0, 0, tt.i64, []goir.TypeID{tt.i64Ptr})
	fb.SetResultSlots([]ssa.ValueID{slotOut[0].ID()})
	slotA, m2 := fb.Block(b0).AddMemOp(goir.OpAlloc, m1.ID(), 0, 0, tt.i64, []goir.TypeID{tt.i64Ptr})
	slotB, m3 := fb.Block(b0).AddMemOp(goir.OpAlloc, m2.ID(), 0, 0, tt.i64, []goir.TypeID{tt.i64Ptr})
	_, m4 := fb.Block(b0).AddMemOp(goir.OpDeferPush, m3.ID(), 0, symTouch, 0, nil, slotA[0].ID())
	_, m5 := fb.Block(b0).AddMemOp(goir.OpDeferPush, m4.ID(), 0, symD, 0, nil, slotOut[0].ID())
	_, m6 := fb.Block(b0).AddMemOp(goir.OpDeferPush, m5.ID(), 0, symTouch, 0, nil, slotB[0].ID())
	c7 := fb.AddConstInt(b0, tt.i64, 7)
	box, m7 := fb.Block(b0).AddMemOp(goir.OpMakeIface, m6.ID(), 0, 0, tt.i64, []goir.TypeID{tt.anyT}, c7)
	_, _ = fb.Block(b0).AddMemOp(goir.OpPanic, m7.ID(), 0, 0, 0, nil, box[0].ID())
	fb.SetBlock(b0, goir.Exit(box[0].ID()))
	_ = p.AddFunc(fb)

	var st ehlocal.Stats
	out, _ := runEhLocalAndLower(t, p, nil, &st)
	if st.FuncsRewritten != 1 || st.PanicSitesDevirt != 1 {
		t.Fatalf("unexpected stats: %+v", st)
	}
	fn := out.Func("example.com/ehlifo.Multi")
	// Inner defer (touch) must be called inline before handler, and outer OpDeferRun emitted before Ret.
	if !hasCallSym(fn, "example.com/ehlifo.touch") || countOp(fn, goir.OpDeferRun) != 1 {
		t.Fatalf("expected inner LIFO call and outer OpDeferRun:\n%s", fn)
	}
}

func TestMultipleRecoverUsesStackSlot(t *testing.T) {
	p := goir.NewPackage("example.com/ehmulti", 8, 8)
	tt := makeTestTypes(p)

	// D calls recover() twice.
	dSig := p.AddFuncType(nil, nil, directive.CallConvGo, false)
	dfb := p.NewFuncBuilder("example.com/ehmulti.twoRec", dSig)
	db0 := dfb.AddBlock()
	_, dm1 := dfb.Block(db0).AddMemOp(goir.OpRecover, dfb.InitMem(), 0, 0, 0, []goir.TypeID{tt.anyT})
	_, _ = dfb.Block(db0).AddMemOp(goir.OpRecover, dm1.ID(), 0, 0, 0, []goir.TypeID{tt.anyT})
	dfb.SetBlock(db0, goir.Ret())
	_ = p.AddFunc(dfb)
	symTwo := p.InternSymbol("example.com/ehmulti.twoRec")

	fb := p.NewFuncBuilder("example.com/ehmulti.F", dSig)
	b0 := fb.AddBlock()
	_, m1 := fb.Block(b0).AddMemOp(goir.OpDeferPush, fb.InitMem(), 0, symTwo, 0, nil)
	c1 := fb.AddConstInt(b0, tt.i64, 1)
	box, m2 := fb.Block(b0).AddMemOp(goir.OpMakeIface, m1.ID(), 0, 0, tt.i64, []goir.TypeID{tt.anyT}, c1)
	_, _ = fb.Block(b0).AddMemOp(goir.OpPanic, m2.ID(), 0, 0, 0, nil, box[0].ID())
	fb.SetBlock(b0, goir.Exit(box[0].ID()))
	_ = p.AddFunc(fb)

	var st ehlocal.Stats
	out, _ := runEhLocalAndLower(t, p, nil, &st)
	if st.FuncsRewritten != 1 || st.PanicSitesDevirt != 1 {
		t.Fatalf("unexpected stats: %+v", st)
	}
	fn := out.Func("example.com/ehmulti.F")
	// Must allocate a local slot and clear it with OpStore(slot, nil).
	if countOp(fn, goir.OpAlloc) != 1 || countOp(fn, goir.OpLoad) != 2 || countOp(fn, goir.OpStore) != 3 {
		t.Fatalf("expected 1 OpAlloc, 2 OpLoad, 3 OpStore for multi-recover:\n%s", fn)
	}
}

func TestNegativeBailouts(t *testing.T) {
	t.Run("LoopDefer", func(t *testing.T) {
		p := goir.NewPackage("example.com/negloop", 8, 8)
		tt := makeTestTypes(p)
		symD := buildSimpleRecoverDefer(p, tt, "example.com/negloop.recD", false)

		sig := p.AddFuncType([]goir.TypeID{tt.boolT}, nil, directive.CallConvGo, false)
		fb := p.NewFuncBuilder("example.com/negloop.F", sig)
		b0 := fb.AddBlock()
		bLoop := fb.AddBlock()
		bPanic := fb.AddBlock()
		slot, m1 := fb.Block(b0).AddMemOp(goir.OpAlloc, fb.InitMem(), 0, 0, tt.i64, []goir.TypeID{tt.i64Ptr})
		fb.SetBlock(b0, goir.Plain(bLoop))

		mPhi := fb.AddPhi(bLoop, p.MemType(), m1.ID())
		_, mPush := fb.Block(bLoop).AddMemOp(goir.OpDeferPush, mPhi, 0, symD, 0, nil, slot[0].ID())
		fb.SetBlock(bLoop, goir.If(fb.Param(0), bLoop, bPanic).WithEdgePhis(0, goir.PhiIncoming{Phi: mPhi, Value: mPush.ID()}))

		c1 := fb.AddConstInt(bPanic, tt.i64, 1)
		box, mBox := fb.Block(bPanic).AddMemOp(goir.OpMakeIface, mPush.ID(), 0, 0, tt.i64, []goir.TypeID{tt.anyT}, c1)
		_, _ = fb.Block(bPanic).AddMemOp(goir.OpPanic, mBox.ID(), 0, 0, 0, nil, box[0].ID())
		fb.SetBlock(bPanic, goir.Exit(box[0].ID()))
		_ = p.AddFunc(fb)

		var st ehlocal.Stats
		runEhLocalAndLower(t, p, nil, &st)
		if st.FuncsRewritten != 0 {
			t.Fatalf("loop defer must bail out, got %+v", st)
		}
	})

	t.Run("ConditionalInnerDefer", func(t *testing.T) {
		p := goir.NewPackage("example.com/negcond", 8, 8)
		tt := makeTestTypes(p)
		symD := buildSimpleRecoverDefer(p, tt, "example.com/negcond.recD", false)

		nSig := p.AddFuncType(nil, nil, directive.CallConvGo, false)
		nfb := p.NewFuncBuilder("example.com/negcond.noop", nSig)
		nb0 := nfb.AddBlock()
		_ = nfb.InitMem()
		nfb.SetBlock(nb0, goir.Ret())
		_ = p.AddFunc(nfb)
		symNoop := p.InternSymbol("example.com/negcond.noop")

		sig := p.AddFuncType([]goir.TypeID{tt.boolT}, nil, directive.CallConvGo, false)
		fb := p.NewFuncBuilder("example.com/negcond.F", sig)
		b0 := fb.AddBlock()
		bThen := fb.AddBlock()
		bJoin := fb.AddBlock()
		slot, m1 := fb.Block(b0).AddMemOp(goir.OpAlloc, fb.InitMem(), 0, 0, tt.i64, []goir.TypeID{tt.i64Ptr})
		_, m2 := fb.Block(b0).AddMemOp(goir.OpDeferPush, m1.ID(), 0, symD, 0, nil, slot[0].ID())
		fb.SetBlock(b0, goir.If(fb.Param(0), bThen, bJoin))

		_, m3 := fb.Block(bThen).AddMemOp(goir.OpDeferPush, m2.ID(), 0, symNoop, 0, nil)
		fb.SetBlock(bThen, goir.Plain(bJoin))

		mJ := fb.AddPhi(bJoin, p.MemType(), m2.ID(), m3.ID())
		c1 := fb.AddConstInt(bJoin, tt.i64, 1)
		box, mBox := fb.Block(bJoin).AddMemOp(goir.OpMakeIface, mJ, 0, 0, tt.i64, []goir.TypeID{tt.anyT}, c1)
		_, _ = fb.Block(bJoin).AddMemOp(goir.OpPanic, mBox.ID(), 0, 0, 0, nil, box[0].ID())
		fb.SetBlock(bJoin, goir.Exit(box[0].ID()))
		_ = p.AddFunc(fb)

		var st ehlocal.Stats
		runEhLocalAndLower(t, p, nil, &st)
		if st.PanicSitesDevirt != 0 {
			t.Fatalf("conditional inner defer must not devirtualize panic, got %+v", st)
		}
	})

	t.Run("RuntimeCallerBailout", func(t *testing.T) {
		p := goir.NewPackage("example.com/negcaller", 8, 8)
		tt := makeTestTypes(p)

		// Helper calling runtime.Caller.
		hSig := p.AddFuncType(nil, nil, directive.CallConvGo, false)
		hfb := p.NewFuncBuilder("example.com/negcaller.inspect", hSig)
		hb0 := hfb.AddBlock()
		_, _ = hfb.AddCall(hb0, hfb.InitMem(), p.InternSymbol("runtime.Caller"), nil)
		hfb.SetBlock(hb0, goir.Ret())
		_ = p.AddFunc(hfb)

		// Recover defer transitively calling inspect -> runtime.Caller.
		dfb := p.NewFuncBuilder("example.com/negcaller.recD", hSig)
		db0 := dfb.AddBlock()
		_, dm1 := dfb.Block(db0).AddMemOp(goir.OpRecover, dfb.InitMem(), 0, 0, 0, []goir.TypeID{tt.anyT})
		_, _ = dfb.AddCall(db0, dm1.ID(), p.InternSymbol("example.com/negcaller.inspect"), nil)
		dfb.SetBlock(db0, goir.Ret())
		_ = p.AddFunc(dfb)
		symD := p.InternSymbol("example.com/negcaller.recD")

		fb := p.NewFuncBuilder("example.com/negcaller.F", hSig)
		b0 := fb.AddBlock()
		_, m1 := fb.Block(b0).AddMemOp(goir.OpDeferPush, fb.InitMem(), 0, symD, 0, nil)
		c1 := fb.AddConstInt(b0, tt.i64, 1)
		box, m2 := fb.Block(b0).AddMemOp(goir.OpMakeIface, m1.ID(), 0, 0, tt.i64, []goir.TypeID{tt.anyT}, c1)
		_, _ = fb.Block(b0).AddMemOp(goir.OpPanic, m2.ID(), 0, 0, 0, nil, box[0].ID())
		fb.SetBlock(b0, goir.Exit(box[0].ID()))
		_ = p.AddFunc(fb)

		var st ehlocal.Stats
		runEhLocalAndLower(t, p, nil, &st)
		if st.FuncsRewritten != 0 {
			t.Fatalf("runtime.Caller defer must bail out, got %+v", st)
		}
	})

	t.Run("AlwaysRepanicDeferBailout", func(t *testing.T) {
		p := goir.NewPackage("example.com/negrepanic", 8, 8)
		tt := makeTestTypes(p)
		sig := p.AddFuncType(nil, nil, directive.CallConvGo, false)

		// defer func() { panic(recover()) }()
		dfb := p.NewFuncBuilder("example.com/negrepanic.recAlways", sig)
		db0 := dfb.AddBlock()
		r, dm1 := dfb.Block(db0).AddMemOp(goir.OpRecover, dfb.InitMem(), 0, 0, 0, []goir.TypeID{tt.anyT})
		_, _ = dfb.Block(db0).AddMemOp(goir.OpPanic, dm1.ID(), 0, 0, 0, nil, r[0].ID())
		dfb.SetBlock(db0, goir.Exit(r[0].ID()))
		_ = p.AddFunc(dfb)
		symD := p.InternSymbol("example.com/negrepanic.recAlways")

		fb := p.NewFuncBuilder("example.com/negrepanic.F", sig)
		b0 := fb.AddBlock()
		_, m1 := fb.Block(b0).AddMemOp(goir.OpDeferPush, fb.InitMem(), 0, symD, 0, nil)
		c1 := fb.AddConstInt(b0, tt.i64, 1)
		box, m2 := fb.Block(b0).AddMemOp(goir.OpMakeIface, m1.ID(), 0, 0, tt.i64, []goir.TypeID{tt.anyT}, c1)
		_, _ = fb.Block(b0).AddMemOp(goir.OpPanic, m2.ID(), 0, 0, 0, nil, box[0].ID())
		fb.SetBlock(b0, goir.Exit(box[0].ID()))
		_ = p.AddFunc(fb)

		var st ehlocal.Stats
		runEhLocalAndLower(t, p, nil, &st)
		if st.PanicSitesDevirt != 0 {
			t.Fatalf("always-repanic defer must not devirtualize panic, got %+v", st)
		}
	})

	t.Run("GoexitNotDevirtualized", func(t *testing.T) {
		p := goir.NewPackage("example.com/neggoexit", 8, 8)
		tt := makeTestTypes(p)
		symD := buildSimpleRecoverDefer(p, tt, "example.com/neggoexit.recD", false)

		sig := p.AddFuncType(nil, nil, directive.CallConvGo, false)
		fb := p.NewFuncBuilder("example.com/neggoexit.F", sig)
		b0 := fb.AddBlock()
		slot, m1 := fb.Block(b0).AddMemOp(goir.OpAlloc, fb.InitMem(), 0, 0, tt.i64, []goir.TypeID{tt.i64Ptr})
		_, m2 := fb.Block(b0).AddMemOp(goir.OpDeferPush, m1.ID(), 0, symD, 0, nil, slot[0].ID())
		_, _ = fb.AddCall(b0, m2.ID(), p.InternSymbol("runtime.Goexit"), nil)
		fb.SetBlock(b0, goir.Ret())
		_ = p.AddFunc(fb)

		var st ehlocal.Stats
		out, _ := runEhLocalAndLower(t, p, nil, &st)
		if st.PanicSitesDevirt != 0 || st.DefersElided != 0 {
			t.Fatalf("Goexit must not devirtualize or elide defer, got %+v", st)
		}
		if countOp(out.Func("example.com/neggoexit.F"), goir.OpDeferPush) != 1 {
			t.Fatal("OpDeferPush must be preserved around runtime.Goexit")
		}
	})
}

func TestCoroDisarmDeferStateLowering(t *testing.T) {
	p := goir.NewPackage("example.com/ehcoro", 8, 8)
	tt := makeTestTypes(p)
	symD := buildSimpleRecoverDefer(p, tt, "example.com/ehcoro.recD", true)
	chT := p.AddChanType(tt.i64, 3)

	// Suspending function (OpChanRecv) with non-suspending recovering defer + local panic.
	sig := p.AddFuncType([]goir.TypeID{chT, tt.i64}, []goir.TypeID{tt.i64}, directive.CallConvGo, false)
	fb := p.NewFuncBuilder("example.com/ehcoro.SuspLocal", sig)
	b0 := fb.AddBlock()
	bPanic := fb.AddBlock()
	bNorm := fb.AddBlock()

	m0 := fb.InitMem()
	ch := fb.Param(0)
	x := fb.Param(1)
	slot, m1 := fb.Block(b0).AddMemOp(goir.OpAlloc, m0, 0, 0, tt.i64, []goir.TypeID{tt.i64Ptr})
	fb.SetResultSlots([]ssa.ValueID{slot[0].ID()})
	_, m2 := fb.Block(b0).AddMemOp(goir.OpDeferPush, m1.ID(), 0, symD, 0, nil, slot[0].ID())
	_, mRecv := fb.Block(b0).AddMemOp(goir.OpChanRecv, m2.ID(), 0, 0, 0, []goir.TypeID{tt.i64}, ch)
	c0 := fb.AddConstInt(b0, tt.i64, 0)
	lt := fb.Block(b0).AddOp(goir.OpCmpLT, tt.boolT, ssa.NoValue, 0, 0, 0, x, c0)
	fb.SetBlock(b0, goir.If(lt.ID(), bPanic, bNorm))

	box, mBox := fb.Block(bPanic).AddMemOp(goir.OpMakeIface, mRecv.ID(), 0, 0, tt.i64, []goir.TypeID{tt.anyT}, x)
	_, _ = fb.Block(bPanic).AddMemOp(goir.OpPanic, mBox.ID(), 0, 0, 0, nil, box[0].ID())
	fb.SetBlock(bPanic, goir.Exit(box[0].ID()))

	_, mDr := fb.Block(bNorm).AddMemOp(goir.OpDeferRun, mRecv.ID(), 0, 0, 0, nil)
	ld, _ := fb.Block(bNorm).AddMemOp(goir.OpLoad, mDr.ID(), 0, 0, 0, []goir.TypeID{tt.i64}, slot[0].ID())
	fb.SetBlock(bNorm, goir.Ret(ld[0].ID()))
	_ = p.AddFunc(fb)
	p.Freeze()

	// Run opt (with CheckIR), coro, and lower end-to-end.
	optPkg, err := opt.Run(p, nil, opt.Options{CheckIR: true})
	if err != nil {
		t.Fatalf("opt.Run: %v", err)
	}
	if !hasCallSym(optPkg.Func("example.com/ehcoro.SuspLocal"), ehlocal.SymDisarmDefer) {
		t.Fatalf("expected disarmDefer in post-opt SuspLocal:\n%s", optPkg.Func("example.com/ehcoro.SuspLocal"))
	}
	coroPkg, err := coro.Lower(optPkg, nil, coro.Options{Mode: coro.ModeStackless})
	if err != nil {
		t.Fatalf("coro.Lower: %v", err)
	}
	// Verify coro lowered __llgo.eh.disarmDefer away into $deferState.mask0 bit clears.
	if hasCallSym(coroPkg.Func("example.com/ehcoro.SuspLocal"), ehlocal.SymDisarmDefer) {
		t.Fatalf("coro.Lower must lower disarmDefer into $deferState:\n%s", coroPkg.Func("example.com/ehcoro.SuspLocal"))
	}
	if !strings.Contains(coroPkg.Func("example.com/ehcoro.SuspLocal").String(), "OpAnd") &&
		!strings.Contains(coroPkg.Func("example.com/ehcoro.SuspLocal").String(), "And ") {
		t.Fatalf("expected bitmask clear And in desugared SuspLocal:\n%s", coroPkg.Func("example.com/ehcoro.SuspLocal"))
	}
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}
	if _, err := lower.Run(coroPkg, nil, lower.Options{Target: spec}); err != nil {
		t.Fatalf("lower.Run after coro.Lower: %v", err)
	}
}
