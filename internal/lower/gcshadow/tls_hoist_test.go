package gcshadow_test

import (
	"testing"

	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower/gcshadow"
	"github.com/xgo-dev/llgo/internal/lower/liveness"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// TestSelectSharedTLSBlockDoesNotHoistAcrossDisjointColdBranches verifies that
// when a function has a TLS-free fast path, one cold branch with an existing
// runtime.tlsPtr() call, and a disjoint cold shadow-stack region, gcshadow
// keeps entry block b0 completely free of runtime.tlsPtr() instead of taking
// domLCA(pushBlock, existingTLSBlocks) and hoisting TLS onto the hot spine.
func TestSelectSharedTLSBlockDoesNotHoistAcrossDisjointColdBranches(t *testing.T) {
	cgu := lir.NewCGU("example.com/tlshoist", 8)
	ty := newTestCGUTypes(cgu, 8)
	i1T := cgu.AddType(lir.PhysI1, 1, 1)

	fn := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/tlshoist.FastPathDisjointCold",
		Linkage: lir.LinkExternal,
		Sig: lir.FuncSig{
			Params:  []lir.ParamSpec{{TypeID: ty.PtrT}, {TypeID: i1T}, {TypeID: i1T}},
			Results: []lir.TypeID{ty.PtrT},
		},
	})
	b0 := fn.AddBlock()
	bCheck2 := fn.AddBlock()
	bColdTLS := fn.AddBlock()
	bColdShadow := fn.AddBlock()
	bFastRet := fn.AddBlock()

	p0 := fn.AddValue(b0, lir.OpParam, ty.PtrT, 0, "p0")
	c1 := fn.AddValue(b0, lir.OpParam, i1T, 1, "c1")
	c2 := fn.AddValue(b0, lir.OpParam, i1T, 2, "c2")
	fn.SetBlock(b0, lir.BlockIf, []ssa.ValueID{c1}, []ssa.BlockID{bColdTLS, bCheck2})

	// Cold branch 1: existing tlsPtr() call (e.g. cold suspend check), no live GC roots across a safepoint.
	coldTLS := fn.AddValue(bColdTLS, lir.OpCall, ty.PtrT, 0, "runtime.tlsPtr")
	fn.Value(coldTLS).AddFlags(lir.FlagNoUnwind)
	susp := fn.AddValue(bColdTLS, lir.OpLoad, ty.PtrT, 8, "", coldTLS)
	fn.SetBlock(bColdTLS, lir.BlockRet, []ssa.ValueID{susp}, nil)

	fn.SetBlock(bCheck2, lir.BlockIf, []ssa.ValueID{c2}, []ssa.BlockID{bColdShadow, bFastRet})

	// Cold branch 2: safepoint with live GC root p0 (shadow region pushBlock = bColdShadow).
	spCall := fn.AddValue(bColdShadow, lir.OpCall, ty.VoidT, 0, "example.com/tlshoist.Slow")
	fn.Value(spCall).AddFlags(lir.FlagNoUnwind)
	fn.SetBlock(bColdShadow, lir.BlockRet, []ssa.ValueID{p0}, nil)

	// Hot fast return: touches neither TLS nor shadow stack.
	fn.SetBlock(bFastRet, lir.BlockRet, []ssa.ValueID{p0}, nil)

	in := gcshadow.Input{
		RootInput: liveness.RootInput{
			GCRoots:    map[ssa.ValueID]bool{p0: true},
			Safepoints: map[ssa.ValueID]bool{spCall: true},
		},
		TLSCalls: []ssa.ValueID{coldTLS},
	}
	if err := gcshadow.Apply(cgu, 0, ty, in, gc.GCModeCaps{NeedsShadowRoots: true}, nil); err != nil {
		t.Fatalf("gcshadow.Apply: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}

	got := cgu.Funcs[0]
	verifyShadowBalance(t, got, map[string]bool{"example.com/tlshoist.Slow": true})
	for _, hotBlk := range []ssa.BlockID{b0, bCheck2, bFastRet} {
		for _, bad := range []string{"runtime.tlsPtr", "runtime.gcPush", "runtime.gcPop"} {
			if blockHasCall(got, hotBlk, bad) {
				t.Fatalf("hot fast-path block %s unexpectedly contains %s", hotBlk, bad)
			}
		}
	}
	if n := countCallSym(got, "runtime.tlsPtr"); n != 2 {
		t.Fatalf("runtime.tlsPtr count = %d, want 2 (one local to each disjoint cold branch)", n)
	}
	if !blockHasCall(got, bColdTLS, "runtime.tlsPtr") || !blockHasCall(got, bColdShadow, "runtime.tlsPtr") {
		t.Fatalf("expected runtime.tlsPtr inside both bColdTLS and bColdShadow")
	}
}

// TestSelectSharedTLSBlockSharesDominatedColdTLS verifies that when a cold
// shadow region's pushBlock strictly dominates a nested existing tlsPtr() call,
// both share one runtime.tlsPtr() placed at pushBlock while keeping b0 clean.
func TestSelectSharedTLSBlockSharesDominatedColdTLS(t *testing.T) {
	cgu := lir.NewCGU("example.com/tlsshare", 8)
	ty := newTestCGUTypes(cgu, 8)
	i1T := cgu.AddType(lir.PhysI1, 1, 1)

	fn := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/tlsshare.DominatedColdTLS",
		Linkage: lir.LinkExternal,
		Sig: lir.FuncSig{
			Params:  []lir.ParamSpec{{TypeID: ty.PtrT}, {TypeID: i1T}, {TypeID: i1T}},
			Results: []lir.TypeID{ty.PtrT},
		},
	})
	b0 := fn.AddBlock()
	bFast := fn.AddBlock()
	bSlow := fn.AddBlock()
	bNestedTLS := fn.AddBlock()
	bSlowDone := fn.AddBlock()

	p0 := fn.AddValue(b0, lir.OpParam, ty.PtrT, 0, "p0")
	cSlow := fn.AddValue(b0, lir.OpParam, i1T, 1, "cSlow")
	cNested := fn.AddValue(b0, lir.OpParam, i1T, 2, "cNested")
	fn.SetBlock(b0, lir.BlockIf, []ssa.ValueID{cSlow}, []ssa.BlockID{bSlow, bFast})
	fn.SetBlock(bFast, lir.BlockRet, []ssa.ValueID{p0}, nil)

	spCall := fn.AddValue(bSlow, lir.OpCall, ty.VoidT, 0, "example.com/tlsshare.Slow")
	fn.Value(spCall).AddFlags(lir.FlagNoUnwind)
	fn.SetBlock(bSlow, lir.BlockIf, []ssa.ValueID{cNested}, []ssa.BlockID{bNestedTLS, bSlowDone})

	nestedTLS := fn.AddValue(bNestedTLS, lir.OpCall, ty.PtrT, 0, "runtime.tlsPtr")
	fn.Value(nestedTLS).AddFlags(lir.FlagNoUnwind)
	_ = fn.AddValue(bNestedTLS, lir.OpLoad, ty.PtrT, 8, "", nestedTLS)
	fn.SetBlock(bNestedTLS, lir.BlockPlain, nil, []ssa.BlockID{bSlowDone})

	fn.SetBlock(bSlowDone, lir.BlockRet, []ssa.ValueID{p0}, nil)

	in := gcshadow.Input{
		RootInput: liveness.RootInput{
			GCRoots:    map[ssa.ValueID]bool{p0: true},
			Safepoints: map[ssa.ValueID]bool{spCall: true},
		},
		TLSCalls: []ssa.ValueID{nestedTLS},
	}
	if err := gcshadow.Apply(cgu, 0, ty, in, gc.GCModeCaps{NeedsShadowRoots: true}, nil); err != nil {
		t.Fatalf("gcshadow.Apply: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}

	got := cgu.Funcs[0]
	verifyShadowBalance(t, got, map[string]bool{"example.com/tlsshare.Slow": true})
	if blockHasCall(got, b0, "runtime.tlsPtr") || blockHasCall(got, bFast, "runtime.tlsPtr") {
		t.Fatalf("hot path unexpectedly contains runtime.tlsPtr")
	}
	if n := countCallSym(got, "runtime.tlsPtr"); n != 1 {
		t.Fatalf("runtime.tlsPtr count = %d, want 1 (shared at dominated bSlow pushBlock)", n)
	}
	if !blockHasCall(got, bSlow, "runtime.tlsPtr") {
		t.Fatalf("expected shared runtime.tlsPtr in bSlow")
	}
}
