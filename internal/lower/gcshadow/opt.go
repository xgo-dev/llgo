package gcshadow

import (
	"strings"

	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower/liveness"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
)

type shadowSlotKind uint8

const (
	slotUninit shadowSlotKind = iota
	slotNull
	slotBound
	slotUnknown
)

type shadowSlotState struct {
	kind    shadowSlotKind
	preVal  ssa.ValueID
	pathIdx int32
}

func meetShadowSlot(a, b shadowSlotState) shadowSlotState {
	if a.kind == slotUninit {
		return b
	}
	if b.kind == slotUninit {
		return a
	}
	if a == b {
		return a
	}
	return shadowSlotState{kind: slotUnknown}
}

func killBlockRedefs(preFn *lir.Func, bid ssa.BlockID, state []shadowSlotState) {
	for i := range state {
		if state[i].kind == slotBound && preFn.ValueBlock(state[i].preVal) == bid && preFn.ValOp(state[i].preVal) != lir.OpPhi {
			state[i] = shadowSlotState{kind: slotUnknown}
		}
	}
}

const (
	nSlotsUninit  int32 = -2
	nSlotsUnknown int32 = -1
)

func meetNSlots(a, b int32) int32 {
	if a == nSlotsUninit {
		return b
	}
	if b == nSlotsUninit {
		return a
	}
	if a == b {
		return a
	}
	return nSlotsUnknown
}

func extractPathResultIsPhysPtr(cgu *lir.CGU, tid lir.TypeID, path []int) bool {
	cur := cgu.Type(tid)
	for _, idx := range path {
		switch cur.Kind() {
		case lir.PhysStruct:
			if idx < 0 || idx >= cur.NumFields() {
				return false
			}
			cur = cgu.Type(cur.FieldID(idx))
		case lir.PhysArray:
			cur = cur.Elem()
		default:
			return false
		}
	}
	return cur.Kind() == lir.PhysPtr
}

// maxShadowSlotDataflowEntries bounds the dense (regionBlocks * physSlots)
// table allocated by cross-block shadow-slot redundant-store elimination
// (~24 MiB peak per function). Giant generated functions (such as GOROOT's
// convinline.go) fall back cleanly to per-block conservative state tracking,
// avoiding multi-gigabyte compiler heap spikes under -Os/-O2.
const maxShadowSlotDataflowEntries = 2_000_000

// computeShadowSlotInStates runs a fast forward dataflow analysis over the
// shrink-wrapped shadow-frame region to determine, at entry to every block,
// which physical slots are guaranteed to hold null or an unchanged SSA root
// value (and, under dynamicNSlots, the known incoming frame.nSlots count).
// Callers use this to elide redundant stores, repeated null-zeroing, and
// redundant frame.nSlots writes across basic blocks without altering the ABI.
func computeShadowSlotInStates(
	cgu *lir.CGU,
	preFn *lir.Func,
	rpo []ssa.BlockID,
	regionOf []int,
	regions []shadowRegion,
	in *Input,
	plan *liveness.Plan,
	physSlots int32,
	logicalBaseSlot []int32,
	getExtractPaths func(ssa.ValueID) [][]int,
	dynamicNSlots bool,
	phiIdx *phiEdgeIndex,
	edgeSyncs [][]slotSyncOp,
	needOutState bool,
) ([][]shadowSlotState, [][]shadowSlotState, []int32) {
	nBlocks := preFn.NumBlocks()
	regionBlocks := 0
	for _, b := range rpo {
		if regionOf[b] > 0 {
			regionBlocks++
		}
	}
	inState := make([][]shadowSlotState, nBlocks)
	var outState [][]shadowSlotState
	var inNSlots []int32
	if dynamicNSlots {
		inNSlots = make([]int32, nBlocks)
		for i := range inNSlots {
			inNSlots[i] = nSlotsUninit
		}
	}
	stride := int(physSlots)
	inSlab := make([]shadowSlotState, regionBlocks*stride)
	var outSlab []shadowSlotState
	if needOutState {
		outState = make([][]shadowSlotState, nBlocks)
		outSlab = make([]shadowSlotState, regionBlocks*stride)
	}
	off := 0
	for _, b := range rpo {
		if regionOf[b] > 0 {
			inState[b] = inSlab[off : off+stride : off+stride]
			if needOutState {
				outState[b] = outSlab[off : off+stride : off+stride]
			}
			off += stride
		}
	}
	queue := make([]ssa.BlockID, 0, len(rpo))
	inQueue := make([]bool, nBlocks)
	enqueue := func(b ssa.BlockID) {
		if !inQueue[b] {
			inQueue[b] = true
			queue = append(queue, b)
		}
	}
	for i := range regions {
		pb := regions[i].pushBlock
		initKind := slotNull
		if dynamicNSlots {
			initKind = slotUnknown
			inNSlots[pb] = 0
		}
		for s := range physSlots {
			inState[pb][s] = shadowSlotState{kind: initKind}
		}
		enqueue(pb)
	}
	if in.HasDefer && in.DeferDrainBlk != 0 && int(in.DeferDrainBlk) < nBlocks && regionOf[in.DeferDrainBlk] > 0 {
		for s := range physSlots {
			inState[in.DeferDrainBlk][s] = shadowSlotState{kind: slotUnknown}
		}
		if dynamicNSlots {
			inNSlots[in.DeferDrainBlk] = nSlotsUnknown
		}
		enqueue(in.DeferDrainBlk)
	}

	cur := make([]shadowSlotState, physSlots)
	edgeOut := make([]shadowSlotState, physSlots)
	bound := make([]bool, physSlots)
	for head := 0; head < len(queue); head++ {
		bid := queue[head]
		inQueue[bid] = false
		copy(cur, inState[bid])
		killBlockRedefs(preFn, bid, cur)
		curNS := nSlotsUnknown
		if dynamicNSlots {
			curNS = inNSlots[bid]
		}

		ob := preFn.Block(bid)
		invokeCtrlID := ssa.NoValue
		if ob.Kind() == lir.BlockInvoke && ob.NumControls() > 0 {
			invokeCtrlID = ob.Control(0)
		}
		for vi := range ob.NumValues() {
			vid := ob.ValueID(vi)
			sm, isSP := plan.Maps[vid]
			if !isSP {
				continue
			}
			if !in.HasDefer && ob.Kind() == lir.BlockUnreachable && vi == ob.NumValues()-1 && vid != invokeCtrlID {
				var pv lir.Value
				preFn.FillValue(vid, &pv)
				if isPrePopTrapCall(&pv) {
					continue
				}
			}
			clear(bound)
			var maxNeed int32
			for _, bd := range sm.Bindings {
				baseSlot := logicalBaseSlot[bd.Slot]
				paths := getExtractPaths(bd.Value)
				if len(paths) == 0 {
					paths = directPtrPath
				}
				valTID := preFn.ValTypeID(bd.Value)
				for pi, path := range paths {
					if !extractPathResultIsPhysPtr(cgu, valTID, path) {
						continue
					}
					pSlot := baseSlot + int32(pi)
					cur[pSlot] = shadowSlotState{kind: slotBound, preVal: bd.Value, pathIdx: int32(pi)}
					bound[pSlot] = true
					if pSlot+1 > maxNeed {
						maxNeed = pSlot + 1
					}
				}
			}
			limit := physSlots
			if dynamicNSlots {
				limit = maxNeed
				curNS = maxNeed
			}
			for s := range limit {
				if !bound[s] {
					cur[s] = shadowSlotState{kind: slotNull}
				}
			}
		}

		if edgeSyncs != nil && int(bid) < len(edgeSyncs) {
			for _, op := range edgeSyncs[bid] {
				cur[op.pSlot] = shadowSlotState{kind: slotBound, preVal: op.preVal, pathIdx: op.pathIdx}
			}
		}
		if needOutState {
			copy(outState[bid], cur)
		}

		for si := range ob.NumSuccs() {
			succ := ob.Succ(si)
			if regionOf[succ] != regionOf[bid] {
				continue
			}
			translateSlotsForEdge(preFn, phiIdx, bid, succ, cur, edgeOut)
			dst := inState[succ]
			changed := false
			for s := range physSlots {
				m := meetShadowSlot(dst[s], edgeOut[s])
				if m != dst[s] {
					dst[s] = m
					changed = true
				}
			}
			if dynamicNSlots {
				mNS := meetNSlots(inNSlots[succ], curNS)
				if mNS != inNSlots[succ] {
					inNSlots[succ] = mNS
					changed = true
				}
			}
			if changed {
				enqueue(succ)
			}
		}
	}
	return inState, outState, inNSlots
}

// shrinkShadowRegionExit tightens inRegion (initially dom(pushBlock)) by
// trimming trailing blocks that cannot reach any safepoint requiring shadow
// roots, closed under BlockInvoke unwind edges so every OpLandingPad retains a
// uniform shadow-stack depth across all predecessors. Popping early before
// trailing error/panic blocks eliminates unnecessary BlockInvoke/LSDA wrappers.
func shrinkShadowRegionExit(
	preFn *lir.Func,
	in *Input,
	rpo []ssa.BlockID,
	inRegion []bool,
	pushBlock ssa.BlockID,
	spBlocks []ssa.BlockID,
) {
	if len(spBlocks) == 0 || in.HasDefer {
		return
	}
	// Preserve full region when blocking C calls maintain nested ex_root_slot
	// gcPush/gcPop frames inside preFn so outer/inner LIFO order never inverts.
	for _, b := range rpo {
		if !inRegion[b] {
			continue
		}
		blk := preFn.Block(b)
		for vi := range blk.NumValues() {
			vid := blk.ValueID(vi)
			if preFn.ValOp(vid) == lir.OpCall {
				sym := preFn.ValAuxSym(vid)
				if sym == "runtime.gcPop" || strings.HasPrefix(sym, "runtime.gcPush") {
					return
				}
			}
		}
	}
	nBlocks := preFn.NumBlocks()
	tight := make([]bool, nBlocks)
	work := make([]ssa.BlockID, 0, len(spBlocks)+1)
	add := func(b ssa.BlockID) {
		if inRegion[b] && !tight[b] {
			tight[b] = true
			work = append(work, b)
		}
	}
	add(pushBlock)
	for _, sb := range spBlocks {
		add(sb)
	}
	drainBack := func() {
		for len(work) > 0 {
			cur := work[len(work)-1]
			work = work[:len(work)-1]
			if cur == pushBlock {
				continue
			}
			bc := preFn.Block(cur)
			for pi := range bc.NumPreds() {
				add(bc.Pred(pi))
			}
		}
	}
	drainBack()
	// Close under BlockInvoke unwind edges (unwind edges cannot hold pop trampolines).
	for changed := true; changed; {
		changed = false
		for _, b := range rpo {
			if !tight[b] {
				continue
			}
			blk := preFn.Block(b)
			if blk.Kind() == lir.BlockInvoke && blk.NumSuccs() > 1 {
				u := blk.Succ(1)
				if inRegion[u] && !tight[u] {
					add(u)
					changed = true
				}
			}
		}
		if changed {
			drainBack()
		}
	}
	copy(inRegion, tight)
}

var directPtrPath = [][]int{{}}

type shadowFrameEmitter struct {
	cgu             *lir.CGU
	preFn           *lir.Func
	postFn          *lir.Func
	types           Types
	sfLayout        gc.ShadowFrameLayout
	valMap          []ssa.ValueID
	frameVal        ssa.ValueID
	tlsVal          ssa.ValueID
	physSlots       int32
	activeRanges    []StackRange
	logicalBaseSlot []int32
	getExtractPaths func(ssa.ValueID) [][]int
	dynamicNSlots   bool
	slotInStates    [][]shadowSlotState
	dynNSlotsIn     []int32
	boundPhys       []bool
	curSlotState    []shadowSlotState
	dynNSlots       int32
	curReg          *shadowRegion
	rangePlan       *rangeLivenessPlan
	rangeInStates   [][]rangeState
	curRangeState   []rangeState
	edgeSlotSyncs   [][]slotSyncOp
	edgeRangeSyncs  [][]rangeSyncOp
}

func newShadowFrameEmitter(
	cgu *lir.CGU,
	preFn, postFn *lir.Func,
	types Types,
	sfLayout gc.ShadowFrameLayout,
	valMap []ssa.ValueID,
	physSlots int32,
	activeRanges []StackRange,
	logicalBaseSlot []int32,
	getExtractPaths func(ssa.ValueID) [][]int,
	dynamicNSlots bool,
	slotInStates [][]shadowSlotState,
	dynNSlotsIn []int32,
	rangePlan *rangeLivenessPlan,
	rangeInStates [][]rangeState,
	maxRangeCount int,
	edgeSlotSyncs [][]slotSyncOp,
	edgeRangeSyncs [][]rangeSyncOp,
) *shadowFrameEmitter {
	e := &shadowFrameEmitter{
		cgu:             cgu,
		preFn:           preFn,
		postFn:          postFn,
		types:           types,
		sfLayout:        sfLayout,
		valMap:          valMap,
		physSlots:       physSlots,
		activeRanges:    activeRanges,
		logicalBaseSlot: logicalBaseSlot,
		getExtractPaths: getExtractPaths,
		dynamicNSlots:   dynamicNSlots,
		slotInStates:    slotInStates,
		dynNSlotsIn:     dynNSlotsIn,
		dynNSlots:       nSlotsUnknown,
		rangePlan:       rangePlan,
		rangeInStates:   rangeInStates,
		edgeSlotSyncs:   edgeSlotSyncs,
		edgeRangeSyncs:  edgeRangeSyncs,
	}
	if physSlots > 0 {
		e.boundPhys = make([]bool, physSlots)
		e.curSlotState = make([]shadowSlotState, physSlots)
	}
	if maxRangeCount > 0 {
		e.curRangeState = make([]rangeState, maxRangeCount)
	}
	return e
}

func (e *shadowFrameEmitter) allocFrame(nb ssa.BlockID, frameBytes int64) ssa.ValueID {
	id := e.postFn.AddValue(nb, lir.OpStackAlloc, e.types.PtrT, frameBytes, "gc_shadow_frame")
	if e.types.WordSize == 8 && frameBytes >= 32 {
		e.postFn.AddValueFlags(id, lir.EncodeAlignFlag(16))
	}
	e.frameVal = id
	return id
}

func (e *shadowFrameEmitter) enterBlock(origBID ssa.BlockID, isFreshRegionEntry bool) {
	if e.physSlots > 0 {
		if e.slotInStates != nil && len(e.slotInStates[origBID]) > 0 {
			copy(e.curSlotState, e.slotInStates[origBID])
			killBlockRedefs(e.preFn, origBID, e.curSlotState)
		} else {
			initKind := slotUnknown
			if isFreshRegionEntry && !e.dynamicNSlots {
				initKind = slotNull
			}
			for s := range e.curSlotState {
				e.curSlotState[s] = shadowSlotState{kind: initKind}
			}
		}
		if e.dynamicNSlots {
			if isFreshRegionEntry {
				e.dynNSlots = 0
			} else if e.dynNSlotsIn != nil {
				e.dynNSlots = e.dynNSlotsIn[origBID]
			} else {
				e.dynNSlots = nSlotsUnknown
			}
		}
	}
	if e.rangeInStates != nil && len(e.rangeInStates[origBID]) > 0 {
		copy(e.curRangeState, e.rangeInStates[origBID])
	} else if len(e.curRangeState) > 0 {
		if isFreshRegionEntry && e.curReg != nil && len(e.curReg.rangeInit) > 0 {
			copy(e.curRangeState, e.curReg.rangeInit)
		} else {
			for ri := range e.curRangeState {
				e.curRangeState[ri] = rangeUnknown
			}
		}
	}
}

func (e *shadowFrameEmitter) emitPush(blk ssa.BlockID) {
	ty := e.types
	postFn := e.postFn
	if e.dynamicNSlots {
		nSlotsVal := postFn.AddValue(blk, lir.OpConstInt, ty.I32T, 0, "")
		nSlotsPtr := postFn.AddValue(blk, lir.OpFieldPtr, ty.PtrT, e.sfLayout.NSlotsOffset, "shadow.nSlots", e.frameVal)
		_ = postFn.AddValue(blk, lir.OpStore, ty.VoidT, 4, "", nSlotsPtr, nSlotsVal)
		nRangesVal := postFn.AddValue(blk, lir.OpConstInt, ty.I32T, 0, "")
		nRangesPtr := postFn.AddValue(blk, lir.OpFieldPtr, ty.PtrT, e.sfLayout.NRangesOffset, "shadow.nRanges", e.frameVal)
		_ = postFn.AddValue(blk, lir.OpStore, ty.VoidT, 4, "", nRangesPtr, nRangesVal)
		push := postFn.AddValue(blk, lir.OpCall, ty.VoidT, 0, "runtime.gcPushN", e.tlsVal, e.frameVal)
		postFn.Value(push).AddFlags(lir.FlagNoUnwind)
		return
	}
	if e.physSlots > 0 {
		var nullPtr ssa.ValueID
		e.emitZeroRange(blk, 0, e.physSlots, &nullPtr)
	}
	nRanges := int32(len(e.activeRanges))
	if e.physSlots >= 5 || nRanges > 0 {
		nSlotsVal := postFn.AddValue(blk, lir.OpConstInt, ty.I32T, int64(e.physSlots), "")
		nSlotsPtr := postFn.AddValue(blk, lir.OpFieldPtr, ty.PtrT, e.sfLayout.NSlotsOffset, "shadow.nSlots", e.frameVal)
		_ = postFn.AddValue(blk, lir.OpStore, ty.VoidT, 4, "", nSlotsPtr, nSlotsVal)
		nRangesVal := postFn.AddValue(blk, lir.OpConstInt, ty.I32T, int64(nRanges), "")
		nRangesPtr := postFn.AddValue(blk, lir.OpFieldPtr, ty.PtrT, e.sfLayout.NRangesOffset, "shadow.nRanges", e.frameVal)
		_ = postFn.AddValue(blk, lir.OpStore, ty.VoidT, 4, "", nRangesPtr, nRangesVal)
		rangesOff := e.sfLayout.SlotOffset(e.physSlots)
		var nullPtr ssa.ValueID
		for ri, sr := range e.activeRanges {
			initSt, rttiSt := rangeStrong, rangeStrong
			if e.curReg != nil && ri < len(e.curReg.rangeInit) {
				initSt = e.curReg.rangeInit[ri]
				rttiSt = e.curReg.rangeConstRTTI[ri]
			}
			var basePtr ssa.ValueID
			if initSt == rangeDead {
				if nullPtr == ssa.NoValue {
					nullPtr = postFn.AddValue(blk, lir.OpConstNull, ty.PtrT, 0, "")
				}
				basePtr = nullPtr
			} else {
				basePtr = e.valMap[sr.Slot]
				if sr.Offset > 0 {
					basePtr = postFn.AddValue(blk, lir.OpFieldPtr, ty.PtrT, sr.Offset, "", basePtr)
				}
			}
			rttiPtr := postFn.AddValue(blk, lir.OpSymAddr, ty.PtrT, 0, sr.RTTISym)
			if rttiSt == rangeDemand {
				rttiPtr = postFn.AddValue(blk, lir.OpFieldPtr, ty.PtrT, 1, "shadow.range.demand", rttiPtr)
			}
			rrOff := rangesOff + int64(ri)*2*ty.WordSize
			bDst := postFn.AddValue(blk, lir.OpFieldPtr, ty.PtrT, rrOff, "shadow.range.base", e.frameVal)
			_ = postFn.AddValue(blk, lir.OpStore, ty.VoidT, ty.AddrSize, "", bDst, basePtr)
			rDst := postFn.AddValue(blk, lir.OpFieldPtr, ty.PtrT, rrOff+ty.WordSize, "shadow.range.rtti", e.frameVal)
			_ = postFn.AddValue(blk, lir.OpStore, ty.VoidT, ty.AddrSize, "", rDst, rttiPtr)
		}
		push := postFn.AddValue(blk, lir.OpCall, ty.VoidT, 0, "runtime.gcPushN", e.tlsVal, e.frameVal)
		postFn.Value(push).AddFlags(lir.FlagNoUnwind)
		return
	}
	push := postFn.AddValue(blk, lir.OpCall, ty.VoidT, 0, PushHelperName(e.physSlots), e.tlsVal, e.frameVal)
	postFn.Value(push).AddFlags(lir.FlagNoUnwind)
}

func (e *shadowFrameEmitter) emitPop(blk ssa.BlockID) {
	pop := e.postFn.AddValue(blk, lir.OpCall, e.types.VoidT, 0, "runtime.gcPop", e.tlsVal, e.frameVal)
	e.postFn.Value(pop).AddFlags(lir.FlagNoUnwind)
}

func (e *shadowFrameEmitter) extractPtr(blk ssa.BlockID, rootVal ssa.ValueID, path []int) ssa.ValueID {
	cur := rootVal
	for _, fieldIdx := range path {
		curType := e.cgu.Type(e.postFn.Value(cur).TypeID)
		var nextT lir.TypeID
		switch curType.Kind() {
		case lir.PhysStruct:
			nextT = curType.FieldID(fieldIdx)
		case lir.PhysArray:
			nextT = curType.Elem().ID()
		default:
			nextT = e.types.PtrT
		}
		cur = e.postFn.AddValue(blk, lir.OpSelectN, nextT, int64(fieldIdx), "", cur)
	}
	return cur
}

// physPtrExtractPaths returns field-index extraction paths for every PhysPtr
// element inside a physical LIR type. Used as a sound fallback when an SSA
// value enters liveness (e.g. via registerBaseOf on an OpConstString {ptr,i64})
// without a rootType entry, guaranteeing emitSafepointSpills never stores a
// multi-word aggregate directly into a single-word shadow frame slot.
func physPtrExtractPaths(cgu *lir.CGU, tid lir.TypeID) [][]int {
	var out [][]int
	var walk func(t lir.PhysType, prefix []int)
	walk = func(t lir.PhysType, prefix []int) {
		switch t.Kind() {
		case lir.PhysPtr:
			cp := make([]int, len(prefix))
			copy(cp, prefix)
			out = append(out, cp)
		case lir.PhysStruct:
			for i := range t.NumFields() {
				walk(cgu.Type(t.FieldID(i)), append(prefix, i))
			}
		case lir.PhysArray:
			elem := t.Elem()
			if elem.Kind() == lir.PhysPtr || elem.Kind() == lir.PhysStruct || elem.Kind() == lir.PhysArray {
				for i := range int(t.ArrayLen()) {
					walk(elem, append(prefix, i))
				}
			}
		}
	}
	walk(cgu.Type(tid), nil)
	return out
}

func (e *shadowFrameEmitter) emitZeroRange(blk ssa.BlockID, startSlot, count int32, nullPtr *ssa.ValueID) {
	if count <= 0 {
		return
	}
	ty := e.types
	postFn := e.postFn
	if count >= 4 {
		base := postFn.AddValue(blk, lir.OpFieldPtr, ty.PtrT, e.sfLayout.SlotOffset(startSlot), "", e.frameVal)
		zeroB := postFn.AddValue(blk, lir.OpConstInt, ty.I8T, 0, "")
		szVal := postFn.AddValue(blk, lir.OpConstInt, ty.WordT, int64(count)*ty.WordSize, "")
		_ = postFn.AddValue(blk, lir.OpMemset, ty.VoidT, ty.WordSize, "", base, zeroB, szVal)
		return
	}
	if *nullPtr == ssa.NoValue {
		*nullPtr = postFn.AddValue(blk, lir.OpConstNull, ty.PtrT, 0, "")
	}
	for s := startSlot; s < startSlot+count; s++ {
		sp := postFn.AddValue(blk, lir.OpFieldPtr, ty.PtrT, e.sfLayout.SlotOffset(s), "", e.frameVal)
		_ = postFn.AddValue(blk, lir.OpStore, ty.VoidT, ty.WordSize, "", sp, *nullPtr)
	}
}

func (e *shadowFrameEmitter) emitSafepointSpills(blk ssa.BlockID, sm liveness.StackMap) {
	ty := e.types
	postFn := e.postFn
	clear(e.boundPhys)
	var maxNeed int32
	for _, bd := range sm.Bindings {
		mappedVal := e.valMap[bd.Value]
		baseSlot := e.logicalBaseSlot[bd.Slot]
		paths := e.getExtractPaths(bd.Value)
		if len(paths) == 0 {
			paths = directPtrPath
		}
		valTID := e.preFn.ValTypeID(bd.Value)
		for pi, path := range paths {
			if !extractPathResultIsPhysPtr(e.cgu, valTID, path) {
				continue
			}
			pSlot := baseSlot + int32(pi)
			want := shadowSlotState{kind: slotBound, preVal: bd.Value, pathIdx: int32(pi)}
			if e.curSlotState[pSlot] != want {
				ptrVal := e.extractPtr(blk, mappedVal, path)
				sp := postFn.AddValue(blk, lir.OpFieldPtr, ty.PtrT, e.sfLayout.SlotOffset(pSlot), "", e.frameVal)
				_ = postFn.AddValue(blk, lir.OpStore, ty.VoidT, ty.WordSize, "", sp, ptrVal)
				e.curSlotState[pSlot] = want
			}
			e.boundPhys[pSlot] = true
			if pSlot+1 > maxNeed {
				maxNeed = pSlot + 1
			}
		}
	}
	limit := e.physSlots
	if e.dynamicNSlots {
		limit = maxNeed
	}
	var nullPtr ssa.ValueID
	runStart := int32(-1)
	for s := range limit {
		if !e.boundPhys[s] && e.curSlotState[s].kind != slotNull {
			e.curSlotState[s] = shadowSlotState{kind: slotNull}
			if runStart < 0 {
				runStart = s
			}
		} else if runStart >= 0 {
			e.emitZeroRange(blk, runStart, s-runStart, &nullPtr)
			runStart = -1
		}
	}
	if runStart >= 0 {
		e.emitZeroRange(blk, runStart, limit-runStart, &nullPtr)
	}
	if e.dynamicNSlots && e.dynNSlots != maxNeed {
		nsVal := postFn.AddValue(blk, lir.OpConstInt, ty.I32T, int64(maxNeed), "")
		nsPtr := postFn.AddValue(blk, lir.OpFieldPtr, ty.PtrT, e.sfLayout.NSlotsOffset, "shadow.nSlots", e.frameVal)
		_ = postFn.AddValue(blk, lir.OpStore, ty.VoidT, 4, "", nsPtr, nsVal)
		e.dynNSlots = maxNeed
	}
}

func (e *shadowFrameEmitter) emitSafepointRanges(blk ssa.BlockID, sp ssa.ValueID) {
	if e.rangePlan == nil || e.curReg == nil || len(e.curReg.ranges) == 0 {
		return
	}
	ty := e.types
	postFn := e.postFn
	rangesOff := e.sfLayout.SlotOffset(e.physSlots)
	var nullPtr ssa.ValueID
	for ri, sr := range e.curReg.ranges {
		want := e.rangePlan.stateAt(sp, sr)
		cur := e.curRangeState[ri]
		if cur == want {
			continue
		}
		rrOff := rangesOff + int64(ri)*2*ty.WordSize
		if want == rangeDead {
			if nullPtr == ssa.NoValue {
				nullPtr = postFn.AddValue(blk, lir.OpConstNull, ty.PtrT, 0, "")
			}
			bDst := postFn.AddValue(blk, lir.OpFieldPtr, ty.PtrT, rrOff, "shadow.range.base", e.frameVal)
			_ = postFn.AddValue(blk, lir.OpStore, ty.VoidT, ty.AddrSize, "", bDst, nullPtr)
			e.curRangeState[ri] = rangeDead
			continue
		}
		if cur != rangeStrong && cur != rangeDemand {
			basePtr := e.valMap[sr.Slot]
			if sr.Offset > 0 {
				basePtr = postFn.AddValue(blk, lir.OpFieldPtr, ty.PtrT, sr.Offset, "", basePtr)
			}
			bDst := postFn.AddValue(blk, lir.OpFieldPtr, ty.PtrT, rrOff, "shadow.range.base", e.frameVal)
			_ = postFn.AddValue(blk, lir.OpStore, ty.VoidT, ty.AddrSize, "", bDst, basePtr)
		}
		if !e.curReg.rangeRTTIConst[ri] {
			rttiPtr := postFn.AddValue(blk, lir.OpSymAddr, ty.PtrT, 0, sr.RTTISym)
			if want == rangeDemand {
				rttiPtr = postFn.AddValue(blk, lir.OpFieldPtr, ty.PtrT, 1, "shadow.range.demand", rttiPtr)
			}
			rDst := postFn.AddValue(blk, lir.OpFieldPtr, ty.PtrT, rrOff+ty.WordSize, "shadow.range.rtti", e.frameVal)
			_ = postFn.AddValue(blk, lir.OpStore, ty.VoidT, ty.AddrSize, "", rDst, rttiPtr)
		}
		e.curRangeState[ri] = want
	}
}
