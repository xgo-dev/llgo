package lower_test

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

func buildPureDStackMultiInvokePkg(t *testing.T, withPanicOnFault bool) (*goir.Package, *ipa.ProgramFacts) {
	t.Helper()
	pkg := goir.NewPackage("example.com/dstackcompact", 8, 8)
	i64T := pkg.AddBasicType(goir.TypeInt64)
	u64T := pkg.AddBasicType(goir.TypeUint64)
	uptrT := pkg.AddBasicType(goir.TypeUintptr)
	ptrT := pkg.AddBasicType(goir.TypeUnsafePtr)
	ptrI64 := pkg.AddPointerType(i64T)
	boolT := pkg.AddBasicType(goir.TypeBool)
	anyT := pkg.AddInterfaceType("any", nil)

	pushSig := pkg.AddFuncType([]goir.TypeID{uptrT, u64T}, []goir.TypeID{ptrT}, directive.CallConvGo, false)
	popSig := pkg.AddFuncType([]goir.TypeID{ptrT}, nil, directive.CallConvGo, false)
	pkg.NewFunc("runtime.dstackPush", pushSig)
	pkg.NewFunc("runtime.dstackPop", popSig)
	symPush := pkg.AddSymbol("runtime.dstackPush")
	symPop := pkg.AddSymbol("runtime.dstackPop")

	stepSig := pkg.AddFuncType([]goir.TypeID{ptrI64}, []goir.TypeID{i64T}, directive.CallConvGo, false)
	fbStep := pkg.NewFuncBuilder("example.com/dstackcompact.MayPanicStep", stepSig)
	sb0 := fbStep.NewBlock()
	sTrap := fbStep.NewBlock()
	sOK := fbStep.NewBlock()
	sNil := sb0.AddOp(goir.OpConstNil, ptrI64, ssa.NoValue, 0, 0, 0)
	sCond := sb0.AddOp(goir.OpCmpEQ, boolT, ssa.NoValue, 0, 0, 0, fbStep.Param(0), sNil.ID())
	sb0.Set(goir.If(sCond.ID(), sTrap.BlockID(), sOK.BlockID()))
	zAny := sTrap.AddOp(goir.OpConstZero, anyT, ssa.NoValue, 0, 0, 0)
	_, _ = sTrap.AddMemOp(goir.OpPanic, fbStep.InitMem(), 0, 0, 0, nil, zAny.ID())
	sTrap.Set(goir.Unreachable())
	sVal, _ := sOK.AddMemOp(goir.OpLoad, fbStep.InitMem(), 0, 0, 0, []goir.TypeID{i64T}, fbStep.Param(0))
	sOK.Set(goir.Ret(sVal[0].ID()))
	pkg.AddFunc(fbStep)
	symStep := pkg.AddSymbol("example.com/dstackcompact.MayPanicStep")

	if withPanicOnFault {
		pofSig := pkg.AddFuncType([]goir.TypeID{boolT}, []goir.TypeID{boolT}, directive.CallConvGo, false)
		pkg.NewFunc("runtime/debug.SetPanicOnFault", pofSig)
		symPOF := pkg.AddSymbol("runtime/debug.SetPanicOnFault")
		fbMain := pkg.NewFuncBuilder("example.com/dstackcompact.EnableFault", pkg.AddFuncType(nil, nil, directive.CallConvGo, false))
		mb := fbMain.NewBlock()
		cTrue := mb.AddConstInt(boolT, 1)
		_, _ = mb.AddCall(fbMain.InitMem(), symPOF, []goir.TypeID{boolT}, cTrue.ID())
		mb.Set(goir.Ret())
		pkg.AddFunc(fbMain)
	}

	// Defer-free dstack owner with 3 MayPanicStep calls and live GC root p.
	fb := pkg.NewFuncBuilder("example.com/dstackcompact.MultiCall", stepSig)
	b0 := fb.NewBlock()
	sz := b0.AddConstInt(uptrT, 32)
	bm := b0.AddConstInt(u64T, 0)
	dsRes, m1 := b0.AddCall(fb.InitMem(), symPush, []goir.TypeID{ptrT}, sz.ID(), bm.ID())
	r1, m2 := b0.AddCall(m1.ID(), symStep, []goir.TypeID{i64T}, fb.Param(0))
	r2, m3 := b0.AddCall(m2.ID(), symStep, []goir.TypeID{i64T}, fb.Param(0))
	r3, m4 := b0.AddCall(m3.ID(), symStep, []goir.TypeID{i64T}, fb.Param(0))
	_, _ = b0.AddCall(m4.ID(), symPop, nil, dsRes[0].ID())
	s12 := b0.AddOp(goir.OpAdd, i64T, ssa.NoValue, 0, 0, 0, r1[0].ID(), r2[0].ID())
	s123 := b0.AddOp(goir.OpAdd, i64T, ssa.NoValue, 0, 0, 0, s12.ID(), r3[0].ID())
	b0.Set(goir.Ret(s123.ID()))
	pkg.AddFunc(fb)

	if err := pkg.VerifyAndFreeze(); err != nil {
		t.Fatalf("pkg.VerifyAndFreeze: %v", err)
	}
	raw := goir.ComputeSummary(pkg)
	facts := ipa.Analyze([]*goir.RawSummary{raw}, ipa.PlanOptions{EntryID: pkg.PkgPath()})
	return pkg, facts
}

func TestPureDStackCleanupConsolidation(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}

	t.Run("NoFault_ZeroEhTakeUnwind_SingleDStackUnwind", func(t *testing.T) {
		pkg, facts := buildPureDStackMultiInvokePkg(t, false)
		cgu, err := lower.Run(pkg, facts, lower.Options{
			Target: spec,
			GCCaps: gc.ProfilePrecise.Caps(),
		})
		if err != nil {
			t.Fatalf("lower.Run: %v", err)
		}
		if err := cgu.Verify(); err != nil {
			t.Fatalf("cgu.Verify: %v", err)
		}
		fn := cgu.Func("example.com/dstackcompact.MultiCall")
		if fn == nil {
			t.Fatal("missing MultiCall")
		}
		if got := countCallSym(fn, "runtime.ehTakeUnwind"); got != 0 {
			t.Fatalf("ehTakeUnwind count = %d, want 0 (Tier-2 pure dstack cleanup must keep ehPending intact)", got)
		}
		if got := countCallSym(fn, "runtime.ehSetUnwind"); got != 0 {
			t.Fatalf("ehSetUnwind count = %d, want 0", got)
		}
		if got := countCallSym(fn, "runtime.dstackUnwindIncluding"); got != 1 {
			t.Fatalf("dstackUnwindIncluding count = %d, want 1 (all 3 invokes consolidated)", got)
		}
		if got := countCallSym(fn, "runtime.ehFaultAnchor"); got != 0 {
			t.Fatalf("ehFaultAnchor count = %d, want 0", got)
		}
	})

	t.Run("HasPanicOnFault_UnifiedSingleDStackAndVolatileAnchor", func(t *testing.T) {
		pkg, facts := buildPureDStackMultiInvokePkg(t, true)
		cgu, err := lower.Run(pkg, facts, lower.Options{
			Target: spec,
			GCCaps: gc.ProfilePrecise.Caps(),
		})
		if err != nil {
			t.Fatalf("lower.Run: %v", err)
		}
		if err := cgu.Verify(); err != nil {
			t.Fatalf("cgu.Verify: %v", err)
		}
		fn := cgu.Func("example.com/dstackcompact.MultiCall")
		if fn == nil {
			t.Fatal("missing MultiCall")
		}
		if got := countCallSym(fn, "runtime.ehFaultAnchor"); got != 1 {
			t.Fatalf("ehFaultAnchor count = %d, want 1", got)
		}
		if got := countCallSym(fn, "runtime.ehBridgeCatchNative"); got != 1 {
			t.Fatalf("ehBridgeCatchNative count = %d, want 1", got)
		}
		if got := countCallSym(fn, "runtime.ehTakeUnwind"); got != 1 {
			t.Fatalf("ehTakeUnwind count = %d, want 1 (3 invokes share 1 Tier-2 take block)", got)
		}
		if got := countCallSym(fn, "runtime.dstackUnwindIncluding"); got != 1 {
			t.Fatalf("dstackUnwindIncluding count = %d, want 1 (shared across Tier-2 and B1 fault LP)", got)
		}
		if got := countCallSym(fn, "runtime.ehResumeFaultOrSetUnwind"); got != 1 {
			t.Fatalf("ehResumeFaultOrSetUnwind count = %d, want 1", got)
		}
		// Verify every load/store on dstack_anchor carries FlagVolatile for B1 fault soundness.
		anchor := ssa.NoValue
		for vi := range fn.Block(0).NumValues() {
			v := fn.Value(fn.Block(0).ValueID(vi))
			if v.Op == lir.OpStackAlloc && v.AuxSym == "dstack_anchor" {
				anchor = v.ID
				break
			}
		}
		if anchor == ssa.NoValue {
			t.Fatal("missing dstack_anchor alloca")
		}
		anchorMemOps := 0
		for bi := range fn.NumBlocks() {
			b := fn.Block(ssa.BlockID(bi))
			for vi := range b.NumValues() {
				v := fn.Value(b.ValueID(vi))
				if (v.Op == lir.OpLoad || v.Op == lir.OpStore) && v.NumArgs() > 0 && v.ArgID(0) == anchor {
					anchorMemOps++
					if !v.HasFlag(lir.FlagVolatile) {
						t.Fatalf("dstack_anchor op %v in b%d missing FlagVolatile under HasPanicOnFault", v, bi)
					}
				}
			}
		}
		if anchorMemOps < 4 {
			t.Fatalf("expected >= 4 volatile dstack_anchor memory ops, got %d", anchorMemOps)
		}
	})
}

func TestPreTrapGCPopElisionSharesUnwExit(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	pkg := goir.NewPackage("example.com/pretrap", 8, 8)
	i64T := pkg.AddBasicType(goir.TypeInt64)
	ptrI64 := pkg.AddPointerType(i64T)
	sliceI64 := pkg.AddSliceType(i64T)
	boolT := pkg.AddBasicType(goir.TypeBool)

	helperSig := pkg.AddFuncType([]goir.TypeID{ptrI64}, []goir.TypeID{i64T}, directive.CallConvGo, false)
	pkg.NewFunc("example.com/pretrap.Work", helperSig)
	symWork := pkg.AddSymbol("example.com/pretrap.Work")

	// Function with live root p across Work(p) + 2 distinct slice bounds traps.
	sig := pkg.AddFuncType([]goir.TypeID{ptrI64, sliceI64, i64T, i64T, boolT}, []goir.TypeID{i64T}, directive.CallConvGo, false)
	fb := pkg.NewFuncBuilder("example.com/pretrap.TwoTraps", sig)
	b0 := fb.NewBlock()
	bA := fb.NewBlock()
	bB := fb.NewBlock()
	bJoin := fb.NewBlock()
	p, sl, i1, i2, cond := fb.Param(0), fb.Param(1), fb.Param(2), fb.Param(3), fb.Param(4)

	w1, m1 := b0.AddCall(fb.InitMem(), symWork, []goir.TypeID{i64T}, p)
	b0.Set(goir.If(cond, bA.BlockID(), bB.BlockID()))

	sLenA := bA.AddOp(goir.OpSliceLen, i64T, ssa.NoValue, 0, 0, 0, sl)
	bcA := bA.AddOp(goir.OpBoundsCheck, pkg.MemType(), m1.ID(), 0, 0, 0, i1, sLenA.ID())
	addrA := bA.AddOp(goir.OpIndexAddr, ptrI64, ssa.NoValue, 0, 0, 0, sl, i1)
	vA, mA := bA.AddMemOp(goir.OpLoad, bcA.ID(), 0, 0, 0, []goir.TypeID{i64T}, addrA.ID())
	bA.Set(goir.Plain(bJoin.BlockID()))

	sLenB := bB.AddOp(goir.OpSliceLen, i64T, ssa.NoValue, 0, 0, 0, sl)
	bcB := bB.AddOp(goir.OpBoundsCheck, pkg.MemType(), m1.ID(), 0, 0, 0, i2, sLenB.ID())
	addrB := bB.AddOp(goir.OpIndexAddr, ptrI64, ssa.NoValue, 0, 0, 0, sl, i2)
	vB, mB := bB.AddMemOp(goir.OpLoad, bcB.ID(), 0, 0, 0, []goir.TypeID{i64T}, addrB.ID())
	bB.Set(goir.Plain(bJoin.BlockID()))

	phiVal := bJoin.AddPhi(i64T, vA[0].ID(), vB[0].ID())
	phiMem := bJoin.AddPhi(pkg.MemType(), mA.ID(), mB.ID())
	w2, m2 := bJoin.AddCall(phiMem.ID(), symWork, []goir.TypeID{i64T}, p)
	pVal, _ := bJoin.AddMemOp(goir.OpLoad, m2.ID(), 0, 0, 0, []goir.TypeID{i64T}, p)
	sum1 := bJoin.AddOp(goir.OpAdd, i64T, ssa.NoValue, 0, 0, 0, w1[0].ID(), phiVal.ID())
	sum2 := bJoin.AddOp(goir.OpAdd, i64T, ssa.NoValue, 0, 0, 0, sum1.ID(), w2[0].ID())
	sum3 := bJoin.AddOp(goir.OpAdd, i64T, ssa.NoValue, 0, 0, 0, sum2.ID(), pVal[0].ID())
	bJoin.Set(goir.Ret(sum3.ID()))
	pkg.AddFunc(fb)

	if err := pkg.VerifyAndFreeze(); err != nil {
		t.Fatalf("VerifyAndFreeze: %v", err)
	}
	cgu, err := lower.Run(pkg, nil, lower.Options{
		Target:             spec,
		GCCaps:             gc.ProfilePrecise.Caps(),
		InlineRuntimeHooks: true,
		OptimizeSize:       true,
	})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}
	fn := cgu.Func("example.com/pretrap.TwoTraps")
	if fn == nil {
		t.Fatal("missing TwoTraps")
	}
	// Under -Os with pre-trap gcPop elision + CompactGCPopExits, normal ret,
	// unwind exit, and both bounds traps share ONE single __llgo.pm.gcPop!
	totalPops := countCallSym(fn, "runtime.gcPop") + countCallSym(fn, "__llgo.pm.gcPop")
	if totalPops != 1 {
		t.Fatalf("TwoTraps total gcPop count = %d, want 1 (shared across ret + unwExit + 2 traps)", totalPops)
	}
}
