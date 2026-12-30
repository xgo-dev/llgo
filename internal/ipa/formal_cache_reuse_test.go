package ipa

import (
	"crypto/sha256"
	"testing"

	"github.com/xgo-dev/llgo/internal/goir"
)

// TestFormalGroup2CrossPkgEscapeReadOnlyAndRetSlotSpec locks down two
// cross-package escape precision contracts for non-inlined callees:
//  1. ReadOnlyParamMask: distinguishes read-only consumption of `[]byte(s)`
//     (enabling zero-copy string->[]byte conversion) from potentially mutating calls;
//  2. RetSlotParamMasks: distinguishes which return slot in a multi-return call
//     `(ptr, err)` carries a parameter pointer.
//
// Both facts MUST participate in L2 RawSummary.Digest() and caller SliceHash
// while leaving unrelated packages' SliceHash untouched.
func TestFormalGroup2CrossPkgEscapeReadOnlyAndRetSlotSpec(t *testing.T) {
	salt := sha256.Sum256([]byte("escape-precision-v1"))

	makeSummaries := func(readOnly bool, retSlots []uint64) []*goir.RawSummary {
		var roMask uint64
		if readOnly {
			roMask = 1 << 0
		}
		app := &goir.RawSummary{
			PkgPath: "app",
			Reach:   &goir.ReachSummary{InitPure: true},
			Funcs: []goir.FuncSummary{
				{Sym: "app.UseBytes", DirectCalls: []string{"dep.InspectBytes"}},
				{Sym: "app.UseMultiRet", DirectCalls: []string{"dep.SplitPair"}},
			},
		}
		unrelated := &goir.RawSummary{
			PkgPath: "unrelated",
			Reach:   &goir.ReachSummary{InitPure: true},
			Funcs:   []goir.FuncSummary{{Sym: "unrelated.Helper"}},
		}
		dep := &goir.RawSummary{
			PkgPath: "dep",
			Reach:   &goir.ReachSummary{InitPure: true},
			Funcs: []goir.FuncSummary{
				{
					Sym: "dep.InspectBytes", // non-inlined callee consuming []byte(s)
					Escape: goir.LocalEscape{
						NoEscapeParamMask: 1 << 0,
						ReadOnlyParamMask: roMask,
					},
				},
				{
					Sym: "dep.SplitPair", // non-inlined callee returning (*T, error)
					Escape: goir.LocalEscape{
						RetSlotParamMasks: retSlots,
					},
				},
			},
		}
		return []*goir.RawSummary{app, unrelated, dep}
	}

	sRO := makeSummaries(true, []uint64{1 << 0, 0})
	sRW := makeSummaries(false, []uint64{1 << 0, 0})
	sSlot1 := makeSummaries(true, []uint64{0, 1 << 0})
	sTrailingZero := makeSummaries(true, []uint64{1 << 0, 0, 0})

	// Canonical normalization: trailing zero return-slot masks MUST NOT alter RawSummary.Digest or SliceHash!
	if sRO[2].Digest() != sTrailingZero[2].Digest() {
		t.Fatal("trailing zero RetSlotParamMasks altered RawSummary.Digest")
	}

	pfRO := NewFactsFromSummaries(sRO, salt)
	pfRW := NewFactsFromSummaries(sRW, salt)
	pfSlot1 := NewFactsFromSummaries(sSlot1, salt)
	pfTrailingZero := NewFactsFromSummaries(sTrailingZero, salt)

	if pfRO.SliceHash("app") != pfTrailingZero.SliceHash("app") {
		t.Fatal("trailing zero RetSlotParamMasks altered caller SliceHash")
	}

	// Case 1: ReadOnlyParamMask contract & caller SliceHash invalidation.
	escRO := pfRO.Func("dep.InspectBytes").Escape()
	if escRO.ParamEscapes(0) || !escRO.ParamReadOnly(0) {
		t.Fatalf("dep.InspectBytes read-only facts = (escapes=%v, readOnly=%v), want (false, true)",
			escRO.ParamEscapes(0), escRO.ParamReadOnly(0))
	}
	escRW := pfRW.Func("dep.InspectBytes").Escape()
	if escRW.ParamReadOnly(0) {
		t.Fatal("dep.InspectBytes mutating variant unexpectedly reported ParamReadOnly(0)=true")
	}
	if sRO[2].Digest() == sRW[2].Digest() {
		t.Fatal("flipping ReadOnlyParamMask failed to change dep RawSummary.Digest")
	}
	if pfRO.SliceHash("app") == pfRW.SliceHash("app") {
		t.Fatal("flipping ReadOnlyParamMask on non-inlined callee failed to invalidate caller app SliceHash")
	}
	if pfRO.SliceHash("unrelated") != pfRW.SliceHash("unrelated") {
		t.Fatal("flipping dep ReadOnlyParamMask unnecessarily invalidated unrelated package SliceHash")
	}

	// Case 2: RetSlotParamMasks per-return-slot contract & caller SliceHash invalidation.
	escPair0 := pfRO.Func("dep.SplitPair").Escape()
	if !escPair0.ParamAliasesReturn(0) || !escPair0.ParamAliasesReturnSlot(0, 0) || escPair0.ParamAliasesReturnSlot(0, 1) {
		t.Fatalf("dep.SplitPair slot0 facts = (any=%v, slot0=%v, slot1=%v), want (true, true, false)",
			escPair0.ParamAliasesReturn(0), escPair0.ParamAliasesReturnSlot(0, 0), escPair0.ParamAliasesReturnSlot(0, 1))
	}
	escPair1 := pfSlot1.Func("dep.SplitPair").Escape()
	if !escPair1.ParamAliasesReturn(0) || escPair1.ParamAliasesReturnSlot(0, 0) || !escPair1.ParamAliasesReturnSlot(0, 1) {
		t.Fatalf("dep.SplitPair slot1 facts = (any=%v, slot0=%v, slot1=%v), want (true, false, true)",
			escPair1.ParamAliasesReturn(0), escPair1.ParamAliasesReturnSlot(0, 0), escPair1.ParamAliasesReturnSlot(0, 1))
	}
	if sRO[2].Digest() == sSlot1[2].Digest() {
		t.Fatal("changing RetSlotParamMasks slot failed to change dep RawSummary.Digest")
	}
	if pfRO.SliceHash("app") == pfSlot1.SliceHash("app") {
		t.Fatal("changing RetSlotParamMasks on non-inlined callee failed to invalidate caller app SliceHash")
	}
	if pfRO.SliceHash("unrelated") != pfSlot1.SliceHash("unrelated") {
		t.Fatal("changing dep RetSlotParamMasks unnecessarily invalidated unrelated package SliceHash")
	}

	// Case 3: Coarse-only RetAliasParamMask (no per-slot precision) MUST conservatively
	// report ParamAliasesReturnSlot(paramIdx, retSlot) == true for every non-negative
	// return slot so callers never drop escaping pointers from legacy/coarse summaries.
	t.Run("CoarseRetAliasFallbackAndMixedParams", func(t *testing.T) {
		coarseDep := &goir.RawSummary{
			PkgPath: "dep",
			Reach:   &goir.ReachSummary{InitPure: true},
			Funcs: []goir.FuncSummary{
				{
					Sym: "dep.CoarsePair",
					Escape: goir.LocalEscape{
						RetAliasParamMask: 1 << 0, // coarse only: RetSlotParamMasks is nil
					},
				},
				{
					Sym: "dep.MixedPair",
					Escape: goir.LocalEscape{
						// param 0 has exact slot 0; param 1 has coarse-only return alias bit.
						RetAliasParamMask: (1 << 0) | (1 << 1),
						RetSlotParamMasks: []uint64{1 << 0, 0},
					},
				},
			},
		}
		exactDep := &goir.RawSummary{
			PkgPath: "dep",
			Reach:   &goir.ReachSummary{InitPure: true},
			Funcs: []goir.FuncSummary{
				{
					Sym: "dep.CoarsePair",
					Escape: goir.LocalEscape{
						RetAliasParamMask: 1 << 0,
						RetSlotParamMasks: []uint64{1 << 0, 0},
					},
				},
				coarseDep.Funcs[1],
			},
		}
		caller := &goir.RawSummary{
			PkgPath: "app",
			Reach:   &goir.ReachSummary{InitPure: true},
			Funcs:   []goir.FuncSummary{{Sym: "app.CallCoarse", DirectCalls: []string{"dep.CoarsePair", "dep.MixedPair"}}},
		}

		pfCoarse := NewFactsFromSummaries([]*goir.RawSummary{caller, coarseDep}, salt)
		pfExact := NewFactsFromSummaries([]*goir.RawSummary{caller, exactDep}, salt)

		esc := pfCoarse.Func("dep.CoarsePair").Escape()
		if !esc.ParamAliasesReturn(0) || esc.HasExactReturnSlots(0) {
			t.Fatalf("coarse param 0: ParamAliasesReturn=%v, HasExactReturnSlots=%v, want (true, false)",
				esc.ParamAliasesReturn(0), esc.HasExactReturnSlots(0))
		}
		if !esc.ParamAliasesReturnSlot(0, 0) || !esc.ParamAliasesReturnSlot(0, 1) || esc.ParamAliasesReturnSlot(0, -1) {
			t.Fatalf("coarse param 0 slots = (slot0=%v, slot1=%v, slotNeg=%v), want (true, true, false)",
				esc.ParamAliasesReturnSlot(0, 0), esc.ParamAliasesReturnSlot(0, 1), esc.ParamAliasesReturnSlot(0, -1))
		}
		if esc.ParamAliasesReturn(1) || !esc.HasExactReturnSlots(1) || esc.ParamAliasesReturnSlot(1, 0) || esc.ParamAliasesReturnSlot(1, 1) {
			t.Fatalf("unaliased param 1 unexpectedly aliased a return slot: any=%v exact=%v s0=%v s1=%v",
				esc.ParamAliasesReturn(1), esc.HasExactReturnSlots(1), esc.ParamAliasesReturnSlot(1, 0), esc.ParamAliasesReturnSlot(1, 1))
		}
		if esc.HasExactReturnSlots(64) || !esc.ParamAliasesReturn(64) ||
			!esc.ParamAliasesReturnSlot(64, 0) || esc.ParamAliasesReturnSlot(64, -1) || !esc.ParamEscapes(64) {
			t.Fatalf("out-of-range param 64 contract mismatch: exact=%v anyRet=%v slot0=%v slotNeg=%v esc=%v",
				esc.HasExactReturnSlots(64), esc.ParamAliasesReturn(64),
				esc.ParamAliasesReturnSlot(64, 0), esc.ParamAliasesReturnSlot(64, -1), esc.ParamEscapes(64))
		}

		mixed := pfCoarse.Func("dep.MixedPair").Escape()
		if !mixed.HasExactReturnSlots(0) || !mixed.ParamAliasesReturnSlot(0, 0) || mixed.ParamAliasesReturnSlot(0, 1) {
			t.Fatalf("mixed param 0 (exact) mismatch: exact=%v s0=%v s1=%v",
				mixed.HasExactReturnSlots(0), mixed.ParamAliasesReturnSlot(0, 0), mixed.ParamAliasesReturnSlot(0, 1))
		}
		if mixed.HasExactReturnSlots(1) || !mixed.ParamAliasesReturnSlot(1, 0) || !mixed.ParamAliasesReturnSlot(1, 1) {
			t.Fatalf("mixed param 1 (coarse) mismatch: exact=%v s0=%v s1=%v",
				mixed.HasExactReturnSlots(1), mixed.ParamAliasesReturnSlot(1, 0), mixed.ParamAliasesReturnSlot(1, 1))
		}

		// Refining a coarse summary into exact per-slot masks MUST invalidate Digest and caller SliceHash.
		if coarseDep.Digest() == exactDep.Digest() {
			t.Fatal("refining coarse RetAliasParamMask to exact RetSlotParamMasks failed to change Digest")
		}
		if pfCoarse.SliceHash("app") == pfExact.SliceHash("app") {
			t.Fatal("refining coarse RetAliasParamMask to exact RetSlotParamMasks failed to invalidate caller SliceHash")
		}
	})

	// Case 4: ProgramFacts.InlineCandidate MUST deep-clone Escape.RetSlotParamMasks
	// (alongside DirectCalls/IfaceCallSlots/DataRefs) so caller mutations cannot
	// corrupt frozen ProgramFacts state or diverge from Func(sym).Escape().
	t.Run("InlineCandidateSliceIsolation", func(t *testing.T) {
		dep := &goir.RawSummary{
			PkgPath: "dep",
			Reach:   &goir.ReachSummary{InitPure: true},
			Funcs: []goir.FuncSummary{
				{
					Sym:             "dep.InlinePair",
					DirectCalls:     []string{"dep.Helper"},
					InlineCandidate: true,
					InlineBodyHash:  sha256.Sum256([]byte("inline-pair-body")),
					Escape: goir.LocalEscape{
						RetAliasParamMask: 1 << 0,
						RetSlotParamMasks: []uint64{1 << 0, 0},
					},
				},
			},
		}
		pf := NewFactsFromSummaries([]*goir.RawSummary{dep}, salt)

		cand1, ok := pf.InlineCandidate("dep.InlinePair")
		if !ok {
			t.Fatal("expected dep.InlinePair to be registered as an InlineCandidate")
		}
		cand1.Escape.RetSlotParamMasks[0] = 1 << 5
		cand1.DirectCalls[0] = "dep.Corrupted"

		cand2, ok := pf.InlineCandidate("dep.InlinePair")
		if !ok {
			t.Fatal("second InlineCandidate lookup failed")
		}
		if cand2.Escape.RetSlotParamMasks[0] != 1<<0 {
			t.Fatalf("InlineCandidate leaked mutable RetSlotParamMasks slice: got %#x, want %#x",
				cand2.Escape.RetSlotParamMasks[0], uint64(1<<0))
		}
		if cand2.DirectCalls[0] != "dep.Helper" {
			t.Fatalf("InlineCandidate leaked mutable DirectCalls slice: got %q", cand2.DirectCalls[0])
		}
		esc := pf.Func("dep.InlinePair").Escape()
		if !esc.ParamAliasesReturnSlot(0, 0) || esc.ParamAliasesReturnSlot(5, 0) {
			t.Fatal("mutating InlineCandidate affected Func().Escape() consistency")
		}
	})
}

// TestFormalGroup2SharedStdlibDoubleEntryReuseSpec verifies LLGo's unified
// shared-stdlib de-specialization contract (`KeepAllSafeStd`) and its exact
// soundness boundary:
//  1. Full shared dependency closure (`KeepAllSafeStd: ["std/http", "std/io"]`):
//     Two entries with different concrete interface implementations and reflect
//     usage (`entryA`: mono non-suspending `impl.A.Read`, UsesReflect=false;
//     `entryB`: bi `{impl.A.Read, suspending impl.B.Read}`, UsesReflect=true)
//     share BOTH `std/http` and `std/io`. Because every direct callee of
//     `std/http` provides identical entry-independent call facts, BOTH `std/http`
//     and `std/io` produce identical `SliceHash`es across both entries (0 L3
//     recompiles) while `entryA` and `entryB` retain entry-specific closed-world
//     devirtualization and method-table pruning.
//  2. Partial shared set (`KeepAllSafeStd: ["std/http"]` only, `std/io` NOT shared):
//     When `std/http.Serve` directly calls non-shared `std/io.Copy`, flipping
//     `std/io.Copy` from non-suspending (`entryA`) to suspending (`entryB`) MUST
//     invalidate `std/http`'s `SliceHash` so `std/http` never reuses a non-`$coro`
//     call sequence against a suspending callee.
func TestFormalGroup2SharedStdlibDoubleEntryReuseSpec(t *testing.T) {
	salt := sha256.Sum256([]byte("shared-stdlib-v1"))
	const slot = "io.Reader.Read"

	stdHTTP := &goir.RawSummary{
		PkgPath: "std/http",
		Reach:   &goir.ReachSummary{InitPure: true},
		Funcs:   []goir.FuncSummary{{Sym: "std/http.Serve", DirectCalls: []string{"std/io.Copy"}}},
	}
	stdIO := &goir.RawSummary{
		PkgPath: "std/io",
		Reach:   &goir.ReachSummary{InitPure: true},
		Funcs:   []goir.FuncSummary{{Sym: "std/io.Copy", IfaceCallSlots: []string{slot}}},
	}
	entryA := &goir.RawSummary{
		PkgPath: "entryA",
		Reach:   &goir.ReachSummary{InitPure: true},
		Funcs:   []goir.FuncSummary{{Sym: "entryA.Main", DirectCalls: []string{"std/http.Serve"}, IfaceCallSlots: []string{slot}}},
	}
	entryB := &goir.RawSummary{
		PkgPath: "entryB",
		Reach:   &goir.ReachSummary{InitPure: true, ReachUses: goir.ReachUses{UsesReflect: true}},
		Funcs:   []goir.FuncSummary{{Sym: "entryB.Main", DirectCalls: []string{"std/http.Serve"}, IfaceCallSlots: []string{slot}}},
	}
	implA := &goir.RawSummary{
		PkgPath: "implA",
		Reach:   &goir.ReachSummary{InitPure: true},
		Funcs:   []goir.FuncSummary{{Sym: "impl.A.Read", LocalSuspend: false, LocalSafepoint: false}},
	}
	implB := &goir.RawSummary{
		PkgPath: "implB",
		Reach:   &goir.ReachSummary{InitPure: true},
		Funcs:   []goir.FuncSummary{{Sym: "impl.B.Read", LocalSuspend: true, LocalSafepoint: true}},
	}

	t.Run("FullSharedClosureReusesAllSharedStdPackages", func(t *testing.T) {
		keep := []string{"std/http", "std/io"}
		pfA := buildSolvedFacts(
			[]*goir.RawSummary{entryA, stdHTTP, stdIO, implA},
			PlanOptions{EntryID: "entryA", KeepAllSafeStd: keep, BuildConfigSalt: salt},
			map[string][]string{slot: {"impl.A.Read"}},
			map[string]bool{"impl.A.Read": false},
			map[string]bool{"impl.A.Read": false},
			ipaMutantNone,
		)
		pfB := buildSolvedFacts(
			[]*goir.RawSummary{entryB, stdHTTP, stdIO, implA, implB},
			PlanOptions{EntryID: "entryB", KeepAllSafeStd: keep, BuildConfigSalt: salt},
			map[string][]string{slot: {"impl.A.Read", "impl.B.Read"}},
			map[string]bool{"impl.A.Read": false, "impl.B.Read": true},
			map[string]bool{"impl.A.Read": false, "impl.B.Read": true},
			ipaMutantNone,
		)

		// 1. Both std/io AND std/http get the EXACT same SliceHash across entryA & entryB!
		for _, pkg := range keep {
			if pfA.SliceHash(pkg) != pfB.SliceHash(pkg) {
				t.Fatalf("full-closure shared stdlib %s SliceHash diverged across entries:\n  entryA=%x\n  entryB=%x",
					pkg, pfA.SliceHash(pkg), pfB.SliceHash(pkg))
			}
		}
		// 2. Shared stdlib queries return conservative, entry-independent facts in BOTH entries.
		for name, pf := range map[string]*ProgramFacts{"entryA": pfA, "entryB": pfB} {
			for _, pkg := range keep {
				if !pf.IsSharedStdPkg(pkg) {
					t.Fatalf("%s: expected %s IsSharedStdPkg=true", name, pkg)
				}
				if _, hasMono := pf.IfaceSlotForPkg(pkg, slot).MonomorphicTarget(); hasMono {
					t.Fatalf("%s: shared %s must not expose entry-specific MonomorphicTarget", name, pkg)
				}
				if _, hasBi := pf.IfaceSlotForPkg(pkg, slot).BimorphicTargets(); hasBi {
					t.Fatalf("%s: shared %s must not expose entry-specific BimorphicTargets", name, pkg)
				}
				if !pf.NeedsAllMethodTablesForPkg(pkg) {
					t.Fatalf("%s: shared %s must conservatively retain all method tables", name, pkg)
				}
			}
			for _, sym := range []string{"std/io.Copy", "std/http.Serve"} {
				ff := pf.Func(sym)
				if !ff.MaySuspend() || !ff.MaySafepoint() {
					t.Fatalf("%s: full-closure shared %s must stay conservatively MaySuspend=true, MaySafepoint=true", name, sym)
				}
			}
		}
		// 3. User entries STILL retain their own entry-specific closed-world optimizations!
		if mono, ok := pfA.IfaceSlotForPkg("entryA", slot).MonomorphicTarget(); !ok || mono != "impl.A.Read" {
			t.Fatalf("entryA user package lost closed-world monomorphic devirt: (%q, %v)", mono, ok)
		}
		if pfA.NeedsAllMethodTablesForPkg("entryA") {
			t.Fatal("entryA user package should prune method tables when UsesReflect=false")
		}
		if _, ok := pfB.IfaceSlotForPkg("entryB", slot).BimorphicTargets(); !ok {
			t.Fatal("entryB user package expected bimorphic targets for io.Reader.Read")
		}
		if !pfB.NeedsAllMethodTablesForPkg("entryB") {
			t.Fatal("entryB user package expected NeedsAllMethodTables=true when UsesReflect=true")
		}
	})

	t.Run("PartialSharedSetInvalidatesWhenNonSharedCalleeFlips", func(t *testing.T) {
		// Only std/http is marked shared; its direct callee std/io is NOT shared!
		keep := []string{"std/http"}
		pfA := buildSolvedFacts(
			[]*goir.RawSummary{entryA, stdHTTP, stdIO, implA},
			PlanOptions{EntryID: "entryA", KeepAllSafeStd: keep, BuildConfigSalt: salt},
			map[string][]string{slot: {"impl.A.Read"}},
			map[string]bool{"impl.A.Read": false},
			map[string]bool{"impl.A.Read": false},
			ipaMutantNone,
		)
		pfB := buildSolvedFacts(
			[]*goir.RawSummary{entryB, stdHTTP, stdIO, implA, implB},
			PlanOptions{EntryID: "entryB", KeepAllSafeStd: keep, BuildConfigSalt: salt},
			map[string][]string{slot: {"impl.A.Read", "impl.B.Read"}},
			map[string]bool{"impl.A.Read": false, "impl.B.Read": true},
			map[string]bool{"impl.A.Read": false, "impl.B.Read": true},
			ipaMutantNone,
		)

		if pfA.Func("std/io.Copy").MaySuspend() || !pfB.Func("std/io.Copy").MaySuspend() {
			t.Fatalf("expected non-shared std/io.Copy to flip MaySuspend false->true (got A=%v, B=%v)",
				pfA.Func("std/io.Copy").MaySuspend(), pfB.Func("std/io.Copy").MaySuspend())
		}
		if pfA.Func("std/http.Serve").MaySuspend() || !pfB.Func("std/http.Serve").MaySuspend() {
			t.Fatalf("expected std/http.Serve to reflect non-shared callee flip (got A=%v, B=%v)",
				pfA.Func("std/http.Serve").MaySuspend(), pfB.Func("std/http.Serve").MaySuspend())
		}
		if pfA.SliceHash("std/http") == pfB.SliceHash("std/http") {
			t.Fatal("partially-shared std/http MUST invalidate SliceHash when non-shared direct callee std/io.Copy flips MaySuspend")
		}
	})

	t.Run("SharedPkgInvalidatesOnWholeProgramHasCCallbackFlip", func(t *testing.T) {
		// Even a zero-outgoing-edge shared stdlib package invalidates its SliceHash
		// when whole-program HasCCallback changes across entries (part of SliceHash inputs).
		stdPure := &goir.RawSummary{
			PkgPath: "std/pure",
			Reach:   &goir.ReachSummary{InitPure: true},
			Funcs:   []goir.FuncSummary{{Sym: "std/pure.Add"}},
		}
		entryNoCB := &goir.RawSummary{
			PkgPath:      "entryNoCB",
			Reach:        &goir.ReachSummary{InitPure: true},
			Funcs:        []goir.FuncSummary{{Sym: "entryNoCB.Main", DirectCalls: []string{"std/pure.Add"}}},
			HasCCallback: false,
		}
		entryWithCB := &goir.RawSummary{
			PkgPath:      "entryWithCB",
			Reach:        &goir.ReachSummary{InitPure: true},
			Funcs:        []goir.FuncSummary{{Sym: "entryWithCB.Main", DirectCalls: []string{"std/pure.Add"}}},
			HasCCallback: true,
		}
		pfNoCB := NewFactsFromSummariesWithOptions([]*goir.RawSummary{entryNoCB, stdPure}, PlanOptions{
			EntryID:         "entryNoCB",
			KeepAllSafeStd:  []string{"std/pure"},
			BuildConfigSalt: salt,
		})
		pfWithCB := NewFactsFromSummariesWithOptions([]*goir.RawSummary{entryWithCB, stdPure}, PlanOptions{
			EntryID:         "entryWithCB",
			KeepAllSafeStd:  []string{"std/pure"},
			BuildConfigSalt: salt,
		})
		if pfNoCB.SliceHash("std/pure") == pfWithCB.SliceHash("std/pure") {
			t.Fatal("shared std/pure SliceHash must invalidate when whole-program HasCCallback flips")
		}
	})

	t.Run("SharedPkgInvariantAcrossDynamicIfaceMethodToggle", func(t *testing.T) {
		stdIO := &goir.RawSummary{
			PkgPath: "std/io",
			Reach:   &goir.ReachSummary{InitPure: true},
			Funcs:   []goir.FuncSummary{{Sym: "std/io.Copy", IfaceCallSlots: []string{"io.Reader.Read"}}},
		}
		entryClosed := &goir.RawSummary{
			PkgPath: "entryClosed",
			Reach:   &goir.ReachSummary{InitPure: true},
			Funcs:   []goir.FuncSummary{{Sym: "entryClosed.Main", IsRoot: true, DirectCalls: []string{"std/io.Copy"}}},
		}
		entryDyn := &goir.RawSummary{
			PkgPath: "entryDyn",
			Reach:   &goir.ReachSummary{InitPure: true},
			Funcs: []goir.FuncSummary{{
				Sym:                    "entryDyn.Main",
				IsRoot:                 true,
				DirectCalls:            []string{"std/io.Copy"},
				UsesDynamicIfaceMethod: true,
			}},
		}
		pfClosed := Analyze([]*goir.RawSummary{entryClosed, stdIO}, PlanOptions{
			EntryID:         "entryClosed",
			KeepAllSafeStd:  []string{"std/io"},
			BuildConfigSalt: salt,
		})
		pfDyn := Analyze([]*goir.RawSummary{entryDyn, stdIO}, PlanOptions{
			EntryID:         "entryDyn",
			KeepAllSafeStd:  []string{"std/io"},
			BuildConfigSalt: salt,
		})
		if !pfClosed.UsesDynamicIfaceMethodForPkg("std/io") || !pfDyn.UsesDynamicIfaceMethodForPkg("std/io") {
			t.Fatal("shared std/io must always report UsesDynamicIfaceMethodForPkg=true")
		}
		if pfClosed.UsesDynamicIfaceMethodForPkg("entryClosed") || !pfDyn.UsesDynamicIfaceMethodForPkg("entryDyn") {
			t.Fatal("non-shared entry packages must track whole-program UsesDynamicIfaceMethod")
		}
		if pfClosed.SliceHash("std/io") != pfDyn.SliceHash("std/io") {
			t.Fatal("shared std/io SliceHash must remain reusable across UsesDynamicIfaceMethod toggle")
		}
	})

	t.Run("SharedPkgPrefersSharedGenericInstantiation", func(t *testing.T) {
		genSym := "slices.Sorted[string]"
		genSummary := goir.FuncSummary{
			Sym:           genSym,
			ParamCallMask: 1,
		}
		stdTesting := &goir.RawSummary{
			PkgPath: "testing",
			Reach:   &goir.ReachSummary{InitPure: true},
			Funcs: []goir.FuncSummary{
				{Sym: "testing.Run", DirectCalls: []string{genSym}},
				genSummary,
			},
		}
		// Package path sorts lexicographically before "testing" (just like
		// github.com/xgo-dev/llgo/test/std/slices) and also emits the same
		// linkonce generic instantiation.
		entryWithoutGen := &goir.RawSummary{
			PkgPath: "a/entry_plain",
			Reach:   &goir.ReachSummary{InitPure: true},
			Funcs:   []goir.FuncSummary{{Sym: "a/entry_plain.Main", IsRoot: true, DirectCalls: []string{"testing.Run"}}},
		}
		entryWithGen := &goir.RawSummary{
			PkgPath: "a/entry_gen",
			Reach:   &goir.ReachSummary{InitPure: true},
			Funcs: []goir.FuncSummary{
				{Sym: "a/entry_gen.Main", IsRoot: true, DirectCalls: []string{"testing.Run", genSym}},
				genSummary,
			},
		}
		pfPlain := Analyze([]*goir.RawSummary{entryWithoutGen, stdTesting}, PlanOptions{
			EntryID:         "a/entry_plain",
			KeepAllSafeStd:  []string{"testing"},
			BuildConfigSalt: salt,
		})
		pfGen := Analyze([]*goir.RawSummary{entryWithGen, stdTesting}, PlanOptions{
			EntryID:         "a/entry_gen",
			KeepAllSafeStd:  []string{"testing"},
			BuildConfigSalt: salt,
		})
		if pfPlain.SliceHash("testing") != pfGen.SliceHash("testing") {
			t.Fatal("shared testing SliceHash must not diverge when an entry package also instantiates the same generic function")
		}
	})
}
