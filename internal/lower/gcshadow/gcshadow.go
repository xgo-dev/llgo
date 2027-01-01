// Package gcshadow implements precise-shadow GC stack lowering, dominating TLS
// hoisting, cold-branch shrink-wrapping, and runtime GC/TLS hook attachment.
package gcshadow

import (
	"fmt"
	"strings"

	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower/liveness"
	"github.com/xgo-dev/llgo/internal/rtcontract"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// StackRange describes one pointer-bearing entry-block OpStackAlloc range
// present in a region's ShadowFrame.Ranges ({Base, RTTI}). Per-safepoint
// liveness transitions each range between dead (Base = nil), strong (RTTI),
// and demand-tagged (RTTI | 1) for address-taken stack objects.
type StackRange struct {
	Slot     ssa.ValueID
	Offset   int64
	Size     int64
	RTTISym  string
	NoDemand bool // Never downgrade to demand-scanned (e.g. NotInHeap local whose &slot is not a GC root)
}

// Types supplies the pre-interned LIR physical types and target word/address
// sizes used when lowering shadow frames and hoisted TLS lookups.
type Types struct {
	VoidT    lir.TypeID
	I8T      lir.TypeID
	I32T     lir.TypeID
	WordT    lir.TypeID
	PtrT     lir.TypeID
	WordSize int64
	AddrSize int64
}

// Input carries per-function GC root, safepoint, TLS, and defer/EH metadata
// from Stage 6.2/6.3 into Stage 6.4 shadow-stack lowering.
type Input struct {
	RootInput                  liveness.RootInput
	SafepointHoldBlocks        map[ssa.ValueID][]ssa.BlockID
	NoEdgeSyncBlocks           map[ssa.BlockID]bool
	TLSCalls                   []ssa.ValueID
	StackRanges                []StackRange
	HasDefer, HasImplicitFault bool
	RestoreShadowTopOnLPad     bool
	DisableResumeTLSParam      bool
	EHSlot                     ssa.ValueID
	DeferDrainBlk              ssa.BlockID
	DeferDrainExPhi            ssa.ValueID
	ExtractPaths               func(val ssa.ValueID) [][]int
}

// IsNoHeapArgTrapCall reports whether v is a non-returning runtime trap call
// whose arguments carry zero live Go-heap pointers, allowing a !HasDefer
// function to pop its GC shadow frame immediately before calling the trap
// instead of emitting a BlockInvoke + cleanup landingpad + LSDA entry.
func IsNoHeapArgTrapCall(v *lir.Value) bool {
	return v != nil && v.Op == lir.OpCall && rtcontract.HasAttr(v.AuxSym, rtcontract.AttrNoHeapArgTrap)
}

// PushHelperName returns the runtime shadow-stack push helper symbol for
// physSlots root slots (specialized gcPush1..gcPush4, or gcPushN otherwise).
func PushHelperName(physSlots int32) string {
	switch physSlots {
	case 1:
		return "runtime.gcPush1"
	case 2:
		return "runtime.gcPush2"
	case 3:
		return "runtime.gcPush3"
	case 4:
		return "runtime.gcPush4"
	default:
		return "runtime.gcPushN"
	}
}

// Apply runs Stage 6.4 precise-shadow GC lowering and single-dominating TLS
// hoisting on cgu.Funcs[fnIdx]:
//  1. When caps.NeedsShadowRoots is true, runs liveness.Analyze on preFn.
//  2. Computes the minimal dominating cold-branch shrink-wrapped push region R
//     so safepoint-free hot fast paths perform ZERO TLS lookups and ZERO
//     gcPush/gcPop operations, and trims trailing safepoint-free exit blocks.
//  3. Hoists at most one dominating runtime.tlsPtr() call per function needing
//     TLS (reusing Param(0) directly for $resume functions).
//  4. Emits 2-operand runtime.gcPush*(tls, frame) and balanced LIFO
//     runtime.gcPop(tls, frame) on normal exit paths (BlockRet, OpResume,
//     pre-popped unreachable traps, and cold-region exit edges) while spilling
//     exact live base GC roots before every safepoint. Non-deferring functions
//     never synthesize cleanup BlockInvoke/OpLandingPad/OpResume wrappers:
//     DWARF stack walking never triggers GC, and every reachable OpLandingPad
//     immediately restores tls.gcFrame (to frameVal when active, or to the
//     entry-saved caller shadowTop otherwise), atomically dropping all unwound
//     non-deferring callee frames in a single store.
func Apply(
	cgu *lir.CGU,
	fnIdx int,
	types Types,
	in Input,
	caps gc.GCModeCaps,
	cache *ssa.Cache,
) error {
	preFn := cgu.Funcs[fnIdx]
	if preFn == nil || preFn.NumBlocks() == 0 {
		return nil
	}

	sfLayout := gc.ShadowFrameLayoutForTarget(types.WordSize)

	var plan *liveness.Plan
	if caps.NeedsShadowRoots && len(in.RootInput.Safepoints) > 0 && len(in.RootInput.GCRoots) > 0 {
		var err error
		plan, err = liveness.Analyze(preFn, in.RootInput, caps)
		if err != nil {
			return fmt.Errorf("gcshadow %s liveness: %w", preFn.Spec.Sym, err)
		}
	}

	needSlots := plan != nil && plan.ShadowSlots > 0
	maybeRanges := caps.NeedsShadowRoots && len(in.RootInput.Safepoints) > 0 && len(in.StackRanges) > 0
	restoreLPad := caps.NeedsShadowRoots || in.RestoreShadowTopOnLPad
	maybeLPad := restoreLPad && hasAnyLandingPad(preFn)

	// Stackless coroutine $resume functions receive tls directly as Param(0),
	// so reuse Param(0) (materializing it in postFn b0 if unused) instead of
	// calling runtime.tlsPtr().
	isResumeTLS := !in.DisableResumeTLSParam && strings.HasSuffix(preFn.Spec.Sym, "$resume") &&
		len(preFn.Spec.Sig.Params) > 0 &&
		cgu.Type(preFn.Spec.Sig.Params[0].TypeID).Kind() == lir.PhysPtr
	resumeTLSParam := ssa.NoValue
	if isResumeTLS {
		b0 := preFn.Block(0)
		for vi := range b0.NumValues() {
			vid := b0.ValueID(vi)
			if preFn.ValOp(vid) == lir.OpParam && preFn.ValAuxInt(vid) == 0 {
				resumeTLSParam = vid
				break
			}
		}
	}

	// Early fast exit before DomTree construction: no shadow roots/ranges, no
	// landingpad shadowTop restore, and no TLS hoisting or $resume Param(0)
	// replacement is required.
	if !needSlots && !maybeRanges && !maybeLPad && ((!isResumeTLS && len(in.TLSCalls) <= 1) ||
		(isResumeTLS && len(in.TLSCalls) == 0)) {
		return nil
	}

	// Build dominator tree (reusing per-worker scratch cache when provided).
	if cache != nil {
		cache.Reset()
	}
	dt := ssa.BuildDomTreeWithCache(preFn, cache)
	rpo := dt.RPO()
	reachable := make([]bool, preFn.NumBlocks())
	for _, b := range rpo {
		reachable[b] = true
	}

	var activeRanges []StackRange
	var zeroRangeSlots []ssa.ValueID
	if maybeRanges {
		activeRanges, zeroRangeSlots = filterActiveStackRanges(preFn, &in, rpo, reachable)
	}
	needShadow := needSlots || len(activeRanges) > 0

	var reachableLPads []ssa.BlockID
	if maybeLPad {
		reachableLPads = collectReachableLandingPads(preFn, rpo)
	}
	hasReachableLPad := len(reachableLPads) > 0

	// Collect reachable existing runtime.tlsPtr() calls.
	var existingTLSBlocks []ssa.BlockID
	var existingTLSSet map[ssa.ValueID]bool
	if len(in.TLSCalls) > 0 {
		existingTLSBlocks = make([]ssa.BlockID, 0, len(in.TLSCalls))
		existingTLSSet = make(map[ssa.ValueID]bool, len(in.TLSCalls))
		for _, vid := range in.TLSCalls {
			b := preFn.ValueBlock(vid)
			if reachable[b] {
				existingTLSSet[vid] = true
				existingTLSBlocks = append(existingTLSBlocks, b)
			}
		}
	}

	// Fast exit: no shadow roots/ranges, no reachable landingpad restore, AND no
	// reachable TLS hoisting/replacement.
	if !needShadow && !hasReachableLPad && ((!isResumeTLS && len(existingTLSBlocks) <= 1) ||
		(isResumeTLS && len(existingTLSBlocks) == 0)) {
		return nil
	}

	// Compute physical pointer slot layout for each logical liveness slot.
	// Single-pointer roots occupy 1 slot; multi-pointer small structs expand
	// cleanly so no pointer field is dropped.
	var physSlots int32
	var logicalBaseSlot []int32
	var physPaths map[lir.TypeID][][]int
	getExtractPaths := func(val ssa.ValueID) [][]int {
		if in.ExtractPaths != nil {
			if paths := in.ExtractPaths(val); len(paths) > 0 {
				return paths
			}
		}
		if int(val) < preFn.NumValues() {
			tid := preFn.ValTypeID(val)
			if paths, cached := physPaths[tid]; cached {
				return paths
			}
			paths := physPtrExtractPaths(cgu, tid)
			if physPaths == nil {
				physPaths = make(map[lir.TypeID][][]int, 8)
			}
			physPaths[tid] = paths
			return paths
		}
		return nil
	}
	if needSlots {
		logicalWidth := make([]int32, plan.ShadowSlots)
		for i := range logicalWidth {
			logicalWidth[i] = 1
		}
		for _, sm := range plan.Maps {
			for _, bd := range sm.Bindings {
				w := int32(1)
				if paths := getExtractPaths(bd.Value); len(paths) > 1 {
					w = int32(len(paths))
				}
				if w > logicalWidth[bd.Slot] {
					logicalWidth[bd.Slot] = w
				}
			}
		}
		logicalBaseSlot = make([]int32, plan.ShadowSlots)
		for i, w := range logicalWidth {
			logicalBaseSlot[i] = physSlots
			physSlots += w
		}
	}

	// Compute cold-branch shrink-wrapped push region(s) (disjoint cold subgraphs
	// whenever a !HasDefer function has a safepoint-free entry-to-return spine).
	var sp shadowPlan
	if needShadow {
		sp = computeShadowPlan(preFn, dt, rpo, reachable, &in, plan, activeRanges, zeroRangeSlots, hasReachableLPad)
		if len(sp.regions) == 0 {
			needShadow = false
			needSlots = false
			physSlots = 0
			activeRanges = nil
			zeroRangeSlots = nil
			if !hasReachableLPad && ((!isResumeTLS && len(existingTLSBlocks) <= 1) ||
				(isResumeTLS && len(existingTLSBlocks) == 0)) {
				return nil
			}
		}
	}

	// Any reachable OpLandingPad whose entry does not already have this
	// function's own shadow frame pushed must restore the entry-saved caller
	// tls.gcFrame top immediately upon landing.
	needSavedTop := false
	if hasReachableLPad {
		for _, lpadBID := range reachableLPads {
			if !lpadHasActiveShadowFrame(needShadow, &sp, lpadBID) {
				needSavedTop = true
				break
			}
		}
	}

	// Compute shared TLS block when needed (for entry savedTop, pre-existing
	// tlsPtr calls, or single-region functions); disjoint cold regions without
	// pre-existing TLS calls emit region-local runtime.tlsPtr() calls strictly
	// inside each cold region so the hot fast path executes zero TLS lookups.
	tlsBlock := selectSharedTLSBlock(dt, isResumeTLS, needSavedTop, needShadow, existingTLSBlocks, &sp)

	// Rebuild postFn cleanly in one pass with hoisted TLS, shadow frame, slot spills,
	// and balanced 2-operand gcPush*(tls, frame) / gcPop(tls, frame).
	// Use NewDetachedFunc so distinct fnIdx entries can run concurrently with zero
	// mutation to cgu.Funcs's slice header while preserving deterministic order.
	postFn := cgu.NewDetachedFunc(preFn.Spec)
	postFn.Reserve(preFn.NumBlocks()+4, preFn.NumValues()+16, preFn.NumValues()*2)
	cgu.Funcs[fnIdx] = postFn

	nBlocks := preFn.NumBlocks()
	newBlk := make([]ssa.BlockID, nBlocks)
	for bi := range nBlocks {
		newBlk[bi] = postFn.AddBlock()
	}

	valMap := make([]ssa.ValueID, preFn.NumValues())
	var frameVal ssa.ValueID
	var tlsVal ssa.ValueID
	var savedTopVal ssa.ValueID
	var pendingPhis []struct {
		prePhi  ssa.ValueID
		postPhi ssa.ValueID
		origBlk ssa.BlockID
	}

	type blockEdge struct {
		from, to ssa.BlockID
	}
	type phiPredSource struct {
		prePredIdx int         // >= 0: read valMap[prePhi.ArgID(prePredIdx)]; < 0: use directVal
		directVal  ssa.ValueID // Synthesized exception value routed to deferDrainBlk
	}
	postPredSources := make([][]phiPredSource, nBlocks)
	var usedEdgeCount map[blockEdge]int
	recordPred := func(fromOrig, toOrig ssa.BlockID) {
		tb := preFn.Block(toOrig)
		if tb.NumValues() == 0 || preFn.ValOp(tb.ValueID(0)) != lir.OpPhi {
			return
		}
		nPreds := tb.NumPreds()
		if nPreds <= 1 {
			postPredSources[toOrig] = append(postPredSources[toOrig], phiPredSource{prePredIdx: 0})
			return
		}
		firstIdx := -1
		dup := false
		for pi := range nPreds {
			if tb.Pred(pi) == fromOrig {
				if firstIdx < 0 {
					firstIdx = pi
				} else {
					dup = true
					break
				}
			}
		}
		if !dup {
			if firstIdx < 0 {
				firstIdx = 0
			}
			postPredSources[toOrig] = append(postPredSources[toOrig], phiPredSource{prePredIdx: firstIdx})
			return
		}
		if usedEdgeCount == nil {
			usedEdgeCount = make(map[blockEdge]int)
		}
		key := blockEdge{from: fromOrig, to: toOrig}
		occ := usedEdgeCount[key]
		usedEdgeCount[key] = occ + 1
		seen := 0
		for pi := range nPreds {
			if tb.Pred(pi) == fromOrig {
				if seen == occ {
					postPredSources[toOrig] = append(postPredSources[toOrig], phiPredSource{prePredIdx: pi})
					return
				}
				seen++
			}
		}
		postPredSources[toOrig] = append(postPredSources[toOrig], phiPredSource{prePredIdx: 0})
	}

	// Dynamic NSlots tracking: when no stack ranges follow the pointer slots and
	// physSlots >= 5 (gcPushN), keep live roots pinned at their colored slots
	// and track frame.nSlots = maxActiveSlot+1 via cross-block forward dataflow,
	// avoiding prologue zeroing, trailing dead-slot zeroing, and cross-block
	// redundant root/nSlots re-stores.
	dynamicNSlots := needSlots && sp.maxRangeCount == 0 && physSlots >= 5
	var slotInStates [][]shadowSlotState
	var dynNSlotsIn []int32
	var edgeSlotSyncs [][]slotSyncOp
	if needSlots {
		slotInStates, dynNSlotsIn, edgeSlotSyncs = computeShadowSlotsWithColdSyncs(
			cgu, preFn, dt, rpo, reachable, sp.regionOf, sp.regions, &in, plan, physSlots, logicalBaseSlot, getExtractPaths, dynamicNSlots,
		)
	}
	var rangePlan *rangeLivenessPlan
	var rangeInStates [][]rangeState
	var edgeRangeSyncs [][]rangeSyncOp
	if needShadow && sp.maxRangeCount > 0 {
		rangePlan = analyzeStackRangeLiveness(cgu, preFn, rpo, reachable, &in, activeRanges)
		rangePlan.pruneRedundantZeroSlots(&sp)
		rangeInStates, edgeRangeSyncs = initRegionRangePlans(preFn, rpo, reachable, &in, &sp, rangePlan)
	}
	shadowEmit := newShadowFrameEmitter(
		cgu, preFn, postFn, types, sfLayout, valMap, physSlots, activeRanges, logicalBaseSlot, getExtractPaths,
		dynamicNSlots, slotInStates, dynNSlotsIn, rangePlan, rangeInStates, sp.maxRangeCount, edgeSlotSyncs, edgeRangeSyncs,
	)

	var preheaderByEdge map[blockEdge]int
	for i := range sp.regions {
		r := &sp.regions[i]
		if r.preheaderSrc != ssa.NoBlock {
			r.preheaderBlk = postFn.AddBlock()
			if preheaderByEdge == nil {
				preheaderByEdge = make(map[blockEdge]int, len(sp.regions))
			}
			preheaderByEdge[blockEdge{from: r.preheaderSrc, to: r.pushBlock}] = i
		}
	}

	emitZeroSlots := func(blk ssa.BlockID, slots []ssa.ValueID) {
		if len(slots) == 0 {
			return
		}
		zeroB := postFn.AddValue(blk, lir.OpConstInt, types.I8T, 0, "")
		for _, preSlot := range slots {
			slotBytes := preFn.ValAuxInt(preSlot)
			if slotBytes <= 0 {
				continue
			}
			szVal := postFn.AddValue(blk, lir.OpConstInt, types.WordT, slotBytes, "")
			_ = postFn.AddValue(blk, lir.OpMemset, types.VoidT, 1, "", valMap[preSlot], zeroB, szVal)
		}
	}

	emitRegionPush := func(blk ssa.BlockID, r *shadowRegion) {
		if r.useSharedTLS {
			r.tlsVal = tlsVal
		} else {
			r.tlsVal = postFn.AddValue(blk, lir.OpCall, types.PtrT, 0, "runtime.tlsPtr")
			postFn.AddValueFlags(r.tlsVal, lir.FlagNoUnwind)
		}
		emitZeroSlots(blk, r.zeroSlots)
		shadowEmit.tlsVal = r.tlsVal
		shadowEmit.activeRanges = r.ranges
		shadowEmit.curReg = r
		shadowEmit.emitPush(blk)
	}

	blockOrder := rpo
	if len(rpo) < nBlocks {
		blockOrder = make([]ssa.BlockID, 0, nBlocks)
		blockOrder = append(blockOrder, rpo...)
		for bi := range nBlocks {
			if !reachable[bi] {
				blockOrder = append(blockOrder, ssa.BlockID(bi))
			}
		}
	}

	var deferLPadBlk ssa.BlockID
	getDeferLPadBlk := func(r *shadowRegion) ssa.BlockID {
		if deferLPadBlk != 0 {
			return deferLPadBlk
		}
		deferLPadBlk = postFn.AddBlock()
		ex := postFn.AddValue(deferLPadBlk, lir.OpLandingPad, types.PtrT, 0, "__llgo_eh_personality")
		if sp.regionOf[in.DeferDrainBlk] != r.id {
			shadowEmit.tlsVal = r.tlsVal
			shadowEmit.emitPop(deferLPadBlk)
		} else {
			_ = postFn.AddValue(deferLPadBlk, lir.OpStore, types.VoidT, types.AddrSize, "", r.tlsVal, frameVal)
		}
		ent := postFn.AddValue(deferLPadBlk, lir.OpCall, types.VoidT, 0, "__llgo_eh_enter_lpad", valMap[in.EHSlot], ex)
		postFn.AddValueFlags(ent, lir.FlagNoUnwind)
		postPredSources[in.DeferDrainBlk] = append(postPredSources[in.DeferDrainBlk], phiPredSource{
			prePredIdx: -1,
			directVal:  ex,
		})
		postFn.SetBlock(deferLPadBlk, lir.BlockPlain, nil, []ssa.BlockID{newBlk[in.DeferDrainBlk]})
		return deferLPadBlk
	}

	argBuf := make([]ssa.ValueID, 0, 8)
	ctrlBuf := make([]ssa.ValueID, 0, 4)
	caseBuf := make([]int64, 0, 4)
	succBuf := make([]ssa.BlockID, 0, 4)

	var pv lir.Value
	for _, origBID := range blockOrder {
		ob := preFn.Block(origBID)
		nb := newBlk[origBID]

		// Phase 1: Copy OpPhis first (must precede all non-Phi ops).
		vi := 0
		for vi < ob.NumValues() {
			preFn.FillValue(ob.ValueID(vi), &pv)
			if pv.Op != lir.OpPhi {
				break
			}
			nv := postFn.AddValue(nb, lir.OpPhi, pv.TypeID, pv.AuxInt, pv.AuxSym)
			postFn.SetValueFlags(nv, pv.Flags)
			copyValDebugID(postFn, nv, &pv)
			valMap[pv.ID] = nv
			pendingPhis = append(pendingPhis, struct {
				prePhi  ssa.ValueID
				postPhi ssa.ValueID
				origBlk ssa.BlockID
			}{prePhi: pv.ID, postPhi: nv, origBlk: origBID})
			vi++
		}

		// Phase 2: Copy OpParam + static OpStackAlloc (in b0) or OpLandingPad.
		if origBID == 0 {
			for vi < ob.NumValues() && preFn.ValOp(ob.ValueID(vi)) == lir.OpParam {
				preFn.FillValue(ob.ValueID(vi), &pv)
				nv := postFn.AddValue(nb, lir.OpParam, pv.TypeID, pv.AuxInt, pv.AuxSym)
				postFn.SetValueFlags(nv, pv.Flags)
				copyValDebugID(postFn, nv, &pv)
				valMap[pv.ID] = nv
				if pv.ID == resumeTLSParam {
					tlsVal = nv
					shadowEmit.tlsVal = nv
				}
				vi++
			}
			if isResumeTLS && tlsVal == ssa.NoValue {
				tlsVal = postFn.AddValue(nb, lir.OpParam, types.PtrT, 0, "p0")
				shadowEmit.tlsVal = tlsVal
			}
			for vi < ob.NumValues() && preFn.ValOp(ob.ValueID(vi)) == lir.OpStackAlloc {
				preFn.FillValue(ob.ValueID(vi), &pv)
				nv := postFn.AddValue(nb, lir.OpStackAlloc, pv.TypeID, pv.AuxInt, pv.AuxSym)
				postFn.SetValueFlags(nv, pv.Flags)
				copyValDebugID(postFn, nv, &pv)
				valMap[pv.ID] = nv
				vi++
			}
			if needShadow {
				frameBytes := sfLayout.HeaderSize + int64(physSlots)*types.WordSize + int64(sp.maxRangeCount)*2*types.WordSize
				frameVal = shadowEmit.allocFrame(nb, frameBytes)
			}
			emitZeroSlots(nb, sp.entryZero)
		} else if vi < ob.NumValues() && preFn.ValOp(ob.ValueID(vi)) == lir.OpLandingPad {
			preFn.FillValue(ob.ValueID(vi), &pv)
			nv := postFn.AddValue(nb, lir.OpLandingPad, pv.TypeID, pv.AuxInt, pv.AuxSym)
			postFn.SetValueFlags(nv, pv.Flags)
			copyValDebugID(postFn, nv, &pv)
			valMap[pv.ID] = nv
			vi++
			if restoreLPad && reachable[origBID] {
				if lpadHasActiveShadowFrame(needShadow, &sp, origBID) {
					reg := &sp.regions[sp.regionOf[origBID]-1]
					_ = postFn.AddValue(nb, lir.OpStore, types.VoidT, types.AddrSize, "", reg.tlsVal, frameVal)
				} else if needSavedTop {
					_ = postFn.AddValue(nb, lir.OpStore, types.VoidT, types.AddrSize, "", tlsVal, savedTopVal)
				}
			}
		}

		// Phase 3: Hoisted dominating runtime.tlsPtr() in shared tlsBlock (when present),
		// plus entry-block snapshot of caller tls.gcFrame when needed by landingpads.
		if tlsBlock != ssa.NoBlock && origBID == tlsBlock && !isResumeTLS {
			tlsVal = postFn.AddValue(nb, lir.OpCall, types.PtrT, 0, "runtime.tlsPtr")
			postFn.AddValueFlags(tlsVal, lir.FlagNoUnwind)
			shadowEmit.tlsVal = tlsVal
		}
		if origBID == 0 && needSavedTop {
			savedTopVal = postFn.AddValue(nb, lir.OpLoad, types.PtrT, types.AddrSize, "", tlsVal)
		}

		// Phase 4: Shrink-wrapped runtime.gcPush*(tls, frame) at pushBlock entry.
		var curReg *shadowRegion
		curRegID := 0
		if needShadow {
			curRegID = sp.regionOf[origBID]
			if curRegID > 0 {
				curReg = &sp.regions[curRegID-1]
				if origBID == curReg.pushBlock && curReg.preheaderSrc == ssa.NoBlock {
					emitRegionPush(nb, curReg)
				} else {
					shadowEmit.tlsVal = curReg.tlsVal
					shadowEmit.activeRanges = curReg.ranges
					shadowEmit.curReg = curReg
				}
			}
		}
		if curReg != nil {
			shadowEmit.enterBlock(origBID, origBID == curReg.pushBlock && curReg.preheaderSrc == ssa.NoBlock)
		}

		// Phase 5: Copy remaining instructions, inserting safepoint root spills,
		// gcPop before OpResume or non-defer unreachable traps, and cleanup
		// BlockInvoke wrappers around unwinding calls in the active shadow region.
		curBlk := nb
		invokeCtrlID := ssa.NoValue
		if ob.Kind() == lir.BlockInvoke && ob.NumControls() > 0 {
			invokeCtrlID = ob.Control(0)
		}
		for ; vi < ob.NumValues(); vi++ {
			preFn.FillValue(ob.ValueID(vi), &pv)
			if existingTLSSet[pv.ID] {
				valMap[pv.ID] = tlsVal
				continue
			}
			prePopTrap := curReg != nil && !in.HasDefer &&
				ob.Kind() == lir.BlockUnreachable && vi == ob.NumValues()-1 &&
				pv.ID != invokeCtrlID && isPrePopTrapCall(&pv)
			if prePopTrap {
				shadowEmit.tlsVal = curReg.tlsVal
				shadowEmit.emitPop(curBlk)
			} else if curReg != nil {
				if physSlots > 0 {
					if sm, isSP := plan.Maps[pv.ID]; isSP {
						shadowEmit.emitSafepointSpills(curBlk, sm)
					}
				}
				if len(curReg.ranges) > 0 && in.RootInput.Safepoints[pv.ID] {
					shadowEmit.emitSafepointRanges(curBlk, pv.ID)
				}
				if pv.Op == lir.OpResume {
					shadowEmit.tlsVal = curReg.tlsVal
					shadowEmit.emitPop(curBlk)
				}
			}

			argBuf = argBuf[:0]
			for ai := range preFn.NumValueArgs(pv.ID) {
				argBuf = append(argBuf, valMap[preFn.ValueArg(pv.ID, ai)])
			}
			nv := postFn.AddValue(curBlk, pv.Op, pv.TypeID, pv.AuxInt, pv.AuxSym, argBuf...)
			postFn.SetValueFlags(nv, pv.Flags)
			copyValDebugID(postFn, nv, &pv)
			if csig, hasSig := preFn.CallSig(pv.ID); hasSig {
				postFn.SetCallSig(nv, csig)
			}
			valMap[pv.ID] = nv

			if curReg != nil && in.HasDefer && in.DeferDrainBlk != 0 && reachable[in.DeferDrainBlk] &&
				pv.ID != invokeCtrlID &&
				(pv.Op == lir.OpCall || pv.Op == lir.OpCallIndirect) &&
				pv.Flags&lir.FlagNoUnwind == 0 {
				bCont := postFn.AddBlock()
				unwBlk := getDeferLPadBlk(curReg)
				postFn.SetBlock(curBlk, lir.BlockInvoke, []ssa.ValueID{nv}, []ssa.BlockID{bCont, unwBlk})
				curBlk = bCont
			}
		}

		// Phase 6: Emit terminator + balanced gcPop on BlockRet or cold-region exit edges.
		ctrlBuf = ctrlBuf[:0]
		for ci := range ob.NumControls() {
			ctrlBuf = append(ctrlBuf, valMap[ob.Control(ci)])
		}
		caseBuf = caseBuf[:0]
		for ci := range ob.NumSwitchCases() {
			caseBuf = append(caseBuf, ob.SwitchCase(ci))
		}

		if curReg != nil && ob.Kind() == lir.BlockRet {
			shadowEmit.tlsVal = curReg.tlsVal
			shadowEmit.emitPop(curBlk)
		}

		succBuf = succBuf[:0]
		allSuccsOutside := ob.NumSuccs() > 0
		anySuccOutside := false
		if curReg != nil {
			for si := range ob.NumSuccs() {
				if sp.regionOf[ob.Succ(si)] == curRegID {
					allSuccsOutside = false
				} else {
					anySuccOutside = true
				}
			}
		} else {
			allSuccsOutside = false
		}

		if allSuccsOutside && anySuccOutside {
			shadowEmit.tlsVal = curReg.tlsVal
			shadowEmit.emitPop(curBlk)
			for si := range ob.NumSuccs() {
				origSucc := ob.Succ(si)
				succBuf = append(succBuf, newBlk[origSucc])
				recordPred(origBID, origSucc)
			}
			postFn.SetBlock(curBlk, ob.Kind(), ctrlBuf, succBuf, caseBuf...)
		} else if anySuccOutside {
			var trampolines []struct {
				bPop     ssa.BlockID
				origSucc ssa.BlockID
			}
			for si := range ob.NumSuccs() {
				origSucc := ob.Succ(si)
				if sp.regionOf[origSucc] == curRegID {
					succBuf = append(succBuf, newBlk[origSucc])
					recordPred(origBID, origSucc)
				} else {
					bPop := postFn.AddBlock()
					shadowEmit.tlsVal = curReg.tlsVal
					shadowEmit.emitPop(bPop)
					succBuf = append(succBuf, bPop)
					trampolines = append(trampolines, struct {
						bPop     ssa.BlockID
						origSucc ssa.BlockID
					}{bPop: bPop, origSucc: origSucc})
				}
			}
			postFn.SetBlock(curBlk, ob.Kind(), ctrlBuf, succBuf, caseBuf...)
			for _, tr := range trampolines {
				recordPred(origBID, tr.origSucc)
				postFn.SetBlock(tr.bPop, lir.BlockPlain, nil, []ssa.BlockID{newBlk[tr.origSucc]})
			}
		} else {
			if curReg != nil && ob.Kind() == lir.BlockPlain {
				shadowEmit.emitEdgeSyncs(curBlk, origBID)
			}
			var preheaders []struct {
				regIdx   int
				origSucc ssa.BlockID
			}
			for si := range ob.NumSuccs() {
				origSucc := ob.Succ(si)
				if preheaderByEdge != nil {
					if rIdx, isPre := preheaderByEdge[blockEdge{from: origBID, to: origSucc}]; isPre {
						succBuf = append(succBuf, sp.regions[rIdx].preheaderBlk)
						preheaders = append(preheaders, struct {
							regIdx   int
							origSucc ssa.BlockID
						}{regIdx: rIdx, origSucc: origSucc})
						continue
					}
				}
				succBuf = append(succBuf, newBlk[origSucc])
				recordPred(origBID, origSucc)
			}
			postFn.SetBlock(curBlk, ob.Kind(), ctrlBuf, succBuf, caseBuf...)
			for _, ph := range preheaders {
				r := &sp.regions[ph.regIdx]
				emitRegionPush(r.preheaderBlk, r)
				recordPred(origBID, ph.origSucc)
				postFn.SetBlock(r.preheaderBlk, lir.BlockPlain, nil, []ssa.BlockID{newBlk[ph.origSucc]})
			}
		}
		copyBlockDebug(postFn.Block(curBlk), ob)
	}

	// Wire all OpPhi operands in exact postFn predecessor order.
	for _, pp := range pendingPhis {
		order := postPredSources[pp.origBlk]
		argBuf = argBuf[:0]
		for _, src := range order {
			if src.prePredIdx < 0 {
				argBuf = append(argBuf, src.directVal)
			} else {
				argBuf = append(argBuf, valMap[preFn.ValueArg(pp.prePhi, src.prePredIdx)])
			}
		}
		postFn.SetValueArgs(pp.postPhi, argBuf...)
	}

	postFn.DebugMeta = remapFuncDebugMeta(preFn.DebugMeta, valMap)
	return nil
}
