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
	skipTransitiveProp := mut == ipaMutantSkipTransitiveProp

	// Seed initial per-package and local facts with unresolvedIfaceConservative=false
	// because this RTA test solver resolves closed-world ifaceTargets below (while
	// still seeding PluginHostOpenWorld and KeepAllSafeStd interface slots conservatively).
	pf := seedFactsFromSummaries(summaries, opts, false)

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

	// Fixed-point propagation of MaySuspend / MaySafepoint across IfaceCallSlots
	// AND DirectCalls (reusing production pf.propagateDirectCalls except under the
	// explicit non-transitive mutant).
	for changed := true; changed; {
		changed = false
		for _, s := range summaries {
			isSharedStd := sharedStdSet[s.PkgPath]
			for _, f := range s.Funcs {
				ff := pf.funcs[f.Sym]
				origSusp, origSP := ff.maySuspend, ff.maySafepoint

				// Interface calls: under PluginHostOpenWorld OR inside a KeepAllSafeStd
				// shared-stdlib package, any interface slot is treated conservatively so
				// shared stdlib objects stay independent of entry-specific implementations.
				for _, sl := range f.IfaceCallSlots {
					if opts.PluginHostOpenWorld || isSharedStd {
						ff.maySuspend = true
						ff.maySafepoint = true
					} else {
						for _, tgt := range ifaceTargets[sl] {
							tf := pf.Func(tgt)
							ff.maySuspend = ff.maySuspend || tf.maySuspend
							ff.maySafepoint = ff.maySafepoint || tf.maySafepoint
						}
					}
				}

				if ff.maySuspend != origSusp || ff.maySafepoint != origSP {
					ff.noNormalSafepoint = !ff.maySafepoint && f.IsLocallyPureLeaf()
					pf.funcs[f.Sym] = ff
					changed = true
				}
			}
		}
		if skipTransitiveProp {
			break
		}
		if pf.propagateDirectCalls(summaries) {
			changed = true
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

// TestFormalGroup2ProductionTransitivePropagationSpec directly exercises the
// UNWRAPPED production constructor NewFactsFromSummariesWithOptions (zero test
// fixed-point helper) to guarantee that transitive MaySuspend / MaySafepoint
// propagation along DirectCalls works in production for:
//  1. Shared-stdlib chains (`app.Run -> io.Wrap -> io.Leaf -> I.M`, KeepAllSafeStd: ["io"]);
//  2. Open-world plugin host chains (`app.F -> dep.G -> I.M`, PluginHostOpenWorld: true);
//  3. Local-suspend leaf chains (`app.Top -> mid.Bridge -> leaf.Park`).
func TestFormalGroup2ProductionTransitivePropagationSpec(t *testing.T) {
	salt := sha256.Sum256([]byte("prod-transitive-prop-v1"))

	t.Run("SharedStdlibChainViaProductionConstructor", func(t *testing.T) {
		app := &goir.RawSummary{
			PkgPath: "app",
			Reach:   &goir.ReachSummary{InitPure: true},
			Funcs: []goir.FuncSummary{
				{Sym: "app.Run", DirectCalls: []string{"io.Wrap"}},
				{Sym: "app.PureLeaf"},
			},
		}
		stdIO := &goir.RawSummary{
			PkgPath: "io",
			Reach:   &goir.ReachSummary{InitPure: true},
			Funcs: []goir.FuncSummary{
				{Sym: "io.Wrap", DirectCalls: []string{"io.Leaf"}},
				{Sym: "io.Leaf", IfaceCallSlots: []string{"I.M"}},
			},
		}
		pf := NewFactsFromSummariesWithOptions([]*goir.RawSummary{app, stdIO}, PlanOptions{
			EntryID:         "app",
			KeepAllSafeStd:  []string{"io"},
			BuildConfigSalt: salt,
		})
		for _, sym := range []string{"io.Leaf", "io.Wrap", "app.Run"} {
			ff := pf.Func(sym)
			if !ff.MaySuspend() || !ff.MaySafepoint() || ff.IsPureLeaf() {
				t.Fatalf("production NewFactsFromSummariesWithOptions %s = (susp=%v, sp=%v, leaf=%v), want (true, true, false)",
					sym, ff.MaySuspend(), ff.MaySafepoint(), ff.IsPureLeaf())
			}
		}
		leaf := pf.Func("app.PureLeaf")
		if leaf.MaySuspend() || leaf.MaySafepoint() || !leaf.IsPureLeaf() {
			t.Fatalf("unrelated app.PureLeaf = (susp=%v, sp=%v, leaf=%v), want (false, false, true)",
				leaf.MaySuspend(), leaf.MaySafepoint(), leaf.IsPureLeaf())
		}
	})

	t.Run("OpenWorldPluginChainViaProductionConstructor", func(t *testing.T) {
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
		sums := []*goir.RawSummary{app, dep}
		pfClosed := NewFactsFromSummariesWithOptions(sums, PlanOptions{
			EntryID:         "app",
			BuildConfigSalt: salt,
		})
		pfOpen := NewFactsFromSummariesWithOptions(sums, PlanOptions{
			EntryID:             "app",
			PluginHostOpenWorld: true,
			BuildConfigSalt:     salt,
		})
		if err := verifyPropagationVector(
			pfOpen,
			true,
			[]expectedFuncProp{
				{sym: "dep.G", maySuspend: true, maySafepoint: true},
				{sym: "app.F", maySuspend: true, maySafepoint: true},
			},
			[]expectedIfaceSlot{
				{slot: "I.M", wantMono: false, wantBi: false},
			},
		); err != nil {
			t.Fatalf("production open-world propagation failed: %v", err)
		}
		if pfOpen.SliceHash("dep") == pfClosed.SliceHash("dep") {
			t.Fatal("production open-world toggle failed to invalidate dep SliceHash")
		}
		if pfOpen.SliceHash("app") == pfClosed.SliceHash("app") {
			t.Fatal("production open-world transitive propagation failed to invalidate app SliceHash")
		}
	})

	t.Run("DirectLocalSuspendChainViaProductionConstructor", func(t *testing.T) {
		app := &goir.RawSummary{
			PkgPath: "app",
			Reach:   &goir.ReachSummary{InitPure: true},
			Funcs:   []goir.FuncSummary{{Sym: "app.Top", DirectCalls: []string{"mid.Bridge"}}},
		}
		mid := &goir.RawSummary{
			PkgPath: "mid",
			Reach:   &goir.ReachSummary{InitPure: true},
			Funcs:   []goir.FuncSummary{{Sym: "mid.Bridge", DirectCalls: []string{"leaf.Park"}}},
		}
		leaf := &goir.RawSummary{
			PkgPath: "leaf",
			Reach:   &goir.ReachSummary{InitPure: true},
			Funcs:   []goir.FuncSummary{{Sym: "leaf.Park", LocalSuspend: true}},
		}
		pf := NewFactsFromSummariesWithOptions([]*goir.RawSummary{app, mid, leaf}, PlanOptions{
			EntryID:         "app",
			BuildConfigSalt: salt,
		})
		for _, sym := range []string{"leaf.Park", "mid.Bridge", "app.Top"} {
			ff := pf.Func(sym)
			if !ff.MaySuspend() || !ff.MaySafepoint() || ff.IsPureLeaf() {
				t.Fatalf("%s = (susp=%v, sp=%v, leaf=%v), want (true, true, false)",
					sym, ff.MaySuspend(), ff.MaySafepoint(), ff.IsPureLeaf())
			}
		}
	})

	t.Run("UnknownDirectCalleeConservativePropagation", func(t *testing.T) {
		// app.Top -> app.Caller calls BOTH known pure leaf app.Pure AND missing
		// ext.Unknown (no RawSummary in summaries). Call-site lookup Func(sym),
		// reverse-edge propagation, and ComputeSliceHash MUST share the exact
		// same conservative unknownFuncFacts fallback:
		//   - app.Caller, app.Top, ext.Unknown -> (MaySuspend=true, MaySafepoint=true, IsPureLeaf=false)
		//   - app.Pure                         -> (MaySuspend=false, MaySafepoint=false, IsPureLeaf=true)
		//   - Providing a pure-leaf summary for ext.Unknown later MUST update
		//     ext.Unknown & app.Caller facts and invalidate app's SliceHash!
		app := &goir.RawSummary{
			PkgPath: "app",
			Reach:   &goir.ReachSummary{InitPure: true},
			Funcs: []goir.FuncSummary{
				{Sym: "app.Top", DirectCalls: []string{"app.Caller"}},
				{Sym: "app.Caller", DirectCalls: []string{"app.Pure", "ext.Unknown"}},
				{Sym: "app.Pure"},
			},
		}
		pf := NewFactsFromSummariesWithOptions([]*goir.RawSummary{app}, PlanOptions{
			EntryID:         "app",
			BuildConfigSalt: salt,
		})
		for _, sym := range []string{"app.Caller", "app.Top", "ext.Unknown"} {
			ff := pf.Func(sym)
			if !ff.MaySuspend() || !ff.MaySafepoint() || ff.IsPureLeaf() {
				t.Fatalf("unknown direct callee %s = (susp=%v, sp=%v, leaf=%v), want (true, true, false)",
					sym, ff.MaySuspend(), ff.MaySafepoint(), ff.IsPureLeaf())
			}
		}
		unkEsc := pf.Func("ext.Unknown").Escape()
		if unkEsc.Known() || !unkEsc.ParamEscapes(0) || unkEsc.ParamReadOnly(0) ||
			unkEsc.HasExactReturnSlots(0) || !unkEsc.ParamAliasesReturn(0) ||
			!unkEsc.ParamAliasesReturnSlot(0, 0) || !unkEsc.ParamAliasesReturnSlot(0, 1) ||
			unkEsc.ParamAliasesReturnSlot(0, -1) || !unkEsc.EnvFieldEscapes(0) {
			t.Fatalf("unknown callee ext.Unknown escape must be conservatively unknown: known=%v esc=%v ro=%v exact=%v anyRet=%v slot0=%v slot1=%v",
				unkEsc.Known(), unkEsc.ParamEscapes(0), unkEsc.ParamReadOnly(0),
				unkEsc.HasExactReturnSlots(0), unkEsc.ParamAliasesReturn(0),
				unkEsc.ParamAliasesReturnSlot(0, 0), unkEsc.ParamAliasesReturnSlot(0, 1))
		}
		pure := pf.Func("app.Pure")
		if pure.MaySuspend() || pure.MaySafepoint() || !pure.IsPureLeaf() {
			t.Fatalf("known pure leaf app.Pure = (susp=%v, sp=%v, leaf=%v), want (false, false, true)",
				pure.MaySuspend(), pure.MaySafepoint(), pure.IsPureLeaf())
		}
		pureEsc := pure.Escape()
		if !pureEsc.Known() || !pureEsc.HasExactReturnSlots(0) || pureEsc.ParamAliasesReturn(0) || pureEsc.ParamAliasesReturnSlot(0, 0) {
			t.Fatalf("known pure leaf app.Pure escape must remain exact: known=%v exact=%v anyRet=%v slot0=%v",
				pureEsc.Known(), pureEsc.HasExactReturnSlots(0), pureEsc.ParamAliasesReturn(0), pureEsc.ParamAliasesReturnSlot(0, 0))
		}
		if nilFF := (*ProgramFacts)(nil).Func("ext.Unknown"); !nilFF.MaySuspend() || !nilFF.MaySafepoint() || nilFF.IsPureLeaf() ||
			nilFF.Escape().HasExactReturnSlots(0) || !nilFF.Escape().ParamAliasesReturnSlot(0, 0) {
			t.Fatalf("nil ProgramFacts.Func must return conservative fallback, got (%v, %v, %v, exact=%v, slot0=%v)",
				nilFF.MaySuspend(), nilFF.MaySafepoint(), nilFF.IsPureLeaf(),
				nilFF.Escape().HasExactReturnSlots(0), nilFF.Escape().ParamAliasesReturnSlot(0, 0))
		}
		// Unresolved / shared-stdlib interface slot escape must also be conservatively unknown.
		slotEsc := pf.IfaceSlot("I.Missing").Escape()
		if slotEsc.Known() || !slotEsc.ParamEscapes(0) || slotEsc.HasExactReturnSlots(0) || !slotEsc.ParamAliasesReturnSlot(0, 0) {
			t.Fatalf("unresolved interface slot escape must be conservatively unknown: known=%v esc=%v exact=%v slot0=%v",
				slotEsc.Known(), slotEsc.ParamEscapes(0), slotEsc.HasExactReturnSlots(0), slotEsc.ParamAliasesReturnSlot(0, 0))
		}

		// Supplying a real pure-leaf summary for ext.Unknown must flip facts to
		// non-suspending and invalidate app's SliceHash via ComputeSliceHash.
		ext := &goir.RawSummary{
			PkgPath: "ext",
			Reach:   &goir.ReachSummary{InitPure: true},
			Funcs:   []goir.FuncSummary{{Sym: "ext.Unknown"}},
		}
		pfKnown := NewFactsFromSummariesWithOptions([]*goir.RawSummary{app, ext}, PlanOptions{
			EntryID:         "app",
			BuildConfigSalt: salt,
		})
		if extFF := pfKnown.Func("ext.Unknown"); extFF.MaySuspend() || extFF.MaySafepoint() || !extFF.IsPureLeaf() {
			t.Fatalf("resolved pure ext.Unknown = (%v, %v, %v), want (false, false, true)",
				extFF.MaySuspend(), extFF.MaySafepoint(), extFF.IsPureLeaf())
		}
		if callerFF := pfKnown.Func("app.Caller"); callerFF.MaySuspend() || callerFF.MaySafepoint() {
			t.Fatalf("app.Caller with all pure callees = (%v, %v), want (false, false)",
				callerFF.MaySuspend(), callerFF.MaySafepoint())
		}
		if pf.SliceHash("app") == pfKnown.SliceHash("app") {
			t.Fatal("resolving unknown callee ext.Unknown to pure leaf must invalidate app SliceHash")
		}
	})

	t.Run("ClosedWorldUnresolvedIfaceCallConservativePropagation", func(t *testing.T) {
		// Ordinary closed-world package (PluginHostOpenWorld=false, KeepAllSafeStd=nil)
		// calling I.M where BoxedImpls registers suspending Impl.M: because
		// NewFactsFromSummariesWithOptions has not run full RTA yet, unresolved
		// interface calls MUST conservatively mark Call and Top as (true, true).
		app := &goir.RawSummary{
			PkgPath: "app",
			Reach:   &goir.ReachSummary{InitPure: true},
			Funcs: []goir.FuncSummary{
				{Sym: "app.Top", DirectCalls: []string{"app.Call"}},
				{Sym: "app.Call", IfaceCallSlots: []string{"I.M"}},
				{Sym: "app.PureLeaf"},
			},
			BoxedImpls: []goir.IfaceImpl{{SlotKey: "I.M", ConcreteMethod: "impl.Impl.M"}},
		}
		implPkg := &goir.RawSummary{
			PkgPath: "impl",
			Reach:   &goir.ReachSummary{InitPure: true},
			Funcs:   []goir.FuncSummary{{Sym: "impl.Impl.M", LocalSuspend: true, LocalSafepoint: true}},
		}
		pf := NewFactsFromSummariesWithOptions([]*goir.RawSummary{app, implPkg}, PlanOptions{
			EntryID:         "app",
			BuildConfigSalt: salt,
		})
		for _, sym := range []string{"app.Call", "app.Top"} {
			ff := pf.Func(sym)
			if !ff.MaySuspend() || !ff.MaySafepoint() || ff.IsPureLeaf() {
				t.Fatalf("unresolved closed-world iface %s = (susp=%v, sp=%v, leaf=%v), want (true, true, false)",
					sym, ff.MaySuspend(), ff.MaySafepoint(), ff.IsPureLeaf())
			}
		}
		leaf := pf.Func("app.PureLeaf")
		if leaf.MaySuspend() || leaf.MaySafepoint() || !leaf.IsPureLeaf() {
			t.Fatalf("unrelated app.PureLeaf = (susp=%v, sp=%v, leaf=%v), want (false, false, true)",
				leaf.MaySuspend(), leaf.MaySafepoint(), leaf.IsPureLeaf())
		}
	})

	t.Run("OrderIndependentLinearChainPropagation4096", func(t *testing.T) {
		const n = 4096
		callerFirst := make([]goir.FuncSummary, n)
		for i := range n {
			fs := goir.FuncSummary{Sym: fmt.Sprintf("chain.F%04d", i)}
			if i+1 < n {
				fs.DirectCalls = []string{fmt.Sprintf("chain.F%04d", i+1)}
			} else {
				fs.LocalSuspend = true
			}
			callerFirst[i] = fs
		}
		calleeFirst := make([]goir.FuncSummary, n)
		for i := range n {
			calleeFirst[i] = callerFirst[n-1-i]
		}
		sumCallerFirst := &goir.RawSummary{PkgPath: "chain", Reach: &goir.ReachSummary{InitPure: true}, Funcs: callerFirst}
		sumCalleeFirst := &goir.RawSummary{PkgPath: "chain", Reach: &goir.ReachSummary{InitPure: true}, Funcs: calleeFirst}

		pfCaller := NewFactsFromSummariesWithOptions([]*goir.RawSummary{sumCallerFirst}, PlanOptions{EntryID: "chain", BuildConfigSalt: salt})
		pfCallee := NewFactsFromSummariesWithOptions([]*goir.RawSummary{sumCalleeFirst}, PlanOptions{EntryID: "chain", BuildConfigSalt: salt})

		for _, idx := range []int{0, 1, n / 2, n - 2, n - 1} {
			sym := fmt.Sprintf("chain.F%04d", idx)
			fc := pfCaller.Func(sym)
			fe := pfCallee.Func(sym)
			if !fc.MaySuspend() || !fc.MaySafepoint() || !fe.MaySuspend() || !fe.MaySafepoint() {
				t.Fatalf("%s facts mismatch: callerFirst=(%v,%v) calleeFirst=(%v,%v)",
					sym, fc.MaySuspend(), fc.MaySafepoint(), fe.MaySuspend(), fe.MaySafepoint())
			}
		}
		if pfCaller.SliceHash("chain") != pfCallee.SliceHash("chain") {
			t.Fatal("summary function ordering changed SliceHash on identical 4096-node chain")
		}
	})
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

// TestFormalGroup2SharedStdlibDoubleEntryReuseSpec verifies NewGen's unified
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
}
