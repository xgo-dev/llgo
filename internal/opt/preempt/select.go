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

// pollStrideMask gates counted-loop preemption polls on call-containing loops
// (such as mutex/map hot loops) so the atomic rtPreemptFlag load only runs
// once every 1024 iterations (iv & 1023 == 0), preserving ~10ms preemption
// liveness while eliminating per-iteration flag loads and branch pressure.
const pollStrideMask int64 = 1023

type stridedPollPlan struct {
	ivPhi ssa.ValueID
	ivTID goir.TypeID
}

// selectStridedPolls identifies polled non-strip-mined natural loops that have
// a unit-stride integer induction variable Phi at the header (for i := 0; ...;
// i++), allowing the header preemption check to execute only every 1024
// iterations (`(iv & 1023) == 0`).
func selectStridedPolls(
	pkg *goir.Package,
	fn goir.Func,
	loops []*ssa.Loop,
	polled map[ssa.BlockID]pollMode,
	stripPlans map[ssa.BlockID]*stripMinePlan,
	irred map[ssa.BlockID]bool,
) map[ssa.BlockID]*stridedPollPlan {
	if len(loops) == 0 || len(polled) == 0 {
		return nil
	}
	var plans map[ssa.BlockID]*stridedPollPlan
	for _, L := range loops {
		h := L.Header
		if polled[h] == pollNone || stripPlans[h] != nil || irred[h] || len(L.Latches) != 1 {
			continue
		}
		ivID, ivTID, ok := findUnitStrideHeaderIV(pkg, fn, L)
		if !ok {
			continue
		}
		if plans == nil {
			plans = make(map[ssa.BlockID]*stridedPollPlan)
		}
		plans[h] = &stridedPollPlan{ivPhi: ivID, ivTID: ivTID}
	}
	return plans
}

func findUnitStrideHeaderIV(pkg *goir.Package, fn goir.Func, L *ssa.Loop) (ssa.ValueID, goir.TypeID, bool) {
	h := L.Header
	latch := L.Latches[0]
	hBlk := fn.Block(h)
	latchPredIdx := -1
	for pi := range hBlk.NumPreds() {
		if hBlk.Pred(pi) == latch {
			latchPredIdx = pi
			break
		}
	}
	if latchPredIdx < 0 {
		return ssa.NoValue, 0, false
	}
	for vi := range hBlk.NumValues() {
		v := hBlk.Value(vi)
		if v.Op() != goir.OpPhi || v.IsMemory() {
			continue
		}
		_, bits, isInt := goir.IntTypeProps(pkg, v.Type())
		if !isInt || bits < 32 {
			continue
		}
		st, ok := goir.ExtractConstStep(v.Arg(latchPredIdx), v.ID(), bits)
		if ok && (st == 1 || st == -1) {
			return v.ID(), v.TypeID(), true
		}
	}
	return ssa.NoValue, 0, false
}

// selectPollTargets returns the set of reachable block IDs in fn that need a
// cooperative preemption poll inserted (with poll mode), along with any
// strip-mining plans for pure counted leaf loops and strided-poll plans for
// counted call-bearing loops.
func selectPollTargets(
	pkg *goir.Package,
	fn goir.Func,
	facts *ipa.ProgramFacts,
	specFacts map[string]ipa.FuncFacts,
) (map[ssa.BlockID]pollMode, map[ssa.BlockID]*stripMinePlan, map[ssa.BlockID]*stridedPollPlan) {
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
		if !irred[L.Header] && loopAlwaysSuspends(fn, L) {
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
	stridedPlans := selectStridedPolls(pkg, fn, loops, polled, stripPlans, irred)
	return polled, stripPlans, stridedPlans
}

// loopAlwaysSuspends reports whether every iteration of natural loop L (from
// header to any latch) unconditionally executes a runtime-yielding or
// blocking operation (blocking channel send/recv, blocking select without
// default, OpCoroSuspend, or direct runtime.Gosched / runtime.rtSleepNs /
// time.Sleep / runtime.rtPollWait calls). Eliding the back-edge preemption
// poll in such loops avoids redundant flag loads and extra coroutine suspend
// states in hot channel/Gosched loops.
func loopAlwaysSuspends(fn goir.Func, L *ssa.Loop) bool {
	if L == nil || len(L.Latches) == 0 {
		return false
	}
	inLoop := make(map[ssa.BlockID]bool, len(L.Blocks))
	for _, bid := range L.Blocks {
		inLoop[bid] = true
	}
	hasUncondSuspend := make(map[ssa.BlockID]bool, len(L.Blocks))
	anySuspend := false
	for _, bid := range L.Blocks {
		if blockHasUncondSuspend(fn.Block(bid)) {
			hasUncondSuspend[bid] = true
			anySuspend = true
		}
	}
	if !anySuspend {
		return false
	}
	// Verify every cycle through L.Header inside L passes through at least one
	// block with an unconditional suspend/yield op (a channel op alone can
	// stay non-blocking on buffered/closed channels, so OpChanSend/OpChanRecv
	// and blocking OpChanSelect are only elided when accompanied by an actual
	// yield or unbuffered synchronization; note runtime.chansend/chanrecv/
	// selectgo run on every iteration and check STW via lock/park, while
	// runtime.Gosched/rtSleepNs/time.Sleep/rtPollWait always yield).
	if hasUncondSuspend[L.Header] {
		return true
	}
	visited := make(map[ssa.BlockID]bool, len(L.Blocks))
	stack := []ssa.BlockID{L.Header}
	visited[L.Header] = true
	for len(stack) > 0 {
		cur := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		b := fn.Block(cur)
		for si := range b.NumSuccs() {
			succ := b.Succ(si)
			if succ == L.Header {
				return false
			}
			if !inLoop[succ] || hasUncondSuspend[succ] || visited[succ] {
				continue
			}
			visited[succ] = true
			stack = append(stack, succ)
		}
	}
	return true
}

func blockHasUncondSuspend(b goir.Block) bool {
	for vi := range b.NumValues() {
		v := b.Value(vi)
		switch v.Op() {
		case goir.OpCoroSuspend:
			return true
		case goir.OpChanSend, goir.OpChanRecv:
			if !v.HasFlag(goir.FlagNonBlock) {
				return true
			}
		case goir.OpChanSelect:
			if !v.HasFlag(goir.FlagNonBlock) {
				return true
			}
		case goir.OpCall:
			switch v.SymName() {
			case "runtime.Gosched", "runtime.rtSleepNs", "time.Sleep", "runtime.rtPollWait":
				return true
			}
		}
	}
	return false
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
		s0 := b.Succ(0)
		if blockHasPreemptCheck(fn, s0) {
			return true
		}
		sb := fn.Block(s0)
		if sb.Kind() == goir.BlockIf && fn.Value(sb.Control(0)).HasFlag(goir.FlagUnlikely) {
			return blockHasPreemptCheck(fn, sb.Succ(0))
		}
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
