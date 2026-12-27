// Formal Verification (Group 2 - Production SliceHash, PlanKey & Open-World Propagation Spec):
//  1. Tests UNMODIFIED production ipa.PlanKey and (*ProgramFacts).ComputeSliceHash
//     directly against solved ProgramFacts (with ZERO wrapper hashing) across
//     devirt target behavior flip, mono->bi expansion, startup-flag-only reuse,
//     and PluginHostOpenWorld toggle.
//  2. Defines an executable IPA Transitive Open-World Propagation & Devirt
//     Spec Vector for `app.F -> dep.G -> I.M` (so `ipa.Analyze` consumes
//     the exact same acceptance vector):
//     - Closed-world (sole non-suspending `impl.A.M`): `I.M` binds uniquely to
//     `impl.A.M` (`MonomorphicTarget() == ("impl.A.M", true)`), and BOTH `dep.G`
//     and `app.F` remain `MaySuspend=false, MaySafepoint=false`.
//     - Open-world (`PluginHostOpenWorld=true`):
//     (a) `MaySuspend=true` and `MaySafepoint=true` MUST propagate transitively
//     from `I.M` through `dep.G` ALL THE WAY BACK TO `app.F`, invalidating
//     BOTH `dep` and `app` via unmodified `ComputeSliceHash`; AND
//     (b) `I.M` MUST NOT expose an unconditional `MonomorphicTarget()` (nor
//     unconditional `BimorphicTargets()`) that would let devirtualize bypass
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
// the IPA Analyze propagation contract) and computes per-package SliceHash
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

// verifyPropagationVector is the reusable IPA acceptance oracle that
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
//     2. `I.M.MonomorphicTarget()` MUST return `("", false)` so devirtualize cannot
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
