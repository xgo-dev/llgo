package goir_test

import (
	"sync"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
)

func TestFuncFeaturesLazyCacheAndConcurrency(t *testing.T) {
	pkg := goir.NewPackage("example.com/feats", 8, 8)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	ptrI64 := pkg.AddPointerType(i64)
	sig := pkg.AddFuncType([]goir.TypeID{i64}, []goir.TypeID{i64}, directive.CallConvGo, false)

	// Pure arithmetic function: zero calls, allocs, checks, defers, suspend/coro ops.
	fbPure := pkg.NewFuncBuilder("example.com/feats.Pure", sig)
	b0 := fbPure.NewBlock()
	c1 := b0.AddConstInt(i64, 1)
	sum := b0.AddOp(goir.OpAdd, i64, 0, 0, 0, 0, fbPure.Param(0), c1.ID())
	b0.Set(goir.Ret(sum.ID()))
	pureFn := pkg.AddFunc(fbPure)

	// Function with stack alloc, load/store, direct call, and defer.
	calleeSig := pkg.AddFuncType(nil, nil, directive.CallConvGo, false)
	pkg.NewFunc("example.com/feats.Callee", calleeSig)
	symCallee := pkg.AddSymbol("example.com/feats.Callee")

	fbRich := pkg.NewFuncBuilder("example.com/feats.Rich", sig)
	rb0 := fbRich.NewBlock()
	m0 := fbRich.InitMem()
	allocRes, m1 := rb0.AddMemOp(goir.OpAlloc, m0, 0, 0, i64, []goir.TypeID{ptrI64})
	_, m2 := rb0.AddMemOp(goir.OpStore, m1.ID(), 0, 0, 0, nil, allocRes[0].ID(), fbRich.Param(0))
	_, m3 := rb0.AddCall(m2.ID(), symCallee, nil)
	loadRes, _ := rb0.AddMemOp(goir.OpLoad, m3.ID(), 0, 0, 0, []goir.TypeID{i64}, allocRes[0].ID())
	rb0.Set(goir.Ret(loadRes[0].ID()))
	richFn := pkg.AddFunc(fbRich)

	if err := pkg.VerifyAndFreeze(); err != nil {
		t.Fatalf("VerifyAndFreeze failed: %v", err)
	}

	if pureFn.Features() != 0 {
		t.Fatalf("Pure expected 0 features, got %#x", pureFn.Features())
	}
	wantRich := goir.FeatHasAllocSite | goir.FeatHasStackAlloc | goir.FeatHasCheckOrMem | goir.FeatHasDirectCall | goir.FeatHasSuspendOp
	if got := richFn.Features(); got != wantRich {
		t.Fatalf("Rich features = %#x, want %#x", got, wantRich)
	}
	if richFn.HasFeature(goir.FeatHasCoroOp | goir.FeatHasDefer | goir.FeatHasIfaceCall) {
		t.Fatalf("Rich unexpectedly set coro/defer/iface feature bits: %#x", richFn.Features())
	}

	// Concurrent reads across 16 goroutines under -race.
	var wg sync.WaitGroup
	wg.Add(16)
	for range 16 {
		go func() {
			defer wg.Done()
			if richFn.Features() != wantRich || pureFn.Features() != 0 {
				t.Errorf("concurrent Features mismatch")
			}
		}()
	}
	wg.Wait()

	// Derived clone rewriting OpAlloc -> OpHeapAlloc updates Features cleanly.
	derived := pkg.Derive()
	editFB := richFn.CloneInto(derived)
	editFB.Value(allocRes[0].ArgID(0)).Rewrite(goir.OpHeapAlloc, 0, false)
	editedFn := derived.ReplaceFunc(editFB)
	if err := derived.VerifyAndFreeze(); err != nil {
		t.Fatalf("derived VerifyAndFreeze failed: %v", err)
	}
	if editedFn.HasFeature(goir.FeatHasStackAlloc) {
		t.Fatalf("edited function after OpAlloc->OpHeapAlloc still reports FeatHasStackAlloc")
	}
	if !editedFn.HasFeature(goir.FeatHasAllocSite) {
		t.Fatalf("edited function missing FeatHasAllocSite")
	}
	if !richFn.HasFeature(goir.FeatHasStackAlloc) {
		t.Fatalf("parent frozen function feature cache mutated")
	}
}
