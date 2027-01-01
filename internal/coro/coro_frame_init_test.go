package coro

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// TestCoroFrameNoUndefInFullMergeSharedSuspend deterministically verifies that
// dead non-pointer coroutine frame slots (specifically sunk dstack anchors and
// dead scalar slots) in BOTH single-body and dual-body fullMerge shared suspend
// blocks emit typed zero values rather than OpUndef.
//
// Regression gate for the Linux arm64 -O0 bug where OpUndef in
// coldSuspendMergeState.addFullMergeEdge left uninitialized stack garbage in
// frame[DStackAnchorOffset] on pre-dstackPush suspend edges (both breaking
// rtUnwindCoroFrameDStackIf safety and conservatively pinning heap objects
// across GC cycles).
func TestCoroFrameNoUndefInFullMergeSharedSuspend(t *testing.T) {
	p := goir.NewPackage("example.com/coroundef", 8, 8)
	i64 := p.AddBasicType(goir.TypeInt64)
	boolT := p.AddBasicType(goir.TypeBool)
	ptrI64 := p.AddPointerType(i64)

	waitSig := p.AddFuncType([]goir.TypeID{i64}, []goir.TypeID{boolT}, directive.CallConvGo, false)
	useSig := p.AddFuncType([]goir.TypeID{ptrI64, i64}, []goir.TypeID{i64}, directive.CallConvGo, false)
	p.NewFunc("example.com/coroundef.Wait", waitSig)
	p.NewFunc("example.com/coroundef.Use", useSig)
	symWait := p.AddSymbol("example.com/coroundef.Wait")
	symUse := p.AddSymbol("example.com/coroundef.Use")

	// (1) Single-body watchdog shape (mirrors requireDeadline.func1):
	// Site 1 suspends BEFORE sunk dstackPush; on the cold branch, dstackPush
	// runs and Site 2 suspends with both dstackAnchor and a scalar live.
	fbSB := p.NewFuncBuilder("example.com/coroundef.SingleBodySunkDStack", p.AddFuncType([]goir.TypeID{i64, i64}, []goir.TypeID{i64}, directive.CallConvGo, false))
	b0, bDone, bCold := fbSB.NewBlock(), fbSB.NewBlock(), fbSB.NewBlock()
	// Add enough non-plumbing instructions to exceed singleBodyMultiSiteMinInsts.
	acc := fbSB.Param(0)
	c1 := fbSB.AddConstInt(b0.BlockID(), i64, 1)
	for range 26 {
		acc = b0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, acc, c1).ID()
	}
	wRes, m1 := b0.AddCall(fbSB.InitMem(), symWait, []goir.TypeID{boolT}, acc)
	b0.Set(goir.If(wRes[0].ID(), bDone.BlockID(), bCold.BlockID()))
	bDone.Set(goir.Ret(fbSB.Param(1)))

	// Cold branch allocates a FlagCrossSuspend item (sinking dstackPush here)
	// and computes a branch-local scalar live across Site 2 (dead at Site 1!).
	coldScalar := bCold.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, acc, fbSB.Param(1)).ID()
	allocRes, m2 := bCold.AddMemOp(goir.OpHeapAlloc, m1.ID(), 0, 0, i64, []goir.TypeID{ptrI64})
	allocRes[0].Arg(0).SetFlags(goir.FlagNoScan | goir.FlagCrossSuspend)
	_, m3 := bCold.AddMemOp(goir.OpStore, m2.ID(), 0, 0, 0, nil, allocRes[0].ID(), coldScalar)
	uRes, _ := bCold.AddCall(m3.ID(), symUse, []goir.TypeID{i64}, allocRes[0].ID(), coldScalar)
	sum := bCold.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, uRes[0].ID(), coldScalar).ID()
	bCold.Set(goir.Ret(sum))
	_ = p.AddFunc(fbSB)

	// (2) Dual-body 3-site fullMerge shape (has a suspend-free fast-return path
	// so shouldUseSingleBody stays false and lowerInitialFunc uses fullMerge
	// sharedSuspCollector across 3 sites, with dstackPush sunk past Site 1).
	fbDB := p.NewFuncBuilder("example.com/coroundef.DualBodyFullMergeSunkDStack", p.AddFuncType([]goir.TypeID{boolT, i64}, []goir.TypeID{i64}, directive.CallConvGo, false))
	d0, dFast, dS1, dS2 := fbDB.NewBlock(), fbDB.NewBlock(), fbDB.NewBlock(), fbDB.NewBlock()
	d0.Set(goir.If(fbDB.Param(0), dFast.BlockID(), dS1.BlockID()))
	dFast.Set(goir.Ret(fbDB.Param(1)))

	// Site 1: suspends BEFORE sunk dstackPush.
	w1, dm1 := dS1.AddCall(fbDB.InitMem(), symWait, []goir.TypeID{boolT}, fbDB.Param(1))
	dS1.Set(goir.If(w1[0].ID(), dFast.BlockID(), dS2.BlockID()))

	// Site 2 & Site 3: sunk dstackPush + branch-local scalar live across both.
	dsScalar := dS2.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, fbDB.Param(1), fbDB.AddConstInt(dS2.BlockID(), i64, 7)).ID()
	da, dm2 := dS2.AddMemOp(goir.OpHeapAlloc, dm1.ID(), 0, 0, i64, []goir.TypeID{ptrI64})
	da[0].Arg(0).SetFlags(goir.FlagNoScan | goir.FlagCrossSuspend)
	_, dm3 := dS2.AddMemOp(goir.OpStore, dm2.ID(), 0, 0, 0, nil, da[0].ID(), dsScalar)
	u2, dm4 := dS2.AddCall(dm3.ID(), symUse, []goir.TypeID{i64}, da[0].ID(), dsScalar)
	u3, _ := dS2.AddCall(dm4.ID(), symUse, []goir.TypeID{i64}, da[0].ID(), u2[0].ID())
	dSum := dS2.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, u3[0].ID(), dsScalar).ID()
	dS2.Set(goir.Ret(dSum))
	_ = p.AddFunc(fbDB)

	p.Freeze()

	var salt [32]byte
	facts := ipa.NewFactsFromSummaries([]*goir.RawSummary{{
		PkgPath: "example.com/coroundef",
		Funcs: []goir.FuncSummary{
			{Sym: "example.com/coroundef.Wait", LocalSuspend: true},
			{Sym: "example.com/coroundef.Use", LocalSuspend: true, Escape: goir.LocalEscape{NoEscapeParamMask: 1}},
			{Sym: "example.com/coroundef.SingleBodySunkDStack", DirectCalls: []string{"example.com/coroundef.Wait", "example.com/coroundef.Use"}},
			{Sym: "example.com/coroundef.DualBodyFullMergeSunkDStack", DirectCalls: []string{"example.com/coroundef.Wait", "example.com/coroundef.Use"}},
		},
	}}, salt)

	layouts := make(map[string]*FrameLayout)
	out, err := Lower(p, facts, Options{Mode: ModeStackless, Layouts: layouts})
	if err != nil {
		t.Fatalf("Lower failed (likely OpUndef reaching frame store): %v", err)
	}
	if err := out.Verify(); err != nil {
		t.Fatalf("out.Verify: %v", err)
	}

	countFrameAllocs := func(fn goir.Func) (allocs, ensures int) {
		for bi := range fn.NumBlocks() {
			b := fn.Block(ssa.BlockID(bi))
			for vi := range b.NumValues() {
				v := fn.Value(b.ValueID(vi))
				if v.Op() == goir.OpCoroAllocFrame {
					allocs++
				} else if v.Op() == goir.OpCall && out.Symbol(v.AuxSym()) == "__llgo.coro.ensureFrame" {
					ensures++
				}
			}
		}
		return allocs, ensures
	}

	checks := []struct {
		sym        string
		singleBody bool
		wantSites  int
	}{
		{"example.com/coroundef.SingleBodySunkDStack", true, 2},
		{"example.com/coroundef.DualBodyFullMergeSunkDStack", false, 3},
	}
	for _, tc := range checks {
		fl := layouts[tc.sym]
		if fl == nil {
			t.Fatalf("%s missing FrameLayout", tc.sym)
		}
		if len(fl.Sites) != tc.wantSites {
			t.Fatalf("%s sites = %d, want %d", tc.sym, len(fl.Sites), tc.wantSites)
		}
		if !fl.hasDStackAnchor {
			t.Fatalf("%s expected sunk dstackAnchor in FrameLayout", tc.sym)
		}
		meta, ok := out.CoroFrameMeta(tc.sym)
		if !ok || !meta.HasDStackAnchor {
			t.Fatalf("%s missing CoroFrameMeta.HasDStackAnchor: ok=%v meta=%+v", tc.sym, ok, meta)
		}
		isSB := strings.HasSuffix(meta.ResumeSym, "$sb$resume")
		if isSB != tc.singleBody {
			t.Fatalf("%s ResumeSym=%q singleBody=%v, want %v", tc.sym, meta.ResumeSym, isSB, tc.singleBody)
		}
		gotAllocs, gotEnsures := countFrameAllocs(out.Func(tc.sym))
		if tc.singleBody {
			if gotEnsures != 1 || gotAllocs != 0 {
				t.Fatalf("%s single-body shared suspend got alloc=%d ensureFrame=%d, want alloc=0 ensureFrame=1", tc.sym, gotAllocs, gotEnsures)
			}
		} else if gotAllocs != 1 {
			t.Fatalf("%s OpCoroAllocFrame count = %d, want 1 (fullMerge shared suspend)", tc.sym, gotAllocs)
		}
	}
}

// TestVerifyLoweredCoroFrameStoresRejectsUndefMutant is a negative mutant check
// proving verifyLoweredCoroFrameStores deterministically catches OpUndef routed
// through an OpPhi into a coroutine frame field store.
func TestVerifyLoweredCoroFrameStoresRejectsUndefMutant(t *testing.T) {
	p := goir.NewPackage("example.com/coromutant", 8, 8)
	uptrT := p.AddBasicType(goir.TypeUnsafePtr)
	uintptrT := p.AddBasicType(goir.TypeUintptr)
	i32T := p.AddBasicType(goir.TypeInt32)
	u32T := p.AddBasicType(goir.TypeUint32)
	boolT := p.AddBasicType(goir.TypeBool)
	frameT := p.AddStructType("coroFrame", []goir.FieldDesc{
		{Name: "child", TypeID: uptrT},
		{Name: "resume", TypeID: uintptrT},
		{Name: "state", TypeID: i32T},
		{Name: "flags", TypeID: u32T},
		{Name: "dstack", TypeID: uintptrT},
	})
	framePtrT := p.AddPointerType(frameT)
	ptrUintptrT := p.AddPointerType(uintptrT)

	fb := p.NewFuncBuilder("example.com/coromutant.Mutant", p.AddFuncType([]goir.TypeID{boolT, framePtrT, uintptrT}, nil, directive.CallConvGo, false))
	b0, bA, bB, bM := fb.NewBlock(), fb.NewBlock(), fb.NewBlock(), fb.NewBlock()
	b0.Set(goir.If(fb.Param(0), bA.BlockID(), bB.BlockID()))
	u := fb.AddUndef(bA.BlockID(), uintptrT)
	bA.Set(goir.Plain(bM.BlockID()))
	bB.Set(goir.Plain(bM.BlockID()))
	phi := fb.AddPhi(bM.BlockID(), uintptrT, u, fb.Param(2))
	slotAddr := bM.AddOp(goir.OpFieldAddr, ptrUintptrT, ssa.NoValue, 4, 0, 0, fb.Param(1)).ID()
	_, _ = bM.AddMemOp(goir.OpStore, fb.InitMem(), 0, 0, 0, nil, slotAddr, phi)
	bM.Set(goir.Ret())
	_ = p.AddFunc(fb)
	p.Freeze()

	if err := verifyLoweredCoroFrameStores(p.Func("example.com/coromutant.Mutant"), framePtrT); err == nil {
		t.Fatal("expected verifyLoweredCoroFrameStores to reject OpUndef routed through OpPhi into frame store")
	}
}
