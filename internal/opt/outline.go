package opt

import (
	"cmp"
	"fmt"
	"slices"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/opt/inline"
	"github.com/xgo-dev/llgo/internal/ssa"
)

const (
	outlineMinFuncValues   = 8192
	outlineMinFuncBlocks   = 512
	outlineMinRegionVals   = 256
	outlineTargetMaxVals   = 2048
	outlinePackParamThresh = 8
	outlineMaxDirectParams = 48
	outlineMaxPackParams   = 48
	outlineMaxResults      = 8
	outlineMaxResultBytes  = 256
	outlineHugeOptNoneVals = 16384
	outlineMaxPostDomWalk  = 64
	outlineMaxRegionsPerFn = 64
)

type outlineConfig struct {
	minFuncVals   int
	minFuncBlocks int
	minRegionVals int
}

func defaultOutlineConfig() outlineConfig {
	return outlineConfig{
		minFuncVals:   outlineMinFuncValues,
		minFuncBlocks: outlineMinFuncBlocks,
		minRegionVals: outlineMinRegionVals,
	}
}

type postDomTree struct {
	vExit ssa.BlockID
	idom  []ssa.BlockID
	tin   []int32
	tout  []int32
}

func (p *postDomTree) postDominates(a, b ssa.BlockID) bool {
	if p == nil || uint64(a) >= uint64(len(p.tin)) || uint64(b) >= uint64(len(p.tin)) {
		return false
	}
	if p.tin[a] == 0 || p.tin[b] == 0 {
		return false
	}
	return p.tin[a] <= p.tin[b] && p.tout[b] <= p.tout[a]
}

func buildPostDomTree(fn goir.Func, rpo []ssa.BlockID, inRPO []bool) *postDomTree {
	nBlocks := fn.NumBlocks()
	vExit := ssa.BlockID(nBlocks)
	n := nBlocks + 1

	revSuccs := make([][]ssa.BlockID, n)
	revPreds := make([][]ssa.BlockID, n)
	for _, bid := range rpo {
		b := fn.Block(bid)
		if b.NumSuccs() == 0 {
			revSuccs[vExit] = append(revSuccs[vExit], bid)
			revPreds[bid] = append(revPreds[bid], vExit)
			continue
		}
		for si := range b.NumSuccs() {
			s := b.Succ(si)
			if int(s) < nBlocks && inRPO[s] {
				revSuccs[s] = append(revSuccs[s], bid)
				revPreds[bid] = append(revPreds[bid], s)
			}
		}
	}

	seen := make([]bool, n)
	post := make([]ssa.BlockID, 0, len(rpo)+1)
	type frame struct {
		b   ssa.BlockID
		idx int
	}
	stack := make([]frame, 1, 32)
	stack[0] = frame{b: vExit}
	seen[vExit] = true
	for len(stack) > 0 {
		tos := len(stack) - 1
		cur := stack[tos].b
		adj := revSuccs[cur]
		if idx := stack[tos].idx; idx < len(adj) {
			stack[tos].idx++
			nxt := adj[idx]
			if !seen[nxt] {
				seen[nxt] = true
				stack = append(stack, frame{b: nxt})
			}
			continue
		}
		post = append(post, cur)
		stack = stack[:tos]
	}

	rpoIdx := make([]int32, n)
	idom := make([]ssa.BlockID, n)
	for i := range n {
		rpoIdx[i] = -1
		idom[i] = ssa.NoBlock
	}
	revRPO := make([]ssa.BlockID, len(post))
	for i, b := range post {
		pos := len(post) - 1 - i
		revRPO[pos] = b
		rpoIdx[b] = int32(pos)
	}
	idom[vExit] = vExit

	intersect := func(b1, b2 ssa.BlockID) ssa.BlockID {
		for b1 != b2 {
			for rpoIdx[b1] > rpoIdx[b2] {
				b1 = idom[b1]
			}
			for rpoIdx[b2] > rpoIdx[b1] {
				b2 = idom[b2]
			}
		}
		return b1
	}

	for changed := true; changed; {
		changed = false
		for _, b := range revRPO[1:] {
			newIDom := ssa.NoBlock
			for _, p := range revPreds[b] {
				if idom[p] == ssa.NoBlock {
					continue
				}
				if newIDom == ssa.NoBlock {
					newIDom = p
				} else {
					newIDom = intersect(p, newIDom)
				}
			}
			if newIDom != ssa.NoBlock && idom[b] != newIDom {
				idom[b] = newIDom
				changed = true
			}
		}
	}

	children := make([][]ssa.BlockID, n)
	for _, b := range revRPO[1:] {
		p := idom[b]
		if p != ssa.NoBlock && p != b {
			children[p] = append(children[p], b)
		}
	}

	tin := make([]int32, n)
	tout := make([]int32, n)
	var timer int32
	timer++
	tin[vExit] = timer
	domStack := make([]frame, 1, 32)
	domStack[0] = frame{b: vExit}
	for len(domStack) > 0 {
		tos := len(domStack) - 1
		b := domStack[tos].b
		ch := children[b]
		if idx := domStack[tos].idx; idx < len(ch) {
			domStack[tos].idx++
			c := ch[idx]
			timer++
			tin[c] = timer
			domStack = append(domStack, frame{b: c})
			continue
		}
		tout[b] = timer
		domStack = domStack[:tos]
	}

	return &postDomTree{vExit: vExit, idom: idom, tin: tin, tout: tout}
}

type outlinePassPhi struct {
	phiID    ssa.ValueID
	extValID ssa.ValueID
}

type outlineRegion struct {
	entry         ssa.BlockID
	exit          ssa.BlockID
	blocks        []ssa.BlockID
	numVals       int
	hasRet        bool
	maySuspend    bool
	packArgs      bool
	liveIn        []ssa.ValueID
	rematVals     []ssa.ValueID
	directLiveOut []ssa.ValueID
	exitPhis      []goir.Value
	passExitPhis  []outlinePassPhi
	resTypes      []goir.TypeID

	// Populated during emission.
	helperSym       string
	entryLoc        goir.SrcLoc
	argsStructTID   goir.TypeID
	argsPtrTID      goir.TypeID
	callMemOut      ssa.ValueID
	callExitPhiVals map[ssa.ValueID]ssa.ValueID
}

func runOutline(work *goir.Package, facts *ipa.ProgramFacts, opts Options) error {
	return runOutlineWithConfig(work, facts, opts, defaultOutlineConfig())
}

func runOutlineWithConfig(work *goir.Package, facts *ipa.ProgramFacts, opts Options, cfg outlineConfig) error {
	if work == nil || work.Policy().IsRuntimePkg() {
		return nil
	}
	// Never outline unreachable functions: newly synthesized $outline#N helpers
	// are absent from Stage 2 IPA and would otherwise be treated as live by
	// LiveDefinedFuncsForPkg, resurrecting dead cross-package callees (e.g.
	// time.parse$outline#0 pulling time.initLocal -> registry.OpenKey / syscall).
	liveSet := facts.LiveDefinedFuncsForPkg(work, nil)
	origCount := work.NumFuncs()
	for fi := range origCount {
		fn := work.FuncAt(fi)
		if !fn.Valid() || !fn.IsDefined() {
			continue
		}
		if liveSet != nil && !liveSet[fn.Sym()] {
			continue
		}
		if opts.Target != nil && fn.NumValues() > outlineHugeOptNoneVals && inline.IsPGOHotFunc(opts.Target, fn.Sym()) {
			work.SetPGOHot(fn.Sym())
		}
		if fn.NumValues() < cfg.minFuncVals && fn.NumBlocks() < cfg.minFuncBlocks {
			continue
		}
		if !isOutlineEligibleFunc(fn) {
			continue
		}
		regions := findOutlineRegions(work, fn, facts, opts, cfg)
		if len(regions) == 0 {
			continue
		}
		if err := applyOutlineRegions(work, fn, regions, facts, opts); err != nil {
			return fmt.Errorf("outline %s: %w", fn.Sym(), err)
		}
	}
	return nil
}

func isOutlineEligibleFunc(fn goir.Func) bool {
	if !fn.IsDefined() || fn.NumBlocks() < 3 {
		return false
	}
	if fn.IsNoSplit() || fn.IsNoWriteBarrier() || fn.IsNoWriteBarrierRec() ||
		fn.IsWrapper() || fn.IsCoroResume() || fn.IsCoroResumeUnwind() ||
		fn.Sig().IsNativeFunc() || fn.IsExported() || fn.WasmExportName() != "" ||
		fn.TargetFeatures() != "" {
		return false
	}
	b0 := fn.BlockAt(0)
	for vi := range b0.NumValues() {
		if b0.Value(vi).Op() == goir.OpInitMem {
			return true
		}
	}
	return false
}

func isOutlineForbiddenOp(v goir.Value) bool {
	switch v.Op() {
	case goir.OpInvalid, goir.OpInitMem, goir.OpParam, goir.OpClosureEnv,
		goir.OpDeferPush, goir.OpDeferRun, goir.OpRecover,
		goir.OpCoroAllocFrame, goir.OpCoroSuspend:
		return true
	case goir.OpAlloc:
		return v.HasFlag(goir.FlagDStackSlot)
	}
	return false
}

func isOutlineRematOp(op goir.Op) bool {
	switch op {
	case goir.OpConstInt, goir.OpConstFloat, goir.OpConstString,
		goir.OpConstNil, goir.OpConstZero, goir.OpUndef,
		goir.OpGlobalAddr, goir.OpFuncAddr:
		return true
	}
	return false
}

type outlineAnalysis struct {
	pkg             *goir.Package
	fn              goir.Func
	facts           *ipa.ProgramFacts
	specFacts       map[string]ipa.FuncFacts
	cfg             outlineConfig
	dt              *ssa.DomTree
	pdt             *postDomTree
	rpo             []ssa.BlockID
	rpoPos          []int
	inRPO           []bool
	origInMem       []ssa.ValueID
	hasMemPhi       []bool
	predsInRPO      []int
	useIdx          goir.ValueUseIndex
	ctrlBlocks      [][]ssa.BlockID
	hasDefer        bool
	hasForbidden    []bool
	subVals         []int
	subHasForbidden []bool
	blockDepth      []int
	isLoopHeader    []bool
	loopHeaderOf    []ssa.BlockID
	boolTID         goir.TypeID
	parentResBytes  int64
	totalVals       int

	// Reusable epoch marks for zero-alloc per-candidate checks.
	blkMark     []uint32
	blkEpoch    uint32
	valMark     []uint32
	valEpoch    uint32
	rematMark   []uint32
	liveOutMark []uint32
	plainAllocs []bool // ValueIDs derived from non-dstack non-cross-suspend local OpAlloc
}

func findOutlineRegions(
	pkg *goir.Package,
	fn goir.Func,
	facts *ipa.ProgramFacts,
	opts Options,
	cfg outlineConfig,
) []*outlineRegion {
	dt := fn.DomTree()
	rpo := dt.RPO()
	nBlocks := fn.NumBlocks()
	nVals := fn.NumValues()
	if len(rpo) < 3 {
		return nil
	}

	inRPO := make([]bool, nBlocks)
	rpoPos := make([]int, nBlocks)
	for i := range rpoPos {
		rpoPos[i] = -1
	}
	for i, bid := range rpo {
		inRPO[bid] = true
		rpoPos[bid] = i
	}

	pdt := buildPostDomTree(fn, rpo, inRPO)
	loops := fn.Loops()
	blockDepth := make([]int, nBlocks)
	isLoopHeader := make([]bool, nBlocks)
	loopHeaderOf := make([]ssa.BlockID, nBlocks)
	for i := range loopHeaderOf {
		loopHeaderOf[i] = ssa.NoBlock
	}
	for _, lp := range loops {
		isLoopHeader[lp.Header] = true
		for _, b := range lp.Blocks {
			if int(b) < nBlocks {
				blockDepth[b]++
				loopHeaderOf[b] = lp.Header
			}
		}
	}

	hasDefer := fn.HasFeature(goir.FeatHasDefer)
	hasForbidden := make([]bool, nBlocks)
	hasMemPhi := make([]bool, nBlocks)
	predsInRPO := make([]int, nBlocks)
	ctrlBlocks := make([][]ssa.BlockID, nVals)
	totalVals := 0

	for _, bid := range rpo {
		b := fn.Block(bid)
		totalVals += b.NumValues()
		for pi := range b.NumPreds() {
			if p := b.Pred(pi); int(p) < nBlocks && inRPO[p] {
				predsInRPO[bid]++
			}
		}
		if hasDefer && b.Kind() == goir.BlockRet {
			hasForbidden[bid] = true
		}
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op() == goir.OpPhi && v.IsMemory() {
				hasMemPhi[bid] = true
			}
			if isOutlineForbiddenOp(v) {
				hasForbidden[bid] = true
			}
		}
		for ci := range b.NumControls() {
			if cid := b.Control(ci); cid != ssa.NoValue && int(cid) < nVals {
				ctrlBlocks[cid] = append(ctrlBlocks[cid], bid)
			}
		}
	}

	subVals := make([]int, nBlocks)
	subHasForbidden := make([]bool, nBlocks)
	for i := len(rpo) - 1; i >= 0; i-- {
		bid := rpo[i]
		subVals[bid] = fn.Block(bid).NumValues()
		subHasForbidden[bid] = hasForbidden[bid]
		for _, ch := range dt.Children(bid) {
			subVals[bid] += subVals[ch]
			if subHasForbidden[ch] {
				subHasForbidden[bid] = true
			}
		}
	}

	var parentResBytes int64
	sig := fn.Sig()
	for ri := range sig.NumResults() {
		parentResBytes += sig.Result(ri).Size()
	}

	a := &outlineAnalysis{
		pkg:             pkg,
		fn:              fn,
		facts:           facts,
		specFacts:       opts.SpecFacts,
		cfg:             cfg,
		dt:              dt,
		pdt:             pdt,
		rpo:             rpo,
		rpoPos:          rpoPos,
		inRPO:           inRPO,
		origInMem:       goir.ComputeBlockInMem(fn, rpo),
		hasMemPhi:       hasMemPhi,
		predsInRPO:      predsInRPO,
		useIdx:          goir.BuildUseIndex(fn, rpo),
		ctrlBlocks:      ctrlBlocks,
		hasDefer:        hasDefer,
		hasForbidden:    hasForbidden,
		subVals:         subVals,
		subHasForbidden: subHasForbidden,
		blockDepth:      blockDepth,
		isLoopHeader:    isLoopHeader,
		loopHeaderOf:    loopHeaderOf,
		parentResBytes:  parentResBytes,
		totalVals:       totalVals,
		blkMark:         make([]uint32, nBlocks),
		valMark:         make([]uint32, nVals),
		rematMark:       make([]uint32, nVals),
		liveOutMark:     make([]uint32, nVals),
		plainAllocs:     computePlainStackAllocValues(fn, rpo),
	}

	var cands []*outlineRegion
	type regKey struct{ entry, exit ssa.BlockID }
	seenCand := make(map[regKey]bool)

	addCand := func(entry, exit ssa.BlockID, blocks []ssa.BlockID) {
		k := regKey{entry: entry, exit: exit}
		if seenCand[k] {
			return
		}
		seenCand[k] = true
		if r := a.evalCandidate(entry, exit, blocks); r != nil {
			cands = append(cands, r)
		}
	}

	maxSubVals := totalVals * 85 / 100
	var tmpBlocks []ssa.BlockID

	for _, e := range rpo[1:] {
		if isLoopHeader[e] || blockDepth[e] > 1 || hasForbidden[e] {
			continue
		}
		if blockDepth[e] == 1 && pdt.postDominates(e, loopHeaderOf[e]) {
			continue
		}

		// Family 1: Dominator-subtree region Sub(e) (switch arms, string-switch arms, if-bodies).
		if !subHasForbidden[e] && subVals[e] >= cfg.minRegionVals && subVals[e] <= maxSubVals {
			tmpBlocks = a.collectDomSubtree(e, tmpBlocks[:0])
			if exit, ok := a.checkSingleNormalExit(tmpBlocks); ok {
				addCand(e, exit, slices.Clone(tmpBlocks))
			}
		}

		// Family 2: SESE hammock / sequential chain (e, x) guided by post-dominators.
		if subVals[e] >= cfg.minRegionVals {
			x := pdt.idom[e]
			for hops := 0; hops < outlineMaxPostDomWalk && x != ssa.NoBlock && x != pdt.vExit; hops++ {
				if !dt.Dominates(e, x) || blockDepth[x] != blockDepth[e] || isLoopHeader[x] {
					break
				}
				est := subVals[e] - subVals[x]
				if est > outlineTargetMaxVals*2 {
					break
				}
				if est >= cfg.minRegionVals && est <= maxSubVals {
					var ok bool
					tmpBlocks, ok = a.collectHammock(e, x, tmpBlocks[:0])
					if ok {
						addCand(e, x, slices.Clone(tmpBlocks))
						break
					}
				}
				x = pdt.idom[x]
			}
		}
	}

	if len(cands) == 0 {
		return nil
	}

	// Deterministic selection: prefer regions in [minRegionVals, outlineTargetMaxVals]
	// (larger first to avoid over-fragmenting switch arms), then oversized regions
	// (smaller first), breaking ties by entry/exit RPO order.
	slices.SortFunc(cands, func(x, y *outlineRegion) int {
		xInWin := x.numVals <= outlineTargetMaxVals
		yInWin := y.numVals <= outlineTargetMaxVals
		if xInWin != yInWin {
			if xInWin {
				return -1
			}
			return 1
		}
		if xInWin {
			if c := cmp.Compare(y.numVals, x.numVals); c != 0 {
				return c
			}
		} else {
			if c := cmp.Compare(x.numVals, y.numVals); c != 0 {
				return c
			}
		}
		if c := cmp.Compare(rpoPos[x.entry], rpoPos[y.entry]); c != 0 {
			return c
		}
		return cmp.Compare(x.exit, y.exit)
	})

	claimed := make([]bool, nBlocks)
	var selected []*outlineRegion
	for _, r := range cands {
		if len(selected) >= outlineMaxRegionsPerFn {
			break
		}
		overlap := false
		for _, b := range r.blocks {
			if claimed[b] {
				overlap = true
				break
			}
		}
		if overlap {
			continue
		}
		// Never let an exit land inside another already-selected region's interior.
		if r.exit != ssa.NoBlock && claimed[r.exit] {
			isEntry := false
			for _, prev := range selected {
				if prev.entry == r.exit {
					isEntry = true
					break
				}
			}
			if !isEntry {
				continue
			}
		}
		// Never claim a block that is the exit of an already-selected region unless it is r.entry.
		exitConflict := false
		for _, prev := range selected {
			if prev.exit != ssa.NoBlock && prev.exit != r.entry {
				for _, b := range r.blocks {
					if b == prev.exit {
						exitConflict = true
						break
					}
				}
			}
			if exitConflict {
				break
			}
		}
		if exitConflict {
			continue
		}
		for _, b := range r.blocks {
			claimed[b] = true
		}
		selected = append(selected, r)
	}

	slices.SortFunc(selected, func(x, y *outlineRegion) int {
		return cmp.Compare(rpoPos[x.entry], rpoPos[y.entry])
	})
	return selected
}
