// Package gcshadow implements Stage 6.4 precise-shadow GC stack lowering,
// single-dominating TLS hoisting, cold-branch entry/exit shrink-wrapping,
// dynamic NSlots packing, forward spill elision, pre-pop trap lowering, and
// Stage 6 alwaysinline runtime GC/TLS hook attachment over Layer-2 LIR.
package gcshadow

import (
	"fmt"
	"strings"

	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower/liveness"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// StackRange describes one pointer-bearing entry-block OpStackAlloc range
// registered in ShadowFrame.Ranges ({Base, RTTI}) whenever the slot may hold
// live Go pointers across a safepoint.
type StackRange struct {
	Slot    ssa.ValueID
	Offset  int64
	RTTISym string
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
	RootInput       liveness.RootInput
	TLSCalls        []ssa.ValueID
	StackRanges     []StackRange
	HasDefer        bool
	EHSlot          ssa.ValueID
	DeferDrainBlk   ssa.BlockID
	DeferDrainExPhi ssa.ValueID
	ExtractPaths    func(val ssa.ValueID) [][]int
}

// IsNoHeapArgTrapCall reports whether v is a non-returning runtime trap call
// whose arguments carry zero live Go-heap pointers, allowing a !HasDefer
// function to pop its GC shadow frame immediately before calling the trap
// instead of emitting a BlockInvoke + cleanup landingpad + LSDA entry.
func IsNoHeapArgTrapCall(v *lir.Value) bool {
	if v == nil || v.Op != lir.OpCall {
		return false
	}
	switch v.AuxSym {
	case "runtime.checkBounds",
		"runtime.checkSliceBounds",
		"runtime.checkNil",
		"runtime.panicdivide",
		"runtime.panicshift",
		"runtime.panicAssert":
		return true
	}
	return false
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

func domLCA(dt *ssa.DomTree, blocks []ssa.BlockID) ssa.BlockID {
	if len(blocks) == 0 {
		return 0
	}
	lca := blocks[0]
	for _, b := range blocks[1:] {
		for lca != b && !dt.Dominates(lca, b) {
			next := dt.IDom(lca)
			if next == ssa.NoBlock || next == lca {
				return 0
			}
			lca = next
		}
	}
	return lca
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
//     runtime.gcPop(tls, frame) on EVERY exit path (BlockRet, OpResume,
//     pre-popped unreachable traps, and cold-region exit edges) while spilling
//     exact live base GC roots before every safepoint.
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

	// Stackless coroutine $resume functions receive tls directly as Param(0),
	// so reuse Param(0) (materializing it in postFn b0 if unused) instead of
	// calling runtime.tlsPtr().
	isResumeTLS := strings.HasSuffix(preFn.Spec.Sym, "$resume") &&
		len(preFn.Spec.Sig.Params) > 0 &&
		cgu.Type(preFn.Spec.Sig.Params[0].TypeID).Kind() == lir.PhysPtr
	resumeTLSParam := ssa.NoValue
	if isResumeTLS {
		b0 := preFn.Block(0)
		for vi := range b0.NumValues() {
			pv := b0.Value(vi)
			if pv.Op == lir.OpParam && pv.AuxInt == 0 {
				resumeTLSParam = pv.ID
				break
			}
		}
	}

	// Early fast exit before DomTree construction: no shadow roots/ranges AND
	// no TLS hoisting or $resume Param(0) replacement is required.
	if !needSlots && !maybeRanges && ((!isResumeTLS && len(in.TLSCalls) <= 1) ||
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
		activeRanges, zeroRangeSlots = filterActiveStackRanges(preFn, &in, reachable)
	}
	needShadow := needSlots || len(activeRanges) > 0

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

	// Fast exit: no shadow roots/ranges needed AND no reachable TLS hoisting/replacement.
	if !needShadow && ((!isResumeTLS && len(existingTLSBlocks) <= 1) ||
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
			tid := preFn.Value(val).TypeID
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

	// Compute cold-branch shrink-wrapped push block & active region R.
	var pushBlock ssa.BlockID
	var inRegion []bool
	if needShadow {
		inRegion = make([]bool, preFn.NumBlocks())
		var spBlocks []ssa.BlockID
		seenSPBlk := make([]bool, preFn.NumBlocks())
		if len(activeRanges) > 0 {
			for sp, isSP := range in.RootInput.Safepoints {
				if !isSP {
					continue
				}
				sb := preFn.ValueBlock(sp)
				if reachable[sb] && !seenSPBlk[sb] {
					seenSPBlk[sb] = true
					spBlocks = append(spBlocks, sb)
				}
			}
		} else {
			for sp, sm := range plan.Maps {
				if len(sm.Bindings) == 0 {
					continue
				}
				sb := preFn.ValueBlock(sp)
				if reachable[sb] && !seenSPBlk[sb] {
					seenSPBlk[sb] = true
					spBlocks = append(spBlocks, sb)
				}
			}
		}
		pushBlock = domLCA(dt, spBlocks)

		for {
			if pushBlock == 0 {
				copy(inRegion, reachable)
				break
			}
			clear(inRegion)
			for _, b := range rpo {
				if dt.Dominates(pushBlock, b) {
					inRegion[b] = true
				}
			}
			valid := true
			// Condition 1: pushBlock must not have a back-edge from inside R.
			pb := preFn.Block(pushBlock)
			for pi := range pb.NumPreds() {
				if inRegion[pb.Pred(pi)] {
					valid = false
					break
				}
			}
			// Condition 2: every BlockInvoke in R must have its unwind target in R
			// (unwind edges cannot be split because OpLandingPad blocks accept only
			// direct BlockInvoke unwind predecessors).
			if valid {
				for _, b := range rpo {
					if !inRegion[b] {
						continue
					}
					blk := preFn.Block(b)
					if blk.Kind() == lir.BlockInvoke && !inRegion[blk.Succ(1)] {
						valid = false
						break
					}
				}
			}
			if valid {
				break
			}
			next := dt.IDom(pushBlock)
			if next == ssa.NoBlock || next == pushBlock {
				pushBlock = 0
			} else {
				pushBlock = next
			}
		}
		shrinkShadowRegionExit(preFn, &in, rpo, inRegion, pushBlock, spBlocks)
	}

	// Compute single dominating TLS block covering pushBlock and all existing TLS uses.
	tlsBlocks := make([]ssa.BlockID, 0, len(existingTLSBlocks)+1)
	if needShadow {
		tlsBlocks = append(tlsBlocks, pushBlock)
	}
	tlsBlocks = append(tlsBlocks, existingTLSBlocks...)
	tlsBlock := domLCA(dt, tlsBlocks)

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
		if tb.NumValues() == 0 || tb.Value(0).Op != lir.OpPhi {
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

	// Dynamic NSlots packing: when no stack ranges follow the pointer slots and
	// physSlots >= 5 (gcPushN), pack only the K live pointers into slots 0..K-1
	// and update frame.nSlots = K, eliminating all per-safepoint dead-slot zeroing.
	dynamicNSlots := needSlots && len(activeRanges) == 0 && physSlots >= 5
	var slotInStates [][]shadowSlotState
	if needSlots && !dynamicNSlots {
		slotInStates = computeShadowSlotInStates(
			preFn, rpo, inRegion, pushBlock, &in, plan, physSlots, logicalBaseSlot, getExtractPaths,
		)
	}
	shadowEmit := newShadowFrameEmitter(
		cgu, preFn, postFn, types, sfLayout, valMap,
		physSlots, activeRanges, logicalBaseSlot, getExtractPaths,
		dynamicNSlots, slotInStates,
	)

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

	var cleanupBlk ssa.BlockID
	getCleanupBlk := func() ssa.BlockID {
		if cleanupBlk != 0 {
			return cleanupBlk
		}
		cleanupBlk = postFn.AddBlock()
		lp := postFn.AddValue(cleanupBlk, lir.OpLandingPad, types.PtrT, 0, "__llgo_eh_personality")
		postFn.Value(lp).AddFlags(lir.FlagCleanup)
		shadowEmit.emitPop(cleanupBlk)
		_ = postFn.AddValue(cleanupBlk, lir.OpResume, types.VoidT, 0, "", lp)
		postFn.SetBlock(cleanupBlk, lir.BlockUnreachable, nil, nil)
		return cleanupBlk
	}
	var deferLPadBlk ssa.BlockID
	getDeferLPadBlk := func() ssa.BlockID {
		if deferLPadBlk != 0 {
			return deferLPadBlk
		}
		deferLPadBlk = postFn.AddBlock()
		ex := postFn.AddValue(deferLPadBlk, lir.OpLandingPad, types.PtrT, 0, "__llgo_eh_personality")
		ent := postFn.AddValue(deferLPadBlk, lir.OpCall, types.VoidT, 0, "__llgo_eh_enter_lpad", valMap[in.EHSlot], ex)
		postFn.Value(ent).AddFlags(lir.FlagNoUnwind)
		if !inRegion[in.DeferDrainBlk] {
			shadowEmit.emitPop(deferLPadBlk)
		}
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

	for _, origBID := range blockOrder {
		ob := preFn.Block(origBID)
		nb := newBlk[origBID]

		// Phase 1: Copy OpPhis first (must precede all non-Phi ops).
		vi := 0
		for vi < ob.NumValues() {
			pv := ob.Value(vi)
			if pv.Op != lir.OpPhi {
				break
			}
			nv := postFn.AddValue(nb, lir.OpPhi, pv.TypeID, pv.AuxInt, pv.AuxSym)
			postFn.Value(nv).SetFlags(pv.Flags)
			copyValDebug(postFn.Value(nv), pv)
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
			for vi < ob.NumValues() && ob.Value(vi).Op == lir.OpParam {
				pv := ob.Value(vi)
				nv := postFn.AddValue(nb, lir.OpParam, pv.TypeID, pv.AuxInt, pv.AuxSym)
				postFn.Value(nv).SetFlags(pv.Flags)
				copyValDebug(postFn.Value(nv), pv)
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
			for vi < ob.NumValues() && ob.Value(vi).Op == lir.OpStackAlloc {
				pv := ob.Value(vi)
				nv := postFn.AddValue(nb, lir.OpStackAlloc, pv.TypeID, pv.AuxInt, pv.AuxSym)
				postFn.Value(nv).SetFlags(pv.Flags)
				copyValDebug(postFn.Value(nv), pv)
				valMap[pv.ID] = nv
				vi++
			}
			if needShadow {
				frameBytes := sfLayout.HeaderSize + int64(physSlots)*types.WordSize + int64(len(activeRanges))*2*types.WordSize
				frameVal = postFn.AddValue(nb, lir.OpStackAlloc, types.PtrT, frameBytes, "gc_shadow_frame")
				shadowEmit.frameVal = frameVal
			}
			if len(zeroRangeSlots) > 0 {
				zeroB := postFn.AddValue(nb, lir.OpConstInt, types.I8T, 0, "")
				for _, preSlot := range zeroRangeSlots {
					slotBytes := preFn.Value(preSlot).AuxInt
					if slotBytes <= 0 {
						continue
					}
					szVal := postFn.AddValue(nb, lir.OpConstInt, types.WordT, slotBytes, "")
					_ = postFn.AddValue(nb, lir.OpMemset, types.VoidT, 1, "", valMap[preSlot], zeroB, szVal)
				}
			}
		} else if vi < ob.NumValues() && ob.Value(vi).Op == lir.OpLandingPad {
			pv := ob.Value(vi)
			nv := postFn.AddValue(nb, lir.OpLandingPad, pv.TypeID, pv.AuxInt, pv.AuxSym)
			postFn.Value(nv).SetFlags(pv.Flags)
			copyValDebug(postFn.Value(nv), pv)
			valMap[pv.ID] = nv
			vi++
		}

		// Phase 3: Hoisted dominating runtime.tlsPtr() in tlsBlock.
		if origBID == tlsBlock && !isResumeTLS {
			tlsVal = postFn.AddValue(nb, lir.OpCall, types.PtrT, 0, "runtime.tlsPtr")
			postFn.Value(tlsVal).AddFlags(lir.FlagNoUnwind)
			shadowEmit.tlsVal = tlsVal
		}

		// Phase 4: Shrink-wrapped runtime.gcPush*(tls, frame) at pushBlock entry.
		if needShadow && origBID == pushBlock {
			shadowEmit.emitPush(nb)
		}
		if needSlots && inRegion[origBID] {
			shadowEmit.enterBlock(origBID, pushBlock)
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
			pv := ob.Value(vi)
			if existingTLSSet[pv.ID] {
				valMap[pv.ID] = tlsVal
				continue
			}
			prePopTrap := needShadow && inRegion[origBID] && !in.HasDefer &&
				ob.Kind() == lir.BlockUnreachable && vi == ob.NumValues()-1 &&
				pv.ID != invokeCtrlID && IsNoHeapArgTrapCall(pv)
			if prePopTrap {
				shadowEmit.emitPop(curBlk)
			} else if needShadow && inRegion[origBID] {
				if physSlots > 0 {
					if sm, isSP := plan.Maps[pv.ID]; isSP {
						shadowEmit.emitSafepointSpills(curBlk, sm)
					}
				}
				if pv.Op == lir.OpResume {
					shadowEmit.emitPop(curBlk)
				}
			}

			argBuf = argBuf[:0]
			for ai := range pv.NumArgs() {
				argBuf = append(argBuf, valMap[pv.ArgID(ai)])
			}
			nv := postFn.AddValue(curBlk, pv.Op, pv.TypeID, pv.AuxInt, pv.AuxSym, argBuf...)
			postFn.Value(nv).SetFlags(pv.Flags)
			copyValDebug(postFn.Value(nv), pv)
			if csig, hasSig := preFn.CallSig(pv.ID); hasSig {
				postFn.SetCallSig(nv, csig)
			}
			valMap[pv.ID] = nv

			if needShadow && inRegion[origBID] && !prePopTrap && pv.ID != invokeCtrlID &&
				(pv.Op == lir.OpCall || pv.Op == lir.OpCallIndirect) &&
				!pv.HasFlag(lir.FlagNoUnwind) {
				bCont := postFn.AddBlock()
				var unwBlk ssa.BlockID
				if in.HasDefer && in.DeferDrainBlk != 0 && reachable[in.DeferDrainBlk] {
					unwBlk = getDeferLPadBlk()
				} else {
					unwBlk = getCleanupBlk()
				}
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

		if needShadow && inRegion[origBID] && ob.Kind() == lir.BlockRet {
			shadowEmit.emitPop(curBlk)
		}

		succBuf = succBuf[:0]
		allSuccsOutside := ob.NumSuccs() > 0
		anySuccOutside := false
		if needShadow && inRegion[origBID] {
			for si := range ob.NumSuccs() {
				if inRegion[ob.Succ(si)] {
					allSuccsOutside = false
				} else {
					anySuccOutside = true
				}
			}
		} else {
			allSuccsOutside = false
		}

		if allSuccsOutside && anySuccOutside {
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
				if inRegion[origSucc] {
					succBuf = append(succBuf, newBlk[origSucc])
					recordPred(origBID, origSucc)
				} else {
					bPop := postFn.AddBlock()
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
			for si := range ob.NumSuccs() {
				origSucc := ob.Succ(si)
				succBuf = append(succBuf, newBlk[origSucc])
				recordPred(origBID, origSucc)
			}
			postFn.SetBlock(curBlk, ob.Kind(), ctrlBuf, succBuf, caseBuf...)
		}
		copyBlockDebug(postFn.Block(curBlk), ob)
	}

	// Wire all OpPhi operands in exact postFn predecessor order.
	for _, pp := range pendingPhis {
		prePhi := preFn.Value(pp.prePhi)
		order := postPredSources[pp.origBlk]
		argBuf = argBuf[:0]
		for _, src := range order {
			if src.prePredIdx < 0 {
				argBuf = append(argBuf, src.directVal)
			} else {
				argBuf = append(argBuf, valMap[prePhi.ArgID(src.prePredIdx)])
			}
		}
		postFn.SetValueArgs(pp.postPhi, argBuf...)
	}

	postFn.DebugMeta = remapFuncDebugMeta(preFn.DebugMeta, valMap)
	return nil
}
