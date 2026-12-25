package lower

import (
	"fmt"
	"strings"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower/liveness"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func gcPushHelperName(physSlots int32) string {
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

// applyShadowAndTLS runs Stage 6.4 precise-shadow GC lowering and single-dominating
// TLS hoisting on cgu.Funcs[fnIdx]:
//  1. When caps.NeedsShadowRoots is true, runs real liveness.Analyze on preFn.
//  2. Computes the minimal dominating cold-branch shrink-wrapped push region R
//     so safepoint-free hot fast paths perform ZERO TLS lookups and ZERO
//     gcPush/gcPop operations.
//  3. Hoists at most one dominating runtime.tlsPtr() call per function needing TLS.
//  4. Emits 2-operand runtime.gcPush*(tls, frame) and balanced LIFO
//     runtime.gcPop(tls, frame) on EVERY exit path (BlockRet, OpResume, and
//     cold-region exit edges) while storing exact live base GC roots from
//     liveness.Plan.Bindings before every safepoint.
func applyShadowAndTLS(
	cgu *lir.CGU,
	fnIdx int,
	tl *typeLowerer,
	meta *funcLowerMeta,
	caps gc.GCModeCaps,
	cache *ssa.Cache,
) error {
	preFn := cgu.Funcs[fnIdx]
	if preFn == nil || preFn.NumBlocks() == 0 {
		return nil
	}

	var plan *liveness.Plan
	if caps.NeedsShadowRoots && len(meta.rootInput.Safepoints) > 0 && len(meta.rootInput.GCRoots) > 0 {
		var err error
		plan, err = liveness.Analyze(preFn, meta.rootInput, caps)
		if err != nil {
			return fmt.Errorf("lower %s liveness: %w", preFn.Spec.Sym, err)
		}
	}

	needSlots := plan != nil && plan.ShadowSlots > 0
	maybeRanges := caps.NeedsShadowRoots && len(meta.rootInput.Safepoints) > 0 && len(meta.stackRanges) > 0

	// Stackless coroutine $resume functions receive tls directly as Param(0),
	// so reuse Param(0) (materializing it in postFn b0 if unused in GoIR)
	// instead of calling runtime.tlsPtr().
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
	if !needSlots && !maybeRanges && ((!isResumeTLS && len(meta.tlsCalls) <= 1) ||
		(isResumeTLS && len(meta.tlsCalls) == 0)) {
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

	var activeRanges []stackRootRange
	var zeroRangeSlots []ssa.ValueID
	if maybeRanges {
		activeRanges, zeroRangeSlots = filterActiveStackRanges(preFn, meta, reachable)
	}
	needShadow := needSlots || len(activeRanges) > 0

	// Collect reachable existing runtime.tlsPtr() calls.
	var existingTLSBlocks []ssa.BlockID
	var existingTLSSet map[ssa.ValueID]bool
	if len(meta.tlsCalls) > 0 {
		existingTLSBlocks = make([]ssa.BlockID, 0, len(meta.tlsCalls))
		existingTLSSet = make(map[ssa.ValueID]bool, len(meta.tlsCalls))
		for _, vid := range meta.tlsCalls {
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
	// Single-pointer roots (PhysPtr, string, slice, interface) occupy 1 slot;
	// multi-pointer small structs expand cleanly so no pointer field is dropped.
	var physSlots int32
	var logicalBaseSlot []int32
	var typePaths map[goir.TypeID][][]int
	getExtractPaths := func(val ssa.ValueID) [][]int {
		goTID, ok := meta.rootType[val]
		if !ok {
			return nil
		}
		if paths, cached := typePaths[goTID]; cached {
			return paths
		}
		paths := tl.ptrExtractPaths(tl.pkg.Type(goTID))
		typePaths[goTID] = paths
		return paths
	}
	if needSlots {
		typePaths = make(map[goir.TypeID][][]int, len(meta.rootType))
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
			for sp, isSP := range meta.rootInput.Safepoints {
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
	postFn := cgu.AddFunc(preFn.Spec)
	// Swap postFn into fnIdx immediately and pop the trailing slot so cgu.Funcs
	// preserves exact deterministic function order.
	cgu.Funcs[fnIdx] = postFn
	cgu.Funcs = cgu.Funcs[:len(cgu.Funcs)-1]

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

	// Track predecessor correspondence only for blocks that actually start with
	// OpPhi, avoiding per-block map allocations across non-Phi CFG blocks.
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

	emitShadowPush := func(blk ssa.BlockID) {
		// Initialize shadow frame slots to null before linking into g.gcFrame.
		if physSlots > 0 {
			nullPtr := postFn.AddValue(blk, lir.OpConstNull, tl.ptrT, 0, "")
			for s := range physSlots {
				sp := postFn.AddValue(blk, lir.OpFieldPtr, tl.ptrT, tl.shadowSlotOffset(s), "", frameVal)
				_ = postFn.AddValue(blk, lir.OpStore, tl.voidT, tl.wordSize, "", sp, nullPtr)
			}
		}
		nRanges := int32(len(activeRanges))
		if physSlots >= 5 || nRanges > 0 {
			// Populate ShadowFrame.NSlots, NRanges, and inline [NRanges]RootRange
			// ({Base, RTTI}) for runtime.gcPushN(tls, frame).
			nSlotsVal := postFn.AddValue(blk, lir.OpConstInt, tl.i32T, int64(physSlots), "")
			nSlotsPtr := postFn.AddValue(blk, lir.OpFieldPtr, tl.ptrT, tl.wordSize, "shadow.nSlots", frameVal)
			_ = postFn.AddValue(blk, lir.OpStore, tl.voidT, 4, "", nSlotsPtr, nSlotsVal)
			nRangesVal := postFn.AddValue(blk, lir.OpConstInt, tl.i32T, int64(nRanges), "")
			nRangesPtr := postFn.AddValue(blk, lir.OpFieldPtr, tl.ptrT, tl.wordSize+4, "shadow.nRanges", frameVal)
			_ = postFn.AddValue(blk, lir.OpStore, tl.voidT, 4, "", nRangesPtr, nRangesVal)
			rangesOff := tl.shadowSlotOffset(physSlots)
			for ri, sr := range activeRanges {
				basePtr := valMap[sr.slot]
				if sr.offset > 0 {
					basePtr = postFn.AddValue(blk, lir.OpFieldPtr, tl.ptrT, sr.offset, "", basePtr)
				}
				rttiPtr := postFn.AddValue(blk, lir.OpSymAddr, tl.ptrT, 0, sr.rttiSym)
				rrOff := rangesOff + int64(ri)*2*tl.wordSize
				bDst := postFn.AddValue(blk, lir.OpFieldPtr, tl.ptrT, rrOff, "shadow.range.base", frameVal)
				_ = postFn.AddValue(blk, lir.OpStore, tl.voidT, tl.addrSize, "", bDst, basePtr)
				rDst := postFn.AddValue(blk, lir.OpFieldPtr, tl.ptrT, rrOff+tl.wordSize, "shadow.range.rtti", frameVal)
				_ = postFn.AddValue(blk, lir.OpStore, tl.voidT, tl.addrSize, "", rDst, rttiPtr)
			}
			push := postFn.AddValue(blk, lir.OpCall, tl.voidT, 0, "runtime.gcPushN", tlsVal, frameVal)
			postFn.Value(push).AddFlags(lir.FlagNoUnwind)
			return
		}
		push := postFn.AddValue(blk, lir.OpCall, tl.voidT, 0, gcPushHelperName(physSlots), tlsVal, frameVal)
		postFn.Value(push).AddFlags(lir.FlagNoUnwind)
	}

	emitShadowPop := func(blk ssa.BlockID) {
		pop := postFn.AddValue(blk, lir.OpCall, tl.voidT, 0, "runtime.gcPop", tlsVal, frameVal)
		postFn.Value(pop).AddFlags(lir.FlagNoUnwind)
	}

	extractPtr := func(blk ssa.BlockID, rootVal ssa.ValueID, path []int) ssa.ValueID {
		cur := rootVal
		for _, fieldIdx := range path {
			curType := cgu.Type(postFn.Value(cur).TypeID)
			var nextT lir.TypeID
			switch curType.Kind() {
			case lir.PhysStruct:
				nextT = curType.FieldID(fieldIdx)
			case lir.PhysArray:
				nextT = curType.Elem().ID()
			default:
				nextT = tl.ptrT
			}
			cur = postFn.AddValue(blk, lir.OpSelectN, nextT, int64(fieldIdx), "", cur)
		}
		return cur
	}

	var boundPhys []bool
	if physSlots > 0 {
		boundPhys = make([]bool, physSlots)
	}
	directPtrPath := [][]int{{}}
	emitSafepointSpills := func(blk ssa.BlockID, sm liveness.StackMap) {
		clear(boundPhys)
		for _, bd := range sm.Bindings {
			mappedVal := valMap[bd.Value]
			baseSlot := logicalBaseSlot[bd.Slot]
			paths := getExtractPaths(bd.Value)
			if len(paths) == 0 {
				// Direct PhysPtr root.
				paths = directPtrPath
			}
			for pi, path := range paths {
				pSlot := baseSlot + int32(pi)
				ptrVal := extractPtr(blk, mappedVal, path)
				sp := postFn.AddValue(blk, lir.OpFieldPtr, tl.ptrT, tl.shadowSlotOffset(pSlot), "", frameVal)
				_ = postFn.AddValue(blk, lir.OpStore, tl.voidT, tl.wordSize, "", sp, ptrVal)
				boundPhys[pSlot] = true
			}
		}
		// Null any unused slots so dead pointers are never retained across GC.
		var nullPtr ssa.ValueID
		for s := range physSlots {
			if boundPhys[s] {
				continue
			}
			if nullPtr == ssa.NoValue {
				nullPtr = postFn.AddValue(blk, lir.OpConstNull, tl.ptrT, 0, "")
			}
			sp := postFn.AddValue(blk, lir.OpFieldPtr, tl.ptrT, tl.shadowSlotOffset(s), "", frameVal)
			_ = postFn.AddValue(blk, lir.OpStore, tl.voidT, tl.wordSize, "", sp, nullPtr)
		}
	}

	// Emit blocks in exact RPO order first (guaranteeing dominating definitions,
	// including tlsVal and frameVal, are created before any uses), then any
	// unreachable blocks.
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

	// Lazily created unwind landingpad for non-invoke unwinding calls inside the
	// active shadow-frame region:
	//   - Without defers: cleanup landingpad unlinks the shadow frame via
	//     runtime.gcPop(tls, frame) before OpResume.
	//   - With defers: enters __llgo_eh_enter_lpad, pops the shadow frame if the
	//     defer-drain block lies outside the active shadow region, and branches
	//     into the defer-drain block so deferred calls still execute.
	var cleanupBlk ssa.BlockID
	getCleanupBlk := func() ssa.BlockID {
		if cleanupBlk != 0 {
			return cleanupBlk
		}
		cleanupBlk = postFn.AddBlock()
		lp := postFn.AddValue(cleanupBlk, lir.OpLandingPad, tl.ptrT, 0, "__llgo_eh_personality")
		postFn.Value(lp).AddFlags(lir.FlagCleanup)
		emitShadowPop(cleanupBlk)
		_ = postFn.AddValue(cleanupBlk, lir.OpResume, tl.voidT, 0, "", lp)
		postFn.SetBlock(cleanupBlk, lir.BlockUnreachable, nil, nil)
		return cleanupBlk
	}
	var deferLPadBlk ssa.BlockID
	getDeferLPadBlk := func() ssa.BlockID {
		if deferLPadBlk != 0 {
			return deferLPadBlk
		}
		deferLPadBlk = postFn.AddBlock()
		ex := postFn.AddValue(deferLPadBlk, lir.OpLandingPad, tl.ptrT, 0, "__llgo_eh_personality")
		ent := postFn.AddValue(deferLPadBlk, lir.OpCall, tl.voidT, 0, "__llgo_eh_enter_lpad", valMap[meta.ehSlot], ex)
		postFn.Value(ent).AddFlags(lir.FlagNoUnwind)
		if !inRegion[meta.deferDrainBlk] {
			emitShadowPop(deferLPadBlk)
		}
		postPredSources[meta.deferDrainBlk] = append(postPredSources[meta.deferDrainBlk], phiPredSource{
			prePredIdx: -1,
			directVal:  ex,
		})
		postFn.SetBlock(deferLPadBlk, lir.BlockPlain, nil, []ssa.BlockID{newBlk[meta.deferDrainBlk]})
		return deferLPadBlk
	}

	// Reusable scratch buffers for instruction/terminator rewriting (AddValue,
	// SetValueArgs, and SetBlock all copy their slice inputs immediately).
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
			postFn.Value(nv).SetPos(pv.Pos)
			valMap[pv.ID] = nv
			pendingPhis = append(pendingPhis, struct {
				prePhi  ssa.ValueID
				postPhi ssa.ValueID
				origBlk ssa.BlockID
			}{prePhi: pv.ID, postPhi: nv, origBlk: origBID})
			vi++
		}

		// Phase 2: Copy OpParam + static OpStackAlloc (in b0) or OpLandingPad (first non-Phi of unwind target).
		if origBID == 0 {
			for vi < ob.NumValues() && ob.Value(vi).Op == lir.OpParam {
				pv := ob.Value(vi)
				nv := postFn.AddValue(nb, lir.OpParam, pv.TypeID, pv.AuxInt, pv.AuxSym)
				postFn.Value(nv).SetFlags(pv.Flags)
				postFn.Value(nv).SetPos(pv.Pos)
				valMap[pv.ID] = nv
				if pv.ID == resumeTLSParam {
					tlsVal = nv
				}
				vi++
			}
			if isResumeTLS && tlsVal == ssa.NoValue {
				tlsVal = postFn.AddValue(nb, lir.OpParam, tl.ptrT, 0, "p0")
			}
			for vi < ob.NumValues() && ob.Value(vi).Op == lir.OpStackAlloc {
				pv := ob.Value(vi)
				nv := postFn.AddValue(nb, lir.OpStackAlloc, pv.TypeID, pv.AuxInt, pv.AuxSym)
				postFn.Value(nv).SetFlags(pv.Flags)
				postFn.Value(nv).SetPos(pv.Pos)
				valMap[pv.ID] = nv
				vi++
			}
			// Static entry-block alloca for the GC shadow frame.
			if needShadow {
				frameBytes := tl.shadowHeaderSize() + int64(physSlots)*tl.wordSize + int64(len(activeRanges))*2*tl.wordSize
				frameVal = postFn.AddValue(nb, lir.OpStackAlloc, tl.ptrT, frameBytes, "gc_shadow_frame")
			}
			// Zero-initialize every stack-range alloca at b0 entry so GC never
			// observes uninitialized stack bytes before the first store.
			if len(zeroRangeSlots) > 0 {
				zeroB := postFn.AddValue(nb, lir.OpConstInt, tl.i8T, 0, "")
				for _, preSlot := range zeroRangeSlots {
					slotBytes := preFn.Value(preSlot).AuxInt
					if slotBytes <= 0 {
						continue
					}
					szVal := postFn.AddValue(nb, lir.OpConstInt, tl.wordT, slotBytes, "")
					_ = postFn.AddValue(nb, lir.OpMemset, tl.voidT, 1, "", valMap[preSlot], zeroB, szVal)
				}
			}
		} else if vi < ob.NumValues() && ob.Value(vi).Op == lir.OpLandingPad {
			pv := ob.Value(vi)
			nv := postFn.AddValue(nb, lir.OpLandingPad, pv.TypeID, pv.AuxInt, pv.AuxSym)
			postFn.Value(nv).SetFlags(pv.Flags)
			postFn.Value(nv).SetPos(pv.Pos)
			valMap[pv.ID] = nv
			vi++
		}

		// Phase 3: Hoisted dominating runtime.tlsPtr() in tlsBlock (skipped when
		// $resume already provides tls via Param(0)).
		if origBID == tlsBlock && !isResumeTLS {
			tlsVal = postFn.AddValue(nb, lir.OpCall, tl.ptrT, 0, "runtime.tlsPtr")
			postFn.Value(tlsVal).AddFlags(lir.FlagNoUnwind)
		}

		// Phase 4: Shrink-wrapped runtime.gcPush*(tls, frame) at pushBlock entry.
		if needShadow && origBID == pushBlock {
			emitShadowPush(nb)
		}

		// Phase 5: Copy remaining instructions, inserting safepoint root spills
		// right before each active safepoint, gcPop right before OpResume, and
		// cleanup BlockInvoke wrappers around non-invoke unwinding calls inside
		// the active shadow-frame region.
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
			if needShadow && inRegion[origBID] {
				if physSlots > 0 {
					if sm, isSP := plan.Maps[pv.ID]; isSP {
						emitSafepointSpills(curBlk, sm)
					}
				}
				if pv.Op == lir.OpResume {
					emitShadowPop(curBlk)
				}
			}

			argBuf = argBuf[:0]
			for ai := range pv.NumArgs() {
				argBuf = append(argBuf, valMap[pv.ArgID(ai)])
			}
			nv := postFn.AddValue(curBlk, pv.Op, pv.TypeID, pv.AuxInt, pv.AuxSym, argBuf...)
			postFn.Value(nv).SetFlags(pv.Flags)
			postFn.Value(nv).SetPos(pv.Pos)
			if csig, hasSig := preFn.CallSig(pv.ID); hasSig {
				postFn.SetCallSig(nv, csig)
			}
			valMap[pv.ID] = nv

			if needShadow && inRegion[origBID] && pv.ID != invokeCtrlID &&
				(pv.Op == lir.OpCall || pv.Op == lir.OpCallIndirect) &&
				!pv.HasFlag(lir.FlagNoUnwind) {
				bCont := postFn.AddBlock()
				var unwBlk ssa.BlockID
				if meta.hasDefer && meta.deferDrainBlk != 0 && reachable[meta.deferDrainBlk] {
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
			emitShadowPop(curBlk)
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
			emitShadowPop(curBlk)
			for si := range ob.NumSuccs() {
				origSucc := ob.Succ(si)
				succBuf = append(succBuf, newBlk[origSucc])
				recordPred(origBID, origSucc)
			}
			postFn.SetBlock(curBlk, ob.Kind(), ctrlBuf, succBuf, caseBuf...)
		} else if anySuccOutside {
			// Mixed in-region / out-of-region successors: insert pop trampoline on each exiting edge.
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
					emitShadowPop(bPop)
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

	return nil
}
