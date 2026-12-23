// Formal Verification (Group 2 - Production SliceHash, PlanKey & Open-World Propagation Spec):
//  1. Tests UNMODIFIED production ipa.PlanKey and (*ProgramFacts).ComputeSliceHash
//     directly against solved ProgramFacts (with ZERO wrapper hashing) across
//     devirt target behavior flip, mono->bi expansion, startup-flag-only reuse,
//     and PluginHostOpenWorld toggle.
//  2. Defines an executable Stage 3 Transitive Open-World Propagation Spec Vector
//     for `app.F -> dep.G -> I.M` (so Phase 0 `ipa.Analyze` consumes the exact
//     same acceptance vector):
//     - Closed-world (sole non-suspending `impl.A.M`): BOTH `dep.G` and `app.F`
//     remain `MaySuspend=false, MaySafepoint=false`.
//     - Open-world (`PluginHostOpenWorld=true`): `MaySuspend=true` and
//     `MaySafepoint=true` MUST propagate transitively from `I.M` through
//     `dep.G` ALL THE WAY BACK TO `app.F`, invalidating BOTH `dep` and `app`
//     via unmodified `ComputeSliceHash`!
//     - Negative mutant (non-transitive marking of only direct interface callers)
//     is explicitly rejected by the propagation vector checker.
package ipa

import (
	"crypto/sha256"
	"fmt"
	"testing"

	"github.com/xgo-dev/llgo/internal/goir"
)

// buildSolvedFacts runs a complete transitive fixed-point over summaries (matching
// the Stage 3 Analyze propagation contract) and computes per-package SliceHash
// using UNMODIFIED production (*ProgramFacts).ComputeSliceHash.
// Setting `skipTransitiveProp = true` injects the non-transitive mutant.
func buildSolvedFacts(
	summaries []*goir.RawSummary,
	opts PlanOptions,
	ifaceTargets map[string][]string,
	targetMaySuspend map[string]bool,
	targetMaySafepoint map[string]bool,
	skipTransitiveProp bool,
) *ProgramFacts {
	pf := NewFactsFromSummaries(summaries, opts.BuildConfigSalt)
	pf.caps.PluginHostOpenWorld = opts.PluginHostOpenWorld

	for sym, susp := range targetMaySuspend {
		ff := pf.funcs[sym]
		ff.reachable = true
		ff.maySuspend = susp
		ff.maySafepoint = targetMaySafepoint[sym] || susp
		ff.noNormalSafepoint = !ff.maySafepoint
		pf.funcs[sym] = ff
	}

	if !opts.PluginHostOpenWorld {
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
	// AND DirectCalls (single pass when skipTransitiveProp == true -> mutant!).
	for changed := true; changed; {
		changed = false
		for _, s := range summaries {
			for _, f := range s.Funcs {
				ff := pf.funcs[f.Sym]
				origSusp, origSP := ff.maySuspend, ff.maySafepoint

				// Interface calls: under PluginHostOpenWorld, any interface slot may
				// dispatch to a dynamically loaded suspending plugin implementation!
				for _, sl := range f.IfaceCallSlots {
					if opts.PluginHostOpenWorld {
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
// `ipa.Analyze` MUST satisfy on the `app.F -> dep.G -> I.M` chain.
type expectedFuncProp struct {
	sym          string
	maySuspend   bool
	maySafepoint bool
}

func verifyPropagationVector(pf *ProgramFacts, wantAllMT bool, want []expectedFuncProp) error {
	if got := pf.ProgramCaps().NeedsAllMethodTables(); got != wantAllMT {
		return fmt.Errorf("NeedsAllMethodTables = %v, want %v", got, wantAllMT)
	}
	for _, w := range want {
		ff := pf.Func(w.sym)
		if ff.MaySuspend() != w.maySuspend || ff.MaySafepoint() != w.maySafepoint {
			return fmt.Errorf("%s facts = (MaySuspend=%v, MaySafepoint=%v), want (%v, %v)",
				w.sym, ff.MaySuspend(), ff.MaySafepoint(), w.maySuspend, w.maySafepoint)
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
		map[string]bool{"impl.A.M": false}, map[string]bool{"impl.A.M": false}, false)
	depHashBase := pfBase.SliceHash("dep")
	depOutBase := consumerOutput(depBase, pfBase)

	// 1. Same interface target name (impl.A.M), ONLY target MaySuspend flips false -> true!
	sumsSusp, depSusp := makeSummaries(false, true)
	pfSusp := buildSolvedFacts(sumsSusp, opts, map[string][]string{"I.M": {"impl.A.M"}},
		map[string]bool{"impl.A.M": true}, map[string]bool{"impl.A.M": true}, false)
	if pfSusp.SliceHash("dep") == depHashBase {
		t.Fatal("unmodified ComputeSliceHash failed to invalidate dep when devirtualized target impl.A.M flipped MaySuspend")
	}
	if consumerOutput(depSusp, pfSusp) == depOutBase {
		t.Fatal("consumer output should reflect target MaySuspend change")
	}

	// 2. Interface target set expands from monomorphic -> bimorphic.
	pfBi := buildSolvedFacts(sumsBase, opts, map[string][]string{"I.M": {"impl.A.M", "impl.B.M"}},
		map[string]bool{"impl.A.M": false, "impl.B.M": false}, nil, false)
	if pfBi.SliceHash("dep") == depHashBase {
		t.Fatal("unmodified ComputeSliceHash failed to invalidate dep when I.M changed from mono to bi")
	}

	// 3. Startup-flag-only change (UsesArgs=true): shared dep SliceHash stays identical.
	sumsArgs, depArgs := makeSummaries(true, false)
	pfArgs := buildSolvedFacts(sumsArgs, opts, map[string][]string{"I.M": {"impl.A.M"}},
		map[string]bool{"impl.A.M": false}, nil, false)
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
		map[string]bool{"impl.A.M": false}, nil, false)
	if pfOpen.SliceHash("dep") == depHashBase {
		t.Fatal("unmodified ComputeSliceHash failed to invalidate dep when PluginHostOpenWorld toggled")
	}
}

// TestFormalGroup2OpenWorldTransitivePropagationSpec locks down the 3-function
// transitive propagation acceptance vector `app.F -> dep.G -> I.M`:
//   - Under PluginHostOpenWorld=true, MaySuspend & MaySafepoint MUST propagate
//     transitively through dep.G all the way back to app.F (and invalidate BOTH
//     dep's and app's unmodified SliceHash!).
//   - A non-transitive mutant (marking only direct interface caller dep.G while
//     leaving app.F false) MUST be rejected by verifyPropagationVector!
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

	// Vector A: Closed-world (PluginHostOpenWorld=false) -> all three remain non-suspending.
	pfClosed := buildSolvedFacts(summaries, PlanOptions{
		EntryID:         "app",
		BuildConfigSalt: salt,
	}, targets, map[string]bool{"impl.A.M": false}, map[string]bool{"impl.A.M": false}, false)
	if err := verifyPropagationVector(pfClosed, false, []expectedFuncProp{
		{sym: "impl.A.M", maySuspend: false, maySafepoint: false},
		{sym: "dep.G", maySuspend: false, maySafepoint: false},
		{sym: "app.F", maySuspend: false, maySafepoint: false},
	}); err != nil {
		t.Fatalf("closed-world vector failed: %v", err)
	}

	// Vector B: Open-world plugin host (PluginHostOpenWorld=true) -> BOTH dep.G AND app.F
	// MUST receive MaySuspend=true, MaySafepoint=true, and BOTH SliceHashes MUST change!
	pfOpen := buildSolvedFacts(summaries, PlanOptions{
		EntryID:             "app",
		PluginHostOpenWorld: true,
		BuildConfigSalt:     salt,
	}, targets, map[string]bool{"impl.A.M": false}, map[string]bool{"impl.A.M": false}, false)
	wantOpen := []expectedFuncProp{
		{sym: "impl.A.M", maySuspend: false, maySafepoint: false},
		{sym: "dep.G", maySuspend: true, maySafepoint: true},
		{sym: "app.F", maySuspend: true, maySafepoint: true},
	}
	if err := verifyPropagationVector(pfOpen, true, wantOpen); err != nil {
		t.Fatalf("open-world transitive propagation vector failed: %v", err)
	}
	if pfOpen.SliceHash("dep") == pfClosed.SliceHash("dep") {
		t.Fatal("open-world toggle failed to invalidate dep SliceHash")
	}
	if pfOpen.SliceHash("app") == pfClosed.SliceHash("app") {
		t.Fatal("open-world transitive propagation failed to invalidate app SliceHash")
	}

	// Negative mutant: non-transitive open-world marking (dep.G=true, app.F=false) MUST fail!
	pfBuggy := buildSolvedFacts(summaries, PlanOptions{
		EntryID:             "app",
		PluginHostOpenWorld: true,
		BuildConfigSalt:     salt,
	}, targets, map[string]bool{"impl.A.M": false}, map[string]bool{"impl.A.M": false}, true)
	err := verifyPropagationVector(pfBuggy, true, wantOpen)
	if err == nil {
		t.Fatal("propagation vector oracle failed to reject non-transitive open-world mutant (app.F.MaySuspend=false)")
	}
	t.Logf("non-transitive open-world mutant rejected cleanly: %v", err)
}
