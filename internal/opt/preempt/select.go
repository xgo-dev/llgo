package preempt

import (
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func canPollFunc(pkg *goir.Package, fn goir.Func, facts *ipa.ProgramFacts, specFacts map[string]ipa.FuncFacts) bool {
	if !fn.Valid() || !fn.IsDefined() {
		return false
	}
	if fn.SuppressLoopPreempt() || fn.IsNoSplit() || fn.Interrupt() != "" {
		return false
	}
	sym := fn.Sym()
	if specFacts != nil {
		if _, ok := specFacts[sym]; ok {
			return true
		}
	}
	if _, ok := pkg.DerivedFuncFacts(sym); ok {
		return true
	}
	if facts.HasFunc(sym) {
		return facts.Func(sym).Reachable()
	}
	return true
}

func funcAllowsSuspendPoll(pkg *goir.Package, fn goir.Func, facts *ipa.ProgramFacts, specFacts map[string]ipa.FuncFacts) bool {
	sym := fn.Sym()
	if specFacts != nil {
		if ff, ok := specFacts[sym]; ok {
			return ff.MaySuspend()
		}
	}
	if df, ok := pkg.DerivedFuncFacts(sym); ok {
		return df.MaySuspend
	}
	return facts.Func(sym).MaySuspend()
}

func lookupLocalEscape(pkg *goir.Package, fn goir.Func, facts *ipa.ProgramFacts, specFacts map[string]ipa.FuncFacts) goir.LocalEscape {
	sym := fn.Sym()
	if specFacts != nil {
		if ff, ok := specFacts[sym]; ok {
			return escapeSummaryToLocal(fn, ff.Escape())
		}
	}
	if df, ok := pkg.DerivedFuncFacts(sym); ok && df.HasEscape {
		return df.Escape
	}
	if facts.HasFunc(sym) {
		return escapeSummaryToLocal(fn, facts.Func(sym).Escape())
	}
	return goir.LocalEscape{}
}

func escapeSummaryToLocal(fn goir.Func, es ipa.EscapeSummary) goir.LocalEscape {
	var loc goir.LocalEscape
	if !es.Known() {
		return loc
	}
	n := min(fn.Sig().NumParams(), 64)
	for i := range n {
		if !es.ParamEscapes(i) {
			loc.NoEscapeParamMask |= 1 << uint(i)
		}
	}
	return loc
}

// selectPollTargets returns the set of reachable block IDs in fn that need a
// cooperative preemption poll inserted (with poll mode), along with any
// strip-mining plans for pure counted leaf loops.
func selectPollTargets(
	pkg *goir.Package,
	fn goir.Func,
	facts *ipa.ProgramFacts,
	specFacts map[string]ipa.FuncFacts,
) (map[ssa.BlockID]pollMode, map[ssa.BlockID]*stripMinePlan) {
	dt := fn.DomTree()
	loops := fn.Loops()
	constReach := goir.ConstReachableBlocks(fn)

	// Find any irreducible cycle entries via DFS back-edges whose target does
	// not dominate the source so goto-based irreducible loops cannot starve.
	irred := goir.FindIrreducibleCycleEntries(fn, dt)

	// Elide small statically bounded loops (<= 1024 total trips, including
	// nested child loops; top-level loops must also be call/sync-safe).
	skipLoop := goir.FindSmallBoundedLoops(fn, loops, irred)

	allowSuspend := funcAllowsSuspendPoll(pkg, fn, facts, specFacts)
	var hasPressure bool
	var maySuspendCall func(goir.Value) bool
	if allowSuspend {
		esc := lookupLocalEscape(pkg, fn, facts, specFacts)
		hasPressure = goir.FuncHasStackAllocPressure(fn, esc)
		maySuspendCall = func(v goir.Value) bool {
			return ipa.ValueMaySuspend(pkg, fn, v, facts, func(sym string) bool {
				if specFacts != nil {
					if ff, ok := specFacts[sym]; ok {
						return ff.MaySuspend()
					}
				}
				if df, ok := pkg.DerivedFuncFacts(sym); ok {
					return df.MaySuspend
				}
				return facts.Func(sym).MaySuspend()
			}, false)
		}
	}

	polled := make(map[ssa.BlockID]pollMode)
	for _, L := range loops {
		if L.Header == 0 || !constReach[L.Header] || skipLoop[L] {
			continue
		}
		if loopAlreadyPolled(fn, dt, L) {
			continue
		}
		mode := pollSuspend
		if !allowSuspend || (hasPressure && !goir.LoopMaySpinOrBlock(fn, dt, L, loops, irred, maySuspendCall)) {
			mode = pollNoSuspend
		}
		polled[L.Header] = mode
	}
	for h := range irred {
		if h == 0 || !constReach[h] || headerAlreadyPolled(fn, h) {
			continue
		}
		mode := pollSuspend
		if !allowSuspend {
			mode = pollNoSuspend
		}
		polled[h] = mode
	}
	stripPlans := selectStripMinedLoops(pkg, fn, dt, loops, polled, irred)
	return polled, stripPlans
}

func loopAlreadyPolled(fn goir.Func, dt *ssa.DomTree, L *ssa.Loop) bool {
	if headerAlreadyPolled(fn, L.Header) {
		return true
	}
	hb := fn.Block(L.Header)
	for si := range hb.NumSuccs() {
		s := hb.Succ(si)
		if L.Contains(s) && headerAlreadyPolled(fn, s) {
			return true
		}
	}
	if L.Parent != nil {
		phb := fn.Block(L.Parent.Header)
		for si := range phb.NumSuccs() {
			s := phb.Succ(si)
			if L.Parent.Contains(s) && headerAlreadyPolled(fn, s) && dt.Dominates(s, L.Header) {
				return true
			}
		}
	}
	return false
}

func headerAlreadyPolled(fn goir.Func, bid ssa.BlockID) bool {
	if blockHasPreemptCheck(fn, bid) {
		return true
	}
	b := fn.Block(bid)
	if b.Kind() == goir.BlockIf && fn.Value(b.Control(0)).HasFlag(goir.FlagUnlikely) {
		return blockHasPreemptCheck(fn, b.Succ(0))
	}
	return false
}

func blockHasPreemptCheck(fn goir.Func, bid ssa.BlockID) bool {
	b := fn.Block(bid)
	for vi := range b.NumValues() {
		if b.Value(vi).Op() == goir.OpPreemptCheck {
			return true
		}
	}
	return false
}
