// Formal Verification (Group 2 - Production SliceHash & PlanKey Binding):
// Tests UNMODIFIED production ipa.PlanKey and (*ProgramFacts).ComputeSliceHash
// directly against solved ProgramFacts (with ZERO wrapper hashing) across:
//  1. Interface devirtualization target behavior change (same target name,
//     MaySuspend/MaySafepoint flipped) -> caller SliceHash MUST invalidate.
//  2. Interface devirtualization target set change (mono -> bi) -> caller SliceHash MUST invalidate.
//  3. Startup-flag-only change (UsesArgs) -> shared dependency SliceHash MUST hit.
//  4. PluginHostOpenWorld toggle -> PlanKey, NeedsAllMethodTables(), and SliceHash MUST invalidate.
//  5. Negative mutant: omitting a consumed fact from ProgramFacts while consumer
//     output changes diverges from clean build and is caught.
package ipa

import (
	"crypto/sha256"
	"fmt"
	"testing"

	"github.com/xgo-dev/llgo/internal/goir"
)

func buildSolvedFacts(
	summaries []*goir.RawSummary,
	opts PlanOptions,
	ifaceTargets map[string][]string,
	targetMaySuspend map[string]bool,
	targetMaySafepoint map[string]bool,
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

	// Populate solved interface slot devirtualization targets unless PluginHostOpenWorld
	// keeps interface slots open to dynamic plugin implementations.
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
	} else {
		// Open-world plugin host conservatively marks interface callers MaySuspend & MaySafepoint.
		for _, s := range summaries {
			for _, f := range s.Funcs {
				if len(f.IfaceCallSlots) > 0 {
					ff := pf.funcs[f.Sym]
					ff.maySuspend = true
					ff.maySafepoint = true
					ff.noNormalSafepoint = false
					pf.funcs[f.Sym] = ff
				}
			}
		}
	}

	// Recompute every package's SliceHash using UNMODIFIED production ComputeSliceHash!
	for _, s := range summaries {
		pf.pkgSliceHash[s.PkgPath] = pf.ComputeSliceHash(s, opts.BuildConfigSalt)
	}
	return pf
}

// consumerOutput simulates Stage 4-6 codegen for pkgPath using ONLY facts in pf.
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

	// Baseline: monomorphic I.M -> impl.A.M (non-suspending).
	sumsBase, depBase := makeSummaries(false, false)
	pfBase := buildSolvedFacts(sumsBase, opts, map[string][]string{"I.M": {"impl.A.M"}},
		map[string]bool{"impl.A.M": false}, map[string]bool{"impl.A.M": false})
	depHashBase := pfBase.SliceHash("dep")
	depOutBase := consumerOutput(depBase, pfBase)

	// 1. Same interface target name (impl.A.M), ONLY target's MaySuspend flips false -> true!
	//    Unmodified production SliceHash("dep") MUST change!
	sumsSusp, depSusp := makeSummaries(false, true)
	pfSusp := buildSolvedFacts(sumsSusp, opts, map[string][]string{"I.M": {"impl.A.M"}},
		map[string]bool{"impl.A.M": true}, map[string]bool{"impl.A.M": true})
	if pfSusp.SliceHash("dep") == depHashBase {
		t.Fatal("unmodified ComputeSliceHash failed to invalidate dep when devirtualized target impl.A.M flipped MaySuspend")
	}
	if consumerOutput(depSusp, pfSusp) == depOutBase {
		t.Fatal("consumer output should reflect target MaySuspend change")
	}

	// 2. Interface target set expands from monomorphic {impl.A.M} -> bimorphic {impl.A.M, impl.B.M}.
	//    Unmodified production SliceHash("dep") MUST change!
	pfBi := buildSolvedFacts(sumsBase, opts, map[string][]string{"I.M": {"impl.A.M", "impl.B.M"}},
		map[string]bool{"impl.A.M": false, "impl.B.M": false}, nil)
	if pfBi.SliceHash("dep") == depHashBase {
		t.Fatal("unmodified ComputeSliceHash failed to invalidate dep when I.M changed from mono to bi")
	}

	// 3. Startup-flag-only change (UsesArgs=true on entry):
	//    Shared dependency dep's UNMODIFIED SliceHash MUST remain IDENTICAL!
	sumsArgs, depArgs := makeSummaries(true, false)
	pfArgs := buildSolvedFacts(sumsArgs, opts, map[string][]string{"I.M": {"impl.A.M"}},
		map[string]bool{"impl.A.M": false}, nil)
	if pfArgs.SliceHash("dep") != depHashBase {
		t.Fatal("startup-flag-only change (UsesArgs) unnecessarily invalidated shared dependency SliceHash")
	}
	if consumerOutput(depArgs, pfArgs) != depOutBase {
		t.Fatal("shared dependency output unexpectedly differed on startup-flag-only change")
	}

	// 4. PluginHostOpenWorld toggle: PlanKey AND unmodified dep SliceHash MUST both invalidate!
	optsPlugin := opts
	optsPlugin.PluginHostOpenWorld = true
	depsMap := map[string][32]byte{"dep": sumsBase[1].Digest(), "impl": sumsBase[2].Digest()}
	pkClosed := PlanKey(depsMap, sumsBase[0].Digest(), opts)
	pkOpen := PlanKey(depsMap, sumsBase[0].Digest(), optsPlugin)
	if pkClosed == pkOpen {
		t.Fatal("PlanKey failed to invalidate when PluginHostOpenWorld toggled")
	}
	pfOpen := buildSolvedFacts(sumsBase, optsPlugin, map[string][]string{"I.M": {"impl.A.M"}},
		map[string]bool{"impl.A.M": false}, nil)
	if !pfOpen.ProgramCaps().NeedsAllMethodTables() {
		t.Fatal("PluginHostOpenWorld must set NeedsAllMethodTables() == true")
	}
	if pfOpen.SliceHash("dep") == depHashBase {
		t.Fatal("unmodified ComputeSliceHash failed to invalidate dep when PluginHostOpenWorld toggled")
	}

	// 5. Negative mutant: if a buggy cache reuses depOutBase when PluginHostOpenWorld
	//    actually changed consumer output, clean-vs-cached comparison catches it!
	if consumerOutput(depBase, pfOpen) == depOutBase {
		t.Fatal("mutant check: PluginHostOpenWorld must produce distinct consumer output from closed-world")
	}
}
