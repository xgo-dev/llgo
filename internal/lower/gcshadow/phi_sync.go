package gcshadow

import (
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower/liveness"
	"github.com/xgo-dev/llgo/internal/ssa"
)

type phiSlotEntry struct {
	phiID   ssa.ValueID
	pSlot   int32
	pathIdx int32
	path    []int
}

type phiEdgeIndex struct {
	byBlock [][]phiSlotEntry
}

type slotSyncOp struct {
	pSlot   int32
	preVal  ssa.ValueID
	pathIdx int32
	path    []int
}

type rangeSyncOp struct {
	ri   int
	want physRangeState
}

func buildPhiEdgeIndex(
	cgu *lir.CGU,
	preFn *lir.Func,
	rpo []ssa.BlockID,
	plan *liveness.Plan,
	logicalBaseSlot []int32,
	getExtractPaths func(ssa.ValueID) [][]int,
) *phiEdgeIndex {
	idx := &phiEdgeIndex{
		byBlock: make([][]phiSlotEntry, preFn.NumBlocks()),
	}
	if plan == nil || len(plan.ValueSlot) == 0 {
		return idx
	}
	for _, bid := range rpo {
		b := preFn.Block(bid)
		for vi := range b.NumValues() {
			vid := b.ValueID(vi)
			if preFn.ValOp(vid) != lir.OpPhi {
				break
			}
			slot, ok := plan.ValueSlot[vid]
			if !ok {
				continue
			}
			base := logicalBaseSlot[slot]
			paths := getExtractPaths(vid)
			if len(paths) == 0 {
				paths = directPtrPath
			}
			tid := preFn.ValTypeID(vid)
			for pi, path := range paths {
				if !extractPathResultIsPhysPtr(cgu, tid, path) {
					continue
				}
				idx.byBlock[bid] = append(idx.byBlock[bid], phiSlotEntry{
					phiID:   vid,
					pSlot:   base + int32(pi),
					pathIdx: int32(pi),
					path:    path,
				})
			}
		}
	}
	return idx
}

func phiIncomingArgForPred(preFn *lir.Func, succ, pred ssa.BlockID, phiID ssa.ValueID) (ssa.ValueID, bool) {
	sb := preFn.Block(succ)
	found := ssa.NoValue
	hasFound := false
	nPreds := min(sb.NumPreds(), preFn.NumValueArgs(phiID))
	for pi := range nPreds {
		if sb.Pred(pi) != pred {
			continue
		}
		arg := preFn.ValueArg(phiID, pi)
		if !hasFound {
			found = arg
			hasFound = true
		} else if found != arg {
			return ssa.NoValue, false
		}
	}
	return found, hasFound
}

// translateSlotsForEdge transforms block exit slot states across edge bid -> succ:
//  1. Kills any slot holding a previous-iteration OpPhi of succ unless that
//     Phi's incoming operand along bid -> succ is itself (loop-invariant).
//  2. Translates any slot holding an unambiguous incoming operand a of an OpPhi
//     p in succ (assigned to that slot) into slotBound{p, pathIdx}.
func translateSlotsForEdge(
	preFn *lir.Func,
	phiIdx *phiEdgeIndex,
	bid, succ ssa.BlockID,
	cur, out []shadowSlotState,
) {
	copy(out, cur)
	for s := range out {
		if out[s].kind == slotBound && preFn.ValueBlock(out[s].preVal) == succ && preFn.ValOp(out[s].preVal) == lir.OpPhi {
			if arg, ok := phiIncomingArgForPred(preFn, succ, bid, out[s].preVal); !ok || arg != out[s].preVal {
				out[s] = shadowSlotState{kind: slotUnknown}
			}
		}
	}
	if phiIdx == nil || len(phiIdx.byBlock[succ]) == 0 {
		return
	}
	translated := make([]bool, len(out))
	for _, pe := range phiIdx.byBlock[succ] {
		if translated[pe.pSlot] {
			continue
		}
		arg, ok := phiIncomingArgForPred(preFn, succ, bid, pe.phiID)
		if !ok {
			continue
		}
		if cur[pe.pSlot] == (shadowSlotState{kind: slotBound, preVal: arg, pathIdx: pe.pathIdx}) {
			out[pe.pSlot] = shadowSlotState{kind: slotBound, preVal: pe.phiID, pathIdx: pe.pathIdx}
			translated[pe.pSlot] = true
		}
	}
}

func isSyncablePlainPred(
	preFn *lir.Func,
	regionOf []int,
	in *Input,
	pred, succ ssa.BlockID,
) bool {
	if pred == succ || int(pred) >= len(regionOf) || int(succ) >= len(regionOf) {
		return false
	}
	if regionOf[pred] <= 0 || regionOf[pred] != regionOf[succ] {
		return false
	}
	if in.HasDefer && pred == in.DeferDrainBlk {
		return false
	}
	if in.NoEdgeSyncBlocks[pred] {
		return false
	}
	pb := preFn.Block(pred)
	if pb.Kind() != lir.BlockPlain || pb.NumSuccs() != 1 || pb.Succ(0) != succ {
		return false
	}
	for vi := range pb.NumValues() {
		vid := pb.ValueID(vi)
		op := preFn.ValOp(vid)
		if op == lir.OpLandingPad || op == lir.OpResume || in.RootInput.Safepoints[vid] {
			return false
		}
	}
	return true
}

func isHoistablePreheaderPred(
	preFn *lir.Func,
	dt *ssa.DomTree,
	regionOf []int,
	in *Input,
	pred, succ ssa.BlockID,
) bool {
	if pred == succ || int(pred) >= len(regionOf) || int(succ) >= len(regionOf) {
		return false
	}
	if regionOf[pred] <= 0 || regionOf[pred] != regionOf[succ] {
		return false
	}
	if dt.Dominates(succ, pred) {
		return false
	}
	if in.HasDefer && pred == in.DeferDrainBlk {
		return false
	}
	if in.NoEdgeSyncBlocks[pred] {
		return false
	}
	pb := preFn.Block(pred)
	return pb.Kind() == lir.BlockPlain && pb.NumSuccs() == 1 && pb.Succ(0) == succ
}

// computeShadowSlotsWithColdSyncs runs cross-block shadow-slot dataflow with
// OpPhi edge translation and plans minimal predecessor slot sync stores on
// BlockPlain predecessors:
//  1. 0-safepoint cold predecessors (e.g. single-body coroutine bChildDone)
//     matching a sibling predecessor's OpPhi root slot; and
//  2. loop preheader predecessors entering a loop header whose back-edge(s)
//     already hold a loop-invariant root in that slot, hoisting the store out
//     of the loop body.
func computeShadowSlotsWithColdSyncs(
	cgu *lir.CGU,
	preFn *lir.Func,
	dt *ssa.DomTree,
	rpo []ssa.BlockID,
	reachable []bool,
	regionOf []int,
	regions []shadowRegion,
	in *Input,
	plan *liveness.Plan,
	physSlots int32,
	logicalBaseSlot []int32,
	getExtractPaths func(ssa.ValueID) [][]int,
	dynamicNSlots bool,
) ([][]shadowSlotState, []int32, [][]slotSyncOp) {
	regionBlocks := 0
	for _, b := range rpo {
		if regionOf[b] > 0 {
			regionBlocks++
		}
	}
	if int64(regionBlocks)*int64(physSlots) > maxShadowSlotDataflowEntries {
		return nil, nil, nil
	}

	phiIdx := buildPhiEdgeIndex(cgu, preFn, rpo, plan, logicalBaseSlot, getExtractPaths)
	hasMergeCandidates := false
	for _, succ := range rpo {
		if regionOf[succ] > 0 && preFn.Block(succ).NumPreds() >= 2 {
			hasMergeCandidates = true
			break
		}
	}

	nBlocks := preFn.NumBlocks()
	var syncs [][]slotSyncOp
	usedSlot := make([]map[int32]bool, nBlocks)

	var inState, outState [][]shadowSlotState
	var inNSlots []int32
	edgeBuf := make([]shadowSlotState, physSlots)

	for round := range 2 {
		needOut := round == 0 && hasMergeCandidates
		inState, outState, inNSlots = computeShadowSlotInStates(
			cgu, preFn, rpo, regionOf, regions, in, plan,
			physSlots, logicalBaseSlot, getExtractPaths, dynamicNSlots, phiIdx, syncs, needOut,
		)
		if round == 1 || !hasMergeCandidates {
			break
		}
		added := 0
		for _, succ := range rpo {
			if regionOf[succ] <= 0 {
				continue
			}
			sb := preFn.Block(succ)
			if sb.NumPreds() < 2 {
				continue
			}
			allPredsInRegion := true
			hasBackEdge := false
			for pi := range sb.NumPreds() {
				p := sb.Pred(pi)
				if !reachable[p] {
					continue
				}
				if regionOf[p] != regionOf[succ] {
					allPredsInRegion = false
					break
				}
				if dt.Dominates(succ, p) {
					hasBackEdge = true
				}
			}
			if !allPredsInRegion {
				continue
			}

			for _, pe := range phiIdx.byBlock[succ] {
				want := shadowSlotState{kind: slotBound, preVal: pe.phiID, pathIdx: pe.pathIdx}
				if inState[succ][pe.pSlot] == want {
					continue
				}
				matchCount := 0
				okSync := true
				type candSync struct {
					pred ssa.BlockID
					arg  ssa.ValueID
				}
				var cands []candSync
				seenPred := make(map[ssa.BlockID]bool, sb.NumPreds())
				for pi := range sb.NumPreds() {
					pred := sb.Pred(pi)
					if !reachable[pred] || seenPred[pred] {
						continue
					}
					seenPred[pred] = true
					if outState[pred] == nil {
						okSync = false
						break
					}
					translateSlotsForEdge(preFn, phiIdx, pred, succ, outState[pred], edgeBuf)
					if edgeBuf[pe.pSlot] == want {
						matchCount++
						continue
					}
					if !isSyncablePlainPred(preFn, regionOf, in, pred, succ) {
						okSync = false
						break
					}
					arg, ok := phiIncomingArgForPred(preFn, succ, pred, pe.phiID)
					if !ok || arg == ssa.NoValue || preFn.ValOp(arg) == lir.OpUndef {
						okSync = false
						break
					}
					if !extractPathResultIsPhysPtr(cgu, preFn.ValTypeID(arg), pe.path) {
						okSync = false
						break
					}
					if usedSlot[pred] != nil && usedSlot[pred][pe.pSlot] {
						okSync = false
						break
					}
					cands = append(cands, candSync{pred: pred, arg: arg})
				}
				if !okSync || matchCount == 0 || len(cands) == 0 {
					continue
				}
				if syncs == nil {
					syncs = make([][]slotSyncOp, nBlocks)
				}
				for _, c := range cands {
					if usedSlot[c.pred] == nil {
						usedSlot[c.pred] = make(map[int32]bool)
					}
					usedSlot[c.pred][pe.pSlot] = true
					syncs[c.pred] = append(syncs[c.pred], slotSyncOp{
						pSlot:   pe.pSlot,
						preVal:  c.arg,
						pathIdx: pe.pathIdx,
						path:    pe.path,
					})
					added++
				}
			}

			// Hoist loop-invariant root spills onto outside-loop BlockPlain preheaders
			// when every back-edge arriving at loop header succ already holds the same
			// dominating root in pSlot.
			if !hasBackEdge {
				continue
			}
			for pSlot := range physSlots {
				if inState[succ][pSlot].kind == slotBound {
					continue
				}
				var want shadowSlotState
				hasWant := false
				okHoist := true
				var hoistPreds []ssa.BlockID
				seenPred := make(map[ssa.BlockID]bool, sb.NumPreds())
				for pi := range sb.NumPreds() {
					pred := sb.Pred(pi)
					if !reachable[pred] || seenPred[pred] {
						continue
					}
					seenPred[pred] = true
					if outState[pred] == nil {
						okHoist = false
						break
					}
					translateSlotsForEdge(preFn, phiIdx, pred, succ, outState[pred], edgeBuf)
					st := edgeBuf[pSlot]
					if dt.Dominates(succ, pred) {
						if st.kind != slotBound {
							okHoist = false
							break
						}
						if !hasWant {
							want = st
							hasWant = true
						} else if st != want {
							okHoist = false
							break
						}
					} else if st.kind == slotBound {
						if !hasWant {
							want = st
							hasWant = true
						} else if st != want {
							okHoist = false
							break
						}
					} else {
						if !isHoistablePreheaderPred(preFn, dt, regionOf, in, pred, succ) {
							okHoist = false
							break
						}
						if usedSlot[pred] != nil && usedSlot[pred][pSlot] {
							okHoist = false
							break
						}
						hoistPreds = append(hoistPreds, pred)
					}
				}
				if !okHoist || !hasWant || len(hoistPreds) == 0 {
					continue
				}
				defBlk := preFn.ValueBlock(want.preVal)
				if defBlk == succ || !dt.Dominates(defBlk, succ) || preFn.ValOp(want.preVal) == lir.OpUndef {
					continue
				}
				paths := getExtractPaths(want.preVal)
				if len(paths) == 0 {
					paths = directPtrPath
				}
				if int(want.pathIdx) >= len(paths) || !extractPathResultIsPhysPtr(cgu, preFn.ValTypeID(want.preVal), paths[want.pathIdx]) {
					continue
				}
				path := paths[want.pathIdx]
				allDefDom := true
				for _, pred := range hoistPreds {
					if !dt.Dominates(defBlk, pred) {
						allDefDom = false
						break
					}
				}
				if !allDefDom {
					continue
				}
				if syncs == nil {
					syncs = make([][]slotSyncOp, nBlocks)
				}
				for _, pred := range hoistPreds {
					if usedSlot[pred] == nil {
						usedSlot[pred] = make(map[int32]bool)
					}
					usedSlot[pred][pSlot] = true
					syncs[pred] = append(syncs[pred], slotSyncOp{
						pSlot:   pSlot,
						preVal:  want.preVal,
						pathIdx: want.pathIdx,
						path:    path,
					})
					added++
				}
			}
		}
		if added == 0 {
			break
		}
	}
	return inState, inNSlots, syncs
}

// planColdEdgeRangeSyncs identifies 0-safepoint BlockPlain predecessors (such
// as single-body bChildDone blocks) where syncing a live stack range state
// matches all sibling predecessors at succ, preventing downstream range re-stores.
func planColdEdgeRangeSyncs(
	preFn *lir.Func,
	rpo []ssa.BlockID,
	reachable []bool,
	in *Input,
	sp *shadowPlan,
	inState [][]physRangeState,
	outState [][]physRangeState,
	existing [][]rangeSyncOp,
) ([][]rangeSyncOp, int) {
	nBlocks := preFn.NumBlocks()
	syncs := existing
	added := 0
	for _, succ := range rpo {
		rid := sp.regionOf[succ]
		if rid <= 0 || len(inState[succ]) == 0 {
			continue
		}
		sb := preFn.Block(succ)
		if sb.NumPreds() < 2 {
			continue
		}
		allInRegion := true
		for pi := range sb.NumPreds() {
			p := sb.Pred(pi)
			if reachable[p] && sp.regionOf[p] != rid {
				allInRegion = false
				break
			}
		}
		if !allInRegion {
			continue
		}
		nr := len(inState[succ])
		for ri := range nr {
			if inState[succ][ri].state == rangeStrong || inState[succ][ri].state == rangeDemand {
				continue
			}
			want := physRangeState{state: rangeUninit, member: -1}
			okSync := true
			var missPreds []ssa.BlockID
			seenPred := make(map[ssa.BlockID]bool, sb.NumPreds())
			for pi := range sb.NumPreds() {
				pred := sb.Pred(pi)
				if !reachable[pred] || seenPred[pred] {
					continue
				}
				seenPred[pred] = true
				if len(outState[pred]) <= ri {
					okSync = false
					break
				}
				st := outState[pred][ri]
				if isSyncablePlainPred(preFn, sp.regionOf, in, pred, succ) && (st.state == rangeDead || st.state == rangeUnknown) {
					missPreds = append(missPreds, pred)
					continue
				}
				if st.state != rangeStrong && st.state != rangeDemand {
					okSync = false
					break
				}
				if want.state == rangeUninit {
					want = st
				} else if want != st {
					okSync = false
					break
				}
			}
			if !okSync || want.state == rangeUninit || len(missPreds) == 0 {
				continue
			}
			if syncs == nil {
				syncs = make([][]rangeSyncOp, nBlocks)
			}
			for _, pred := range missPreds {
				dup := false
				for _, ex := range syncs[pred] {
					if ex.ri == ri {
						dup = true
						break
					}
				}
				if !dup {
					syncs[pred] = append(syncs[pred], rangeSyncOp{ri: ri, want: want})
					added++
				}
			}
		}
	}
	return syncs, added
}

func (e *shadowFrameEmitter) emitEdgeSyncs(blk ssa.BlockID, origBID ssa.BlockID) {
	ty := e.types
	postFn := e.postFn
	if e.edgeSlotSyncs != nil && int(origBID) < len(e.edgeSlotSyncs) {
		for _, op := range e.edgeSlotSyncs[origBID] {
			want := shadowSlotState{kind: slotBound, preVal: op.preVal, pathIdx: op.pathIdx}
			if e.curSlotState[op.pSlot] == want {
				continue
			}
			ptrVal := e.extractPtr(blk, e.valMap[op.preVal], op.path)
			sp := postFn.AddValue(blk, lir.OpFieldPtr, ty.PtrT, e.sfLayout.SlotOffset(op.pSlot), "", e.frameVal)
			_ = postFn.AddValue(blk, lir.OpStore, ty.VoidT, ty.WordSize, "", sp, ptrVal)
			e.curSlotState[op.pSlot] = want
		}
	}
	if e.edgeRangeSyncs != nil && int(origBID) < len(e.edgeRangeSyncs) && e.curReg != nil {
		rangesOff := e.sfLayout.SlotOffset(e.physSlots)
		for _, op := range e.edgeRangeSyncs[origBID] {
			if op.ri >= len(e.curReg.physRanges) || e.curRangeState[op.ri] == op.want {
				continue
			}
			pr := &e.curReg.physRanges[op.ri]
			if op.want.member < 0 || int(op.want.member) >= len(pr.members) {
				continue
			}
			sr := pr.members[op.want.member]
			cur := e.curRangeState[op.ri]
			rrOff := rangesOff + int64(op.ri)*2*ty.WordSize
			if (cur.state != rangeStrong && cur.state != rangeDemand) || cur.member != op.want.member {
				basePtr := e.valMap[sr.Slot]
				if sr.Offset > 0 {
					basePtr = postFn.AddValue(blk, lir.OpFieldPtr, ty.PtrT, sr.Offset, "", basePtr)
				}
				bDst := postFn.AddValue(blk, lir.OpFieldPtr, ty.PtrT, rrOff, "shadow.range.base", e.frameVal)
				_ = postFn.AddValue(blk, lir.OpStore, ty.VoidT, ty.AddrSize, "", bDst, basePtr)
			}
			if !pr.rttiConst {
				rttiPtr := postFn.AddValue(blk, lir.OpSymAddr, ty.PtrT, 0, sr.RTTISym)
				if op.want.state == rangeDemand {
					rttiPtr = postFn.AddValue(blk, lir.OpFieldPtr, ty.PtrT, 1, "shadow.range.demand", rttiPtr)
				}
				rDst := postFn.AddValue(blk, lir.OpFieldPtr, ty.PtrT, rrOff+ty.WordSize, "shadow.range.rtti", e.frameVal)
				_ = postFn.AddValue(blk, lir.OpStore, ty.VoidT, ty.AddrSize, "", rDst, rttiPtr)
			}
			e.curRangeState[op.ri] = op.want
		}
	}
}
