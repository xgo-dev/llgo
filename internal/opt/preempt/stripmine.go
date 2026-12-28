package preempt

import (
	"math"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// stripMineChunkDefault is the number of iterations executed per cooperative
// poll in a strip-mined small/medium pure leaf loop (65536 iterations =
// ~15-100us on scalar/vector compute, ~50-300x shorter than the 5ms sysmon
// tick while keeping outer strip overhead negligible and letting LLVM fully
// vectorize/unroll the unpolled inner strip).
const stripMineChunkDefault int64 = 65536

// stripMineChunkLargeBody caps the strip chunk for large leaf loop bodies
// (> 64 SSA values) so each strip still finishes well under 1ms.
const stripMineChunkLargeBody int64 = 4096

const stripMineLargeBodyMaxVals = 64

type stripMineMode uint8

const (
	stripModeCounted stripMineMode = iota
	stripModeCounter
)

type stripMinePlan struct {
	mode      stripMineMode
	chunk     int64
	loop      *ssa.Loop
	header    ssa.BlockID
	bodySucc  ssa.BlockID
	exitSucc  ssa.BlockID
	latch     ssa.BlockID
	ivPhi     ssa.ValueID
	boundVal  ssa.ValueID
	cmpOp     goir.Op // Canonicalized: OpCmpLT (iv < bound) or OpCmpLE (iv <= bound)
	signed    bool
	bits      int
	bodyMemOp bool // True if any block in loop.Blocks\{header} produces a memory token
	noSuspend bool // True if outer poll emits FlagNonBlock non-suspending preemptPoll
	inLoop    map[ssa.BlockID]bool
}

// selectStripMinedLoops identifies polled natural leaf loops eligible for
// counted loop strip-mining (HotSpot C2 style): single-exit, single-latch,
// call/safepoint/atomic-free unit-stride loops `for i := ...; i < n; i++` or
// `for i := ...; i <= n; i++`. Strip-mining moves the cooperative preemption
// poll into an outer strip header running once per 4096 iterations so the
// inner loop has zero polls/calls and stays 100% vectorizable and unrollable.
func selectStripMinedLoops(
	pkg *goir.Package,
	fn goir.Func,
	dt *ssa.DomTree,
	loops []*ssa.Loop,
	polled map[ssa.BlockID]pollMode,
	irred map[ssa.BlockID]bool,
) map[ssa.BlockID]*stripMinePlan {
	if len(loops) == 0 || len(polled) == 0 {
		return nil
	}
	hasChild := make(map[*ssa.Loop]bool, len(loops))
	for _, L := range loops {
		if L.Parent != nil {
			hasChild[L.Parent] = true
		}
	}

	reachable := make([]bool, fn.NumBlocks())
	for _, b := range dt.RPO() {
		reachable[b] = true
	}

	var usedOutsideDef []bool
	var plans map[ssa.BlockID]*stripMinePlan
	for _, L := range loops {
		mode := polled[L.Header]
		if mode == pollNone || irred[L.Header] || hasChild[L] {
			continue
		}
		pl := analyzeStripMineLoop(pkg, fn, dt, L, reachable, &usedOutsideDef)
		if pl == nil {
			continue
		}
		pl.noSuspend = mode == pollNoSuspend
		if plans == nil {
			plans = make(map[ssa.BlockID]*stripMinePlan)
		}
		plans[L.Header] = pl
	}
	return plans
}

func computeUsedOutsideDefBlock(fn goir.Func) []bool {
	usedOut := make([]bool, fn.NumValues())
	for bi := range fn.NumBlocks() {
		bid := ssa.BlockID(bi)
		b := fn.Block(bid)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			for ai := range v.NumArgs() {
				if aid := v.ArgID(ai); aid != ssa.NoValue && fn.ValueBlock(aid) != bid {
					usedOut[aid] = true
				}
			}
		}
		for ci := range b.NumControls() {
			if cid := b.Control(ci); cid != ssa.NoValue && fn.ValueBlock(cid) != bid {
				usedOut[cid] = true
			}
		}
	}
	return usedOut
}

func analyzeStripMineLoop(
	pkg *goir.Package,
	fn goir.Func,
	dt *ssa.DomTree,
	L *ssa.Loop,
	reachable []bool,
	usedOutsideDef *[]bool,
) *stripMinePlan {
	if len(L.Latches) != 1 || len(L.Exits) != 1 || L.Exits[0] != L.Header {
		return nil
	}
	h := L.Header
	latch := L.Latches[0]
	if latch == h {
		return nil
	}
	hBlk := fn.Block(h)
	lBlk := fn.Block(latch)
	if hBlk.Kind() != goir.BlockIf || lBlk.Kind() != goir.BlockPlain || lBlk.Succ(0) != h {
		return nil
	}

	inLoop := make(map[ssa.BlockID]bool, len(L.Blocks))
	for _, b := range L.Blocks {
		inLoop[b] = true
	}

	// Verify L is a strictly single-entry natural loop dominated by h so
	// multi-entry goto cycles cannot cause dominance violations at the latch.
	for _, bid := range L.Blocks {
		if !dt.Dominates(h, bid) {
			return nil
		}
		if bid == h {
			continue
		}
		b := fn.Block(bid)
		for pi := range b.NumPreds() {
			if p := b.Pred(pi); reachable[p] && !inLoop[p] {
				return nil
			}
		}
	}

	yesIn := inLoop[hBlk.Succ(0)]
	noIn := inLoop[hBlk.Succ(1)]
	if yesIn == noIn {
		return nil
	}
	bodySucc, exitSucc := hBlk.Succ(0), hBlk.Succ(1)
	if !yesIn {
		bodySucc, exitSucc = exitSucc, bodySucc
	}

	// Classify non-Phi values defined in H: every non-Phi value must be pure,
	// and any non-invariant value (depending on a Phi of H, such as the loop
	// exit compare) must be used exclusively within H. Loop-invariant pure ops
	// in H (e.g., OpSliceLen(a) in `for i := 0; i < len(a); i++`) stay valid on
	// H_outer because H_outer dominates both exitSucc and H_inner.
	hInv := make(map[ssa.ValueID]bool)
	hVariant := make(map[ssa.ValueID]bool)
	for vi := range hBlk.NumValues() {
		v := hBlk.Value(vi)
		if v.Op() == goir.OpPhi {
			continue
		}
		if !v.IsPure() || v.IsMemory() {
			return nil
		}
		inv := true
		for ai := range v.NumArgs() {
			arg := v.Arg(ai)
			if arg.BlockID() == h {
				if !hInv[arg.ID()] {
					inv = false
					break
				}
			} else if !dt.Dominates(arg.BlockID(), h) {
				inv = false
				break
			}
		}
		if inv {
			hInv[v.ID()] = true
		} else {
			hVariant[v.ID()] = true
		}
	}
	hVariantUsedOut := false
	if len(hVariant) > 0 {
		if *usedOutsideDef == nil {
			*usedOutsideDef = computeUsedOutsideDefBlock(fn)
		}
		usedOut := *usedOutsideDef
		for vid := range hVariant {
			if usedOut[vid] {
				hVariantUsedOut = true
				break
			}
		}
	}

	// Verify every body block is free of calls, safepoints, atomics, and panics
	// that could delay completion of a strip, and size the chunk adaptively.
	bodyMemOp := false
	bodyVals := 0
	for vi := range hBlk.NumValues() {
		if hBlk.Value(vi).Op() != goir.OpPhi {
			bodyVals++
		}
	}
	for _, bid := range L.Blocks {
		if bid == h {
			continue
		}
		b := fn.Block(bid)
		if b.Kind() == goir.BlockExit {
			return nil
		}
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if !isStripMineSafeOp(v) {
				return nil
			}
			if v.Op() != goir.OpPhi {
				bodyVals++
				if v.IsMemory() {
					bodyMemOp = true
				}
			}
		}
	}
	chunk := stripMineChunkDefault
	if bodyVals > stripMineLargeBodyMaxVals {
		chunk = stripMineChunkLargeBody
	}

	// Match header integer comparison on a >=32-bit header Phi.
	cond := fn.Value(hBlk.Control(0))
	op := cond.Op()
	if !yesIn {
		op = goir.InvertCmpOp(op)
	}
	if cond.NumArgs() != 2 {
		return nil
	}
	switch op {
	case goir.OpCmpLT, goir.OpCmpLE, goir.OpCmpGT, goir.OpCmpGE, goir.OpCmpNE, goir.OpCmpEQ:
	default:
		return nil
	}
	isLoopInvariant := func(v goir.Value) bool {
		if v.BlockID() == h {
			return hInv[v.ID()]
		}
		return dt.Dominates(v.BlockID(), h)
	}
	lhs, rhs := cond.Arg(0), cond.Arg(1)
	var ivVal, boundVal goir.Value
	hasInvariantBound := false
	if lhs.Op() == goir.OpPhi && lhs.BlockID() == h {
		ivVal, boundVal = lhs, rhs
		hasInvariantBound = isLoopInvariant(rhs)
	} else if rhs.Op() == goir.OpPhi && rhs.BlockID() == h {
		ivVal, boundVal = rhs, lhs
		op = goir.SwapCmpOp(op)
		hasInvariantBound = isLoopInvariant(lhs)
	} else {
		return nil
	}

	signed, bits, isInt := goir.IntTypeProps(pkg, ivVal.Type())
	if !isInt || bits < 32 {
		return nil
	}

	// Prefer HotSpot C2 counted strip-mining (overflow-proof sat+min limit) for
	// canonical unit-stride ascending loops so LLVM SCEV/LoopVectorize fully
	// vectorizes the inner strip.
	if !hVariantUsedOut && hasInvariantBound && (op == goir.OpCmpLT || op == goir.OpCmpLE) {
		for pi := range hBlk.NumPreds() {
			if hBlk.Pred(pi) != latch {
				continue
			}
			if st, okStep := goir.ExtractConstStep(ivVal.Arg(pi), ivVal.ID(), bits); okStep && st == 1 {
				return &stripMinePlan{
					mode:      stripModeCounted,
					chunk:     chunk,
					loop:      L,
					header:    h,
					bodySucc:  bodySucc,
					exitSucc:  exitSucc,
					latch:     latch,
					ivPhi:     ivVal.ID(),
					boundVal:  boundVal.ID(),
					cmpOp:     op,
					signed:    signed,
					bits:      bits,
					bodyMemOp: bodyMemOp,
					inLoop:    inLoop,
				}
			}
		}
	}

	// Fall back to trip-counter strip-mining for non-unit-stride, variable-stride
	// (e.g. sieve `for j := i*i; j <= limit; j += i`), or descending pure leaf loops.
	return &stripMinePlan{
		mode:      stripModeCounter,
		chunk:     chunk,
		loop:      L,
		header:    h,
		bodySucc:  bodySucc,
		exitSucc:  exitSucc,
		latch:     latch,
		ivPhi:     ivVal.ID(),
		signed:    signed,
		bits:      bits,
		bodyMemOp: bodyMemOp,
		inLoop:    inLoop,
	}
}

func isStripMineSafeOp(v goir.Value) bool {
	if goir.IsLocalSafepointValue(v) {
		return false
	}
	switch v.Op() {
	case goir.OpCall, goir.OpIfaceCall, goir.OpCallIndirect,
		goir.OpForeignCall,
		goir.OpAtomic, goir.OpIntrinsic, goir.OpLLVMIntrinsic,
		goir.OpMapLookup, goir.OpMemCopy, goir.OpMemZero, goir.OpSliceCopy:
		return false
	}
	return true
}

// stripMineState holds the synthetic blocks and SSA handles created while
// rewriting one strip-mined loop inside rewriteFuncWithPolls.
type stripMineState struct {
	plan         *stripMinePlan
	checkBackBlk ssa.BlockID
	pollBlk      ssa.BlockID
	preemptBlk   ssa.BlockID
	stripInit    ssa.BlockID
	addSpanBlk   ssa.BlockID
	satJoin      ssa.BlockID
	useSatBlk    ssa.BlockID
	stripJoin    ssa.BlockID
	innerHdr     ssa.BlockID
	backPhi      ssa.ValueID
	limitVal     ssa.ValueID
	cntPhi       ssa.ValueID // NoValue when mode == stripModeCounted
	innerMemPhi  ssa.ValueID // NoValue when !plan.bodyMemOp
	innerMemOut  ssa.ValueID
	innerData    []clonedDataPhi
	outerToIn    map[ssa.ValueID]ssa.ValueID
}

func maxIntForType(signed bool, bits int) int64 {
	if signed {
		if bits >= 64 {
			return math.MaxInt64
		}
		return (int64(1) << (bits - 1)) - 1
	}
	if bits >= 64 {
		return -1 // ^uint64(0) bit pattern stored in int64 AuxInt
	}
	return int64((uint64(1) << bits) - 1)
}

// emitStripMinedHeader emits H_outer -> {H_poll, exitSucc}, H_poll -> {H_preempt, H_stripInit},
// the overflow-proof strip limit computation, and H_inner (with inner Phis),
// returning the inner state for body cloning.
func emitStripMinedHeader(
	fb *goir.FuncBuilder,
	fn goir.Func,
	pl *stripMinePlan,
	hb ssa.BlockID,
	curMem ssa.ValueID,
	outerPhis []clonedDataPhi,
	valMap []ssa.ValueID,
	lookup func(ssa.ValueID) ssa.ValueID,
	pt *pollTypes,
	st *stripMineState,
	headBlk []ssa.BlockID,
	visited []bool,
	wiredOrigPreds [][]int,
	memPhiOf []ssa.ValueID,
	dataPhisOf [][]clonedDataPhi,
) {
	origBlk := fn.Block(pl.header)

	// 1. Emit original pure header instructions (including loop-invariant bounds
	//    and exit cond) on hb (H_outer).
	hDst := fb.Block(hb)
	for vi := range origBlk.NumValues() {
		v := origBlk.Value(vi)
		if v.Op() == goir.OpPhi {
			continue
		}
		newID, _ := cloneInstruction(hDst, fb, v, curMem, lookup)
		valMap[v.ID()] = newID
	}
	condID := lookup(origBlk.Control(0))
	exitNew := headBlk[pl.exitSucc]

	// Determine outgoing edge index for exitSucc in origBlk so NewEdgePhis matches.
	var exitSpec goir.BlockSpec
	exitEdgeIdx := 1
	if origBlk.Succ(0) == pl.exitSucc {
		exitSpec = goir.If(condID, exitNew, st.checkBackBlk)
		exitEdgeIdx = 0
	} else {
		exitSpec = goir.If(condID, st.checkBackBlk, exitNew)
		exitEdgeIdx = 1
	}
	se := origBlk.SuccEdge(exitEdgeIdx)
	if !visited[pl.exitSucc] {
		wiredOrigPreds[pl.exitSucc] = append(wiredOrigPreds[pl.exitSucc], se.Index())
	} else {
		var phis []goir.PhiIncoming
		if mp := memPhiOf[pl.exitSucc]; mp != ssa.NoValue {
			phis = append(phis, goir.PhiIncoming{Phi: mp, Value: curMem})
		}
		for _, dp := range dataPhisOf[pl.exitSucc] {
			origPhi := fn.Value(dp.origID)
			phis = append(phis, goir.PhiIncoming{
				Phi:   dp.newID,
				Value: lookup(origPhi.ArgID(se.Index())),
			})
		}
		if len(phis) > 0 {
			exitSpec = exitSpec.WithEdgePhis(exitEdgeIdx, phis...)
		}
	}
	fb.SetBlock(hb, exitSpec)
	fb.SetBlockLoc(hb, origBlk.TermLoc(), origBlk.TermInlSite())

	// 1b. Skip rtPreemptFlag load on initial loop entry; poll only on outer strip back-edges.
	fb.SetBlock(st.checkBackBlk, goir.If(st.backPhi, st.pollBlk, st.stripInit))

	// 2. H_poll: single relaxed atomic load of runtime.rtPreemptFlag + cold branch.
	pollB := fb.Block(st.pollBlk)
	flagAddr := pollB.AddOp(goir.OpGlobalAddr, pt.u32PtrID, ssa.NoValue, 0, pt.flagSym, 0)
	loadRes, mAtomic := pollB.AddMemOp(goir.OpAtomic, curMem, atomicMonotonic, 0, 0, []goir.TypeID{pt.u32TID}, flagAddr.ID())
	zero32 := fb.AddConstInt(st.pollBlk, pt.u32TID, 0)
	need := pollB.AddOp(goir.OpCmpNE, pt.boolTID, ssa.NoValue, 0, 0, 0, loadRes[0].ID(), zero32)
	need.AddFlags(goir.FlagUnlikely)
	fb.SetBlock(st.pollBlk, goir.If(need.ID(), st.preemptBlk, st.stripInit))

	// 3. H_preempt (cold slow path): OpPreemptCheck.
	preemptB := fb.Block(st.preemptBlk)
	_, mPreempt := preemptB.AddMemOp(goir.OpPreemptCheck, mAtomic.ID(), 0, 0, 0, nil)
	if pl.noSuspend {
		mPreempt.AddFlags(goir.FlagNonBlock)
	}
	fb.SetBlock(st.preemptBlk, goir.Plain(st.stripInit))

	// 4. H_stripInit: merge memory [checkBackBlk, pollBlk, preemptBlk] + compute overflow-proof
	//    inclusive inner limit in saturating-add + min form so LLVM folds it to
	//    {s,u}add.sat + {s,u}min and SCEV directly proves limit <= nLast:
	//      nLast = (bound - 1) if cmpOp == OpCmpLT else bound
	//      sat   = (ivOuter <= maxT - (stripMineChunk-1)) ? ivOuter + (stripMineChunk-1) : maxT
	//      limit = (sat < nLast) ? sat : nLast
	memStrip := fb.AddPhi(st.stripInit, pt.memTID, curMem, mAtomic.ID(), mPreempt.ID())
	ivTID := fn.Value(pl.ivPhi).TypeID()
	ivOuter := lookup(pl.ivPhi)
	boundNew := lookup(pl.boundVal)

	initB := fb.Block(st.stripInit)
	nLast := boundNew
	if pl.cmpOp == goir.OpCmpLT {
		cOne := fb.AddConstInt(st.stripInit, ivTID, 1)
		nLast = initB.AddOp(goir.OpSub, ivTID, ssa.NoValue, 0, 0, 0, boundNew, cOne).ID()
	}
	stepSpan := pl.chunk - 1
	maxVal := maxIntForType(pl.signed, pl.bits)
	maxSafeVal := maxVal - stepSpan
	cMaxVal := fb.AddConstInt(st.stripInit, ivTID, maxVal)
	cMaxSafe := fb.AddConstInt(st.stripInit, ivTID, maxSafeVal)
	canAdd := initB.AddOp(goir.OpCmpLE, pt.boolTID, ssa.NoValue, 0, 0, 0, ivOuter, cMaxSafe).ID()
	fb.SetBlock(st.stripInit, goir.If(canAdd, st.addSpanBlk, st.satJoin))

	addB := fb.Block(st.addSpanBlk)
	cSpan := fb.AddConstInt(st.addSpanBlk, ivTID, stepSpan)
	cand := addB.AddOp(goir.OpAdd, ivTID, ssa.NoValue, 0, 0, 0, ivOuter, cSpan).ID()
	fb.SetBlock(st.addSpanBlk, goir.Plain(st.satJoin))

	// Distinct predecessors of satJoin: [stripInit -> cMaxVal, addSpanBlk -> cand].
	sat := fb.AddPhi(st.satJoin, ivTID, cMaxVal, cand)
	satB := fb.Block(st.satJoin)
	useSat := satB.AddOp(goir.OpCmpLT, pt.boolTID, ssa.NoValue, 0, 0, 0, sat, nLast).ID()
	fb.SetBlock(st.satJoin, goir.If(useSat, st.useSatBlk, st.stripJoin))
	fb.SetBlock(st.useSatBlk, goir.Plain(st.stripJoin))

	// Distinct predecessors of stripJoin: [satJoin -> nLast, useSatBlk -> sat].
	st.limitVal = fb.AddPhi(st.stripJoin, ivTID, nLast, sat)
	fb.SetBlock(st.stripJoin, goir.Plain(st.innerHdr))

	// 5. H_inner: inner loop header with inner Phis mirroring H_outer's Phis.
	if pl.bodyMemOp {
		st.innerMemPhi = fb.AddPhi(st.innerHdr, pt.memTID, memStrip)
		st.innerMemOut = st.innerMemPhi
	} else {
		st.innerMemPhi = ssa.NoValue
		st.innerMemOut = memStrip
	}
	st.innerData = make([]clonedDataPhi, 0, len(outerPhis))
	for _, dp := range outerPhis {
		inPhi := fb.AddPhi(st.innerHdr, fn.Value(dp.origID).TypeID(), dp.newID)
		copyValMeta(fb.Value(inPhi), fn.Value(dp.origID))
		st.innerData = append(st.innerData, clonedDataPhi{origID: dp.origID, newID: inPhi})
		st.outerToIn[dp.origID] = inPhi
	}
	fb.SetBlock(st.innerHdr, goir.Plain(headBlk[pl.bodySucc]))
	// Record H_inner -> bodySucc edge for bodySucc's wiredOrigPreds using the
	// original header -> bodySucc predecessor index.
	bodyEdgeIdx := 0
	if origBlk.Succ(1) == pl.bodySucc {
		bodyEdgeIdx = 1
	}
	wiredOrigPreds[pl.bodySucc] = append(wiredOrigPreds[pl.bodySucc], origBlk.SuccEdge(bodyEdgeIdx).Index())
}

// emitStripMinedCounterHeader emits trip-counter strip-mining for non-unit-stride,
// variable-stride, or descending pure leaf loops:
//
//	H_outer (poll rtPreemptFlag) -> {H_preempt, H_stripInit}
//	H_stripInit (cnt = chunk) -> H_inner
//	H_inner (inner Phis + cntPhi + original header condition) -> {bodySucc, exitSucc}
//
// Because H_inner is the unique predecessor of both bodySucc and exitSucc, it
// strictly dominates every block originally dominated by H, so updating valMap
// to H_inner's cloned Phis and values preserves exact SSA dominance everywhere.
func emitStripMinedCounterHeader(
	fb *goir.FuncBuilder,
	fn goir.Func,
	pl *stripMinePlan,
	hb ssa.BlockID,
	curMem ssa.ValueID,
	outerPhis []clonedDataPhi,
	valMap []ssa.ValueID,
	lookup func(ssa.ValueID) ssa.ValueID,
	pt *pollTypes,
	st *stripMineState,
	headBlk []ssa.BlockID,
	visited []bool,
	wiredOrigPreds [][]int,
	memPhiOf []ssa.ValueID,
	dataPhisOf [][]clonedDataPhi,
) {
	origBlk := fn.Block(pl.header)

	// 1. H_outer: relaxed atomic load of runtime.rtPreemptFlag + cold branch.
	pollB := fb.Block(hb)
	flagAddr := pollB.AddOp(goir.OpGlobalAddr, pt.u32PtrID, ssa.NoValue, 0, pt.flagSym, 0)
	loadRes, mAtomic := pollB.AddMemOp(goir.OpAtomic, curMem, atomicMonotonic, 0, 0, []goir.TypeID{pt.u32TID}, flagAddr.ID())
	zero32 := fb.AddConstInt(hb, pt.u32TID, 0)
	need := pollB.AddOp(goir.OpCmpNE, pt.boolTID, ssa.NoValue, 0, 0, 0, loadRes[0].ID(), zero32)
	need.AddFlags(goir.FlagUnlikely)
	fb.SetBlock(hb, goir.If(need.ID(), st.preemptBlk, st.stripInit))

	// 2. H_preempt (cold slow path): OpPreemptCheck.
	preemptB := fb.Block(st.preemptBlk)
	_, mPreempt := preemptB.AddMemOp(goir.OpPreemptCheck, mAtomic.ID(), 0, 0, 0, nil)
	if pl.noSuspend {
		mPreempt.AddFlags(goir.FlagNonBlock)
	}
	fb.SetBlock(st.preemptBlk, goir.Plain(st.stripInit))

	// 3. H_stripInit: merge poll memory and seed uint32 trip counter = pl.chunk.
	memStrip := fb.AddPhi(st.stripInit, pt.memTID, mAtomic.ID(), mPreempt.ID())
	cChunk := fb.AddConstInt(st.stripInit, pt.u32TID, pl.chunk)
	fb.SetBlock(st.stripInit, goir.Plain(st.innerHdr))

	// 4. H_inner: inner Phis mirroring H_outer's Phis + cntPhi, followed by
	//    the original pure header instructions and exit branch.
	if pl.bodyMemOp {
		st.innerMemPhi = fb.AddPhi(st.innerHdr, pt.memTID, memStrip)
		st.innerMemOut = st.innerMemPhi
	} else {
		st.innerMemPhi = ssa.NoValue
		st.innerMemOut = memStrip
	}
	st.cntPhi = fb.AddPhi(st.innerHdr, pt.u32TID, cChunk)
	st.innerData = make([]clonedDataPhi, 0, len(outerPhis))
	for _, dp := range outerPhis {
		inPhi := fb.AddPhi(st.innerHdr, fn.Value(dp.origID).TypeID(), dp.newID)
		copyValMeta(fb.Value(inPhi), fn.Value(dp.origID))
		st.innerData = append(st.innerData, clonedDataPhi{origID: dp.origID, newID: inPhi})
		st.outerToIn[dp.origID] = inPhi
		valMap[dp.origID] = inPhi
	}

	inDst := fb.Block(st.innerHdr)
	for vi := range origBlk.NumValues() {
		v := origBlk.Value(vi)
		if v.Op() == goir.OpPhi {
			continue
		}
		newID, _ := cloneInstruction(inDst, fb, v, st.innerMemOut, lookup)
		valMap[v.ID()] = newID
	}

	condID := lookup(origBlk.Control(0))
	spec := goir.If(condID, headBlk[origBlk.Succ(0)], headBlk[origBlk.Succ(1)])
	for ei := range origBlk.NumSuccs() {
		se := origBlk.SuccEdge(ei)
		succOrig := se.Block()
		origPredIdx := se.Index()
		if !visited[succOrig] {
			wiredOrigPreds[succOrig] = append(wiredOrigPreds[succOrig], origPredIdx)
			continue
		}
		var phis []goir.PhiIncoming
		if mp := memPhiOf[succOrig]; mp != ssa.NoValue {
			phis = append(phis, goir.PhiIncoming{Phi: mp, Value: st.innerMemOut})
		}
		for _, dp := range dataPhisOf[succOrig] {
			origPhi := fn.Value(dp.origID)
			phis = append(phis, goir.PhiIncoming{
				Phi:   dp.newID,
				Value: lookup(origPhi.ArgID(origPredIdx)),
			})
		}
		if len(phis) > 0 {
			spec = spec.WithEdgePhis(ei, phis...)
		}
	}
	fb.SetBlock(st.innerHdr, spec)
	fb.SetBlockLoc(st.innerHdr, origBlk.TermLoc(), origBlk.TermInlSite())
}
