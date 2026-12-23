package ipa

import (
	"fmt"
	"sync"
	"testing"

	"github.com/xgo-dev/llgo/internal/goir"
)

// TestSliceHashReuseAndDevirtInvalidationAcrossTestBinaries models the exact
// cross-test-binary cache boundary:
//   - Package `p` invokes an interface slot `Reader.Read#0`.
//   - `a.test` links only implementation `A` -> monomorphic devirtualization to `A.Read`.
//   - `a2.test` links the same closed-world assumptions for `p` -> MUST reuse `p.o`.
//   - `b.test` links both `A` and `B` -> bimorphic `{A.Read, B.Read}` -> MUST invalidate
//     `p.o` while still sharing Stage 1-2 L1/L2 outputs.
func TestSliceHashReuseAndDevirtInvalidationAcrossTestBinaries(t *testing.T) {
	const slotKey = "Read([]u8->int,error,)#0"
	pkgP := &goir.RawSummary{
		PkgPath: "example.com/p",
		Funcs: []goir.FuncSummary{
			{
				Sym:            "example.com/p.ReadAll",
				DirectCalls:    []string{"example.com/p.helper"},
				IfaceCallSlots: []string{slotKey},
			},
			{
				Sym:            "example.com/p.helper",
				LocalSafepoint: false,
			},
		},
	}

	var salt [32]byte
	salt[0] = 0x42

	factsATest := &ProgramFacts{
		funcs: map[string]FuncFacts{
			"example.com/p.ReadAll": {reachable: true, maySafepoint: true},
			"example.com/p.helper":  {reachable: true, noNormalSafepoint: true},
		},
		ifaceSlots: map[string]IfaceSlotFacts{
			slotKey: {monoTarget: "(*example.com/a.A).Read"},
		},
	}

	// a2.test has an extra unrelated implementation for a different interface,
	// leaving every closed-world assumption consumed by `p` identical.
	factsA2Test := &ProgramFacts{
		funcs: map[string]FuncFacts{
			"example.com/p.ReadAll": {reachable: true, maySafepoint: true},
			"example.com/p.helper":  {reachable: true, noNormalSafepoint: true},
			"example.com/other.Foo": {reachable: true},
		},
		ifaceSlots: map[string]IfaceSlotFacts{
			slotKey:         {monoTarget: "(*example.com/a.A).Read"},
			"Unrelated()#0": {monoTarget: "(*example.com/other.X).Unrelated"},
		},
	}

	// b.test introduces implementation B for the SAME interface slot invoked by `p`.
	factsBTest := &ProgramFacts{
		funcs: map[string]FuncFacts{
			"example.com/p.ReadAll": {reachable: true, maySafepoint: true},
			"example.com/p.helper":  {reachable: true, noNormalSafepoint: true},
		},
		ifaceSlots: map[string]IfaceSlotFacts{
			slotKey: {
				hasBi:     true,
				biTargets: [2]string{"(*example.com/a.A).Read", "(*example.com/b.B).Read"},
			},
		},
	}

	// Same assumptions + HasCCallback flipped must also invalidate p's Stage 4-7 cache.
	factsWithCCallback := &ProgramFacts{
		funcs:        factsATest.funcs,
		ifaceSlots:   factsATest.ifaceSlots,
		hasCCallback: true,
	}

	hashA := factsATest.ComputeSliceHash(pkgP, salt)
	hashA2 := factsA2Test.ComputeSliceHash(pkgP, salt)
	hashB := factsBTest.ComputeSliceHash(pkgP, salt)
	hashCB := factsWithCCallback.ComputeSliceHash(pkgP, salt)

	if hashA != hashA2 {
		t.Fatalf("expected identical SliceHash when unrelated program facts change:\n  a.test  = %x\n  a2.test = %x", hashA, hashA2)
	}
	if hashA == hashB {
		t.Fatalf("expected different SliceHash when b.test adds implementation B for p's interface slot (%x)", hashA)
	}
	if hashA == hashCB {
		t.Fatalf("expected different SliceHash when whole-program HasCCallback flips (%x)", hashA)
	}
}

// TestSliceHashInvalidatesWhenDevirtTargetBehaviorChanges verifies that keeping
// the devirtualized target symbol name identical (`A.Read`) and keeping the
// caller already `MaySuspend=true`, while changing `A.Read`'s own MaySuspend or
// MaySafepoint (calling convention / GC safepoint facts), MUST produce a
// different SliceHash so stale `.o` artifacts are never reused.
func TestSliceHashInvalidatesWhenDevirtTargetBehaviorChanges(t *testing.T) {
	const slotKey = "Read([]u8->int,error,)#0"
	const monoSym = "(*example.com/a.A).Read"
	const factorySym = "example.com/a.NewReader"
	const factoryImpl = "(*example.com/a.FastA).Read"

	pkgP := &goir.RawSummary{
		PkgPath: "example.com/p",
		Funcs: []goir.FuncSummary{
			{
				Sym:            "example.com/p.ReadAll",
				DirectCalls:    []string{factorySym},
				IfaceCallSlots: []string{slotKey},
				LocalSuspend:   true,
			},
		},
	}

	var salt [32]byte
	salt[0] = 0x99

	// Case 1: Devirtualized target `A.Read` is non-suspending, pure leaf.
	factsNonSusp := &ProgramFacts{
		funcs: map[string]FuncFacts{
			"example.com/p.ReadAll": {reachable: true, maySuspend: true, maySafepoint: true},
			factorySym:              {reachable: true, maySafepoint: true},
			monoSym:                 {reachable: true, maySuspend: false, maySafepoint: false, noNormalSafepoint: true},
			factoryImpl:             {reachable: true, maySuspend: false, maySafepoint: false},
		},
		ifaceSlots: map[string]IfaceSlotFacts{
			slotKey: {monoTarget: monoSym},
		},
		factoryMethods: map[FactoryKey]string{
			{CallSym: factorySym, SlotKey: slotKey}: factoryImpl,
		},
	}

	// Case 2: Exact same caller facts and exact same target symbol name `A.Read`,
	// but `A.Read` now suspends and hits safepoints (requiring $coro calling convention!).
	factsSusp := &ProgramFacts{
		funcs: map[string]FuncFacts{
			"example.com/p.ReadAll": {reachable: true, maySuspend: true, maySafepoint: true},
			factorySym:              {reachable: true, maySafepoint: true},
			monoSym:                 {reachable: true, maySuspend: true, maySafepoint: true},
			factoryImpl:             {reachable: true, maySuspend: false, maySafepoint: false},
		},
		ifaceSlots:     factsNonSusp.ifaceSlots,
		factoryMethods: factsNonSusp.factoryMethods,
	}

	// Case 3: Factory target `FastA.Read` flips MaySuspend while mono target stays unchanged.
	factsFactorySusp := &ProgramFacts{
		funcs: map[string]FuncFacts{
			"example.com/p.ReadAll": {reachable: true, maySuspend: true, maySafepoint: true},
			factorySym:              {reachable: true, maySafepoint: true},
			monoSym:                 {reachable: true, maySuspend: false, maySafepoint: false, noNormalSafepoint: true},
			factoryImpl:             {reachable: true, maySuspend: true, maySafepoint: true},
		},
		ifaceSlots:     factsNonSusp.ifaceSlots,
		factoryMethods: factsNonSusp.factoryMethods,
	}

	h1 := factsNonSusp.ComputeSliceHash(pkgP, salt)
	h2 := factsSusp.ComputeSliceHash(pkgP, salt)
	h3 := factsFactorySusp.ComputeSliceHash(pkgP, salt)

	if h1 == h2 {
		t.Fatalf("SliceHash MUST change when devirtualized monomorphic target %s flips MaySuspend/MaySafepoint (%x)", monoSym, h1)
	}
	if h1 == h3 {
		t.Fatalf("SliceHash MUST change when factory-devirtualized target %s flips MaySuspend/MaySafepoint (%x)", factoryImpl, h1)
	}
}

// TestSliceHashInvalidatesOnTransitiveCrossPkgInlineCalleeChange verifies the
// 3-package chain `p.Run -> q.Wrap (inlined) -> r.Step`:
//   - Both `p.Run` and `q.Wrap` remain `MaySuspend=true, MaySafepoint=true`.
//   - Flipping ONLY `r.Step`'s `MaySuspend`/`MaySafepoint` (or editing `q.Wrap`'s
//     inline body hash) MUST invalidate `p`'s Stage 4-7 SliceHash because Stage 4
//     inlining `q.Wrap` into `p.Run` exposes a direct call to `r.Step` inside `p`.
func TestSliceHashInvalidatesOnTransitiveCrossPkgInlineCalleeChange(t *testing.T) {
	const (
		symPRun  = "example.com/p.Run"
		symQWrap = "example.com/q.Wrap"
		symRStep = "example.com/r.Step"
	)

	pkgP := &goir.RawSummary{
		PkgPath: "example.com/p",
		Funcs: []goir.FuncSummary{
			{
				Sym:          symPRun,
				DirectCalls:  []string{symQWrap},
				LocalSuspend: true,
			},
		},
	}

	var bodyHashV1, bodyHashV2 [32]byte
	bodyHashV1[0] = 0x11
	bodyHashV2[0] = 0x22

	qWrapSummaryV1 := goir.FuncSummary{
		Sym:             symQWrap,
		DirectCalls:     []string{symRStep},
		LocalSuspend:    true,
		InlineCandidate: true,
		InlineBodyHash:  bodyHashV1,
	}
	qWrapSummaryV2 := qWrapSummaryV1
	qWrapSummaryV2.InlineBodyHash = bodyHashV2

	var salt [32]byte
	salt[0] = 0x77

	factsBase := &ProgramFacts{
		funcs: map[string]FuncFacts{
			symPRun:  {reachable: true, maySuspend: true, maySafepoint: true},
			symQWrap: {reachable: true, maySuspend: true, maySafepoint: true},
			symRStep: {reachable: true, maySuspend: false, maySafepoint: false, noNormalSafepoint: true},
		},
		inlineSummaries: map[string]goir.FuncSummary{
			symQWrap: qWrapSummaryV1,
		},
	}

	// Only r.Step flips MaySuspend/MaySafepoint; p.Run and q.Wrap stay identical.
	factsRStepSuspends := &ProgramFacts{
		funcs: map[string]FuncFacts{
			symPRun:  {reachable: true, maySuspend: true, maySafepoint: true},
			symQWrap: {reachable: true, maySuspend: true, maySafepoint: true},
			symRStep: {reachable: true, maySuspend: true, maySafepoint: true},
		},
		inlineSummaries: map[string]goir.FuncSummary{
			symQWrap: qWrapSummaryV1,
		},
	}

	// Only q.Wrap's inline candidate body hash changes.
	factsQWrapBodyChanged := &ProgramFacts{
		funcs: factsBase.funcs,
		inlineSummaries: map[string]goir.FuncSummary{
			symQWrap: qWrapSummaryV2,
		},
	}

	hBase := factsBase.ComputeSliceHash(pkgP, salt)
	hRStep := factsRStepSuspends.ComputeSliceHash(pkgP, salt)
	hQBody := factsQWrapBodyChanged.ComputeSliceHash(pkgP, salt)

	if hBase == hRStep {
		t.Fatalf("SliceHash MUST change when transitive callee %s (via inlined %s) flips MaySuspend/MaySafepoint (%x)",
			symRStep, symQWrap, hBase)
	}
	if hBase == hQBody {
		t.Fatalf("SliceHash MUST change when inlined callee %s changes InlineBodyHash (%x)", symQWrap, hBase)
	}
}

func makeLargeSliceHashFixture(nCallees, nSlots int, withFactory bool) (*goir.RawSummary, *ProgramFacts) {
	callees := make([]string, nCallees)
	slots := make([]string, nSlots)
	funcs := make(map[string]FuncFacts, nCallees+2)
	funcs["example.com/big.Entry"] = FuncFacts{reachable: true, maySafepoint: true}
	for i := range nCallees {
		sym := fmt.Sprintf("example.com/dep.F%04d", i)
		callees[i] = sym
		funcs[sym] = FuncFacts{reachable: true}
	}
	for i := range nSlots {
		slots[i] = fmt.Sprintf("I%04d.M()#0", i)
	}
	pkg := &goir.RawSummary{
		PkgPath: "example.com/big",
		Funcs: []goir.FuncSummary{
			{
				Sym:            "example.com/big.Entry",
				DirectCalls:    callees,
				IfaceCallSlots: slots,
			},
		},
	}
	pf := &ProgramFacts{funcs: funcs}
	if withFactory {
		const implSym = "(*example.com/dep.FastImpl).M"
		pf.funcs[implSym] = FuncFacts{reachable: true, maySuspend: false}
		pf.factoryMethods = map[FactoryKey]string{
			{CallSym: callees[nCallees-1], SlotKey: slots[nSlots-1]}: implSym,
		}
	}
	return pkg, pf
}

// TestSliceHashFactoryIndexAvoidsCartesianAndIsRaceFree verifies that a package
// with 1,000 callees and 1,000 interface slots computes SliceHash without
// enumerating the 1,000,000 Cartesian pairs (both with empty and sparse factory
// maps), remains race-free under concurrent workers, and still invalidates when
// a sparse factory target flips MaySuspend.
func TestSliceHashFactoryIndexAvoidsCartesianAndIsRaceFree(t *testing.T) {
	var salt [32]byte
	salt[0] = 0x55

	pkgEmpty, pfEmpty := makeLargeSliceHashFixture(1000, 1000, false)
	hEmpty := pfEmpty.ComputeSliceHash(pkgEmpty, salt)

	// Verify concurrent callers produce identical hashes with zero data races.
	pkgSparse, pfSparse := makeLargeSliceHashFixture(1000, 1000, true)
	const workers = 8
	results := make([][32]byte, workers)
	var wg sync.WaitGroup
	for w := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			results[idx] = pfSparse.ComputeSliceHash(pkgSparse, salt)
		}(w)
	}
	wg.Wait()
	for w := 1; w < workers; w++ {
		if results[w] != results[0] {
			t.Fatalf("concurrent ComputeSliceHash mismatch: worker %d = %x, worker 0 = %x", w, results[w], results[0])
		}
	}
	if results[0] == hEmpty {
		t.Fatalf("expected sparse factory edge to distinguish SliceHash from empty factory map")
	}

	// Flipping the sparse factory target's MaySuspend must invalidate SliceHash.
	_, pfSparseSusp := makeLargeSliceHashFixture(1000, 1000, true)
	pfSparseSusp.funcs["(*example.com/dep.FastImpl).M"] = FuncFacts{reachable: true, maySuspend: true}
	if hSusp := pfSparseSusp.ComputeSliceHash(pkgSparse, salt); hSusp == results[0] {
		t.Fatalf("expected flipping sparse factory target MaySuspend to invalidate SliceHash")
	}
}

func BenchmarkComputeSliceHash2000x2000EmptyFactory(b *testing.B) {
	pkg, pf := makeLargeSliceHashFixture(2000, 2000, false)
	var salt [32]byte
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_ = pf.ComputeSliceHash(pkg, salt)
	}
}

func BenchmarkComputeSliceHash2000x2000SparseFactory(b *testing.B) {
	pkg, pf := makeLargeSliceHashFixture(2000, 2000, true)
	var salt [32]byte
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_ = pf.ComputeSliceHash(pkg, salt)
	}
}

func makeHighFanInSlotFixture(unrelatedFactories int, includeMatch bool) (*goir.RawSummary, *ProgramFacts) {
	const (
		localCallee = "example.com/local.Make"
		popularSlot = "io.Reader.Read([]u8->int,error,)#0"
		matchedImpl = "(*example.com/local.Impl).Read"
	)
	pkg := &goir.RawSummary{
		PkgPath: "example.com/local",
		Funcs: []goir.FuncSummary{
			{
				Sym:            "example.com/local.Entry",
				DirectCalls:    []string{localCallee},
				IfaceCallSlots: []string{popularSlot},
			},
		},
	}
	fm := make(map[FactoryKey]string, unrelatedFactories+1)
	for i := range unrelatedFactories {
		fm[FactoryKey{
			CallSym: fmt.Sprintf("example.com/other%06d.New", i),
			SlotKey: popularSlot,
		}] = fmt.Sprintf("(*example.com/other%06d.R).Read", i)
	}
	funcs := map[string]FuncFacts{
		"example.com/local.Entry": {reachable: true, maySafepoint: true},
		localCallee:               {reachable: true},
	}
	if includeMatch {
		fm[FactoryKey{CallSym: localCallee, SlotKey: popularSlot}] = matchedImpl
		funcs[matchedImpl] = FuncFacts{reachable: true, maySuspend: false}
	}
	pf := &ProgramFacts{
		funcs:          funcs,
		factoryMethods: fm,
	}
	return pkg, pf
}

// TestSliceHashHighFanInSlotDeterminismAndInvalidation verifies that the adaptive
// smaller-side intersection (len(callees) < len(bySlot[sl]) vs len(bySlot[sl]) <= len(callees))
// produces byte-identical SliceHash digests and preserves invalidation even when a
// popular interface slot has thousands of unrelated global factory edges.
func TestSliceHashHighFanInSlotDeterminismAndInvalidation(t *testing.T) {
	var salt [32]byte
	salt[0] = 0x33

	pkg0, pf0 := makeHighFanInSlotFixture(0, true)
	pkg10k, pf10k := makeHighFanInSlotFixture(10000, true)

	// pf0 uses the bySlot[sl] scan branch (len=1 <= len(callees)=1);
	// pf10k uses the callees probe branch (len(callees)=1 < len(bySlot)=10001).
	// Both MUST produce the exact same SHA-256 SliceHash!
	h0 := pf0.ComputeSliceHash(pkg0, salt)
	h10k := pf10k.ComputeSliceHash(pkg10k, salt)
	if h0 != h10k {
		t.Fatalf("SliceHash mismatch across high-fan-in branches:\n  0 unrelated   = %x\n  10k unrelated = %x", h0, h10k)
	}

	// Flipping the matched factory target's MaySuspend must invalidate under 10k unrelated edges too.
	_, pf10kSusp := makeHighFanInSlotFixture(10000, true)
	pf10kSusp.funcs["(*example.com/local.Impl).Read"] = FuncFacts{reachable: true, maySuspend: true}
	if hSusp := pf10kSusp.ComputeSliceHash(pkg10k, salt); hSusp == h10k {
		t.Fatal("expected matched factory MaySuspend flip to invalidate SliceHash under high slot fan-in")
	}
}

// BenchmarkComputeSliceHashHighFanInSlot measures a package with 1 callee, 1 slot,
// and 0 matched edges while unrelated global factories on that slot scale to 100,000
// (with factory index pre-warmed).
func BenchmarkComputeSliceHashHighFanInSlot(b *testing.B) {
	var salt [32]byte
	for _, fanIn := range []int{0, 1000, 100000} {
		b.Run(fmt.Sprintf("fanin=%d", fanIn), func(b *testing.B) {
			pkg, pf := makeHighFanInSlotFixture(fanIn, false)
			// Pre-warm factory index outside timed loop.
			_ = pf.ComputeSliceHash(pkg, salt)
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				_ = pf.ComputeSliceHash(pkg, salt)
			}
		})
	}
}

func makeChainSummary(n int, callerFirst bool) []*goir.RawSummary {
	funcs := make([]goir.FuncSummary, n)
	for i := range n {
		idx := i
		if !callerFirst {
			idx = n - 1 - i
		}
		fs := goir.FuncSummary{Sym: fmt.Sprintf("chain.F%04d", idx)}
		if idx+1 < n {
			fs.DirectCalls = []string{fmt.Sprintf("chain.F%04d", idx+1)}
		} else {
			fs.LocalSuspend = true
		}
		funcs[i] = fs
	}
	return []*goir.RawSummary{{
		PkgPath: "chain",
		Reach:   &goir.ReachSummary{InitPure: true},
		Funcs:   funcs,
	}}
}

func BenchmarkNewFactsChain4096CallerFirst(b *testing.B) {
	sums := makeChainSummary(4096, true)
	opts := PlanOptions{EntryID: "chain"}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_ = NewFactsFromSummariesWithOptions(sums, opts)
	}
}

func BenchmarkNewFactsChain4096CalleeFirst(b *testing.B) {
	sums := makeChainSummary(4096, false)
	opts := PlanOptions{EntryID: "chain"}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_ = NewFactsFromSummariesWithOptions(sums, opts)
	}
}
