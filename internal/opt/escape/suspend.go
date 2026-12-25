package escape

import (
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// markCrossSuspendAllocs marks allocations in fn that must not be placed on the
// native OS stack because their address (or a forward-reachable derived value)
// is live across a coroutine suspend site, is passed to a suspending call, or
// resides in a loop containing a suspend site. Running before backward escape
// propagation also ensures any inner allocation stored into a cross-suspend
// container is promoted to heap so no heap object points to the native stack.
func markCrossSuspendAllocs(
	pkg *goir.Package,
	fn goir.Func,
	rpo []ssa.BlockID,
	blockLoops [][]*ssa.Loop,
	allocSites []ssa.ValueID,
	flowsTo [][]ssa.ValueID,
	facts *ipa.ProgramFacts,
	specFacts map[string]ipa.FuncFacts,
	escapes []bool,
	visited []int32,
	visitGen *int32,
	bfsQueue []ssa.ValueID,
) []bool {
	if facts == nil {
		return nil
	}
	if fn.Interrupt() != "" || (pkg != nil && pkg.PkgPath() == "runtime" && fn.IsNoSplit()) {
		// Mirror Stage 5 (coro/lower.go): interrupt handlers and //go:nosplit
		// runtime primitives are never coroutine-split, so their stack locals
		// never cross a coroutine frame suspension.
		return nil
	}
	if !lookupFuncFacts(pkg, facts, specFacts, fn.Sym()).MaySuspend() {
		return nil
	}

	anyDeferMaySuspend := false
	for _, bid := range rpo {
		b := fn.Block(bid)
		for vi := range b.NumValues() {
			v := fn.Value(b.ValueID(vi))
			if v.Op() == goir.OpDeferPush {
				sym := v.SymName()
				if sym == "" || lookupFuncFacts(pkg, facts, specFacts, sym).MaySuspend() {
					anyDeferMaySuspend = true
					break
				}
			}
		}
		if anyDeferMaySuspend {
			break
		}
	}

	// Collect suspend sites per reachable block and mark enclosing loops.
	nVals := fn.NumValues()
	isSuspend := make([]bool, nVals)
	var suspendBlocks []ssa.BlockID
	loopHasSuspend := make(map[*ssa.Loop]bool)
	for _, bid := range rpo {
		b := fn.Block(bid)
		blkHasSuspend := false
		for vi := range b.NumValues() {
			vid := b.ValueID(vi)
			if isSuspendSite(pkg, fn, fn.Value(vid), facts, specFacts, anyDeferMaySuspend) {
				isSuspend[vid] = true
				blkHasSuspend = true
			}
		}
		if blkHasSuspend {
			suspendBlocks = append(suspendBlocks, bid)
			for _, L := range blockLoops[bid] {
				loopHasSuspend[L] = true
			}
		}
	}
	if len(suspendBlocks) == 0 {
		return nil
	}

	// Compute exact non-memory SSA values live across or passed into any suspend site.
	track := func(vid ssa.ValueID) bool {
		return !fn.Value(vid).IsMemory()
	}
	lv := fn.Liveness(track)
	crossSuspend := make([]bool, nVals)
	live := make([]bool, nVals)
	var liveList []ssa.ValueID
	setLive := func(vid ssa.ValueID) {
		if vid == ssa.NoValue || !track(vid) || live[vid] {
			return
		}
		live[vid] = true
		liveList = append(liveList, vid)
	}

	for _, bid := range suspendBlocks {
		for _, u := range liveList {
			live[u] = false
		}
		liveList = liveList[:0]

		lv.ForEachLiveOut(bid, setLive)
		b := fn.Block(bid)
		for ci := range b.NumControls() {
			setLive(b.Control(ci))
		}

		for vi := b.NumValues() - 1; vi >= 0; vi-- {
			vid := b.ValueID(vi)
			v := fn.Value(vid)
			if v.Op() == goir.OpPhi {
				continue
			}
			// vid is defined here; exclude vid itself from values live across vid.
			live[vid] = false

			if isSuspend[vid] {
				for _, u := range liveList {
					if live[u] {
						crossSuspend[u] = true
					}
				}
				// Operands passed into a suspend site (such as arguments to a
				// suspending call or channel op) may be held across suspension.
				for ai := range v.NumArgs() {
					arg := v.ArgID(ai)
					if arg != ssa.NoValue && track(arg) {
						crossSuspend[arg] = true
					}
				}
			}

			for ai := range v.NumArgs() {
				setLive(v.ArgID(ai))
			}
		}
	}

	// Mark native-stack candidate allocations (OpAlloc, OpHeapAlloc, OpMapMake,
	// OpSliceMake, OpMakeIface, OpMakeClosure) whose derived values cross a
	// suspend site or live in a suspending loop. OpConvert stack tmpBuf candidates
	// are recorded separately in noStackBuf so zero-copy FlagDStack views remain
	// eligible when their backing buffer does not live on the native stack.
	var noStackBuf []bool
	if len(visited) < nVals {
		visited = make([]int32, nVals)
		*visitGen = 0
	}
	if bfsQueue == nil {
		bfsQueue = make([]ssa.ValueID, 0, 16)
	}
	for _, allocID := range allocSites {
		if escapes[allocID] {
			continue
		}
		op := fn.Value(allocID).Op()
		isConv := op == goir.OpConvert
		if !isConv && op != goir.OpAlloc && op != goir.OpHeapAlloc && op != goir.OpMapMake &&
			op != goir.OpSliceMake && op != goir.OpMakeIface && op != goir.OpMakeClosure {
			continue
		}

		markBlocked := func() {
			if isConv {
				if noStackBuf == nil {
					noStackBuf = make([]bool, nVals)
				}
				noStackBuf[allocID] = true
			} else {
				escapes[allocID] = true
			}
		}

		allocBlk := fn.ValueBlock(allocID)
		inSuspendLoop := false
		for _, L := range blockLoops[allocBlk] {
			if loopHasSuspend[L] {
				inSuspendLoop = true
				break
			}
		}
		if inSuspendLoop {
			// Preserve conservative heap placement for explicit OpHeapAlloc inside
			// suspending loops, but allow pure stack OpAlloc temporaries (such as
			// struct/array composite literals) whose derived values stay strictly
			// within allocBlk with zero intervening suspend sites.
			if op != goir.OpAlloc || !isSameBlockTempNoSuspend(fn, allocID, allocBlk, isSuspend, flowsTo) {
				markBlocked()
				continue
			}
		}

		*visitGen++
		gen := *visitGen
		bfsQueue = bfsQueue[:0]
		visited[allocID] = gen
		bfsQueue = append(bfsQueue, allocID)
		for head := 0; head < len(bfsQueue); head++ {
			cur := bfsQueue[head]
			if crossSuspend[cur] {
				markBlocked()
				break
			}
			for _, nxt := range flowsTo[cur] {
				if visited[nxt] != gen {
					visited[nxt] = gen
					bfsQueue = append(bfsQueue, nxt)
				}
			}
		}
	}
	return noStackBuf
}

func isSuspendSite(
	pkg *goir.Package,
	fn goir.Func,
	v goir.Value,
	facts *ipa.ProgramFacts,
	specFacts map[string]ipa.FuncFacts,
	anyDeferMaySuspend bool,
) bool {
	return ipa.ValueMaySuspend(pkg, fn, v, facts, func(sym string) bool {
		return lookupFuncFacts(pkg, facts, specFacts, sym).MaySuspend()
	}, anyDeferMaySuspend)
}

// isSameBlockTempNoSuspend reports whether stack OpAlloc allocID and every
// forward-reachable derived value are defined and used strictly within
// allocBlk with no suspend site occurring between allocID and its last use.
func isSameBlockTempNoSuspend(
	fn goir.Func,
	allocID ssa.ValueID,
	allocBlk ssa.BlockID,
	isSuspend []bool,
	flowsTo [][]ssa.ValueID,
) bool {
	derived := map[ssa.ValueID]bool{allocID: true}
	work := []ssa.ValueID{allocID}
	for head := 0; head < len(work); head++ {
		cur := work[head]
		if fn.ValueBlock(cur) != allocBlk {
			return false
		}
		for _, nxt := range flowsTo[cur] {
			if !derived[nxt] {
				if fn.ValueBlock(nxt) != allocBlk {
					return false
				}
				derived[nxt] = true
				work = append(work, nxt)
			}
		}
	}

	b := fn.Block(allocBlk)
	allocPos := -1
	lastPos := -1
	for vi := range b.NumValues() {
		vid := b.ValueID(vi)
		if vid == allocID {
			allocPos = vi
			lastPos = vi
		}
		if derived[vid] && vi > lastPos {
			lastPos = vi
		}
		v := fn.Value(vid)
		for ai := range v.NumArgs() {
			if derived[v.ArgID(ai)] && vi > lastPos {
				lastPos = vi
				break
			}
		}
	}
	if allocPos < 0 {
		return false
	}
	// Ensure no block outside allocBlk uses any derived value (including terminators).
	for bi := range fn.NumBlocks() {
		ob := fn.BlockAt(bi)
		for ci := range ob.NumControls() {
			if derived[ob.Control(ci)] {
				return false
			}
		}
		if ssa.BlockID(bi) == allocBlk {
			continue
		}
		for vi := range ob.NumValues() {
			v := ob.Value(vi)
			for ai := range v.NumArgs() {
				if derived[v.ArgID(ai)] {
					return false
				}
			}
		}
	}
	for vi := allocPos + 1; vi <= lastPos; vi++ {
		if isSuspend[b.ValueID(vi)] {
			return false
		}
	}
	return true
}
