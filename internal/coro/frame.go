package coro

import (
	"cmp"
	"fmt"
	"slices"

	"github.com/xgo-dev/llgo/internal/bitvec"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// siteInfo holds internal per-suspend-site analysis details alongside SuspendSite.
type siteInfo struct {
	block       ssa.BlockID
	callVal     ssa.ValueID
	callPos     int           // instruction index of callVal in block
	splitEndPos int           // last instruction index belonging to callVal (including its OpSelectN projections)
	resultProjs []ssa.ValueID // data result ValueIDs (OpSelectN[0..N-1], or [callVal] if non-tuple data op)
	resultTypes []goir.TypeID // Go data result types corresponding to resultProjs
	resultsUsed bool          // true iff at least one value in resultProjs has a post-suspend use
	rematValues []ssa.ValueID // conditionally rematerializable values recreated in rnChildDone
}

// funcPlan holds the complete Stage 5 analysis result for one stackless function.
type funcPlan struct {
	pkgPath           string
	wordSize          int64
	addrSize          int64
	dt                *ssa.DomTree
	loops             []*ssa.Loop
	reachable         []bool
	layout            *FrameLayout
	sites             []siteInfo
	sitesByBlock      map[ssa.BlockID][]int // ordered site indices within each block
	valToSlot         map[ssa.ValueID]int   // spilled ValueID -> slot index in layout.Slots
	slotNeedsPtrCast  []bool                // true when slot holds mixed single-word ptr types as unsafe.Pointer
	promotedAllocs    map[ssa.ValueID]bool  // original OpAlloc ValueIDs promoted to OpHeapAlloc
	postSuspendBlocks map[ssa.BlockID]bool  // blocks reachable strictly after at least one suspend site
	uncondRemat       map[ssa.ValueID]bool  // zero-dependency pure constants/symbol addrs
	hasAnyDeferPush   bool
}

// AnalyzeFrame runs read-only Stage 5 suspend-site, loop, alloca-promotion,
// liveness, rematerialization, interference-coloring, and pointer-first frame
// layout analysis on fn without mutating its Package. Returns (nil, nil) if fn
// does not need stackless splitting.
func AnalyzeFrame(pkg *goir.Package, fn goir.Func, facts *ipa.ProgramFacts, opts Options) (*FrameLayout, error) {
	if pkg == nil || !fn.Valid() || !fn.IsDefined() {
		return nil, nil
	}
	if !opts.Mode.NeedsSplitting() {
		return nil, nil
	}
	if facts != nil && !facts.Func(fn.Sym()).MaySuspend() {
		return nil, nil
	}
	plan, err := analyzeFunc(pkg, fn, facts, opts)
	if err != nil || plan == nil {
		return nil, err
	}
	return plan.layout, nil
}

func analyzeFunc(pkg *goir.Package, fn goir.Func, facts *ipa.ProgramFacts, opts Options) (*funcPlan, error) {
	if !fn.Valid() || !fn.IsDefined() {
		return nil, nil
	}
	dt := ssa.BuildDomTreeWithCache(fn, opts.Cache)
	rpo := dt.RPO()
	if len(rpo) == 0 {
		return nil, nil
	}
	nBlocks := fn.NumBlocks()
	reachable := make([]bool, nBlocks)
	for _, b := range rpo {
		reachable[b] = true
	}

	// 1. Discover defer pushes and all suspend sites in deterministic RPO order.
	deferPushes, hasSuspDefer := collectDeferPushes(fn, rpo, facts)
	sites, sitesByBlock := findSuspendSites(pkg.PkgPath(), fn, rpo, facts, deferPushes, hasSuspDefer)
	if len(sites) == 0 {
		return nil, nil
	}

	// 2. Natural loop analysis (HasLoopSuspend + post-suspend loop/body policy).
	loops := dt.Loops(fn)
	inLoopBlock := make([]bool, nBlocks)
	for _, L := range loops {
		for _, b := range L.Blocks {
			if int(b) < nBlocks {
				inLoopBlock[b] = true
			}
		}
	}

	postSuspendBlocks := computePostSuspendBlocks(fn, sites, reachable)
	lastDeferRunPos, postSuspendHasDeferRun, anyPostSuspendDeferRun := computeDeferRunInfo(fn, rpo, sites, postSuspendBlocks)
	postSuspendHasLoop := false
	for _, L := range loops {
		if postSuspendBlocks[L.Header] {
			postSuspendHasLoop = true
			break
		}
	}
	postSuspendInsts := countPostSuspendInsts(fn, sites, sitesByBlock, postSuspendBlocks)

	// 3. Classify unconditionally rematerializable values and compute exact
	//    per-site live values via ssa.BuildLiveness.
	uncondRemat := make(map[ssa.ValueID]bool)
	for _, bid := range rpo {
		b := fn.Block(bid)
		for i := range b.NumValues() {
			vid := b.ValueID(i)
			if isUncondRematOp(fn.Value(vid).Op()) {
				uncondRemat[vid] = true
			}
		}
	}

	isTracked := func(vid ssa.ValueID) bool {
		return isSpillTrackedValue(fn, vid, uncondRemat)
	}

	lv := ssa.BuildLiveness(fn, isTracked)

	// Compute raw per-site live sets (before conditional rematerialization) and
	// detect whether each suspend call's results have any post-suspend uses.
	rawLive := make([]bitvec.BitVec, len(sites))
	for si := range sites {
		s := &sites[si]
		live := computeLiveAfterSite(fn, lv, s, isTracked)
		// Preserve tracked operands of dominating OpDeferPush when an OpDeferRun
		// is reachable after this suspend site (in case OpDeferPush returned mem
		// only without an explicit handle threaded into OpDeferRun).
		if len(deferPushes) > 0 && (postSuspendHasDeferRun || lastDeferRunPos[s.block] > s.splitEndPos) {
			for _, dp := range deferPushes {
				if !dt.Dominates(dp.block, s.block) {
					continue
				}
				if dp.block == s.block && dp.pos > s.callPos {
					continue
				}
				dpv := fn.Value(dp.val)
				for ai := range dpv.NumArgs() {
					arg := dpv.ArgID(ai)
					if isTracked(arg) {
						live.Set(int32(arg))
					}
				}
			}
		}
		rawLive[si] = live
		s.resultsUsed = anyResultUsedAfterSite(fn, lv, s)
	}

	// 4. Analyze address-taken / self-referential / loop-crossing OpAllocs and
	//    mark unsafe cross-suspend allocas for promotion before splitting.
	promotedAllocs, promotedList := findPromotedAllocs(fn, rpo, loops, sites, rawLive, lastDeferRunPos, anyPostSuspendDeferRun, facts)

	// 5. Apply conditional pure-value rematerialization (OpFieldAddr, slice/string/iface
	//    projections whose base value is already live across the same site) to trim
	//    unnecessary frame spills.
	siteLiveLists := make([][]ssa.ValueID, len(sites))
	for si := range sites {
		liveSlice, rematVals := pruneCondRemat(fn, rawLive[si], uncondRemat, isTracked)
		siteLiveLists[si] = liveSlice
		sites[si].rematValues = rematVals
	}

	// 6. Build interference-colored, pointer-first FrameLayout anchored to target ABI.
	wordSize := pkg.WordSize()
	addrSize := pkg.AddrSize()
	fl := NewFrameLayout(wordSize, addrSize)
	fl.resumeSym = fn.Sym() + ResumeSymSuffix
	fl.postSuspendHasLoop = postSuspendHasLoop
	fl.postSuspendInsts = postSuspendInsts
	fl.promotedAllocs = promotedList

	// Populate SuspendSite entries (DeadPtrSlot filled after slot coloring).
	fl.Sites = make([]SuspendSite, len(sites))
	for si := range sites {
		fl.Sites[si] = SuspendSite{
			StateID:    int32(si + 1),
			CallValue:  sites[si].callVal,
			Block:      sites[si].block,
			inLoop:     inLoopBlock[sites[si].block],
			LiveAcross: siteLiveLists[si],
		}
	}

	// Classify $resume hot vs Cold+MinSize policy (Proposal 03, section 3.1).
	threshold := opts.SmallBodyThreshold
	if threshold <= 0 {
		threshold = DefaultSmallBodyThreshold
	}
	if fl.HasLoopSuspend() {
		// Loop-suspending functions run steady-state iterations in $resume: ALWAYS hot.
		fl.resumeOpt = ResumeOptHot
	} else if opts.OptimizeSize {
		// Explicit -Oz on acyclic function: Cold + MinSize.
		fl.resumeOpt = ResumeOptColdMinSize
	} else if postSuspendHasLoop || postSuspendInsts > threshold {
		// Acyclic suspend followed by loops or heavy computation: normal hot opt.
		fl.resumeOpt = ResumeOptHot
	} else {
		// Small straight-line acyclic post-suspend continuation: Cold + MinSize.
		fl.resumeOpt = ResumeOptColdMinSize
	}

	// Collect all unique spilled values across all sites.
	isSpilledMap := make(map[ssa.ValueID]bool)
	var allSpilled []ssa.ValueID
	for _, list := range siteLiveLists {
		for _, vid := range list {
			if !isSpilledMap[vid] {
				isSpilledMap[vid] = true
				allSpilled = append(allSpilled, vid)
			}
		}
	}
	slices.Sort(allSpilled)

	maxInterf := opts.MaxInterferenceValues
	if maxInterf <= 0 {
		maxInterf = DefaultMaxInterferenceValues
	}

	valToSlot, slotNeedsPtrCast, usedLinear := colorAndPackSlots(
		fn, lv, fl, allSpilled, isSpilledMap, siteLiveLists, maxInterf,
	)
	fl.linearSlotFallback = usedLinear

	// Compute per-site DeadPtrSlot lists (every pointer slot not live at site si).
	nPtrSlots := len(fl.PtrSlots())
	if nPtrSlots > 0 {
		for si := range fl.Sites {
			liveSlot := make([]bool, nPtrSlots)
			for _, vid := range fl.Sites[si].LiveAcross {
				if slotIdx, ok := valToSlot[vid]; ok && slotIdx < nPtrSlots {
					liveSlot[slotIdx] = true
				}
			}
			var dead []int32
			for slotIdx := range nPtrSlots {
				if !liveSlot[slotIdx] {
					dead = append(dead, int32(slotIdx))
				}
			}
			fl.Sites[si].DeadPtrSlot = dead
		}
	}

	return &funcPlan{
		pkgPath:           pkg.PkgPath(),
		wordSize:          wordSize,
		addrSize:          addrSize,
		dt:                dt,
		loops:             loops,
		reachable:         reachable,
		layout:            fl,
		sites:             sites,
		sitesByBlock:      sitesByBlock,
		valToSlot:         valToSlot,
		slotNeedsPtrCast:  slotNeedsPtrCast,
		promotedAllocs:    promotedAllocs,
		postSuspendBlocks: postSuspendBlocks,
		uncondRemat:       uncondRemat,
		hasAnyDeferPush:   len(deferPushes) > 0,
	}, nil
}

type deferPushInfo struct {
	block      ssa.BlockID
	pos        int
	val        ssa.ValueID
	handleVal  ssa.ValueID // data handle produced by OpDeferPush, if any
	maySuspend bool
}

func collectDeferPushes(fn goir.Func, rpo []ssa.BlockID, facts *ipa.ProgramFacts) ([]deferPushInfo, bool) {
	var pushes []deferPushInfo
	anySusp := false
	for _, bid := range rpo {
		b := fn.Block(bid)
		for i := range b.NumValues() {
			vid := b.ValueID(i)
			v := fn.Value(vid)
			if v.Op() != goir.OpDeferPush {
				continue
			}
			sym := v.SymName()
			maySusp := true
			if sym != "" && facts != nil {
				maySusp = facts.Func(sym).MaySuspend()
			}
			if maySusp {
				anySusp = true
			}
			var handle ssa.ValueID
			if v.Type().IsTuple() {
				for j := i + 1; j < b.NumValues(); j++ {
					pv := fn.Value(b.ValueID(j))
					if pv.Op() == goir.OpSelectN && pv.ArgID(0) == vid && !pv.IsMemory() {
						handle = pv.ID()
						break
					}
				}
			} else if !v.IsMemory() {
				handle = vid
			}
			pushes = append(pushes, deferPushInfo{
				block:      bid,
				pos:        i,
				val:        vid,
				handleVal:  handle,
				maySuspend: maySusp,
			})
		}
	}
	return pushes, anySusp
}

func findSuspendSites(
	pkgPath string,
	fn goir.Func,
	rpo []ssa.BlockID,
	facts *ipa.ProgramFacts,
	deferPushes []deferPushInfo,
	hasSuspDefer bool,
) ([]siteInfo, map[ssa.BlockID][]int) {
	pushByHandle := make(map[ssa.ValueID]deferPushInfo, len(deferPushes))
	for _, dp := range deferPushes {
		if dp.handleVal != ssa.NoValue {
			pushByHandle[dp.handleVal] = dp
		}
	}

	var sites []siteInfo
	sitesByBlock := make(map[ssa.BlockID][]int)
	for _, bid := range rpo {
		b := fn.Block(bid)
		for pos := range b.NumValues() {
			vid := b.ValueID(pos)
			v := fn.Value(vid)
			if !isSuspendOp(pkgPath, fn, v, facts, pushByHandle, hasSuspDefer) {
				continue
			}

			// Collect result projections for this call/op.
			splitEnd := pos
			var resProjs []ssa.ValueID
			var resTypes []goir.TypeID

			if v.Type().IsTuple() {
				nElems := v.Type().NumTupleElems()
				nRes := nElems - 1
				resProjs = make([]ssa.ValueID, nRes)
				resTypes = make([]goir.TypeID, nRes)
				for ri := range nRes {
					resTypes[ri] = v.Type().TupleElemID(ri)
				}
				for j := pos + 1; j < b.NumValues(); j++ {
					pvid := b.ValueID(j)
					pv := fn.Value(pvid)
					if pv.Op() == goir.OpSelectN && pv.ArgID(0) == vid {
						idx := int(pv.AuxInt())
						if idx >= 0 && idx < nRes && !pv.IsMemory() {
							resProjs[idx] = pvid
						}
						splitEnd = j
					} else if pv.Op() != goir.OpSelectN {
						break
					}
				}
			} else if !v.IsMemory() {
				resProjs = []ssa.ValueID{vid}
				resTypes = []goir.TypeID{v.TypeID()}
			}

			si := len(sites)
			sites = append(sites, siteInfo{
				block:       bid,
				callVal:     vid,
				callPos:     pos,
				splitEndPos: splitEnd,
				resultProjs: resProjs,
				resultTypes: resTypes,
			})
			sitesByBlock[bid] = append(sitesByBlock[bid], si)
		}
	}
	return sites, sitesByBlock
}

func isSuspendOp(
	pkgPath string,
	fn goir.Func,
	v goir.Value,
	facts *ipa.ProgramFacts,
	pushByHandle map[ssa.ValueID]deferPushInfo,
	hasSuspDefer bool,
) bool {
	switch v.Op() {
	case goir.OpCall:
		sym := v.SymName()
		if sym == SymRuntimeTLSPtr || sym == SymRuntimeCoroFreeFrame {
			return false
		}
		if facts == nil {
			return true
		}
		return facts.Func(sym).MaySuspend()
	case goir.OpIfaceCall:
		if facts == nil || facts.IsSharedStdPkg(pkgPath) {
			return true
		}
		sf := facts.IfaceSlotForPkg(pkgPath, v.SymName())
		if mono, ok := sf.MonomorphicTarget(); ok {
			return facts.Func(mono).MaySuspend()
		}
		if bi, ok := sf.BimorphicTargets(); ok {
			return facts.Func(bi[0]).MaySuspend() || facts.Func(bi[1]).MaySuspend()
		}
		return true
	case goir.OpCallIndirect:
		return true
	case goir.OpChanSend, goir.OpChanRecv, goir.OpChanSelect:
		return true
	case goir.OpPreemptCheck:
		return !fn.SuppressLoopPreempt()
	case goir.OpDeferRun:
		if v.NumArgs() > 0 {
			if dp, ok := pushByHandle[v.ArgID(0)]; ok {
				return dp.maySuspend
			}
		}
		return hasSuspDefer
	default:
		return false
	}
}

func computePostSuspendBlocks(fn goir.Func, sites []siteInfo, reachable []bool) map[ssa.BlockID]bool {
	post := make(map[ssa.BlockID]bool)
	var queue []ssa.BlockID
	for _, s := range sites {
		b := fn.Block(s.block)
		for i := range b.NumSuccs() {
			succ := b.Succ(i)
			if int(succ) < len(reachable) && reachable[succ] && !post[succ] {
				post[succ] = true
				queue = append(queue, succ)
			}
		}
	}
	for head := 0; head < len(queue); head++ {
		cur := queue[head]
		b := fn.Block(cur)
		for i := range b.NumSuccs() {
			succ := b.Succ(i)
			if int(succ) < len(reachable) && reachable[succ] && !post[succ] {
				post[succ] = true
				queue = append(queue, succ)
			}
		}
	}
	return post
}

func isPlumbingOp(op goir.Op) bool {
	switch op {
	case goir.OpInvalid, goir.OpInitMem, goir.OpParam, goir.OpPhi, goir.OpSelectN:
		return true
	}
	return false
}

func countPostSuspendInsts(fn goir.Func, sites []siteInfo, sitesByBlock map[ssa.BlockID][]int, postSuspendBlocks map[ssa.BlockID]bool) int {
	count := 0
	for bid := range postSuspendBlocks {
		b := fn.Block(bid)
		for i := range b.NumValues() {
			if !isPlumbingOp(fn.Value(b.ValueID(i)).Op()) {
				count++
			}
		}
	}
	// For suspend-site blocks not already counted via postSuspendBlocks (acyclic
	// blocks), count instructions strictly after the block's earliest suspend site.
	for bid, siteIdxs := range sitesByBlock {
		if postSuspendBlocks[bid] || len(siteIdxs) == 0 {
			continue
		}
		startPos := sites[siteIdxs[0]].splitEndPos + 1
		b := fn.Block(bid)
		for i := startPos; i < b.NumValues(); i++ {
			if !isPlumbingOp(fn.Value(b.ValueID(i)).Op()) {
				count++
			}
		}
	}
	return count
}

func isUncondRematOp(op goir.Op) bool {
	switch op {
	case goir.OpConstInt, goir.OpConstFloat, goir.OpConstString,
		goir.OpConstNil, goir.OpConstZero, goir.OpUndef,
		goir.OpGlobalAddr, goir.OpFuncAddr:
		return true
	}
	return false
}

func isCondRematOp(v goir.Value) bool {
	if !v.IsPure() {
		return false
	}
	switch v.Op() {
	case goir.OpFieldAddr, goir.OpPtrAdd,
		goir.OpSlicePtr, goir.OpSliceLen, goir.OpSliceCap,
		goir.OpStringPtr, goir.OpStringLen,
		goir.OpIfaceData, goir.OpIfaceType,
		goir.OpClosureEnv:
		return v.NumArgs() > 0
	}
	return false
}

func computeLiveAfterSite(fn goir.Func, lv *ssa.Liveness, s *siteInfo, isTracked func(ssa.ValueID) bool) bitvec.BitVec {
	nVals := int32(fn.NumValues())
	live := bitvec.New(nVals)
	b := fn.Block(s.block)
	live.Copy(lv.LiveOut(s.block))

	for ci := range b.NumControls() {
		ctrl := b.Control(ci)
		if isTracked(ctrl) {
			live.Set(int32(ctrl))
		}
	}

	for pos := b.NumValues() - 1; pos > s.splitEndPos; pos-- {
		vid := b.ValueID(pos)
		v := fn.Value(vid)
		if v.Op() == goir.OpPhi {
			continue
		}
		if isTracked(vid) {
			live.Unset(int32(vid))
		}
		for ai := range v.NumArgs() {
			arg := v.ArgID(ai)
			if isTracked(arg) {
				live.Set(int32(arg))
			}
		}
	}

	// Unset the suspend call and all of its own result projections: they are
	// produced BY resuming the suspend site, never live before it.
	if isTracked(s.callVal) {
		live.Unset(int32(s.callVal))
	}
	for _, rp := range s.resultProjs {
		if rp != ssa.NoValue && isTracked(rp) {
			live.Unset(int32(rp))
		}
	}
	return live
}

func anyResultUsedAfterSite(fn goir.Func, lv *ssa.Liveness, s *siteInfo) bool {
	if len(s.resultProjs) == 0 {
		return false
	}
	projSet := make(map[ssa.ValueID]bool, len(s.resultProjs))
	for _, rp := range s.resultProjs {
		if rp != ssa.NoValue {
			projSet[rp] = true
		}
	}
	if len(projSet) == 0 {
		return false
	}
	b := fn.Block(s.block)
	for pos := s.splitEndPos + 1; pos < b.NumValues(); pos++ {
		v := fn.Value(b.ValueID(pos))
		for ai := range v.NumArgs() {
			if projSet[v.ArgID(ai)] {
				return true
			}
		}
	}
	for ci := range b.NumControls() {
		if projSet[b.Control(ci)] {
			return true
		}
	}
	for rp := range projSet {
		if lv.IsLiveOut(s.block, rp) {
			return true
		}
	}
	return false
}

// isSpillTrackedValue reports whether vid is a non-zero-sized Go data value
// tracked across suspend sites and $resume segment boundaries (shared by
// analyzeFunc and buildResumeFunc so spill and resume liveness policies stay aligned).
func isSpillTrackedValue(fn goir.Func, vid ssa.ValueID, uncondRemat map[ssa.ValueID]bool) bool {
	if vid == ssa.NoValue || int(vid) >= fn.NumValues() {
		return false
	}
	v := fn.Value(vid)
	if v.Op() == goir.OpInvalid || v.IsMemory() {
		return false
	}
	t := v.Type()
	if !t.Valid() || t.IsTuple() || t.Kind() == goir.TypeVoid || t.Size() == 0 {
		return false
	}
	return !uncondRemat[vid]
}

// computeDeferRunInfo precomputes per-block last OpDeferRun positions and
// post-suspend OpDeferRun presence once in O(blocks + insts) so site liveness
// and alloca-promotion checks run in O(1).
func computeDeferRunInfo(
	fn goir.Func,
	rpo []ssa.BlockID,
	sites []siteInfo,
	postSuspendBlocks map[ssa.BlockID]bool,
) (lastDeferRunPos []int, postSuspendHasDeferRun bool, anyPostSuspendDeferRun bool) {
	lastDeferRunPos = make([]int, fn.NumBlocks())
	for i := range lastDeferRunPos {
		lastDeferRunPos[i] = -1
	}
	for _, bid := range rpo {
		b := fn.Block(bid)
		for pos := range b.NumValues() {
			if fn.Value(b.ValueID(pos)).Op() == goir.OpDeferRun {
				lastDeferRunPos[bid] = pos
			}
		}
		if postSuspendBlocks[bid] && lastDeferRunPos[bid] >= 0 {
			postSuspendHasDeferRun = true
		}
	}
	anyPostSuspendDeferRun = postSuspendHasDeferRun
	if !anyPostSuspendDeferRun {
		for _, s := range sites {
			if lastDeferRunPos[s.block] > s.splitEndPos {
				anyPostSuspendDeferRun = true
				break
			}
		}
	}
	return lastDeferRunPos, postSuspendHasDeferRun, anyPostSuspendDeferRun
}

func pruneCondRemat(
	fn goir.Func,
	rawLive bitvec.BitVec,
	uncondRemat map[ssa.ValueID]bool,
	isTracked func(ssa.ValueID) bool,
) (spilled []ssa.ValueID, remat []ssa.ValueID) {
	kept := bitvec.New(rawLive.N)
	kept.Copy(rawLive)

	var candidates []ssa.ValueID
	for u := rawLive.Next(0); u >= 0; u = rawLive.Next(u + 1) {
		vid := ssa.ValueID(u)
		if isCondRematOp(fn.Value(vid)) {
			candidates = append(candidates, vid)
		}
	}

	rematSet := make(map[ssa.ValueID]bool)
	// Fixed-point loop over candidates (collected in ascending ValueID order):
	// drop a cond-remat candidate iff every operand is unconditionally
	// rematerializable, already in rematSet, or still in kept. Because the loop
	// iterates until convergence, chains like FieldAddr(FieldAddr(base, 0), 1)
	// resolve regardless of candidate order, and topoSortRemat orders emission.
	changed := true
	for changed {
		changed = false
		for _, vid := range candidates {
			if rematSet[vid] {
				continue
			}
			v := fn.Value(vid)
			allAvail := true
			for ai := range v.NumArgs() {
				arg := v.ArgID(ai)
				if uncondRemat[arg] || rematSet[arg] {
					continue
				}
				if !isTracked(arg) || !kept.Get(int32(arg)) {
					allAvail = false
					break
				}
			}
			if allAvail {
				// Any remaining kept value is spilled directly and does not depend
				// on vid for reconstruction; any rematerialized user sees vid in
				// rematSet and topoSortRemat emits vid before it.
				rematSet[vid] = true
				kept.Unset(int32(vid))
				changed = true
			}
		}
	}

	for u := kept.Next(0); u >= 0; u = kept.Next(u + 1) {
		spilled = append(spilled, ssa.ValueID(u))
	}
	// Order remat values topologically so operands are rematerialized before users.
	remat = topoSortRemat(fn, rematSet)
	return spilled, remat
}

func topoSortRemat(fn goir.Func, rematSet map[ssa.ValueID]bool) []ssa.ValueID {
	if len(rematSet) == 0 {
		return nil
	}
	keys := make([]ssa.ValueID, 0, len(rematSet))
	for vid := range rematSet {
		keys = append(keys, vid)
	}
	slices.Sort(keys)

	visited := make(map[ssa.ValueID]bool, len(keys))
	out := make([]ssa.ValueID, 0, len(keys))
	var visit func(vid ssa.ValueID)
	visit = func(vid ssa.ValueID) {
		if visited[vid] {
			return
		}
		visited[vid] = true
		v := fn.Value(vid)
		for ai := range v.NumArgs() {
			arg := v.ArgID(ai)
			if rematSet[arg] {
				visit(arg)
			}
		}
		out = append(out, vid)
	}
	for _, k := range keys {
		visit(k)
	}
	return out
}

// findPromotedAllocs identifies native-stack OpAlloc instructions whose address
// can survive across a suspend point (including live-across pointers, self-
// referential structs, loop-crossing allocas, address-escaping stores, and
// pointers passed to suspending calls/defers) so Stage 5 promotes ONLY unsafe
// cross-suspend allocas to OpHeapAlloc before splitting while keeping strictly
// post-suspend and non-cross-suspend locals on the native OS stack.
func findPromotedAllocs(
	fn goir.Func,
	rpo []ssa.BlockID,
	loops []*ssa.Loop,
	sites []siteInfo,
	rawLive []bitvec.BitVec,
	lastDeferRunPos []int,
	anyPostSuspendDeferRun bool,
	facts *ipa.ProgramFacts,
) (map[ssa.ValueID]bool, []ssa.ValueID) {
	// Precompute which blocks can reach at least one suspend site.
	siteBlocks := make(map[ssa.BlockID]bool, len(sites))
	siteSet := make(map[ssa.ValueID]bool, len(sites))
	for _, s := range sites {
		siteBlocks[s.block] = true
		siteSet[s.callVal] = true
	}

	// Precompute backward reachability from all suspend-site blocks.
	canReachSiteBlock := make(map[ssa.BlockID]bool, len(rpo))
	var bq []ssa.BlockID
	for sb := range siteBlocks {
		canReachSiteBlock[sb] = true
		bq = append(bq, sb)
	}
	for head := 0; head < len(bq); head++ {
		cur := bq[head]
		b := fn.Block(cur)
		for pi := range b.NumPreds() {
			p := b.Pred(pi)
			if !canReachSiteBlock[p] {
				canReachSiteBlock[p] = true
				bq = append(bq, p)
			}
		}
	}

	// Precompute loops that contain at least one suspend site.
	suspLoopBlocks := make(map[ssa.BlockID]bool)
	for _, L := range loops {
		hasSusp := false
		for _, b := range L.Blocks {
			if siteBlocks[b] {
				hasSusp = true
				break
			}
		}
		if hasSusp {
			for _, b := range L.Blocks {
				suspLoopBlocks[b] = true
			}
		}
	}

	// Build use-list across all reachable blocks for fast derived-pointer tracing.
	users := make(map[ssa.ValueID][]ssa.ValueID)
	retControls := make(map[ssa.ValueID]bool)
	for _, bid := range rpo {
		b := fn.Block(bid)
		for pos := range b.NumValues() {
			vid := b.ValueID(pos)
			v := fn.Value(vid)
			for ai := range v.NumArgs() {
				arg := v.ArgID(ai)
				users[arg] = append(users[arg], vid)
			}
		}
		if b.Kind() == goir.BlockRet || b.Kind() == goir.BlockExit {
			for ci := range b.NumControls() {
				retControls[b.Control(ci)] = true
			}
		}
	}

	// Determine whether a suspend site is reachable AFTER (block, pos).
	canReachSuspendAfter := func(bid ssa.BlockID, pos int) bool {
		// Same block has a suspend site after pos?
		for _, s := range sites {
			if s.block == bid && s.callPos > pos {
				return true
			}
		}
		b := fn.Block(bid)
		for si := range b.NumSuccs() {
			if canReachSiteBlock[b.Succ(si)] {
				return true
			}
		}
		return false
	}

	promoted := make(map[ssa.ValueID]bool)
	var promotedList []ssa.ValueID

	for _, bid := range rpo {
		b := fn.Block(bid)
		for pos := range b.NumValues() {
			vid := b.ValueID(pos)
			v := fn.Value(vid)
			if v.Op() != goir.OpAlloc {
				continue
			}
			// Allocations already routed to Per-G dstack are off the native OS stack.
			if v.UsesDStack() {
				continue
			}

			// Find pointer result ValueID of this OpAlloc.
			ptrID := ssa.NoValue
			if v.Type().IsTuple() {
				for j := pos + 1; j < b.NumValues(); j++ {
					pv := fn.Value(b.ValueID(j))
					if pv.Op() == goir.OpSelectN && pv.ArgID(0) == vid && !pv.IsMemory() {
						ptrID = pv.ID()
						break
					}
				}
			} else if !v.IsMemory() {
				ptrID = vid
			}
			if ptrID == ssa.NoValue {
				continue
			}

			// If no suspend site is reachable after this allocation (and it's not
			// inside a suspending loop), this alloca is strictly post-suspend and
			// completely safe on the native OS stack!
			if !canReachSuspendAfter(bid, pos) && !suspLoopBlocks[bid] {
				continue
			}

			// Compute transitive closure of values derived from ptrID.
			derived := map[ssa.ValueID]bool{ptrID: true}
			work := []ssa.ValueID{ptrID}
			unsafe := false

			for head := 0; head < len(work) && !unsafe; head++ {
				cur := work[head]
				// Check 1: Is cur directly live across any suspend site?
				for si := range rawLive {
					if rawLive[si].Get(int32(cur)) {
						unsafe = true
						break
					}
				}
				if unsafe {
					break
				}
				// Check 2: Returned / exited directly?
				if retControls[cur] {
					unsafe = true
					break
				}
				// Inspect all users of cur.
				pushDerived := func(id ssa.ValueID) {
					if !derived[id] {
						derived[id] = true
						work = append(work, id)
					}
				}
				for _, uid := range users[cur] {
					uv := fn.Value(uid)
					switch uv.Op() {
					case goir.OpFieldAddr, goir.OpIndexAddr, goir.OpPtrAdd,
						goir.OpConvert, goir.OpPhi,
						goir.OpSliceMake, goir.OpSliceSub, goir.OpSlicePtr,
						goir.OpStringPtr, goir.OpIfaceData, goir.OpClosureEnv,
						goir.OpMakeIface, goir.OpTypeAssert, goir.OpMakeTuple, goir.OpSelectN:
						pushDerived(uid)
					case goir.OpLoad, goir.OpNilCheck, goir.OpBoundsCheck, goir.OpSliceBoundsCheck,
						goir.OpSliceLen, goir.OpSliceCap, goir.OpStringLen, goir.OpIfaceType,
						goir.OpMemZero, goir.OpKeepAlive,
						goir.OpCmpEQ, goir.OpCmpNE, goir.OpCmpLT, goir.OpCmpLE, goir.OpCmpGT, goir.OpCmpGE:
						// Pure dereference, metadata read, or comparison does not escape address.
					case goir.OpStore:
						// Storing cur as the VALUE (arg[1]) into any memory (including
						// self-referential struct `s.self = &s`) escapes the address.
						if uv.NumArgs() >= 2 && uv.ArgID(1) == cur {
							unsafe = true
						}
					case goir.OpDeferPush:
						// Captured by a defer that may execute after a suspend site.
						if anyPostSuspendDeferRun || lastDeferRunPos[bid] > pos {
							unsafe = true
						}
					case goir.OpCall:
						if siteSet[uid] || facts == nil {
							// Passed directly to a suspending call or unknown escape facts.
							unsafe = true
						} else {
							esc := facts.Func(uv.SymName()).Escape()
							for ai := range uv.NumArgs() {
								if uv.ArgID(ai) != cur {
									continue
								}
								if esc.ParamEscapes(ai) {
									unsafe = true
									break
								}
								// Parameter may flow into callee return value(s) even when
								// !ParamEscapes(ai) (e.g., func id(p *T) *T { return p }).
								// Follow every aliased return slot into derived so any
								// post-call spill, store, return, or escape is caught.
								if esc.ParamAliasesReturn(ai) {
									if uv.Type().IsTuple() {
										for _, selID := range users[uid] {
											sv := fn.Value(selID)
											if sv.Op() != goir.OpSelectN {
												unsafe = true
												break
											}
											if sv.IsMemory() {
												continue
											}
											if esc.ParamAliasesReturnSlot(ai, int(sv.AuxInt())) {
												pushDerived(selID)
											}
										}
									} else if !uv.IsMemory() && esc.ParamAliasesReturnSlot(ai, 0) {
										pushDerived(uid)
									}
									if unsafe {
										break
									}
								}
							}
						}
					default:
						// Conservative fallback for any other op (OpAtomic, OpIntrinsic,
						// OpLLVMIntrinsic, OpSIMD, OpPanic, OpForeignCall, OpPyCall,
						// OpIfaceCall, OpCallIndirect, OpChanSend, OpGoSpawn,
						// OpMakeClosure, OpMapAssign, OpSliceAppend, OpMemCopy, etc.).
						unsafe = true
					}
					if unsafe {
						break
					}
				}
			}

			if unsafe {
				promoted[vid] = true
				promotedList = append(promotedList, vid)
			}
		}
	}

	return promoted, promotedList
}

// isSingleWordGCPtr reports whether t occupies exactly one Go word (wordSize),
// has align == wordSize, and has a single GC pointer at offset 0.
func isSingleWordGCPtr(t goir.Type, wordSize int64) bool {
	if !t.Valid() || !t.HasPointers() || t.Size() != wordSize || t.Align() != wordSize {
		return false
	}
	switch t.Kind() {
	case goir.TypeUnsafePtr, goir.TypePointer, goir.TypeMap, goir.TypeChan:
		return true
	case goir.TypeFunc:
		return !t.IsNativeFunc()
	}
	return false
}

// markTypePtrWords marks every word index (relative to frame offset 0, stride
// wordSize) that holds a GC-scannable pointer inside a value of type t placed
// at byte offset baseOffset.
func markTypePtrWords(t goir.Type, baseOffset, wordSize int64, setWord func(wordIdx int64)) {
	if !t.Valid() || !t.HasPointers() {
		return
	}
	switch t.Kind() {
	case goir.TypeUnsafePtr, goir.TypePointer, goir.TypeMap, goir.TypeChan:
		setWord(baseOffset / wordSize)
	case goir.TypeFunc:
		if !t.IsNativeFunc() {
			setWord(baseOffset / wordSize)
		}
	case goir.TypeString, goir.TypeSlice:
		// Word 0 is the backing data pointer; len (and cap) are scalars.
		setWord(baseOffset / wordSize)
	case goir.TypeInterface:
		// Both type/itab word 0 and data pointer word 1 are marked (matching Go's typebits).
		setWord(baseOffset / wordSize)
		setWord(baseOffset/wordSize + 1)
	case goir.TypeArray:
		elem := t.Elem()
		if !elem.HasPointers() {
			return
		}
		elemSize := elem.Size()
		for i := int64(0); i < t.ArrayLen(); i++ {
			markTypePtrWords(elem, baseOffset+i*elemSize, wordSize, setWord)
		}
	case goir.TypeStruct:
		for i := range t.NumFields() {
			ft := t.FieldType(i)
			if !ft.HasPointers() {
				continue
			}
			markTypePtrWords(ft, baseOffset+t.Field(i).Offset, wordSize, setWord)
		}
	}
}

func alignUp(offset, align int64) int64 {
	if align <= 1 {
		return offset
	}
	return (offset + align - 1) &^ (align - 1)
}

type rawSlot struct {
	hasPtr       bool
	singlePtr    bool
	needsPtrCast bool
	typ          goir.Type
	size         int64
	align        int64
	values       []ssa.ValueID
}

func colorAndPackSlots(
	fn goir.Func,
	lv *ssa.Liveness,
	fl *FrameLayout,
	allSpilled []ssa.ValueID,
	isSpilledMap map[ssa.ValueID]bool,
	siteLiveLists [][]ssa.ValueID,
	maxInterf int,
) (map[ssa.ValueID]int, []bool, bool) {
	valToSlot := make(map[ssa.ValueID]int, len(allSpilled))
	wordSize := fl.ABI.WordSize

	if len(allSpilled) == 0 {
		fl.useCFrame = fl.Size <= CFrameMaxSize && fl.PtrData <= CFrameMaxPtrData && fl.Align <= CFrameMaxAlign
		return valToSlot, nil, false
	}

	var ig *ssa.InterferenceGraph
	useLinearFallback := len(allSpilled) > maxInterf
	if !useLinearFallback {
		ig = lv.Interference(fn, func(vid ssa.ValueID) bool {
			return isSpilledMap[vid]
		})
	}

	// Build site-membership index so co-liveness at any suspend site is always
	// checked in O(sites) alongside SSA interference.
	valSites := make(map[ssa.ValueID][]int, len(allSpilled))
	for si, list := range siteLiveLists {
		for _, vid := range list {
			valSites[vid] = append(valSites[vid], si)
		}
	}
	coLive := func(a, b ssa.ValueID) bool {
		sa, sb := valSites[a], valSites[b]
		i, j := 0, 0
		for i < len(sa) && j < len(sb) {
			if sa[i] == sb[j] {
				return true
			}
			if sa[i] < sb[j] {
				i++
			} else {
				j++
			}
		}
		return false
	}
	interferes := func(a, b ssa.ValueID) bool {
		if a == b {
			return false
		}
		if ig != nil && ig.Interferes(a, b) {
			return true
		}
		return coLive(a, b)
	}

	var ptrSlots []rawSlot
	var scalarSlots []rawSlot

	assignInto := func(list *[]rawSlot, vid ssa.ValueID, t goir.Type, hasPtr, singlePtr bool) {
		if !useLinearFallback {
			for i := range *list {
				sl := &(*list)[i]
				// Type compatibility: exact type identity OR both single-word GC pointers.
				compat := sl.typ.Identical(t)
				crossPtr := false
				if !compat && singlePtr && sl.singlePtr {
					compat = true
					crossPtr = true
				}
				if !compat {
					continue
				}
				conflict := false
				for _, existing := range sl.values {
					if interferes(vid, existing) {
						conflict = true
						break
					}
				}
				if !conflict {
					sl.values = append(sl.values, vid)
					if crossPtr {
						sl.needsPtrCast = true
					}
					return
				}
			}
		}
		*list = append(*list, rawSlot{
			hasPtr:    hasPtr,
			singlePtr: singlePtr,
			typ:       t,
			size:      t.Size(),
			align:     max(t.Align(), 1),
			values:    []ssa.ValueID{vid},
		})
	}

	for _, vid := range allSpilled {
		t := fn.Value(vid).Type()
		hasPtr := t.HasPointers()
		singlePtr := hasPtr && isSingleWordGCPtr(t, wordSize)
		if hasPtr {
			assignInto(&ptrSlots, vid, t, true, singlePtr)
		} else {
			assignInto(&scalarSlots, vid, t, false, false)
		}
	}

	// Deterministic pointer-first packing:
	// 1. All pointer slots first (largest align first, then smallest first ValueID
	//    to minimize internal padding and PtrData).
	// 2. All scalar slots second (largest align first to minimize internal padding).
	sortSlots := func(s []rawSlot) {
		slices.SortFunc(s, func(a, b rawSlot) int {
			if c := cmp.Compare(b.align, a.align); c != 0 {
				return c
			}
			if c := cmp.Compare(b.size, a.size); c != 0 {
				return c
			}
			return cmp.Compare(a.values[0], b.values[0])
		})
	}
	sortSlots(ptrSlots)
	sortSlots(scalarSlots)

	totalSlots := len(ptrSlots) + len(scalarSlots)
	fl.Slots = make([]FrameSlot, 0, totalSlots)
	slotNeedsPtrCast := make([]bool, 0, totalSlots)

	offset := fl.HeaderBytes
	maxAlign := fl.Align
	maxPtrWord := int64(0) // Word 0 is always Child @0.
	var ptrWordList []int64

	packGroup := func(group []rawSlot) {
		for _, rs := range group {
			offset = alignUp(offset, rs.align)
			maxAlign = max(maxAlign, rs.align)
			slotIdx := len(fl.Slots)

			dwarfName := dwarfNameForValue(fn, rs.values[0])
			fl.Slots = append(fl.Slots, FrameSlot{
				Offset:    offset,
				Size:      rs.size,
				Align:     rs.align,
				Type:      rs.typ,
				hasPtr:    rs.hasPtr,
				Values:    rs.values,
				DWARFName: dwarfName,
			})
			slotNeedsPtrCast = append(slotNeedsPtrCast, rs.needsPtrCast)

			for _, vid := range rs.values {
				valToSlot[vid] = slotIdx
			}
			if rs.hasPtr {
				if rs.needsPtrCast {
					w := offset / wordSize
					ptrWordList = append(ptrWordList, w)
					if w > maxPtrWord {
						maxPtrWord = w
					}
				} else {
					markTypePtrWords(rs.typ, offset, wordSize, func(w int64) {
						ptrWordList = append(ptrWordList, w)
						if w > maxPtrWord {
							maxPtrWord = w
						}
					})
				}
			}
			offset += rs.size
		}
	}

	packGroup(ptrSlots)
	packGroup(scalarSlots)

	fl.Align = maxAlign
	fl.Size = alignUp(offset, maxAlign)
	fl.PtrData = (maxPtrWord + 1) * wordSize

	bv := bitvec.New(int32(maxPtrWord + 1))
	bv.Set(0) // Word 0 (offset 0) is Child unsafe.Pointer.
	for _, w := range ptrWordList {
		bv.Set(int32(w))
	}
	fl.PtrBitmap = bv.Bytes()

	fl.useCFrame = fl.Size <= CFrameMaxSize && fl.PtrData <= CFrameMaxPtrData && fl.Align <= CFrameMaxAlign
	return valToSlot, slotNeedsPtrCast, useLinearFallback
}

// dwarfNameForValue returns a deterministic placeholder label for a slot's
// primary SSA value ("paramN" or "vN") until GoIR carries source variable names.
func dwarfNameForValue(fn goir.Func, vid ssa.ValueID) string {
	v := fn.Value(vid)
	if v.Op() == goir.OpParam {
		return fmt.Sprintf("param%d", v.AuxInt())
	}
	return vid.String()
}
