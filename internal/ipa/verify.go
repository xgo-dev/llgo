package ipa

import (
	"fmt"
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/rtcontract"
)

// AnalyzeChecked runs whole-program IPA and enforces default-on compile-time
// contract verification:
//  1. Transitive //go:nosplit non-suspension check across all packages (with
//     audited package runtime leaf-suspend exceptions in internal/rtcontract).
//  2. First-class fail-closed package runtime contract verification:
//     - Every non-synthetic bodyless declaration in package runtime MUST be
//     known in internal/rtcontract (ExternDecl or symTable/intrinsicTable).
//     - Default-NoSuspend across ALL defined package runtime functions unless
//     explicitly contracted as suspending, plus explicit upper-bound assertions
//     (NoAlloc, NoSafepoint, NoPanic, PureLeaf, NonSuspendingIndirect).
//     - Lower-bound anti-regression verification (blocking initiators retain
//     MaySuspend when scheduler is active; alloc/safepoint roots retain
//     MaySafepoint when GC is active).
func AnalyzeChecked(summaries []*goir.RawSummary, opts PlanOptions) (*ProgramFacts, error) {
	facts := Analyze(summaries, opts)
	if err := verifyProgramContractsMode(summaries, facts, opts, goir.VerifyEnabled()); err != nil {
		return nil, err
	}
	return facts, nil
}

// VerifyProgramContracts verifies compile-time //go:nosplit non-suspension and
// closed-world package runtime contract invariants against summaries and facts.
func VerifyProgramContracts(summaries []*goir.RawSummary, facts *ProgramFacts, opts PlanOptions) error {
	return verifyProgramContractsMode(summaries, facts, opts, true)
}

func verifyProgramContractsMode(summaries []*goir.RawSummary, facts *ProgramFacts, opts PlanOptions, checkRuntimeContracts bool) error {
	if facts == nil || len(summaries) == 0 {
		return nil
	}

	var (
		suspRep  *MaySuspendReport
		attrRep  *AttrReport
		rtSum    *goir.RawSummary
		noSplits []struct {
			pkg string
			fs  goir.FuncSummary
		}
	)
	getSuspRep := func() *MaySuspendReport {
		if suspRep == nil {
			suspRep = ExplainMaySuspend(summaries, opts)
		}
		return suspRep
	}
	getAttrRep := func() *AttrReport {
		if attrRep == nil {
			attrRep = ExplainFuncAttrs(summaries, opts)
		}
		return attrRep
	}

	for _, s := range summaries {
		if s == nil {
			continue
		}
		if s.PkgPath == "runtime" && rtSum == nil {
			rtSum = s
		}
		for i := range s.Funcs {
			fs := s.Funcs[i]
			if fs.IsNoSplit && !fs.IsDecl {
				noSplits = append(noSplits, struct {
					pkg string
					fs  goir.FuncSummary
				}{pkg: s.PkgPath, fs: fs})
			}
		}
	}

	// 1. Always-on transitive //go:nosplit non-suspension check (user-facing LLGO0176).
	for _, item := range noSplits {
		sym := item.fs.Sym
		ff := facts.Func(sym)
		if !ff.Reachable() || !ff.MaySuspend() {
			continue
		}
		if item.pkg == "runtime" && rtcontract.AllowsRuntimeNoSplitSuspend(sym) {
			continue
		}
		chain := formatWitnessChain(getSuspRep().Chain(sym))
		return fmt.Errorf(
			"LLGO0176: //go:nosplit function %s transitively may suspend: %s",
			sym, chain,
		)
	}

	// 2. Closed-world internal runtime contract self-check (tests / -verify / LLGO_VERIFY=1).
	if !checkRuntimeContracts || rtSum == nil {
		return nil
	}
	presentPkgs := make(map[string]bool, len(summaries))
	for _, s := range summaries {
		if s != nil {
			presentPkgs[s.PkgPath] = true
		}
	}
	depsComplete := true
	if rtSum.Reach != nil {
		for _, imp := range rtSum.Reach.Imports {
			if imp == "" || imp == "unsafe" || imp == "C" {
				continue
			}
			if !presentPkgs[imp] {
				depsComplete = false
				break
			}
		}
	}
	return verifyRuntimeClosedWorld(rtSum, facts, depsComplete, getSuspRep, getAttrRep)
}

func verifyRuntimeClosedWorld(
	rtSum *goir.RawSummary,
	facts *ProgramFacts,
	depsComplete bool,
	getSuspRep func() *MaySuspendReport,
	getAttrRep func() *AttrReport,
) error {
	var (
		unlisted    []string
		schedActive bool
		gcActive    bool
	)
	seen := make(map[string]bool, len(rtSum.Funcs))
	for i := range rtSum.Funcs {
		fs := rtSum.Funcs[i]
		sym := fs.Sym
		if sym == "" {
			continue
		}
		if !fs.IsDecl {
			if sym == "runtime.rtPublishLeafFrame" {
				schedActive = true
			}
			if sym == "runtime.gcScanAllRoots" || sym == "runtime.gcCollectImpl" {
				gcActive = true
			}
		}
		if seen[sym] {
			continue
		}
		seen[sym] = true
		if rtcontract.IsSyntheticRuntimeSym(sym) {
			continue
		}
		if fs.IsDecl && !rtcontract.IsKnownRuntimeDecl(sym) {
			unlisted = append(unlisted, sym)
		}
	}

	// 2a. Fail-closed on any unlisted bodyless package runtime declaration.
	if len(unlisted) > 0 {
		slices.Sort(unlisted)
		return fmt.Errorf(
			"LLGO0177: unlisted bodyless package runtime declaration(s) missing from internal/rtcontract (%d): %s",
			len(unlisted), strings.Join(unlisted, ", "),
		)
	}

	// 2b. Default-NoSuspend + two-sided soundness (upper-bound) and
	// anti-regression (lower-bound) check.
	checked := make(map[string]bool, len(rtSum.Funcs))
	for i := range rtSum.Funcs {
		fs := rtSum.Funcs[i]
		sym := fs.Sym
		if sym == "" || checked[sym] || rtcontract.IsSyntheticRuntimeSym(sym) {
			continue
		}
		checked[sym] = true
		ff := facts.Func(sym)
		if !ff.Reachable() {
			continue
		}
		c, hasContract := rtcontract.LookupRuntimeContract(sym)

		// Upper-bound checks (soundness / anti-taint) require runtime's
		// declared dependency summaries to be present so missing imports do
		// not produce conservative unknown-callee taint in partial fixtures.
		if depsComplete {
			allowSuspend := hasContract && !c.IsNoSuspend()
			if !allowSuspend && ff.MaySuspend() {
				suspClass := rtcontract.SuspendNone
				if hasContract {
					suspClass = c.Suspend
				}
				chain := formatWitnessChain(getSuspRep().Chain(sym))
				return fmt.Errorf(
					"LLGO0178: runtime contract upper-bound violation: %s declared %s but IPA inferred MaySuspend=true: %s",
					sym, suspClass, chain,
				)
			}
			if hasContract {
				if c.Alloc == rtcontract.AllocNone && ff.MayAlloc() {
					rep := getAttrRep().Funcs[sym]
					return fmt.Errorf(
						"LLGO0178: runtime contract upper-bound violation: %s declared NoAlloc but IPA inferred MayAlloc=true: %s",
						sym, rep.ExplainViolation(AttrNoAlloc),
					)
				}
				if c.Safepoint == rtcontract.SafepointNone && ff.MaySafepoint() {
					rep := getAttrRep().Funcs[sym]
					return fmt.Errorf(
						"LLGO0178: runtime contract upper-bound violation: %s declared NoSafepoint but IPA inferred MaySafepoint=true: %s",
						sym, rep.ExplainViolation(AttrNoSafepoint),
					)
				}
				if c.Panic == rtcontract.PanicNone && ff.MayPanic() {
					rep := getAttrRep().Funcs[sym]
					return fmt.Errorf(
						"LLGO0178: runtime contract upper-bound violation: %s declared NoPanic but IPA inferred MayPanic=true: %s",
						sym, rep.ExplainViolation(AttrNoPanic),
					)
				}
				if c.PureLeaf {
					if ff.MaySuspend() || ff.MaySafepoint() || ff.MayAlloc() || !ff.IsPureLeaf() {
						rep := getAttrRep().Funcs[sym]
						return fmt.Errorf(
							"LLGO0178: runtime contract upper-bound violation: %s declared PureLeaf but violated: %s",
							sym, rep.ExplainViolation(AttrPureLeaf),
						)
					}
				}
			}
		}

		if !hasContract {
			continue
		}

		// Lower-bound checks (anti-regression).
		if schedActive && c.ExpectsSuspendWhenSchedActive() && !ff.MaySuspend() {
			return fmt.Errorf(
				"LLGO0179: runtime contract lower-bound violation: %s declared %s but IPA lost MaySuspend=true (scheduler active)",
				sym, c.Suspend,
			)
		}
		if gcActive && c.ExpectsSafepointWhenGCActive() && !ff.MaySafepoint() {
			return fmt.Errorf(
				"LLGO0179: runtime contract lower-bound violation: %s declared %s/%s but IPA lost MaySafepoint=true (GC active)",
				sym, c.Alloc, c.Safepoint,
			)
		}
		if gcActive && c.Alloc == rtcontract.AllocRoot && !ff.MayAlloc() {
			return fmt.Errorf(
				"LLGO0179: runtime contract lower-bound violation: %s declared AllocRoot but IPA lost MayAlloc=true (GC active)",
				sym,
			)
		}
	}
	return nil
}

func formatWitnessChain(chain []string) string {
	if len(chain) == 0 {
		return "(no witness chain)"
	}
	return strings.Join(chain, " -> ")
}
