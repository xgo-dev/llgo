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
	escapes []bool,
) {
	if facts == nil || !facts.Func(fn.Sym()).MaySuspend() {
		return
	}

	anyDeferMaySuspend := false
	for _, bid := range rpo {
		b := fn.Block(bid)
		for vi := range b.NumValues() {
			v := fn.Value(b.ValueID(vi))
			if v.Op() == goir.OpDeferPush {
				sym := v.SymName()
				if sym == "" || facts.Func(sym).MaySuspend() {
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
			if isSuspendSite(pkg, fn, fn.Value(vid), facts, anyDeferMaySuspend) {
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
		return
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

		outBV := lv.LiveOut(bid)
		for u := outBV.Next(0); u >= 0; u = outBV.Next(u + 1) {
			setLive(ssa.ValueID(u))
		}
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

	// Mark native-stack candidate allocations (OpAlloc, OpHeapAlloc, OpMapMake)
	// whose derived values cross a suspend site or live in a suspending loop.
	for _, allocID := range allocSites {
		if escapes[allocID] {
			continue
		}
		op := fn.Value(allocID).Op()
		if op != goir.OpAlloc && op != goir.OpHeapAlloc && op != goir.OpMapMake {
			continue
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
			escapes[allocID] = true
			continue
		}

		seen := make(map[ssa.ValueID]bool, 8)
		queue := []ssa.ValueID{allocID}
		seen[allocID] = true
		for head := 0; head < len(queue); head++ {
			cur := queue[head]
			if crossSuspend[cur] {
				escapes[allocID] = true
				break
			}
			for _, nxt := range flowsTo[cur] {
				if !seen[nxt] {
					seen[nxt] = true
					queue = append(queue, nxt)
				}
			}
		}
	}
}

func isSuspendSite(pkg *goir.Package, fn goir.Func, v goir.Value, facts *ipa.ProgramFacts, anyDeferMaySuspend bool) bool {
	switch v.Op() {
	case goir.OpCall:
		sym := v.SymName()
		if sym == "runtime.tlsPtr" || sym == "runtime.coroFreeFrame" {
			return false
		}
		return facts.Func(sym).MaySuspend()
	case goir.OpIfaceCall:
		if facts.IsSharedStdPkg(pkg.PkgPath()) || facts.ProgramCaps().PluginHostOpenWorld {
			return true
		}
		sf := facts.IfaceSlotForPkg(pkg.PkgPath(), v.SymName())
		if mono, ok := sf.MonomorphicTarget(); ok {
			return facts.Func(mono).MaySuspend()
		}
		if bi, ok := sf.BimorphicTargets(); ok {
			return facts.Func(bi[0]).MaySuspend() || facts.Func(bi[1]).MaySuspend()
		}
		return true
	case goir.OpCallIndirect, goir.OpChanSend, goir.OpChanRecv, goir.OpChanSelect:
		return true
	case goir.OpPreemptCheck:
		return !fn.SuppressLoopPreempt()
	case goir.OpDeferRun:
		return anyDeferMaySuspend
	default:
		return false
	}
}
