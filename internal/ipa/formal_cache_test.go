// Formal Verification (Group 2 - Production SliceHash, PlanKey & Open-World Propagation Spec):
//  1. Tests UNMODIFIED production ipa.PlanKey and (*ProgramFacts).ComputeSliceHash
//     directly against solved ProgramFacts (with ZERO wrapper hashing) across
//     devirt target behavior flip, mono->bi expansion, startup-flag-only reuse,
//     and PluginHostOpenWorld toggle.
//  2. Defines an executable Stage 3 Transitive Open-World Propagation & Devirt
//     Spec Vector for `app.F -> dep.G -> I.M` (so Phase 0 `ipa.Analyze` consumes
//     the exact same acceptance vector):
//     - Closed-world (sole non-suspending `impl.A.M`): `I.M` binds uniquely to
//     `impl.A.M` (`MonomorphicTarget() == ("impl.A.M", true)`), and BOTH `dep.G`
//     and `app.F` remain `MaySuspend=false, MaySafepoint=false`.
//     - Open-world (`PluginHostOpenWorld=true`):
//     (a) `MaySuspend=true` and `MaySafepoint=true` MUST propagate transitively
//     from `I.M` through `dep.G` ALL THE WAY BACK TO `app.F`, invalidating
//     BOTH `dep` and `app` via unmodified `ComputeSliceHash`; AND
//     (b) `I.M` MUST NOT expose an unconditional `MonomorphicTarget()` (nor
//     unconditional `BimorphicTargets()`) that would let Stage 4 bypass
//     later plugin-loaded implementations via static `OpCall`!
//     - Negative mutants:
//     * Mutant A: non-transitive marking of only direct interface callers (`app.F=false`).
//     * Mutant B: open-world keeps `MaySuspend`/`MaySafepoint` right on BOTH `dep.G`
//     and `app.F`, yet still exposes `I.M -> impl.A.M` via `MonomorphicTarget()`.
package ipa

import (
	"crypto/sha256"
	"fmt"
	"testing"

	"github.com/xgo-dev/llgo/internal/goir"
)

type ipaModelMutant uint8

const (
	ipaMutantNone ipaModelMutant = iota
	ipaMutantSkipTransitiveProp
	ipaMutantOpenWorldKeepsMonoTarget
)

// buildSolvedFacts runs a complete transitive fixed-point over summaries (matching
// the Stage 3 Analyze propagation contract) and computes per-package SliceHash
// using UNMODIFIED production (*ProgramFacts).ComputeSliceHash.
func buildSolvedFacts(
	summaries []*goir.RawSummary,
	opts PlanOptions,
	ifaceTargets map[string][]string,
	targetMaySuspend map[string]bool,
	targetMaySafepoint map[string]bool,
	mut ipaModelMutant,
) *ProgramFacts {
	pf := NewFactsFromSummaries(summaries, opts.BuildConfigSalt)
	pf.caps.PluginHostOpenWorld = opts.PluginHostOpenWorld

	sharedStdSet := make(map[string]bool, len(opts.KeepAllSafeStd))
	for _, sp := range opts.KeepAllSafeStd {
		sharedStdSet[sp] = true
		if pk, ok := pf.packages[sp]; ok {
			pk.KeepAllSafeStd = true
			pf.packages[sp] = pk
		}
	}

	for sym, susp := range targetMaySuspend {
		ff := pf.funcs[sym]
		ff.reachable = true
		ff.maySuspend = susp
		ff.maySafepoint = targetMaySafepoint[sym] || susp
		ff.noNormalSafepoint = !ff.maySafepoint
		pf.funcs[sym] = ff
	}

	if !opts.PluginHostOpenWorld || mut == ipaMutantOpenWorldKeepsMonoTarget {
		for slot, tgts := range ifaceTargets {
			var sf IfaceSlotFacts
			switch len(tgts) {
			case 1:
				sf.monoTarget = tgts[0]
			case 2:
				sf.hasBi = true
				sf.biTargets = [2]string{tgts[0], tgts[1]}
			}
			pf.ifaceSlots[slot] = sf
		}
	}

	skipTransitiveProp := mut == ipaMutantSkipTransitiveProp

	// Fixed-point propagation of MaySuspend / MaySafepoint across IfaceCallSlots
	// AND DirectCalls (single pass when skipTransitiveProp == true -> mutant!).
	for changed := true; changed; {
		changed = false
		for _, s := range summaries {
			isSharedStd := sharedStdSet[s.PkgPath]
			for _, f := range s.Funcs {
				ff := pf.funcs[f.Sym]
				origSusp, origSP := ff.maySuspend, ff.maySafepoint

				// Interface calls: under PluginHostOpenWorld OR inside a KeepAllSafeStd
				// shared-stdlib package, any interface slot is treated conservatively so
				// shared stdlib objects stay independent of entry-specific implementations!
				for _, sl := range f.IfaceCallSlots {
					if opts.PluginHostOpenWorld || isSharedStd {
						ff.maySuspend = true
						ff.maySafepoint = true
					} else {
						for _, tgt := range ifaceTargets[sl] {
							tf := pf.funcs[tgt]
							ff.maySuspend = ff.maySuspend || tf.maySuspend
							ff.maySafepoint = ff.maySafepoint || tf.maySafepoint
						}
					}
				}

				// Direct calls: propagate callee MaySuspend / MaySafepoint transitively!
				if !skipTransitiveProp {
					for _, callee := range f.DirectCalls {
						cf := pf.funcs[callee]
						ff.maySuspend = ff.maySuspend || cf.maySuspend
						ff.maySafepoint = ff.maySafepoint || cf.maySafepoint
					}
				}

				ff.noNormalSafepoint = !ff.maySafepoint
				if ff.maySuspend != origSusp || ff.maySafepoint != origSP {
					pf.funcs[f.Sym] = ff
					changed = true
				}
			}
		}
		if skipTransitiveProp {
			break
		}
	}

	// Recompute every package's SliceHash using UNMODIFIED production ComputeSliceHash!
	for _, s := range summaries {
		pf.pkgSliceHash[s.PkgPath] = pf.ComputeSliceHash(s, opts.BuildConfigSalt)
	}
	return pf
}

func consumerOutput(s *goir.RawSummary, pf *ProgramFacts) string {
	out := fmt.Sprintf("pkg=%s|allMT=%v", s.PkgPath, pf.ProgramCaps().NeedsAllMethodTables())
	for _, f := range s.Funcs {
		ff := pf.Func(f.Sym)
		out += fmt.Sprintf("|fn=%s(susp=%v,sp=%v)", f.Sym, ff.MaySuspend(), ff.MaySafepoint())
		for _, sl := range f.IfaceCallSlots {
			sf := pf.IfaceSlot(sl)
			mono, hasMono := sf.MonomorphicTarget()
			bi, hasBi := sf.BimorphicTargets()
			out += fmt.Sprintf("|slot=%s(mono=%v:%s(susp=%v),bi=%v:%v)",
				sl, hasMono, mono, pf.Func(mono).MaySuspend(), hasBi, bi)
		}
	}
	return out
}

// verifyPropagationVector is the reusable Stage 3 acceptance oracle that Phase 0
// `ipa.Analyze` MUST satisfy on the `app.F -> dep.G -> I.M` chain (checking both
// transitive MaySuspend/MaySafepoint facts AND interface devirtualization eligibility).
type expectedFuncProp struct {
	sym          string
	maySuspend   bool
	maySafepoint bool
}

type expectedIfaceSlot struct {
	slot     string
	wantMono bool
	monoSym  string
	wantBi   bool
}

func verifyPropagationVector(pf *ProgramFacts, wantAllMT bool, wantFuncs []expectedFuncProp, wantSlots []expectedIfaceSlot) error {
	if got := pf.ProgramCaps().NeedsAllMethodTables(); got != wantAllMT {
		return fmt.Errorf("NeedsAllMethodTables = %v, want %v", got, wantAllMT)
	}
	for _, w := range wantFuncs {
		ff := pf.Func(w.sym)
		if ff.MaySuspend() != w.maySuspend || ff.MaySafepoint() != w.maySafepoint {
			return fmt.Errorf("%s facts = (MaySuspend=%v, MaySafepoint=%v), want (%v, %v)",
				w.sym, ff.MaySuspend(), ff.MaySafepoint(), w.maySuspend, w.maySafepoint)
		}
	}
	for _, ws := range wantSlots {
		sf := pf.IfaceSlot(ws.slot)
		gotMonoSym, gotMono := sf.MonomorphicTarget()
		if gotMono != ws.wantMono || (ws.wantMono && gotMonoSym != ws.monoSym) {
			return fmt.Errorf("slot %s MonomorphicTarget() = (%q, %v), want (%q, %v)",
				ws.slot, gotMonoSym, gotMono, ws.monoSym, ws.wantMono)
		}
		_, gotBi := sf.BimorphicTargets()
		if gotBi != ws.wantBi {
			return fmt.Errorf("slot %s BimorphicTargets() ok = %v, want %v", ws.slot, gotBi, ws.wantBi)
		}
	}
	return nil
}

// TestFormalGroup2ProductionSliceHashDirectBinding exercises UNMODIFIED production
// ipa.PlanKey and (*ProgramFacts).ComputeSliceHash with ZERO wrapper hashing.
func TestFormalGroup2ProductionSliceHashDirectBinding(t *testing.T) {
	makeSummaries := func(entryUsesArgs bool, implASusp bool) ([]*goir.RawSummary, *goir.RawSummary) {
		var rtInit goir.RuntimeInitFlags
		if entryUsesArgs {
			rtInit |= goir.UsesArgs
		}
		entry := &goir.RawSummary{
			PkgPath: "app/a_test",
			Reach:   &goir.ReachSummary{ReachUses: goir.ReachUses{RuntimeInit: rtInit}},
			Funcs:   []goir.FuncSummary{{Sym: "app/a_test.TestA", DirectCalls: []string{"dep.Run"}}},
		}
		dep := &goir.RawSummary{
			PkgPath: "dep",
			Reach:   &goir.ReachSummary{InitPure: true},
			Funcs:   []goir.FuncSummary{{Sym: "dep.Run", IfaceCallSlots: []string{"I.M"}}},
		}
		impl := &goir.RawSummary{
			PkgPath: "impl",
			Reach:   &goir.ReachSummary{InitPure: true},
			Funcs: []goir.FuncSummary{
				{Sym: "impl.A.M", LocalSuspend: implASusp, LocalSafepoint: implASusp},
				{Sym: "impl.B.M", LocalSuspend: false, LocalSafepoint: false},
			},
		}
		return []*goir.RawSummary{entry, dep, impl}, dep
	}

	opts := PlanOptions{EntryID: "app/a_test", BuildConfigSalt: sha256.Sum256([]byte("salt-v1"))}

	sumsBase, depBase := makeSummaries(false, false)
	pfBase := buildSolvedFacts(sumsBase, opts, map[string][]string{"I.M": {"impl.A.M"}},
		map[string]bool{"impl.A.M": false}, map[string]bool{"impl.A.M": false}, ipaMutantNone)
	depHashBase := pfBase.SliceHash("dep")
	depOutBase := consumerOutput(depBase, pfBase)

	// 1. Same interface target name (impl.A.M), ONLY target MaySuspend flips false -> true!
	sumsSusp, depSusp := makeSummaries(false, true)
	pfSusp := buildSolvedFacts(sumsSusp, opts, map[string][]string{"I.M": {"impl.A.M"}},
		map[string]bool{"impl.A.M": true}, map[string]bool{"impl.A.M": true}, ipaMutantNone)
	if pfSusp.SliceHash("dep") == depHashBase {
		t.Fatal("unmodified ComputeSliceHash failed to invalidate dep when devirtualized target impl.A.M flipped MaySuspend")
	}
	if consumerOutput(depSusp, pfSusp) == depOutBase {
		t.Fatal("consumer output should reflect target MaySuspend change")
	}

	// 2. Interface target set expands from monomorphic -> bimorphic.
	pfBi := buildSolvedFacts(sumsBase, opts, map[string][]string{"I.M": {"impl.A.M", "impl.B.M"}},
		map[string]bool{"impl.A.M": false, "impl.B.M": false}, nil, ipaMutantNone)
	if pfBi.SliceHash("dep") == depHashBase {
		t.Fatal("unmodified ComputeSliceHash failed to invalidate dep when I.M changed from mono to bi")
	}

	// 3. Startup-flag-only change (UsesArgs=true): shared dep SliceHash stays identical.
	sumsArgs, depArgs := makeSummaries(true, false)
	pfArgs := buildSolvedFacts(sumsArgs, opts, map[string][]string{"I.M": {"impl.A.M"}},
		map[string]bool{"impl.A.M": false}, nil, ipaMutantNone)
	if pfArgs.SliceHash("dep") != depHashBase {
		t.Fatal("startup-flag-only change (UsesArgs) unnecessarily invalidated shared dependency SliceHash")
	}
	if consumerOutput(depArgs, pfArgs) != depOutBase {
		t.Fatal("shared dependency output unexpectedly differed on startup-flag-only change")
	}

	// 4. PluginHostOpenWorld toggle: PlanKey & unmodified SliceHash invalidate.
	optsPlugin := opts
	optsPlugin.PluginHostOpenWorld = true
	depsMap := map[string][32]byte{"dep": sumsBase[1].Digest(), "impl": sumsBase[2].Digest()}
	if PlanKey(depsMap, sumsBase[0].Digest(), opts) == PlanKey(depsMap, sumsBase[0].Digest(), optsPlugin) {
		t.Fatal("PlanKey failed to invalidate when PluginHostOpenWorld toggled")
	}
	pfOpen := buildSolvedFacts(sumsBase, optsPlugin, map[string][]string{"I.M": {"impl.A.M"}},
		map[string]bool{"impl.A.M": false}, nil, ipaMutantNone)
	if pfOpen.SliceHash("dep") == depHashBase {
		t.Fatal("unmodified ComputeSliceHash failed to invalidate dep when PluginHostOpenWorld toggled")
	}
}

// TestFormalGroup2OpenWorldTransitivePropagationSpec locks down the 3-function
// transitive propagation + devirtualization acceptance vector `app.F -> dep.G -> I.M`:
//   - Closed-world: `I.M` binds uniquely to `impl.A.M` (`MonomorphicTarget() == ("impl.A.M", true)`),
//     and both `dep.G` and `app.F` stay non-suspending.
//   - Open-world (`PluginHostOpenWorld=true`):
//     1. `MaySuspend` & `MaySafepoint` MUST propagate transitively through `dep.G`
//     all the way back to `app.F` (invalidating BOTH `dep` and `app` SliceHashes);
//     2. `I.M.MonomorphicTarget()` MUST return `("", false)` so Stage 4 cannot
//     rewrite `I.M` into an unconditional static `OpCall impl.A.M`!
//   - Rejects BOTH negative mutants:
//   - Mutant A: non-transitive marking (`dep.G=true, app.F=false`).
//   - Mutant B: open-world keeps `I.M.MonomorphicTarget() == ("impl.A.M", true)`
//     even though `dep.G` and `app.F` both have `MaySuspend=true, MaySafepoint=true`!
func TestFormalGroup2OpenWorldTransitivePropagationSpec(t *testing.T) {
	app := &goir.RawSummary{
		PkgPath: "app",
		Reach:   &goir.ReachSummary{InitPure: true},
		Funcs:   []goir.FuncSummary{{Sym: "app.F", DirectCalls: []string{"dep.G"}}},
	}
	dep := &goir.RawSummary{
		PkgPath: "dep",
		Reach:   &goir.ReachSummary{InitPure: true},
		Funcs:   []goir.FuncSummary{{Sym: "dep.G", IfaceCallSlots: []string{"I.M"}}},
	}
	impl := &goir.RawSummary{
		PkgPath: "impl",
		Reach:   &goir.ReachSummary{InitPure: true},
		Funcs:   []goir.FuncSummary{{Sym: "impl.A.M", LocalSuspend: false, LocalSafepoint: false}},
	}
	summaries := []*goir.RawSummary{app, dep, impl}
	targets := map[string][]string{"I.M": {"impl.A.M"}}
	salt := sha256.Sum256([]byte("open-world-prop-v1"))

	// Vector A: Closed-world (PluginHostOpenWorld=false) -> I.M uniquely binds to impl.A.M;
	// all three functions remain non-suspending.
	pfClosed := buildSolvedFacts(summaries, PlanOptions{
		EntryID:         "app",
		BuildConfigSalt: salt,
	}, targets, map[string]bool{"impl.A.M": false}, map[string]bool{"impl.A.M": false}, ipaMutantNone)
	if err := verifyPropagationVector(
		pfClosed,
		false,
		[]expectedFuncProp{
			{sym: "impl.A.M", maySuspend: false, maySafepoint: false},
			{sym: "dep.G", maySuspend: false, maySafepoint: false},
			{sym: "app.F", maySuspend: false, maySafepoint: false},
		},
		[]expectedIfaceSlot{
			{slot: "I.M", wantMono: true, monoSym: "impl.A.M", wantBi: false},
		},
	); err != nil {
		t.Fatalf("closed-world vector failed: %v", err)
	}

	// Vector B: Open-world plugin host (PluginHostOpenWorld=true) -> BOTH dep.G AND app.F
	// MUST receive MaySuspend=true, MaySafepoint=true, I.M MUST NOT expose an unconditional
	// MonomorphicTarget(), and BOTH SliceHashes MUST change!
	pfOpen := buildSolvedFacts(summaries, PlanOptions{
		EntryID:             "app",
		PluginHostOpenWorld: true,
		BuildConfigSalt:     salt,
	}, targets, map[string]bool{"impl.A.M": false}, map[string]bool{"impl.A.M": false}, ipaMutantNone)
	wantOpenFuncs := []expectedFuncProp{
		{sym: "impl.A.M", maySuspend: false, maySafepoint: false},
		{sym: "dep.G", maySuspend: true, maySafepoint: true},
		{sym: "app.F", maySuspend: true, maySafepoint: true},
	}
	wantOpenSlots := []expectedIfaceSlot{
		{slot: "I.M", wantMono: false, wantBi: false},
	}
	if err := verifyPropagationVector(pfOpen, true, wantOpenFuncs, wantOpenSlots); err != nil {
		t.Fatalf("open-world transitive propagation & devirt vector failed: %v", err)
	}
	if pfOpen.SliceHash("dep") == pfClosed.SliceHash("dep") {
		t.Fatal("open-world toggle failed to invalidate dep SliceHash")
	}
	if pfOpen.SliceHash("app") == pfClosed.SliceHash("app") {
		t.Fatal("open-world transitive propagation failed to invalidate app SliceHash")
	}

	// Negative Mutant A: non-transitive open-world marking (dep.G=true, app.F=false) MUST fail!
	pfNonTrans := buildSolvedFacts(summaries, PlanOptions{
		EntryID:             "app",
		PluginHostOpenWorld: true,
		BuildConfigSalt:     salt,
	}, targets, map[string]bool{"impl.A.M": false}, map[string]bool{"impl.A.M": false}, ipaMutantSkipTransitiveProp)
	if err := verifyPropagationVector(pfNonTrans, true, wantOpenFuncs, wantOpenSlots); err == nil {
		t.Fatal("propagation vector oracle failed to reject non-transitive open-world mutant (app.F.MaySuspend=false)")
	} else {
		t.Logf("Mutant A (non-transitive open-world) rejected cleanly: %v", err)
	}

	// Negative Mutant B: open-world has correct MaySuspend/MaySafepoint on BOTH dep.G and app.F,
	// yet still registers `impl.A.M` as I.M's unconditional MonomorphicTarget() -> MUST fail!
	pfUncondMono := buildSolvedFacts(summaries, PlanOptions{
		EntryID:             "app",
		PluginHostOpenWorld: true,
		BuildConfigSalt:     salt,
	}, targets, map[string]bool{"impl.A.M": false}, map[string]bool{"impl.A.M": false}, ipaMutantOpenWorldKeepsMonoTarget)
	if err := verifyPropagationVector(pfUncondMono, true, wantOpenFuncs, wantOpenSlots); err == nil {
		t.Fatal("propagation vector oracle failed to reject open-world unconditional MonomorphicTarget() mutant")
	} else {
		t.Logf("Mutant B (open-world unconditional MonomorphicTarget) rejected cleanly: %v", err)
	}
}

// TestFormalGroup2CrossPkgEscapeReadOnlyAndRetSlotSpec locks down llgo2's two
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
}

// TestFormalGroup2SharedStdlibDoubleEntryReuseSpec verifies NewGen's unified
// shared-stdlib de-specialization contract (`KeepAllSafeStd`):
//   - Two entries with DIFFERENT concrete interface implementations and reflect
//     usage (`entryA`: monomorphic non-suspending `impl.A.Read`, UsesReflect=false;
//     `entryB`: bimorphic `{impl.A.Read, suspending impl.B.Read}`, UsesReflect=true)
//     both import shared stdlib `std/io` (`KeepAllSafeStd: ["std/io"]`).
//   - `std/io` MUST produce the EXACT same `SliceHash` across both entries (so
//     its L3 `.o` is reused with 0 recompiles) AND expose identical conservative
//     facts via `IfaceSlotForPkg` / `FactoryMethodForPkg` / `NeedsAllMethodTablesForPkg`.
//   - Meanwhile, user packages `entryA` and `entryB` STILL receive their own
//     entry-specific closed-world devirtualization and method-table pruning!
func TestFormalGroup2SharedStdlibDoubleEntryReuseSpec(t *testing.T) {
	salt := sha256.Sum256([]byte("shared-stdlib-v1"))
	const slot = "io.Reader.Read"

	stdIO := &goir.RawSummary{
		PkgPath: "std/io",
		Reach:   &goir.ReachSummary{InitPure: true},
		Funcs:   []goir.FuncSummary{{Sym: "std/io.Copy", IfaceCallSlots: []string{slot}}},
	}
	entryA := &goir.RawSummary{
		PkgPath: "entryA",
		Reach:   &goir.ReachSummary{InitPure: true},
		Funcs:   []goir.FuncSummary{{Sym: "entryA.Main", DirectCalls: []string{"std/io.Copy"}, IfaceCallSlots: []string{slot}}},
	}
	entryB := &goir.RawSummary{
		PkgPath: "entryB",
		Reach:   &goir.ReachSummary{InitPure: true, ReachUses: goir.ReachUses{UsesReflect: true}},
		Funcs:   []goir.FuncSummary{{Sym: "entryB.Main", DirectCalls: []string{"std/io.Copy"}, IfaceCallSlots: []string{slot}}},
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

	pfA := buildSolvedFacts(
		[]*goir.RawSummary{entryA, stdIO, implA},
		PlanOptions{EntryID: "entryA", KeepAllSafeStd: []string{"std/io"}, BuildConfigSalt: salt},
		map[string][]string{slot: {"impl.A.Read"}},
		map[string]bool{"impl.A.Read": false},
		map[string]bool{"impl.A.Read": false},
		ipaMutantNone,
	)
	pfB := buildSolvedFacts(
		[]*goir.RawSummary{entryB, stdIO, implA, implB},
		PlanOptions{EntryID: "entryB", KeepAllSafeStd: []string{"std/io"}, BuildConfigSalt: salt},
		map[string][]string{slot: {"impl.A.Read", "impl.B.Read"}},
		map[string]bool{"impl.A.Read": false, "impl.B.Read": true},
		map[string]bool{"impl.A.Read": false, "impl.B.Read": true},
		ipaMutantNone,
	)

	// 1. Shared stdlib `std/io` gets the EXACT same SliceHash across entryA & entryB!
	if pfA.SliceHash("std/io") != pfB.SliceHash("std/io") {
		t.Fatalf("shared stdlib std/io SliceHash diverged across entries:\n  entryA=%x\n  entryB=%x",
			pfA.SliceHash("std/io"), pfB.SliceHash("std/io"))
	}
	// 2. Shared stdlib queries return conservative, entry-independent facts in BOTH entries.
	for name, pf := range map[string]*ProgramFacts{"entryA": pfA, "entryB": pfB} {
		if !pf.IsSharedStdPkg("std/io") {
			t.Fatalf("%s: expected std/io IsSharedStdPkg=true", name)
		}
		if _, hasMono := pf.IfaceSlotForPkg("std/io", slot).MonomorphicTarget(); hasMono {
			t.Fatalf("%s: shared std/io must not expose entry-specific MonomorphicTarget", name)
		}
		if _, hasBi := pf.IfaceSlotForPkg("std/io", slot).BimorphicTargets(); hasBi {
			t.Fatalf("%s: shared std/io must not expose entry-specific BimorphicTargets", name)
		}
		if !pf.NeedsAllMethodTablesForPkg("std/io") {
			t.Fatalf("%s: shared std/io must conservatively retain all method tables", name)
		}
		ff := pf.Func("std/io.Copy")
		if !ff.MaySuspend() || !ff.MaySafepoint() {
			t.Fatalf("%s: shared std/io.Copy must stay conservatively MaySuspend=true, MaySafepoint=true", name)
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
}
