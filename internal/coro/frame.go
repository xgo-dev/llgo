package coro

import (
	"slices"
	"strings"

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

type slotCastMode uint8

const (
	slotCastNone         slotCastMode = iota
	slotCastValueConvert              // zero-cost value OpConvert (single-word GC ptr -> unsafe.Pointer, or same-width ints -> uintN)
	slotCastAddrPtr                   // bit-exact slot pointer cast (*slotT -> unsafe.Pointer -> *valT) for mixed non-ptr scalars
	slotCastHeapBox                   // heap-boxed pointer slot (unsafe.Pointer) for >CFrameMaxAlign (32B/64B SIMD) values
)

// funcPlan holds the complete Stage 5 analysis result for one stackless function.
type funcPlan struct {
	dt                *ssa.DomTree
	reachable         []bool
	layout            *FrameLayout
	sites             []siteInfo
	sitesByBlock      map[ssa.BlockID][]int // ordered site indices within each block
	valToSlot         map[ssa.ValueID]int   // spilled ValueID -> slot index in layout.Slots
	slotCast          []slotCastMode        // per-slot store/load cast mode for cross-type colored slots
	promotedAllocs    map[ssa.ValueID]bool  // original OpAlloc ValueIDs promoted to OpHeapAlloc
	uncondRemat       map[ssa.ValueID]bool  // zero-dependency pure constants/symbol addrs
	deferUnwindSym    string                // synthesized fn$deferUnwind symbol when defers were desugared
	deferStateVal     ssa.ValueID
	deferStateTID     goir.TypeID
	deferStateInline  bool // true when small stack $deferState is embedded inline inside F$frame
	deferStateByParam bool // true when fn is $deferUnwind taking *F$deferState by param (lazy heap-copy on suspend)
	tailPassthrough   bool // true when all suspend sites are pure tail calls (no $resume)
}

// FrameAnalyzer caches a single lazily-derived scratch Package for read-only
// Stage 5 frame analysis across multiple functions in pkg without mutating or
// freezing pkg. Both frozen and mutable packages analyze the exact same
// desugared and pre-compressed view that Lower/LowerInto lowers.
type FrameAnalyzer struct {
	src              *goir.Package
	scratch          *goir.Package
	helpers          *coroHelpers
	prepared         map[string]goir.Func
	localMaySusp     map[string]bool
	localMaySuspInit bool
	facts            *ipa.ProgramFacts
	opts             Options
}

// NewFrameAnalyzer creates a reusable Stage 5 frame analyzer bound to pkg.
// Callers must not mutate pkg while the FrameAnalyzer is in use.
func NewFrameAnalyzer(pkg *goir.Package, facts *ipa.ProgramFacts, opts Options) *FrameAnalyzer {
	return &FrameAnalyzer{
		src:   pkg,
		facts: facts,
		opts:  opts,
	}
}

// Analyze runs read-only Stage 5 suspend-site, loop, alloca-promotion,
// pre-split compression, liveness, rematerialization, interference-coloring,
// and pointer-first frame layout analysis on fn using the cached package
// scratch view when defer desugaring or compression is required. Returns
// (nil, nil) if fn does not need splitting.
func (a *FrameAnalyzer) Analyze(fn goir.Func) (*FrameLayout, error) {
	if a == nil || a.src == nil || !fn.Valid() || !fn.IsDefined() {
		return nil, nil
	}
	if a.src.PkgPath() == "runtime" && fn.IsNoSplit() {
		return nil, nil
	}
	if !a.opts.Mode.NeedsSplitting() {
		return nil, nil
	}
	if !a.localMaySuspInit {
		a.localMaySusp = computePostOptLocalMaySuspend(a.src, a.facts, nil)
		a.localMaySuspInit = true
	}
	if !lookupLocalOrFactMaySuspend(a.src, a.facts, a.localMaySusp, fn.Sym()) {
		return nil, nil
	}
	pkgView, fnView := a.src, fn
	if cached, ok := a.prepared[fn.Sym()]; ok {
		pkgView, fnView = a.scratch, cached
	} else if fn.HasFeature(goir.FeatHasSuspendOp) {
		ensureScratch := func() {
			if a.scratch == nil {
				a.scratch = a.src.DeriveScratch()
				a.helpers = newCoroHelpers(a.scratch)
			}
		}
		if fn.HasFeature(goir.FeatHasDefer) {
			if rpo := fn.DomTree().RPO(); len(rpo) > 0 {
				scan := scanFuncSuspendInfoWithLocal(a.src, fn, rpo, a.facts, a.localMaySusp)
				if len(scan.sites) == 0 {
					return nil, nil
				}
				if shouldDesugarCoroDefers(fn, scan) {
					ensureScratch()
					dfn, changed, _, err := desugarCoroDefers(a.scratch, a.scratch.Func(fn.Sym()), a.helpers, a.facts, a.localMaySusp)
					if err != nil {
						return nil, err
					}
					if changed {
						pkgView, fnView = a.scratch, dfn
					}
				}
			}
		}
		// Run pre-split frame compression on scratch when it makes changes.
		if a.scratch != nil && pkgView == a.scratch {
			cfn, changed, err := compressFuncBeforeCoroSplit(a.scratch, fnView, a.facts, a.localMaySusp)
			if err != nil {
				return nil, err
			}
			if changed {
				fnView = cfn
			}
		} else {
			// Check cheaply if compression would transform fn before deriving scratch.
			if rpo := fnView.DomTree().RPO(); len(rpo) > 0 {
				ensureScratch()
				cfn, changed, err := compressFuncBeforeCoroSplit(a.scratch, a.scratch.Func(fn.Sym()), a.facts, a.localMaySusp)
				if err != nil {
					return nil, err
				}
				if changed {
					pkgView, fnView = a.scratch, cfn
				}
			}
		}
		if pkgView == a.scratch {
			if a.prepared == nil {
				a.prepared = make(map[string]goir.Func)
			}
			a.prepared[fn.Sym()] = fnView
		}
	}
	plan, err := analyzeFunc(pkgView, fnView, a.facts, a.opts, a.localMaySusp)
	if err != nil || plan == nil || plan.tailPassthrough {
		return nil, err
	}
	return plan.layout, nil
}

// AnalyzeFrame runs read-only Stage 5 suspend-site, loop, alloca-promotion,
// liveness, rematerialization, interference-coloring, and pointer-first frame
// layout analysis on fn without mutating or freezing pkg. Returns (nil, nil) if
// fn does not need stackless splitting. For analyzing multiple functions in the
// same package, prefer NewFrameAnalyzer to share one derived scratch package.
func AnalyzeFrame(pkg *goir.Package, fn goir.Func, facts *ipa.ProgramFacts, opts Options) (*FrameLayout, error) {
	return NewFrameAnalyzer(pkg, facts, opts).Analyze(fn)
}

func analyzeFunc(pkg *goir.Package, fn goir.Func, facts *ipa.ProgramFacts, opts Options, localMaySusp map[string]bool) (*funcPlan, error) {
	if !fn.Valid() || !fn.IsDefined() || !fn.HasFeature(goir.FeatHasSuspendOp) {
		return nil, nil
	}
	dt := fn.DomTree()
	rpo := dt.RPO()
	if len(rpo) == 0 {
		return nil, nil
	}
	nBlocks := fn.NumBlocks()
	reachable := make([]bool, nBlocks)
	for _, b := range rpo {
		reachable[b] = true
	}

	// 1. Single RPO scan discovering defer pushes, suspend sites, unconditional
	//    remat ops, per-block last OpDeferRun positions, and non-dstack OpAllocs.
	scan := scanFuncSuspendInfoWithLocal(pkg, fn, rpo, facts, localMaySusp)
	if len(scan.sites) == 0 {
		return nil, nil
	}
	sites := scan.sites
	sitesByBlock := scan.sitesByBlock
	deferPushes := scan.deferPushes
	uncondRemat := scan.uncondRemat

	// 2. Natural loop analysis (HasLoopSuspend + post-suspend loop/body policy).
	loops := fn.Loops()
	inLoopBlock := make([]bool, nBlocks)
	for _, L := range loops {
		for _, b := range L.Blocks {
			if int(b) < nBlocks {
				inLoopBlock[b] = true
			}
		}
	}

	postSuspendBlocks := computePostSuspendBlocks(fn, sites, reachable)
	postSuspendHasLoop := false
	for _, L := range loops {
		if postSuspendBlocks[L.Header] {
			postSuspendHasLoop = true
			break
		}
	}
	postSuspendInsts := countPostSuspendInsts(fn, sites, sitesByBlock, postSuspendBlocks)

	// 3. Compute exact per-site live values via post-suspend ROI liveness pruning.
	isTracked := func(vid ssa.ValueID) bool {
		return isSpillTrackedValue(fn, vid, uncondRemat)
	}

	lv := buildPostSuspendLiveness(fn, rpo, sites, sitesByBlock, postSuspendBlocks, isTracked)

	// Compute raw per-site live sets (before conditional rematerialization) and
	// detect whether each suspend call's results have any post-suspend uses.
	wantUnwindSym := fn.Sym() + DeferUnwindSymSuffix
	isSelfUnwind := isSelfUnwindSym(fn.Sym())
	isDeferUnwindHelper := strings.HasSuffix(fn.Sym(), DeferUnwindSymSuffix)
	rawLive := make([]bitvec.BitVec, len(sites))
	for si := range sites {
		s := &sites[si]
		live := computeLiveAfterSite(fn, lv, s, isTracked)
		// Preserve tracked operands of dominating OpDeferPush across dominated
		// suspend sites so post-suspend returns/unwinds have live defer state.
		// For F$deferUnwind's self-defer (OpDeferPush(F$deferUnwind, st)), skip
		// forcing st live on dead final static defers (resumeUnwind guards nil).
		if len(deferPushes) > 0 {
			for _, dp := range deferPushes {
				if !dt.Dominates(dp.block, s.block) {
					continue
				}
				if dp.block == s.block && dp.pos > s.callPos {
					continue
				}
				dpv := fn.Value(dp.val)
				if isDeferUnwindHelper && dp.block == 0 && dpv.NumArgs() == 1 && dpv.SymName() == fn.Sym() {
					continue
				}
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

	// Identify compiler-synthesized b0 *fn$deferState before alloc promotion:
	// it stays stack-allocated on the fast path and is copied to heap lazily
	// inside emitInitialColdSuspend only if a suspend site actually suspends.
	var deferUnwindSym string
	var deferStateVal ssa.ValueID
	var deferStateByParam bool
	for _, dp := range deferPushes {
		if dp.block != 0 {
			continue
		}
		dpv := fn.Value(dp.val)
		if dpv.NumArgs() == 1 && (dpv.SymName() == wantUnwindSym || (isSelfUnwind && dpv.SymName() == fn.Sym())) {
			deferUnwindSym = dpv.SymName()
			deferStateVal = dpv.ArgID(0)
			deferStateByParam = isSelfUnwind && dpv.SymName() == fn.Sym()
			break
		}
	}

	// When defers are desugared and at least one deferred call may invoke
	// recover(), keep every non-zero-sized named result slot live across all
	// dominated suspend sites so findPromotedAllocs promotes it to heap and
	// assigns it a dedicated frame slot readable from $resume's recover return.
	var trackedNamedRes []ssa.ValueID
	if deferUnwindSym != "" && fn.NumResultSlots() > 0 && coroDeferMayRecover(pkg, deferUnwindSym) {
		sig := fn.Sig()
		nRes := min(fn.NumResultSlots(), sig.NumResults())
		trackedNamedRes = make([]ssa.ValueID, sig.NumResults())
		for i := range trackedNamedRes {
			trackedNamedRes[i] = ssa.NoValue
		}
		for ri := range nRes {
			rs := fn.ResultSlot(ri)
			if rs == ssa.NoValue || sig.Result(ri).Size() == 0 || !isTracked(rs) {
				continue
			}
			rsBlk := fn.Value(rs).BlockID()
			trackedNamedRes[ri] = rs
			for si := range sites {
				if dt.Dominates(rsBlk, sites[si].block) {
					rawLive[si].Set(int32(rs))
				}
			}
		}
	}

	// 4. Analyze address-taken / self-referential / loop-crossing OpAllocs and
	//    mark unsafe cross-suspend allocas for promotion before splitting.
	promotedAllocs, promotedList := findPromotedAllocs(
		pkg, fn, rpo, loops, sites, sitesByBlock, rawLive,
		scan.hasNonDStackAlloc, facts,
	)
	var deferStateTID goir.TypeID
	var deferStateInline bool
	if deferStateVal != ssa.NoValue {
		if stSrc := fn.Value(deferStateVal); stSrc.Op() == goir.OpSelectN && stSrc.NumArgs() > 0 && stSrc.Arg(0).Op() == goir.OpAlloc {
			allocID := stSrc.ArgID(0)
			if promotedAllocs[allocID] {
				delete(promotedAllocs, allocID)
				promotedList = slices.DeleteFunc(promotedList, func(id ssa.ValueID) bool { return id == allocID })
			}
			if stTID := stSrc.Arg(0).AuxType(); stTID != 0 {
				if stT := pkg.Type(stTID); stT.Valid() && stT.Size() > 0 && stT.Align() <= CFrameMaxAlign && !isLargeAggregateSlot(stT) {
					deferStateTID = stTID
					deferStateInline = true
				}
			}
		}
	}

	// 4.5. Filter pure tail-suspend sites AFTER findPromotedAllocs so unsafe
	//      stack allocas passed to tail-suspending callees are still promoted.
	keptSites, keptByBlock, allTail := filterTailSuspendSites(pkg, fn, sites, sitesByBlock, reachable, facts)
	if allTail {
		return &funcPlan{
			promotedAllocs:  promotedAllocs,
			tailPassthrough: true,
		}, nil
	}
	if len(keptSites) != len(sites) {
		oldByCall := make(map[ssa.ValueID]int, len(sites))
		for si := range sites {
			oldByCall[sites[si].callVal] = si
		}
		newRawLive := make([]bitvec.BitVec, len(keptSites))
		for ni := range keptSites {
			newRawLive[ni] = rawLive[oldByCall[keptSites[ni].callVal]]
		}
		sites = keptSites
		sitesByBlock = keptByBlock
		rawLive = newRawLive

		postSuspendBlocks = computePostSuspendBlocks(fn, sites, reachable)
		postSuspendHasLoop = false
		for _, L := range loops {
			if postSuspendBlocks[L.Header] {
				postSuspendHasLoop = true
				break
			}
		}
		postSuspendInsts = countPostSuspendInsts(fn, sites, sitesByBlock, postSuspendBlocks)
	}

	// 5. Apply GC-sound conditional pure-value rematerialization (Phase-1
	//    multi-field base consolidation + Phase-2 bounded-depth pure expr remat)
	//    to trim unnecessary frame spills.
	//    A non-rawLive Phase-1 base is only pulled into site si when si is NOT
	//    reachable from any earlier suspend site (or every reaching site already
	//    has base in rawLive / base is defined strictly after that site), so
	//    $resume never lacks an SSA definition for a consolidated base!
	wordSize := pkg.WordSize()
	siteLiveLists := make([][]ssa.ValueID, len(sites))
	for si := range sites {
		s := &sites[si]
		inResume := postSuspendBlocks[s.block]
		if !inResume {
			if bs := sitesByBlock[s.block]; len(bs) > 0 && bs[0] != si {
				inResume = true
			}
		}
		allowNewBase := func(base ssa.ValueID) bool {
			if !inResume {
				return true
			}
			baseBlk := fn.Value(base).BlockID()
			for s0 := range sites {
				if s0 == si {
					continue
				}
				if !rawLive[s0].Get(int32(base)) && dt.Dominates(baseBlk, sites[s0].block) {
					return false
				}
			}
			return true
		}
		liveSlice, rematVals := pruneCondRemat(fn, dt, s.block, rawLive[si], uncondRemat, isTracked, wordSize, allowNewBase)
		siteLiveLists[si] = liveSlice
		sites[si].rematValues = rematVals
	}

	// 6. Build interference-colored, pointer-first FrameLayout anchored to target ABI.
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
		// Keep runtime primitives and compact hot coro loops (channel/select/mutex)
		// hot; mark larger loop $resume continuations Cold+MinSize so dual-body
		// loop functions keep reducible hot sync loops without duplicating -O2
		// unrolling/inlining into cold resume paths.
		if pkg.PkgPath() == "runtime" || isEffGateMutexSym(fn.Sym()) ||
			(countReachableNonPlumbingInsts(fn, dt.RPO()) <= singleBodyMaxHotLoopInsts && len(sites) <= singleBodyMaxHotLoopSites) {
			fl.resumeOpt = ResumeOptHot
		} else {
			fl.resumeOpt = ResumeOptColdMinSize
		}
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

	var preservedVals map[ssa.ValueID]bool
	if deferStateVal != ssa.NoValue || len(trackedNamedRes) > 0 {
		preservedVals = make(map[ssa.ValueID]bool, 1+len(trackedNamedRes))
		if deferStateVal != ssa.NoValue {
			preservedVals[deferStateVal] = true
		}
		for _, rs := range trackedNamedRes {
			if rs != ssa.NoValue {
				preservedVals[rs] = true
			}
		}
	}

	var inlineDeferVal ssa.ValueID
	var inlineDeferType goir.Type
	if deferStateInline {
		inlineDeferVal = deferStateVal
		inlineDeferType = pkg.Type(deferStateTID)
	}

	allowAddrCast := len(sites) < 3
	valToSlot, slotCast, usedLinear := colorAndPackSlots(
		fn, fl, allSpilled, siteLiveLists, maxInterf, allowAddrCast, preservedVals,
		inlineDeferVal, inlineDeferType,
	)
	fl.linearSlotFallback = usedLinear

	if len(trackedNamedRes) > 0 {
		offs := make([]int64, len(trackedNamedRes))
		hasAny := false
		for ri, rs := range trackedNamedRes {
			offs[ri] = -1
			if rs == ssa.NoValue {
				continue
			}
			if slotIdx, ok := valToSlot[rs]; ok {
				offs[ri] = fl.Slots[slotIdx].Offset
				hasAny = true
			}
		}
		if hasAny {
			fl.resultSlotOffsets = offs
		}
	}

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

	plan := &funcPlan{
		dt:                dt,
		reachable:         reachable,
		layout:            fl,
		sites:             sites,
		sitesByBlock:      sitesByBlock,
		valToSlot:         valToSlot,
		slotCast:          slotCast,
		promotedAllocs:    promotedAllocs,
		uncondRemat:       uncondRemat,
		deferUnwindSym:    deferUnwindSym,
		deferStateVal:     deferStateVal,
		deferStateTID:     deferStateTID,
		deferStateInline:  deferStateInline,
		deferStateByParam: deferStateByParam,
	}
	if err := verifyFrameLayout(fn, plan); err != nil {
		return nil, err
	}
	return plan, nil
}

func computeLiveAfterSite(fn goir.Func, lv *postSuspendLiveness, s *siteInfo, isTracked func(ssa.ValueID) bool) bitvec.BitVec {
	nVals := int32(fn.NumValues())
	live := bitvec.New(nVals)
	b := fn.Block(s.block)
	lv.ForEachLiveOut(s.block, func(u ssa.ValueID) {
		live.Set(int32(u))
	})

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

func anyResultUsedAfterSite(fn goir.Func, lv *postSuspendLiveness, s *siteInfo) bool {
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
// coroDeferMayRecover reports whether any deferred function invoked by the
// synthesized $deferUnwind helper could directly call recover(). Per the Go
// spec, recover() only intercepts a panic when invoked directly inside a
// deferred function, so inspecting each direct intra-package defer target for
// OpRecover is strictly sound (indirect or external callees return true).
func coroDeferMayRecover(pkg *goir.Package, deferUnwindSym string) bool {
	if pkg == nil || deferUnwindSym == "" {
		return true
	}
	unw := pkg.Func(deferUnwindSym)
	if !unw.Valid() || !unw.IsDefined() {
		return true
	}
	for bi := range unw.NumBlocks() {
		b := unw.BlockAt(bi)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			switch v.Op() {
			case goir.OpCallIndirect, goir.OpIfaceCall:
				return true
			case goir.OpCall:
				sym := v.SymName()
				if sym == deferUnwindSym || isKnownNoRecoverDeferSym(sym) {
					continue
				}
				if strings.HasSuffix(sym, ".$deferChain") {
					return true
				}
				callee := pkg.Func(sym)
				if !callee.Valid() || !callee.IsDefined() || coroFuncHasRecover(callee) || callee.HasFeature(goir.FeatHasDefer) {
					return true
				}
			}
		}
	}
	return false
}

func isKnownNoRecoverDeferSym(sym string) bool {
	if strings.HasPrefix(sym, "runtime.") {
		switch sym {
		case "runtime.gorecover", "runtime.gorecoverDefer", "runtime.ehRecoverDirect", "runtime.ehWinRecoverDirect",
			"runtime.reflectcall", "runtime.reflectcall$resume",
			"runtime.rtReflectCallDispatch", "runtime.rtReflectCallDispatch$resume",
			"runtime.rtReflectMakeFuncCall", "runtime.rtReflectMakeFuncResume",
			"runtime.rtCallRawFn4":
			return false
		}
		return true
	}
	if strings.HasPrefix(sym, "sync.") || strings.HasPrefix(sym, "(*sync.") {
		return strings.HasSuffix(sym, ").Lock") || strings.HasSuffix(sym, ").Unlock") ||
			strings.HasSuffix(sym, ").RLock") || strings.HasSuffix(sym, ").RUnlock") ||
			strings.HasSuffix(sym, ").Add") || strings.HasSuffix(sym, ").Done")
	}
	if strings.HasPrefix(sym, "sync/atomic.") || strings.HasPrefix(sym, "(*sync/atomic.") {
		return true
	}
	return false
}

func coroFuncHasRecover(fn goir.Func) bool {
	for bi := range fn.NumBlocks() {
		b := fn.BlockAt(bi)
		for vi := range b.NumValues() {
			if b.Value(vi).Op() == goir.OpRecover {
				return true
			}
		}
	}
	return false
}

func alignUp(offset, align int64) int64 {
	if align <= 1 {
		return offset
	}
	return (offset + align - 1) &^ (align - 1)
}
