package coro

import (
	"fmt"
	"strings"

	"github.com/xgo-dev/llgo/internal/goir"
)

// buildBaseOccupiedSyms snapshots all pre-existing function and global symbol
// names in pkg (plus deterministic $deferUnwind helper names for defer-bearing
// functions) into a read-only lookup set. Because allocateResumeSym and
// allocateResumeUnwindSym never mutate this set, companion symbol allocation is
// strictly deterministic, idempotent across repeated FrameAnalyzer.Analyze
// calls, order-independent across functions, and identical between
// FrameAnalyzer and LowerInto.
func buildBaseOccupiedSyms(pkg *goir.Package) map[string]bool {
	if pkg == nil {
		return nil
	}
	occ := make(map[string]bool, pkg.NumFuncs()+pkg.NumGlobals())
	for fi := range pkg.NumFuncs() {
		fn := pkg.FuncAt(fi)
		if !fn.Valid() {
			continue
		}
		sym := fn.Sym()
		occ[sym] = true
		if fn.IsDefined() && fn.HasFeature(goir.FeatHasDefer) {
			occ[sym+DeferUnwindSymSuffix] = true
		}
	}
	for gi := range pkg.NumGlobals() {
		if sym := pkg.Global(gi).Sym; sym != "" {
			occ[sym] = true
		}
	}
	return occ
}

// allocateResumeSym chooses a canonical, non-colliding companion resume symbol
// for ownerSym using the read-only baseOccupied snapshot of pkg's functions and
// globals. Rejecting any candidate whose exact name, "$resume"-stripped stem,
// or "$sb$resume"-stripped stem belongs to another occupied symbol guarantees
// global injectivity across all owners in pkg with zero query-order dependence.
func allocateResumeSym(baseOccupied map[string]bool, ownerSym string, singleBody bool) string {
	suffix := ResumeSymSuffix
	if singleBody {
		suffix = SingleBodyResumeSymSuffix
	}
	cand := ownerSym + suffix
	collides := func(sym string) bool {
		if baseOccupied[sym] {
			return true
		}
		if stem, ok := strings.CutSuffix(sym, ResumeSymSuffix); ok && stem != ownerSym && baseOccupied[stem] {
			return true
		}
		if stem, ok := strings.CutSuffix(sym, SingleBodyResumeSymSuffix); ok && stem != ownerSym && baseOccupied[stem] {
			return true
		}
		return false
	}
	for idx := 1; collides(cand); idx++ {
		cand = fmt.Sprintf("%s$c%d%s", ownerSym, idx, suffix)
	}
	return cand
}

// allocateResumeUnwindSym chooses a canonical, non-colliding $resumeUnwind
// companion symbol for ownerSym using baseOccupied so synthesizing a defer
// unwind helper never collides with or clobbers a user-defined symbol (e.g.
// //go:linkname foo pkg.F$deferUnwind$resumeUnwind).
func allocateResumeUnwindSym(baseOccupied map[string]bool, ownerSym string) string {
	cand := ownerSym + ResumeUnwindSymSuffix
	collides := func(sym string) bool {
		if baseOccupied[sym] {
			return true
		}
		if stem, ok := strings.CutSuffix(sym, ResumeUnwindSymSuffix); ok && stem != ownerSym && baseOccupied[stem] {
			return true
		}
		return false
	}
	for idx := 1; collides(cand); idx++ {
		cand = fmt.Sprintf("%s$c%d%s", ownerSym, idx, ResumeUnwindSymSuffix)
	}
	return cand
}

// applySingleBodyLayout checks whether fn should use single-body lowering and,
// when selected, marks plan.layout as single-body with a non-colliding
// "$sb$resume" symbol. Shared by FrameAnalyzer.Analyze and LowerInto.
func applySingleBodyLayout(pkg *goir.Package, baseOccupied map[string]bool, fn goir.Func, plan *funcPlan, opts Options) bool {
	if !shouldUseSingleBody(pkg, fn, plan, opts) {
		return false
	}
	if len(plan.sites) >= 2 && !canFullMergeSingleBodySpills(plan, opts.OptimizeSize) {
		plan.enableSaveBufLayout(pkg, fn, opts)
	}
	plan.layout.isSingleBody = true
	plan.layout.resumeSym = allocateResumeSym(baseOccupied, fn.Sym(), true)
	return true
}
