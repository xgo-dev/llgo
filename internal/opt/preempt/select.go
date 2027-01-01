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
	if fn.SuppressLoopPreempt() || fn.IsNoSplit() {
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

func funcAllowsSuspendLoopPoll(pkg *goir.Package, fn goir.Func, facts *ipa.ProgramFacts, specFacts map[string]ipa.FuncFacts) bool {
	sym := fn.Sym()
	if specFacts != nil {
		if ff, ok := specFacts[sym]; ok {
			if !ff.MaySuspend() {
				return false
			}
			if ff.Reachable() && !ff.BaseMaySuspend() {
				return false
			}
			return true
		}
	}
	if df, ok := pkg.DerivedFuncFacts(sym); ok {
		return df.MaySuspend
	}
	ff := facts.Func(sym)
	if !ff.MaySuspend() {
		return false
	}
	// Pure parametric helpers and closure-factory bodies (baseMaySuspend==false)
	// may be invoked from non-suspending callers with pure callbacks, so their own
	// loops must use non-suspending polls (preemptPoll).
	if ff.Reachable() && !ff.BaseMaySuspend() {
		return false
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
	for i := range 64 {
		if !es.EnvFieldEscapes(i) {
			loc.EnvFieldNoEscapeMask |= 1 << uint(i)
		}
	}
	return loc
}

// pollStrideMask gates counted-loop preemption polls on call-containing loops
// (such as mutex/map hot loops) so the atomic rtPreemptFlag load only runs
// once every 1024 iterations (iv & 1023 == 0), preserving ~10ms preemption
// liveness while eliminating per-iteration flag loads and branch pressure.
const pollStrideMask int64 = 1023

type stridedPollKind uint8

const (
	stridedPollIV stridedPollKind = iota
	stridedPollSynthCounter
	stridedPollBackEdgeOnly
)

type stridedPollPlan struct {
	kind          stridedPollKind
	mode          pollMode
	header        ssa.BlockID
	latch         ssa.BlockID
	latchSuccIdx  int
	latchPredIdx  int
	latchBackEdge bool
	ivPhi         ssa.ValueID
	ivNext        ssa.ValueID
	ivTID         goir.TypeID
	inLoop        map[ssa.BlockID]bool
	synthPhi      ssa.ValueID
	synthNextCnt  ssa.ValueID
	latchChkBlk   ssa.BlockID
	flagChkBlk    ssa.BlockID
	preemptBlk    ssa.BlockID
	latchJoinBlk  ssa.BlockID
}

func loopHasCall(fn goir.Func, L *ssa.Loop) bool {
	for _, bid := range L.Blocks {
		b := fn.Block(bid)
		for vi := range b.NumValues() {
			switch b.Value(vi).Op() {
			case goir.OpCall, goir.OpIfaceCall, goir.OpCallIndirect:
				return true
			}
		}
	}
	return false
}

func loopHasChanOrSelect(fn goir.Func, L *ssa.Loop) bool {
	for _, bid := range L.Blocks {
		b := fn.Block(bid)
		for vi := range b.NumValues() {
			switch b.Value(vi).Op() {
			case goir.OpChanSend, goir.OpChanRecv, goir.OpChanSelect:
				return true
			}
		}
	}
	return false
}

func loopBlockSet(L *ssa.Loop) map[ssa.BlockID]bool {
	m := make(map[ssa.BlockID]bool, len(L.Blocks))
	for _, bid := range L.Blocks {
		m[bid] = true
	}
	return m
}

func loopHasAtomicOrSync(fn goir.Func, L *ssa.Loop) bool {
	for _, bid := range L.Blocks {
		b := fn.Block(bid)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op() == goir.OpAtomic {
				return true
			}
			if v.Op() == goir.OpCall && goir.IsAtomicOrSyncCall(v.SymName()) {
				return true
			}
		}
	}
	return false
}

// selectStridedPolls identifies polled non-strip-mined natural loops that can
// gate header preemption flag loads:
//  1. Unit-stride counted loops (`for i := 0; ...; i++`) reuse the existing IV
//     for `(iv & 1023) == 0`.
//  2. Other non-atomic/non-channel loops (iterators, tree/heap walks) use a
//     synthetic counter Phi initialized to 1 so iteration 0 skips polling and
//     subsequent iterations poll every 1024 trips.
//  3. Non-channel atomic/sync loops (e.g., 1-trip HashTrieMap bucket scans or
//     atomic spinners) gate polling on a back-edge bool Phi so iteration 0
//     avoids loading rtPreemptFlag while every back-edge still polls promptly.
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
	var inStripLoop map[ssa.BlockID]bool
	if len(stripPlans) > 0 {
		inStripLoop = make(map[ssa.BlockID]bool)
		for _, sp := range stripPlans {
			for bid := range sp.inLoop {
				inStripLoop[bid] = true
			}
		}
	}
	usedLatch := make(map[ssa.BlockID]bool)
	var plans map[ssa.BlockID]*stridedPollPlan
	for _, L := range loops {
		h := L.Header
		if polled[h] == pollNone || stripPlans[h] != nil || irred[h] {
			continue
		}
		if loopHasAtomicOrSync(fn, L) {
			if !loopHasChanOrSelect(fn, L) {
				if plans == nil {
					plans = make(map[ssa.BlockID]*stridedPollPlan)
				}
				plans[h] = &stridedPollPlan{
					kind:   stridedPollBackEdgeOnly,
					inLoop: loopBlockSet(L),
				}
			}
			continue
		}
		if len(L.Latches) == 1 {
			if ivID, ivNext, ivTID, latchPredIdx, ok := findUnitStrideHeaderIV(pkg, fn, L); ok {
				if plans == nil {
					plans = make(map[ssa.BlockID]*stridedPollPlan)
				}
				sp := &stridedPollPlan{
					kind:         stridedPollIV,
					mode:         polled[h],
					header:       h,
					latch:        L.Latches[0],
					latchPredIdx: latchPredIdx,
					ivPhi:        ivID,
					ivNext:       ivNext,
					ivTID:        ivTID,
				}
				if succIdx, canLatch := canPlaceStridedPollOnLatch(fn, L.Latches[0], h, inStripLoop, usedLatch); canLatch {
					sp.latchBackEdge = true
					sp.latchSuccIdx = succIdx
					usedLatch[L.Latches[0]] = true
				}
				plans[h] = sp
				continue
			}
		}
		if loopHasChanOrSelect(fn, L) || !loopHasCall(fn, L) {
			continue
		}
		if plans == nil {
			plans = make(map[ssa.BlockID]*stridedPollPlan)
		}
		plans[h] = &stridedPollPlan{
			kind:   stridedPollSynthCounter,
			inLoop: loopBlockSet(L),
		}
	}
	return plans
}

func canPlaceStridedPollOnLatch(
	fn goir.Func,
	latch, header ssa.BlockID,
	inStripLoop, usedLatch map[ssa.BlockID]bool,
) (int, bool) {
	if inStripLoop[latch] || usedLatch[latch] {
		return -1, false
	}
	lb := fn.Block(latch)
	if lb.Kind() != goir.BlockPlain && lb.Kind() != goir.BlockIf {
		return -1, false
	}
	succIdx := -1
	hits := 0
	for si := range lb.NumSuccs() {
		if lb.Succ(si) == header {
			succIdx = si
			hits++
		}
	}
	if hits != 1 {
		return -1, false
	}
	return succIdx, true
}

func findUnitStrideHeaderIV(pkg *goir.Package, fn goir.Func, L *ssa.Loop) (ssa.ValueID, ssa.ValueID, goir.TypeID, int, bool) {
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
		return ssa.NoValue, ssa.NoValue, 0, -1, false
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
		ivNext := v.Arg(latchPredIdx)
		st, ok := goir.ExtractConstStep(ivNext, v.ID(), bits)
		if ok && (st == 1 || st == -1) {
			return v.ID(), ivNext.ID(), v.TypeID(), latchPredIdx, true
		}
	}
	return ssa.NoValue, ssa.NoValue, 0, -1, false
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

	allowSuspend := funcAllowsSuspendLoopPoll(pkg, fn, facts, specFacts)
	var maySuspendCall func(goir.Value) bool
	if allowSuspend {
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
		if !allowSuspend || !goir.LoopMaySpinOrBlock(fn, dt, L, loops, irred, maySuspendCall) {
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
	hasSelect := false
	for _, bid := range L.Blocks {
		inLoop[bid] = true
		b := fn.Block(bid)
		for vi := range b.NumValues() {
			if b.Value(vi).Op() == goir.OpChanSelect {
				hasSelect = true
				break
			}
		}
	}
	// If the loop contains OpChanSelect, reusable loop select descriptors
	// remove the per-iteration heap allocation that previously serviced STW GC
	// on closed/buffered ready channels. Require a true unconditional yield
	// (not OpChanSend/OpChanRecv/OpChanSelect) before eliding the loop poll.
	hasUncondSuspend := make(map[ssa.BlockID]bool, len(L.Blocks))
	anySuspend := false
	for _, bid := range L.Blocks {
		if blockHasUncondSuspend(fn.Block(bid), !hasSelect) {
			hasUncondSuspend[bid] = true
			anySuspend = true
		}
	}
	if !anySuspend {
		return false
	}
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

func blockHasUncondSuspend(b goir.Block, allowChanOps bool) bool {
	for vi := range b.NumValues() {
		v := b.Value(vi)
		switch v.Op() {
		case goir.OpCoroSuspend:
			return true
		case goir.OpChanSend, goir.OpChanRecv:
			if allowChanOps && !v.HasFlag(goir.FlagNonBlock) {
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
		if !L.Contains(s) {
			continue
		}
		if headerAlreadyPolled(fn, s) {
			return true
		}
		sb := fn.Block(s)
		for ssi := range sb.NumSuccs() {
			ss := sb.Succ(ssi)
			if L.Contains(ss) && headerAlreadyPolled(fn, ss) {
				return true
			}
		}
	}
	for _, latch := range L.Latches {
		if headerAlreadyPolled(fn, latch) {
			return true
		}
		lb := fn.Block(latch)
		for pi := range lb.NumPreds() {
			p := lb.Pred(pi)
			if L.Contains(p) && headerAlreadyPolled(fn, p) {
				return true
			}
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
