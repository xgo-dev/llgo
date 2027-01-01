package escape

import (
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// markCrossSuspendAllocs identifies non-escaping allocations in fn that must
// not be placed on the native OS stack because their address (or a derived
// value) is live across a coroutine suspend site or passed to a suspending
// call. Returns crossSusp (for OpAlloc/OpHeapAlloc/OpMapMake/OpSliceMake/
// OpMakeIface/OpMakeClosure) and noStackBuf (for OpConvert tmpBuf) without
// mutating escapes so true heap escapes remain distinct from Per-G LIFO
// dstack-eligible cross-suspend allocations.
func markCrossSuspendAllocs(
	pkg *goir.Package,
	fn goir.Func,
	rpo []ssa.BlockID,
	allocSites []ssa.ValueID,
	flowsTo [][]ssa.ValueID,
	facts *ipa.ProgramFacts,
	specFacts map[string]ipa.FuncFacts,
	escapes []bool,
	visited []int32,
	visitGen *int32,
	bfsQueue []ssa.ValueID,
) ([]bool, []bool) {
	if pkg != nil && pkg.PkgPath() == "runtime" && fn.IsNoSplit() {
		// Mirror coro/lower.go: //go:nosplit runtime primitives are
		// never coroutine-split, so their stack locals never cross a coroutine
		// frame suspension.
		return nil, nil
	}
	if facts != nil && !lookupFuncFacts(pkg, facts, specFacts, fn.Sym()).MaySuspend() {
		return nil, nil
	}

	anyDeferMaySuspend := false
	if facts != nil {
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
	}

	// Collect suspend sites per reachable block. When facts == nil, only
	// locally-known blocking OpChanSelect sites are tracked so blocking select
	// descriptors stay FlagCrossSuspend instead of demoting to native stack.
	nVals := fn.NumValues()
	isSuspend := make([]bool, nVals)
	var suspendBlocks []ssa.BlockID
	for _, bid := range rpo {
		b := fn.Block(bid)
		blkHasSuspend := false
		for vi := range b.NumValues() {
			vid := b.ValueID(vi)
			v := fn.Value(vid)
			susp := false
			if facts == nil {
				susp = v.Op() == goir.OpChanSelect && !v.HasFlag(goir.FlagNonBlock)
			} else {
				susp = isSuspendSite(pkg, fn, v, facts, specFacts, anyDeferMaySuspend)
			}
			if susp {
				isSuspend[vid] = true
				blkHasSuspend = true
			}
		}
		if blkHasSuspend {
			suspendBlocks = append(suspendBlocks, bid)
		}
	}
	if len(suspendBlocks) == 0 {
		return nil, nil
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
	// suspend site. OpConvert stack tmpBuf candidates are recorded separately in
	// noStackBuf so zero-copy FlagDStack views remain eligible when their backing
	// buffer does not live on the native stack.
	var crossSusp []bool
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
				if crossSusp == nil {
					crossSusp = make([]bool, nVals)
				}
				crossSusp[allocID] = true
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
	return crossSusp, noStackBuf
}

func combineBoolSlices(a, b []bool) []bool {
	if b == nil {
		return a
	}
	out := make([]bool, len(a))
	for i := range a {
		out[i] = a[i] || b[i]
	}
	return out
}

func canCrossSuspendDStackSlice(fn goir.Func, v goir.Value, elemT goir.Type) bool {
	if !elemT.Valid() || elemT.Size() <= 0 || elemT.Align() > 16 {
		return false
	}
	if v.NumArgs() == 3 {
		return false
	}
	if v.NumArgs() == 2 {
		k := v.Arg(0).Type().Kind()
		if k == goir.TypePointer || k == goir.TypeUnsafePtr {
			return false
		}
	}
	capN, ok := sliceMakeConstCap(fn, v)
	return ok && capN > 0 && capN <= MaxCrossSuspendDStackBytes/elemT.Size()
}

func canCrossSuspendDStackConvert(v goir.Value) bool {
	if isStringToBytes(v) {
		if src := v.Arg(0); src.Op() == goir.OpConstString {
			return int64(len(src.SymName())) <= goir.MaxStackConstStringBytes
		}
		return true
	}
	return isBytesToString(v)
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
