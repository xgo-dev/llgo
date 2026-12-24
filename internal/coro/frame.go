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
	dt               *ssa.DomTree
	reachable        []bool
	layout           *FrameLayout
	sites            []siteInfo
	sitesByBlock     map[ssa.BlockID][]int // ordered site indices within each block
	valToSlot        map[ssa.ValueID]int   // spilled ValueID -> slot index in layout.Slots
	slotNeedsPtrCast []bool                // true when slot holds mixed single-word ptr types as unsafe.Pointer
	promotedAllocs   map[ssa.ValueID]bool  // original OpAlloc ValueIDs promoted to OpHeapAlloc
	uncondRemat      map[ssa.ValueID]bool  // zero-dependency pure constants/symbol addrs
	deferUnwindSym   string                // synthesized fn$deferUnwind symbol when defers were desugared
	deferStateVal    ssa.ValueID           // b0 *fn$deferState pointer spilled across suspend sites
}

// FrameAnalyzer caches a single lazily-derived scratch Package for read-only
// Stage 5 frame analysis across multiple functions in pkg without mutating or
// freezing pkg. Both frozen and mutable packages analyze the exact same
// desugared view that Lower/LowerInto lowers.
type FrameAnalyzer struct {
	src       *goir.Package
	scratch   *goir.Package
	helpers   *coroHelpers
	desugared map[string]goir.Func
	facts     *ipa.ProgramFacts
	opts      Options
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
// liveness, rematerialization, interference-coloring, and pointer-first frame
// layout analysis on fn using the cached package scratch view when defer
// desugaring is required. Returns (nil, nil) if fn does not need splitting.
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
	if !lookupFuncMaySuspend(a.src, a.facts, fn.Sym()) {
		return nil, nil
	}
	pkgView, fnView := a.src, fn
	if fn.HasFeature(goir.FeatHasDefer) && fn.HasFeature(goir.FeatHasSuspendOp) {
		if cached, ok := a.desugared[fn.Sym()]; ok {
			pkgView, fnView = a.scratch, cached
		} else if rpo := fn.DomTree().RPO(); len(rpo) > 0 {
			scan := scanFuncSuspendInfo(a.src, fn, rpo, a.facts)
			if len(scan.sites) == 0 {
				return nil, nil
			}
			if shouldDesugarCoroDefers(fn, scan) {
				if a.scratch == nil {
					a.scratch = a.src.DeriveScratch()
					a.helpers = newCoroHelpers(a.scratch)
				}
				dfn, changed, err := desugarCoroDefers(a.scratch, a.scratch.Func(fn.Sym()), a.helpers)
				if err != nil {
					return nil, err
				}
				if changed {
					if a.desugared == nil {
						a.desugared = make(map[string]goir.Func)
					}
					a.desugared[fn.Sym()] = dfn
					pkgView, fnView = a.scratch, dfn
				}
			}
		}
	}
	plan, err := analyzeFunc(pkgView, fnView, a.facts, a.opts)
	if err != nil || plan == nil {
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

func analyzeFunc(pkg *goir.Package, fn goir.Func, facts *ipa.ProgramFacts, opts Options) (*funcPlan, error) {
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
	scan := scanFuncSuspendInfo(pkg, fn, rpo, facts)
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

	// 3. Compute exact per-site live values via ssa.BuildLiveness.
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
		// Preserve tracked operands of dominating OpDeferPush across every
		// dominated suspend site so both post-suspend normal returns and
		// post-suspend panic/unwind drains have live defer state in the frame.
		if len(deferPushes) > 0 {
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

	// Identify compiler-synthesized b0 *fn$deferState before alloc promotion:
	// it stays stack-allocated on the fast path and is copied to heap lazily
	// inside emitInitialColdSuspend only if a suspend site actually suspends.
	var deferUnwindSym string
	var deferStateVal ssa.ValueID
	wantUnwindSym := fn.Sym() + DeferUnwindSymSuffix
	for _, dp := range deferPushes {
		if dp.block != 0 {
			continue
		}
		dpv := fn.Value(dp.val)
		if dpv.SymName() == wantUnwindSym && dpv.NumArgs() == 1 {
			deferUnwindSym = wantUnwindSym
			deferStateVal = dpv.ArgID(0)
			break
		}
	}

	// 4. Analyze address-taken / self-referential / loop-crossing OpAllocs and
	//    mark unsafe cross-suspend allocas for promotion before splitting.
	promotedAllocs, promotedList := findPromotedAllocs(
		pkg, fn, rpo, loops, sites, sitesByBlock, rawLive,
		scan.hasNonDStackAlloc, facts,
	)
	if deferStateVal != ssa.NoValue {
		if stSrc := fn.Value(deferStateVal); stSrc.Op() == goir.OpSelectN && stSrc.NumArgs() > 0 && stSrc.Arg(0).Op() == goir.OpAlloc {
			allocID := stSrc.ArgID(0)
			if promotedAllocs[allocID] {
				delete(promotedAllocs, allocID)
				promotedList = slices.DeleteFunc(promotedList, func(id ssa.ValueID) bool { return id == allocID })
			}
		}
	}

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
		dt:               dt,
		reachable:        reachable,
		layout:           fl,
		sites:            sites,
		sitesByBlock:     sitesByBlock,
		valToSlot:        valToSlot,
		slotNeedsPtrCast: slotNeedsPtrCast,
		promotedAllocs:   promotedAllocs,
		uncondRemat:      uncondRemat,
		deferUnwindSym:   deferUnwindSym,
		deferStateVal:    deferStateVal,
	}, nil
}

func computeLiveAfterSite(fn goir.Func, lv *ssa.Liveness, s *siteInfo, isTracked func(ssa.ValueID) bool) bitvec.BitVec {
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
	if len(allSpilled) <= maxInterf {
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

	types := make([]goir.Type, len(allSpilled))
	hasPtr := make([]bool, len(allSpilled))
	singlePtr := make([]bool, len(allSpilled))
	for i, vid := range allSpilled {
		t := fn.Value(vid).Type()
		types[i] = t
		hp := t.HasPointers()
		hasPtr[i] = hp
		singlePtr[i] = hp && isSingleWordGCPtr(t, wordSize)
	}

	// Partition spilled values into explicit equivalence classes for ssa.ColorCompatible:
	//   - Class 0: all single-word GC pointers (shareable via unsafe.Pointer cast).
	//   - Class 1..K: distinct exact Go types (via goir.Type.Identical).
	classOf := make([]int32, len(allSpilled))
	var typeClasses []goir.Type
	for i, t := range types {
		if singlePtr[i] {
			classOf[i] = 0
			continue
		}
		cls := int32(-1)
		for ci, ct := range typeClasses {
			if ct.Identical(t) {
				cls = int32(ci + 1)
				break
			}
		}
		if cls < 0 {
			typeClasses = append(typeClasses, t)
			cls = int32(len(typeClasses))
		}
		classOf[i] = cls
	}

	// Delegate greedy interference-graph coloring + O(N) linear fallback to shared
	// ssa.ColorCompatible (matching verify/lean/SlotAlloc.lean).
	colors, nColors, useLinearFallback := ssa.ColorCompatible(
		len(allSpilled),
		nil,
		classOf,
		maxInterf,
		func(a, b int) bool {
			va, vb := allSpilled[a], allSpilled[b]
			if va == vb {
				return false
			}
			if ig != nil && ig.Interferes(va, vb) {
				return true
			}
			return coLive(va, vb)
		},
	)

	slots := make([]rawSlot, nColors)
	for i, vid := range allSpilled {
		c := colors[i]
		sl := &slots[c]
		if len(sl.values) == 0 {
			sl.hasPtr = hasPtr[i]
			sl.singlePtr = singlePtr[i]
			sl.typ = types[i]
			sl.size = types[i].Size()
			sl.align = max(types[i].Align(), 1)
		} else if !sl.typ.Identical(types[i]) {
			sl.needsPtrCast = true
		}
		sl.values = append(sl.values, vid)
	}

	var ptrSlots []rawSlot
	var scalarSlots []rawSlot
	for i := range slots {
		if slots[i].hasPtr {
			ptrSlots = append(ptrSlots, slots[i])
		} else {
			scalarSlots = append(scalarSlots, slots[i])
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
