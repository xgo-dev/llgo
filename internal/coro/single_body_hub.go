package coro

import (
	"fmt"
	"slices"

	"github.com/xgo-dev/llgo/internal/bitvec"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// enableSaveBufLayout re-packs plan.layout with whole-CFG liveness interference
// over all spilled values so a wide/multi-site single-body coroutine can store
// each spilled value ONCE at its definition into a stack saveBuf matching
// F$frame's layout, reducing cold suspend spills and resume reloads from
// O(S * V) to O(S + V) with <= 1 ensureFrame call per function.
func (p *funcPlan) enableSaveBufLayout(pkg *goir.Package, fn goir.Func, opts Options) {
	if p == nil || p.layout == nil || len(p.valToSlot) == 0 {
		p.useSaveBuf = true
		return
	}
	fl := p.layout
	allSpilled := make([]ssa.ValueID, 0, len(p.valToSlot))
	for vid := range p.valToSlot {
		allSpilled = append(allSpilled, vid)
	}
	slices.Sort(allSpilled)

	// Build compact index + full-CFG liveness interference over allSpilled.
	valToIdx := make(map[ssa.ValueID]int, len(allSpilled))
	for i, vid := range allSpilled {
		valToIdx[vid] = i
	}
	nSpill := len(allSpilled)
	rpo := p.dt.RPO()
	nBlocks := fn.NumBlocks()
	liveIn := make([]bitvec.BitVec, nBlocks)
	liveOut := make([]bitvec.BitVec, nBlocks)
	for _, bid := range rpo {
		liveIn[bid] = bitvec.New(int32(nSpill))
		liveOut[bid] = bitvec.New(int32(nSpill))
	}
	useBlk := make([]bitvec.BitVec, nBlocks)
	defBlk := make([]bitvec.BitVec, nBlocks)
	for _, bid := range rpo {
		u := bitvec.New(int32(nSpill))
		d := bitvec.New(int32(nSpill))
		b := fn.Block(bid)
		for pos := range b.NumValues() {
			vid := b.ValueID(pos)
			v := fn.Value(vid)
			if v.Op() == goir.OpPhi {
				if idx, ok := valToIdx[vid]; ok {
					d.Set(int32(idx))
				}
				continue
			}
			for ai := range v.NumArgs() {
				if idx, ok := valToIdx[v.ArgID(ai)]; ok && !d.Get(int32(idx)) {
					u.Set(int32(idx))
				}
			}
			if idx, ok := valToIdx[vid]; ok {
				d.Set(int32(idx))
			}
		}
		for ci := range b.NumControls() {
			if idx, ok := valToIdx[b.Control(ci)]; ok && !d.Get(int32(idx)) {
				u.Set(int32(idx))
			}
		}
		useBlk[bid] = u
		defBlk[bid] = d
	}
	// Precompute per-predecessor Phi uses into liveOut of predecessor.
	phiEdgeUses := make([][]int32, nBlocks)
	for _, bid := range rpo {
		b := fn.Block(bid)
		for pos := range b.NumValues() {
			v := fn.Value(b.ValueID(pos))
			if v.Op() != goir.OpPhi {
				break
			}
			for pi := range b.NumPreds() {
				if pi < v.NumArgs() {
					if idx, ok := valToIdx[v.ArgID(pi)]; ok {
						pred := b.Pred(pi)
						if int(pred) < nBlocks && p.reachable[pred] {
							phiEdgeUses[pred] = append(phiEdgeUses[pred], int32(idx))
						}
					}
				}
			}
		}
	}

	tmpOut := bitvec.New(int32(nSpill))
	tmpIn := bitvec.New(int32(nSpill))
	bvEqual := func(a, b bitvec.BitVec) bool {
		return slices.Equal(a.B, b.B)
	}
	for changed := true; changed; {
		changed = false
		for ri := len(rpo) - 1; ri >= 0; ri-- {
			bid := rpo[ri]
			b := fn.Block(bid)
			tmpOut.Clear()
			for _, idx := range phiEdgeUses[bid] {
				tmpOut.Set(idx)
			}
			for si := range b.NumSuccs() {
				succ := b.Succ(si)
				if int(succ) < nBlocks && p.reachable[succ] {
					tmpOut.Or(tmpOut, liveIn[succ])
				}
			}
			if !bvEqual(liveOut[bid], tmpOut) {
				liveOut[bid].Copy(tmpOut)
				changed = true
			}
			tmpIn.AndNot(liveOut[bid], defBlk[bid])
			tmpIn.Or(tmpIn, useBlk[bid])
			if !bvEqual(liveIn[bid], tmpIn) {
				liveIn[bid].Copy(tmpIn)
				changed = true
			}
		}
	}

	// Build exact per-value interference matrix over allSpilled.
	interf := make([]bitvec.BitVec, nSpill)
	for i := range nSpill {
		interf[i] = bitvec.New(int32(nSpill))
	}
	addInterf := func(a, b int) {
		if a != b {
			interf[a].Set(int32(b))
			interf[b].Set(int32(a))
		}
	}
	// All OpParams are simultaneously live at entrySeg start.
	var paramIdxs []int
	b0 := fn.Block(0)
	for pos := range b0.NumValues() {
		vid := b0.ValueID(pos)
		if fn.Value(vid).Op() == goir.OpParam {
			if idx, ok := valToIdx[vid]; ok {
				paramIdxs = append(paramIdxs, idx)
			}
		}
	}
	for i := range paramIdxs {
		for j := i + 1; j < len(paramIdxs); j++ {
			addInterf(paramIdxs[i], paramIdxs[j])
		}
	}
	curLive := bitvec.New(int32(nSpill))
	for _, bid := range rpo {
		b := fn.Block(bid)
		curLive.Copy(liveOut[bid])
		for ci := range b.NumControls() {
			if idx, ok := valToIdx[b.Control(ci)]; ok {
				curLive.Set(int32(idx))
			}
		}
		var blockPhis []int
		for pos := b.NumValues() - 1; pos >= 0; pos-- {
			vid := b.ValueID(pos)
			v := fn.Value(vid)
			if v.Op() == goir.OpPhi {
				if idx, ok := valToIdx[vid]; ok {
					blockPhis = append(blockPhis, idx)
				}
				continue
			}
			if idx, ok := valToIdx[vid]; ok {
				for other := curLive.Next(0); other >= 0; other = curLive.Next(other + 1) {
					addInterf(idx, int(other))
				}
				curLive.Unset(int32(idx))
			}
			for ai := range v.NumArgs() {
				if idx, ok := valToIdx[v.ArgID(ai)]; ok {
					curLive.Set(int32(idx))
				}
			}
		}
		for i, pi := range blockPhis {
			for other := curLive.Next(0); other >= 0; other = curLive.Next(other + 1) {
				addInterf(pi, int(other))
			}
			for j := i + 1; j < len(blockPhis); j++ {
				addInterf(pi, blockPhis[j])
			}
		}
	}

	siteLiveLists := make([][]ssa.ValueID, len(fl.Sites))
	for si := range fl.Sites {
		siteLiveLists[si] = fl.Sites[si].LiveAcross
	}
	var preservedVals map[ssa.ValueID]bool
	var trackedNamedRes []ssa.ValueID
	if p.deferStateVal != ssa.NoValue || p.dstackAnchorVal != ssa.NoValue || len(fl.resultSlotOffsets) > 0 {
		preservedVals = make(map[ssa.ValueID]bool, 2+fn.NumResultSlots())
		if p.deferStateVal != ssa.NoValue {
			preservedVals[p.deferStateVal] = true
		}
		if p.dstackAnchorVal != ssa.NoValue {
			preservedVals[p.dstackAnchorVal] = true
		}
		for ri := range fn.NumResultSlots() {
			rs := fn.ResultSlot(ri)
			trackedNamedRes = append(trackedNamedRes, rs)
			if rs != ssa.NoValue {
				preservedVals[rs] = true
			}
		}
	}
	var inlineDeferVal ssa.ValueID
	var inlineDeferType goir.Type
	if p.deferStateInline {
		inlineDeferVal = p.deferStateVal
		inlineDeferType = pkg.Type(p.deferStateTID)
	}
	maxInterf := opts.MaxInterferenceValues
	if maxInterf <= 0 {
		maxInterf = DefaultMaxInterferenceValues
	}

	newFL := NewFrameLayout(fl.ABI.WordSize, fl.ABI.AddrSize)
	newFL.resumeSym = fl.resumeSym
	newFL.resumeOpt = fl.resumeOpt
	newFL.postSuspendHasLoop = fl.postSuspendHasLoop
	newFL.postSuspendInsts = fl.postSuspendInsts
	newFL.promotedAllocs = fl.promotedAllocs
	newFL.Sites = fl.Sites

	valToSlot, slotCast, usedLinear := colorAndPackSlots(
		fn, newFL, allSpilled, siteLiveLists, maxInterf, true, preservedVals,
		inlineDeferVal, inlineDeferType, p.deferStateVal, p.dstackAnchorVal,
		func(a, b ssa.ValueID) bool {
			ia, okA := valToIdx[a]
			ib, okB := valToIdx[b]
			return okA && okB && interf[ia].Get(int32(ib))
		},
	)
	newFL.linearSlotFallback = usedLinear

	if len(trackedNamedRes) > 0 {
		offs := make([]int64, len(trackedNamedRes))
		hasAny := false
		for ri, rs := range trackedNamedRes {
			offs[ri] = -1
			if rs == ssa.NoValue {
				continue
			}
			if slotIdx, ok := valToSlot[rs]; ok {
				offs[ri] = newFL.Slots[slotIdx].Offset
				hasAny = true
			}
		}
		if hasAny {
			newFL.resultSlotOffsets = offs
		}
	}
	if p.dstackAnchorVal != ssa.NoValue {
		if slotIdx, ok := valToSlot[p.dstackAnchorVal]; ok {
			newFL.hasDStackAnchor = true
			newFL.dstackAnchorOffset = newFL.Slots[slotIdx].Offset
		}
	}
	nPtrSlots := len(newFL.PtrSlots())
	if nPtrSlots > 0 {
		for si := range newFL.Sites {
			liveSlot := make([]bool, nPtrSlots)
			for _, vid := range newFL.Sites[si].LiveAcross {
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
			newFL.Sites[si].DeadPtrSlot = dead
		}
	}

	p.layout = newFL
	p.valToSlot = valToSlot
	p.slotCast = slotCast
	p.useSaveBuf = true
	p.saveBufDead = buildSaveBufDeadPlan(pkg, fn, p)
}

// saveBufState manages the O(S+V) entry-block stack mirror buffers for a
// wide/multi-site single-body coroutine:
//   - ptrBuf holds all saveBuf-backed pointer slots (zero-initialized once by
//     OpAlloc in b0 and registered as a single GC ShadowFrame range);
//   - nonPtrBuf holds all saveBuf-backed non-pointer slots (zero GC cost).
type saveBufState struct {
	work     *goir.Package
	fn       goir.Func
	plan     *funcPlan
	h        *coroHelpers
	slotTIDs []goir.TypeID

	slotKind     []uint8 // 0=excluded, 1=ptrBuf, 2=nonPtrBuf
	slotFieldIdx []int   // field index within ptrBuf or nonPtrBuf

	ptrSlots       []int // frame slot indices in ptrBuf
	ptrBufTID      goir.TypeID
	ptrBufPtr      ssa.ValueID
	ptrBulkCopy    bool
	ptrBulkSpan    int64
	ptrFirstFrame  int
	nonPtrSlots    []int // frame slot indices in nonPtrBuf
	nonPtrBufTID   goir.TypeID
	nonPtrBufPtr   ssa.ValueID
	nonPtrBulkCopy bool
	nonPtrBulkSpan int64
	nonPtrFirstFrm int

	origPhiNeedsSave map[ssa.ValueID]bool          // origPhi in origB that is saveBuf or reads a saveBuf arg
	origPhisByBlock  map[ssa.BlockID][]ssa.ValueID // ordered origPhi ValueIDs per origB
	emittedOrigPhis  map[int]map[ssa.ValueID]ssa.ValueID
	predOrigPhiArgs  map[int]map[int]map[ssa.ValueID]ssa.ValueID // fromNID -> edgeIdx -> origPhi -> emitted GoIR val
	edgeMemOverride  map[saveBufEdgeKey]ssa.ValueID
}

func newSaveBufState(
	work *goir.Package,
	fn goir.Func,
	plan *funcPlan,
	h *coroHelpers,
	fb *goir.FuncBuilder,
	b0 ssa.BlockID,
	curMem ssa.ValueID,
	slotTIDs []goir.TypeID,
) (*saveBufState, ssa.ValueID) {
	fl := plan.layout
	nSlots := len(fl.Slots)
	sb := &saveBufState{
		work:             work,
		fn:               fn,
		plan:             plan,
		h:                h,
		slotTIDs:         slotTIDs,
		slotKind:         make([]uint8, nSlots),
		slotFieldIdx:     make([]int, nSlots),
		origPhiNeedsSave: make(map[ssa.ValueID]bool),
		origPhisByBlock:  make(map[ssa.BlockID][]ssa.ValueID),
		emittedOrigPhis:  make(map[int]map[ssa.ValueID]ssa.ValueID),
		predOrigPhiArgs:  make(map[int]map[int]map[ssa.ValueID]ssa.ValueID),
	}

	dsSlot := -1
	if plan.deferStateVal != ssa.NoValue {
		if idx, ok := plan.valToSlot[plan.deferStateVal]; ok {
			dsSlot = idx
		}
	}
	dstackSlot := -1
	if plan.dstackAnchorVal != ssa.NoValue {
		if idx, ok := plan.valToSlot[plan.dstackAnchorVal]; ok {
			dstackSlot = idx
		}
	}

	for si, sl := range fl.Slots {
		if si == dsSlot || si == dstackSlot || plan.slotCast[si] == slotCastHeapBox {
			continue
		}
		if sl.hasPtr {
			sb.slotKind[si] = 1
			sb.slotFieldIdx[si] = len(sb.ptrSlots)
			sb.ptrSlots = append(sb.ptrSlots, si)
		} else {
			sb.slotKind[si] = 2
			sb.slotFieldIdx[si] = len(sb.nonPtrSlots)
			sb.nonPtrSlots = append(sb.nonPtrSlots, si)
		}
	}

	makeStruct := func(name string, slots []int) (goir.TypeID, ssa.ValueID, bool, int64, int) {
		if len(slots) == 0 {
			return 0, ssa.NoValue, false, 0, -1
		}
		fields := make([]goir.FieldDesc, len(slots))
		for i, si := range slots {
			fields[i] = goir.FieldDesc{
				Name:   fmt.Sprintf("s%d", i),
				TypeID: slotTIDs[si],
			}
		}
		tid := work.AddStructType(name, fields)
		st := work.Type(tid)
		allocRes, mNext := fb.Block(b0).AddMemOp(goir.OpAlloc, curMem, 0, 0, tid, []goir.TypeID{h.ptrTo(tid)})
		curMem = mNext.ID()

		// Check if slots form a contiguous byte-identical prefix/suffix in F$frame.
		firstFrm := slots[0]
		baseOff := fl.Slots[firstFrm].Offset
		bulkOK := true
		for i, si := range slots {
			if si != firstFrm+i || st.Field(i).Offset != fl.Slots[si].Offset-baseOff {
				bulkOK = false
				break
			}
		}
		lastFrm := slots[len(slots)-1]
		span := fl.Slots[lastFrm].Offset + fl.Slots[lastFrm].Size - baseOff
		if bulkOK && span > st.Size() {
			bulkOK = false
		}
		return tid, allocRes[0].ID(), bulkOK, span, firstFrm
	}

	// Suffix "$frame" so reflectdata omits full reflect RTTI/typelinks.
	sb.ptrBufTID, sb.ptrBufPtr, sb.ptrBulkCopy, sb.ptrBulkSpan, sb.ptrFirstFrame = makeStruct(fn.Sym()+"$sbPtr$frame", sb.ptrSlots)
	sb.nonPtrBufTID, sb.nonPtrBufPtr, sb.nonPtrBulkCopy, sb.nonPtrBulkSpan, sb.nonPtrFirstFrm = makeStruct(fn.Sym()+"$sbVal$frame", sb.nonPtrSlots)

	// Index original user OpPhis that either produce a saveBuf value or consume
	// at least one saveBuf argument so they are wired via saveBuf loads in preds.
	for _, bid := range plan.dt.RPO() {
		ob := fn.Block(bid)
		for pos := range ob.NumValues() {
			vid := ob.ValueID(pos)
			if fn.Value(vid).Op() != goir.OpPhi {
				break
			}
			if isSaveBufOrigPhi(fn, plan, vid) {
				sb.origPhiNeedsSave[vid] = true
				sb.origPhisByBlock[bid] = append(sb.origPhisByBlock[bid], vid)
			}
		}
	}
	return sb, curMem
}

// isSaveBufOrigPhi reports whether original OpPhi vid either produces a
// saveBuf-backed value or consumes at least one saveBuf-backed argument.
func isSaveBufOrigPhi(fn goir.Func, plan *funcPlan, vid ssa.ValueID) bool {
	if !isSpillTrackedValue(fn, vid, plan.uncondRemat) {
		return false
	}
	if plan.isSaveBufVal(vid) {
		return true
	}
	v := fn.Value(vid)
	for ai := range v.NumArgs() {
		if plan.isSaveBufVal(v.ArgID(ai)) {
			return true
		}
	}
	return false
}

// visitSaveBufSuccPhiArgs invokes fnArg for every incoming argument of a
// saveBuf-managed original OpPhi across all outgoing edges of node n.
func visitSaveBufSuccPhiArgs(fn goir.Func, plan *funcPlan, nodes []*resumeNode, n *resumeNode, fnArg func(ssa.ValueID) error) error {
	for _, edge := range n.succs {
		tn := nodes[edge.to]
		if tn.kind != rnSeg || tn.segIdx != 0 || edge.origPredIdx < 0 {
			continue
		}
		tb := fn.Block(tn.origB)
		for pos := range tb.NumValues() {
			pvid := tb.ValueID(pos)
			pv := fn.Value(pvid)
			if pv.Op() != goir.OpPhi {
				break
			}
			if edge.origPredIdx < pv.NumArgs() && isSaveBufOrigPhi(fn, plan, pvid) {
				if err := fnArg(pv.ArgID(edge.origPredIdx)); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func (sb *saveBufState) bufFieldPtr(fb *goir.FuncBuilder, blk ssa.BlockID, slotIdx int) ssa.ValueID {
	base := sb.ptrBufPtr
	if sb.slotKind[slotIdx] == 2 {
		base = sb.nonPtrBufPtr
	}
	fIdx := sb.slotFieldIdx[slotIdx]
	return fb.Block(blk).AddOp(goir.OpFieldAddr, sb.h.ptrTo(sb.slotTIDs[slotIdx]), ssa.NoValue, int64(fIdx), 0, 0, base).ID()
}

func (sb *saveBufState) emitStoreVal(fb *goir.FuncBuilder, blk ssa.BlockID, curMem ssa.ValueID, origV, valID ssa.ValueID) ssa.ValueID {
	slotIdx := sb.plan.valToSlot[origV]
	slotTID := sb.slotTIDs[slotIdx]
	cast := sb.plan.slotCast[slotIdx]
	b := fb.Block(blk)
	slotPtr := sb.bufFieldPtr(fb, blk, slotIdx)
	valT := fb.Value(valID).Type()
	storeVal := valID
	if !valT.Identical(sb.work.Type(slotTID)) {
		if cast == slotCastAddrPtr {
			rawPtr := b.AddOp(goir.OpConvert, sb.h.uptrTID, ssa.NoValue, 0, 0, sb.h.uptrTID, slotPtr).ID()
			dstPtrTID := sb.h.ptrTo(valT.ID())
			slotPtr = b.AddOp(goir.OpConvert, dstPtrTID, ssa.NoValue, 0, 0, dstPtrTID, rawPtr).ID()
		} else {
			storeVal = b.AddOp(goir.OpConvert, slotTID, ssa.NoValue, 0, 0, slotTID, valID).ID()
		}
	}
	_, nextMem := b.AddMemOp(goir.OpStore, curMem, 0, 0, 0, nil, slotPtr, storeVal)
	return nextMem.ID()
}

func (sb *saveBufState) emitLoadVal(fb *goir.FuncBuilder, blk ssa.BlockID, curMem ssa.ValueID, origV ssa.ValueID) (ssa.ValueID, ssa.ValueID) {
	slotIdx := sb.plan.valToSlot[origV]
	slotTID := sb.slotTIDs[slotIdx]
	wantTID := sb.fn.Value(origV).TypeID()
	cast := sb.plan.slotCast[slotIdx]
	b := fb.Block(blk)
	slotPtr := sb.bufFieldPtr(fb, blk, slotIdx)
	if !sb.work.Type(slotTID).Identical(sb.work.Type(wantTID)) && cast == slotCastAddrPtr {
		rawPtr := b.AddOp(goir.OpConvert, sb.h.uptrTID, ssa.NoValue, 0, 0, sb.h.uptrTID, slotPtr).ID()
		wantPtrTID := sb.h.ptrTo(wantTID)
		slotPtr = b.AddOp(goir.OpConvert, wantPtrTID, ssa.NoValue, 0, 0, wantPtrTID, rawPtr).ID()
		res, nextMem := b.AddMemOp(goir.OpLoad, curMem, 0, 0, 0, []goir.TypeID{wantTID}, slotPtr)
		return res[0].ID(), nextMem.ID()
	}
	res, nextMem := b.AddMemOp(goir.OpLoad, curMem, 0, 0, 0, []goir.TypeID{slotTID}, slotPtr)
	val := res[0].ID()
	if !sb.work.Type(slotTID).Identical(sb.work.Type(wantTID)) {
		val = b.AddOp(goir.OpConvert, wantTID, ssa.NoValue, 0, 0, wantTID, val).ID()
	}
	return val, nextMem.ID()
}

func (sb *saveBufState) emitCopyRegion(
	fb *goir.FuncBuilder,
	blk ssa.BlockID,
	curMem ssa.ValueID,
	framePtr ssa.ValueID,
	toFrame bool,
	slots []int,
	bufPtr ssa.ValueID,
	bulkCopy bool,
	bulkSpan int64,
	firstFrm int,
) ssa.ValueID {
	if len(slots) == 0 {
		return curMem
	}
	b := fb.Block(blk)
	if bulkCopy && bulkSpan > 0 {
		frmAddr := b.AddOp(goir.OpFieldAddr, sb.h.ptrTo(sb.slotTIDs[firstFrm]), ssa.NoValue, int64(4+firstFrm), 0, 0, framePtr).ID()
		frmRaw := b.AddOp(goir.OpConvert, sb.h.uptrTID, ssa.NoValue, 0, 0, sb.h.uptrTID, frmAddr).ID()
		bufRaw := b.AddOp(goir.OpConvert, sb.h.uptrTID, ssa.NoValue, 0, 0, sb.h.uptrTID, bufPtr).ID()
		dst, src := bufRaw, frmRaw
		if toFrame {
			dst, src = frmRaw, bufRaw
		}
		_, mCopy := b.AddMemOp(goir.OpMemCopy, curMem, bulkSpan, 0, 0, nil, dst, src)
		return mCopy.ID()
	}
	m := curMem
	for _, si := range slots {
		tid := sb.slotTIDs[si]
		frmPtr := b.AddOp(goir.OpFieldAddr, sb.h.ptrTo(tid), ssa.NoValue, int64(4+si), 0, 0, framePtr).ID()
		bufField := sb.bufFieldPtr(fb, blk, si)
		if toFrame {
			ld, mLd := b.AddMemOp(goir.OpLoad, m, 0, 0, 0, []goir.TypeID{tid}, bufField)
			_, mSt := b.AddMemOp(goir.OpStore, mLd.ID(), 0, 0, 0, nil, frmPtr, ld[0].ID())
			m = mSt.ID()
		} else {
			ld, mLd := b.AddMemOp(goir.OpLoad, m, 0, 0, 0, []goir.TypeID{tid}, frmPtr)
			_, mSt := b.AddMemOp(goir.OpStore, mLd.ID(), 0, 0, 0, nil, bufField, ld[0].ID())
			m = mSt.ID()
		}
	}
	return m
}

func (sb *saveBufState) emitRestoreFromFrameAndClear(
	fb *goir.FuncBuilder,
	blk ssa.BlockID,
	curMem ssa.ValueID,
	inFramePtr ssa.ValueID,
	clearPtrs bool,
) ssa.ValueID {
	m := sb.emitCopyRegion(fb, blk, curMem, inFramePtr, false, sb.ptrSlots, sb.ptrBufPtr, sb.ptrBulkCopy, sb.ptrBulkSpan, sb.ptrFirstFrame)
	m = sb.emitCopyRegion(fb, blk, m, inFramePtr, false, sb.nonPtrSlots, sb.nonPtrBufPtr, sb.nonPtrBulkCopy, sb.nonPtrBulkSpan, sb.nonPtrFirstFrm)
	if !clearPtrs {
		return m
	}
	fl := sb.plan.layout
	firstClear, lastClear := -1, -1
	for si, sl := range fl.Slots {
		if !sl.hasPtr {
			break
		}
		if sb.plan.isPreservedPtrSlot(si) {
			continue
		}
		if firstClear < 0 {
			firstClear = si
		}
		lastClear = si
	}
	if firstClear >= 0 && lastClear >= firstClear {
		span := fl.Slots[lastClear].Offset + fl.Slots[lastClear].Size - fl.Slots[firstClear].Offset
		if span > 0 {
			dst := fb.Block(blk).AddOp(goir.OpFieldAddr, sb.h.ptrTo(sb.slotTIDs[firstClear]), ssa.NoValue, int64(4+firstClear), 0, 0, inFramePtr).ID()
			_, mZero := fb.Block(blk).AddMemOp(goir.OpMemZero, m, span, 0, 0, nil, dst)
			m = mZero.ID()
		}
	}
	return m
}

func (sb *saveBufState) emitSaveToFrame(
	fb *goir.FuncBuilder,
	blk ssa.BlockID,
	curMem ssa.ValueID,
	framePtr ssa.ValueID,
) ssa.ValueID {
	m := sb.emitCopyRegion(fb, blk, curMem, framePtr, true, sb.ptrSlots, sb.ptrBufPtr, sb.ptrBulkCopy, sb.ptrBulkSpan, sb.ptrFirstFrame)
	m = sb.emitCopyRegion(fb, blk, m, framePtr, true, sb.nonPtrSlots, sb.nonPtrBufPtr, sb.nonPtrBulkCopy, sb.nonPtrBulkSpan, sb.nonPtrFirstFrm)
	return m
}

func (e *resumeEmitter) ensureSaveBufLoaded(
	blk ssa.BlockID,
	curMem ssa.ValueID,
	origV ssa.ValueID,
	segSaveVals map[ssa.ValueID]ssa.ValueID,
) ssa.ValueID {
	if e.saveBuf == nil || !e.plan.isSaveBufVal(origV) {
		return curMem
	}
	if _, ok := segSaveVals[origV]; ok {
		return curMem
	}
	loaded, nextMem := e.saveBuf.emitLoadVal(e.fb, blk, curMem, origV)
	segSaveVals[origV] = loaded
	return nextMem
}

func (e *resumeEmitter) emitSaveBufSegPrologue(
	n *resumeNode,
	blk ssa.BlockID,
	curMem ssa.ValueID,
	wp []resumeEdge,
	segSaveVals map[ssa.ValueID]ssa.ValueID,
) (ssa.ValueID, error) {
	nid := n.id
	// 1. On initial sync entry (entrySegID), spill all saveBuf-backed OpParams ONCE.
	if nid == e.g.entrySegID {
		ob0 := e.fn.Block(0)
		for pos := range ob0.NumValues() {
			vid := ob0.ValueID(pos)
			v := e.fn.Value(vid)
			if v.Op() == goir.OpParam && e.plan.isSaveBufVal(vid) {
				pVal := e.fb.Param(int(v.AuxInt()))
				curMem = e.saveBuf.emitStoreVal(e.fb, blk, curMem, vid, pVal)
				segSaveVals[vid] = pVal
			}
		}
	}
	// 2. On original block entries (segIdx == 0), emit original user OpPhis that
	//    produce or consume saveBuf values, then store saveBuf-backed Phi results.
	if n.segIdx == 0 {
		origPhis := e.saveBuf.origPhisByBlock[n.origB]
		if len(origPhis) > 0 {
			emitted := make(map[ssa.ValueID]ssa.ValueID, len(origPhis))
			e.saveBuf.emittedOrigPhis[nid] = emitted
			for _, origPhi := range origPhis {
				args := make([]ssa.ValueID, len(wp))
				for i, pe := range wp {
					if pe.origPredIdx < 0 {
						return curMem, fmt.Errorf("coro: %s saveBuf origPhi %s received synthetic pred", e.fn.Sym(), origPhi)
					}
					val, ok := e.saveBuf.predOrigPhiArgs[pe.to][pe.origPredIdx][origPhi]
					if !ok {
						return curMem, fmt.Errorf("coro: %s missing saveBuf origPhi arg for %s from pred %d (idx %d)", e.fn.Sym(), origPhi, pe.to, pe.origPredIdx)
					}
					args[i] = val
				}
				newPhi := e.fb.AddPhi(blk, e.fn.Value(origPhi).TypeID(), args...)
				emitted[origPhi] = newPhi
				if e.plan.isSaveBufVal(origPhi) {
					segSaveVals[origPhi] = newPhi
				} else {
					e.bindLocal(nid, origPhi, newPhi)
				}
			}
			for _, origPhi := range origPhis {
				if e.plan.isSaveBufVal(origPhi) {
					curMem = e.saveBuf.emitStoreVal(e.fb, blk, curMem, origPhi, emitted[origPhi])
				}
			}
		}
		if kills := e.plan.saveBufDead.entryKills(n.origB); len(kills) > 0 {
			curMem = e.saveBuf.emitZeroSlots(e.fb, blk, curMem, kills)
		}
	}
	return curMem, nil
}

func (e *resumeEmitter) prepareSaveBufSuccOrigPhis(
	n *resumeNode,
	blk ssa.BlockID,
	curMem ssa.ValueID,
	segTuples map[ssa.ValueID]ssa.ValueID,
	segSaveVals map[ssa.ValueID]ssa.ValueID,
) (ssa.ValueID, error) {
	nid := n.id
	for _, edge := range n.succs {
		tn := e.g.nodes[edge.to]
		if tn.kind != rnSeg || tn.segIdx != 0 || edge.origPredIdx < 0 {
			continue
		}
		origPhis := e.saveBuf.origPhisByBlock[tn.origB]
		if len(origPhis) == 0 {
			continue
		}
		byPred := e.saveBuf.predOrigPhiArgs[nid]
		if byPred == nil {
			byPred = make(map[int]map[ssa.ValueID]ssa.ValueID)
			e.saveBuf.predOrigPhiArgs[nid] = byPred
		}
		edgeMap := byPred[edge.origPredIdx]
		if edgeMap == nil {
			edgeMap = make(map[ssa.ValueID]ssa.ValueID, len(origPhis))
			byPred[edge.origPredIdx] = edgeMap
		}
		for _, origPhi := range origPhis {
			pv := e.fn.Value(origPhi)
			argID := pv.ArgID(edge.origPredIdx)
			curMem = e.ensureSaveBufLoaded(blk, curMem, argID, segSaveVals)
			val, err := e.lookupAt(nid, segTuples, argID)
			if err != nil {
				return curMem, err
			}
			edgeMap[origPhi] = val
		}
	}
	return curMem, nil
}
