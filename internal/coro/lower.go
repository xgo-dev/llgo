package coro

import (
	"fmt"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func lowerIntoImpl(work *goir.Package, facts *ipa.ProgramFacts, opts Options) error {
	if work == nil {
		return fmt.Errorf("coro: nil working package")
	}
	if work.IsFrozen() {
		return fmt.Errorf("coro: expected mutable working package")
	}
	switch opts.Mode {
	case ModeStackless:
		// Full converged 2-symbol lowering below.
	case ModeStackful, ModePthread, ModeNone:
		// Clean pass-through: zero splitting, zero cloning!
		return nil
	default:
		return fmt.Errorf("coro: unsupported mode %d", opts.Mode)
	}

	origCount := work.NumFuncs()
	liveSet := facts.LiveDefinedFuncsForPkg(work, nil)
	localMaySusp := computePostOptLocalMaySuspend(work, facts, liveSet)
	var helpers *coroHelpers
	var pendingUnwinds []string
	baseOccupied := buildBaseOccupiedSyms(work)

	for fi := range origCount {
		fn := work.FuncAt(fi)
		if !fn.Valid() || !fn.IsDefined() {
			continue
		}
		if liveSet != nil && !liveSet[fn.Sym()] {
			// Provably dead unreachable function: skip Stage 5 splitting completely.
			continue
		}
		if work.PkgPath() == "runtime" && fn.IsNoSplit() {
			// Low-level //go:nosplit runtime scheduler and leaf-suspend
			// primitives must never be coroutine-split themselves.
			continue
		}
		if !lookupLocalOrFactMaySuspend(work, facts, localMaySusp, fn.Sym()) {
			// Proven non-suspending (either by Stage 3 IPA or post-Stage-4 local fixed point):
			// skip with zero cloning!
			continue
		}

		// If fn contains defers AND either has a body suspend site or can run a
		// suspending defer followed by another defer on unwind, desugar
		// OpDeferPush/OpDeferRun into $deferState + LIFO drain before splitting.
		if fn.HasFeature(goir.FeatHasDefer) {
			if rpo := fn.DomTreeWithCache(opts.Cache).RPO(); len(rpo) > 0 {
				preScan := scanFuncSuspendInfoWithLocal(work, fn, rpo, facts, localMaySusp)
				if len(preScan.sites) == 0 && !needsUnwindSuspendDesugar(fn, preScan) {
					continue
				}
				if shouldDesugarCoroDefers(fn, preScan) {
					if helpers == nil {
						helpers = newCoroHelpers(work)
					}
					desugared, changed, unwindNeedsSplit, err := desugarCoroDefers(work, fn, helpers, facts, localMaySusp)
					if err != nil {
						return fmt.Errorf("coro: desugar defers %s: %w", fn.Sym(), err)
					}
					if changed {
						fn = desugared
						if unwindNeedsSplit {
							pendingUnwinds = append(pendingUnwinds, fn.Sym()+DeferUnwindSymSuffix)
						}
					}
				}
			}
		}

		// Pre-split frame compression (safe non-address-taken alloca promotion,
		// frame-safe dominator-scoped pure CSE, and pure DCE) before alloca
		// promotion and liveness analysis.
		if compressed, changed, err := compressFuncBeforeCoroSplit(work, fn, facts, localMaySusp); err != nil {
			return fmt.Errorf("coro: compress %s: %w", fn.Sym(), err)
		} else if changed {
			fn = compressed
		}

		if err := lowerPreparedFunc(work, fn, facts, localMaySusp, opts, &helpers, baseOccupied, true); err != nil {
			return err
		}
	}

	// Coroutine-split synthesized $deferUnwind helpers that can suspend before
	// draining subsequent defers (always dual-body, never re-desugared, and
	// skipping pre-split CSE so no interior FieldAddr of stParam crosses suspend).
	for _, unwSym := range pendingUnwinds {
		ufn := work.Func(unwSym)
		if !ufn.Valid() || !ufn.IsDefined() {
			continue
		}
		if err := lowerPreparedFunc(work, ufn, facts, localMaySusp, opts, &helpers, baseOccupied, false); err != nil {
			return err
		}
	}
	return nil
}

func lowerPreparedFunc(
	work *goir.Package,
	fn goir.Func,
	facts *ipa.ProgramFacts,
	localMaySusp map[string]bool,
	opts Options,
	helpers **coroHelpers,
	baseOccupied map[string]bool,
	allowSingleBody bool,
) error {
	// Lower eligible cross-suspend non-escaping allocations into a Per-G LIFO dstack frame.
	if canUseDStack(work, opts) {
		if *helpers == nil {
			*helpers = newCoroHelpers(work)
		}
		if dfn, dchanged, err := lowerDStackForFunc(work, fn, *helpers, facts, localMaySusp, opts); err != nil {
			return fmt.Errorf("coro: dstack %s: %w", fn.Sym(), err)
		} else if dchanged {
			fn = dfn
			if goir.VerifyEnabled() {
				if err := VerifyDStackFunc(work, fn, nil); err != nil {
					return err
				}
			}
		}
	}

	plan, err := analyzeFunc(work, fn, facts, opts, localMaySusp)
	if err != nil {
		return fmt.Errorf("coro: analyze %s: %w", fn.Sym(), err)
	}
	if plan == nil {
		return nil
	}
	if plan.tailPassthrough {
		// Whole-function pure tail-suspend passthrough: zero $resume and
		// zero wrapper frame, while still promoting unsafe stack locals
		// passed into the tail-suspending callee.
		if allowSingleBody && len(plan.promotedAllocs) > 0 {
			if err := promoteAllocsOnly(work, fn, plan.promotedAllocs); err != nil {
				return fmt.Errorf("coro: promote tail allocs %s: %w", fn.Sym(), err)
			}
		}
		return nil
	}
	if len(plan.sites) == 0 {
		return nil
	}

	if *helpers == nil {
		*helpers = newCoroHelpers(work)
	}
	useSingleBody := allowSingleBody && applySingleBodyLayout(work, baseOccupied, fn, plan, opts)
	_, framePtrTID, slotTIDs := (*helpers).buildFrameStructType(fn, plan)

	if useSingleBody {
		if err := lowerSingleBodyFunc(work, fn, plan, *helpers, framePtrTID, slotTIDs, baseOccupied); err != nil {
			return fmt.Errorf("coro: lower single-body %s: %w", fn.Sym(), err)
		}
		if err := verifyLoweredCoroFrameStores(work.Func(fn.Sym()), framePtrTID); err != nil {
			return err
		}
	} else {
		plan.layout.resumeSym = allocateResumeSym(baseOccupied, fn.Sym(), false)
		if err := lowerInitialFunc(work, fn, plan, *helpers, framePtrTID, slotTIDs); err != nil {
			return fmt.Errorf("coro: lower initial %s: %w", fn.Sym(), err)
		}
		if err := buildResumeFunc(work, fn, plan, *helpers, framePtrTID, slotTIDs, baseOccupied); err != nil {
			return fmt.Errorf("coro: build resume %s: %w", fn.Sym(), err)
		}
		if err := verifyLoweredCoroFrameStores(work.Func(fn.Sym()), framePtrTID); err != nil {
			return err
		}
		if err := verifyLoweredCoroFrameStores(work.Func(plan.layout.resumeSym), framePtrTID); err != nil {
			return err
		}
	}

	work.SetCoroFrameMeta(fn.Sym(), plan.layout.toGoIRMeta(fn.Sym()))
	if goir.VerifyEnabled() {
		if err := VerifyLoweredCoroRoots(work, fn.Sym(), plan.layout); err != nil {
			return err
		}
	}
	if opts.Layouts != nil {
		opts.Layouts[fn.Sym()] = plan.layout
	}
	if opts.RecordLayout != nil {
		opts.RecordLayout(fn.Sym(), plan.layout)
	}
	return nil
}

func lookupLocalOrFactMaySuspend(pkg *goir.Package, facts *ipa.ProgramFacts, localMaySusp map[string]bool, sym string) bool {
	// Strict monotone refinement: never override a proven false IPA fact to true.
	if !lookupFuncMaySuspend(pkg, facts, sym) {
		return false
	}
	if localMaySusp != nil {
		if ms, ok := localMaySusp[sym]; ok {
			return ms
		}
	}
	return true
}

// lowerInitialFunc rewrites public initial entry pkg.F(args...) -> R in place on
// a single-owner clone bound to work:
//   - Preserves exact original Go signature (zero hidden (tls, frame) params).
//   - Zero entry dispatch switch and zero entry TLS load unless a suspend site is reached.
//   - 100% reducible hot loops (cold suspend blocks only return, never re-enter CFG).
//   - Promotes unsafe cross-suspend OpAlloc -> OpHeapAlloc before address-taking.
//   - At each suspend site k: checks tls.suspFrame != nil; on the cold suspend edge
//     keeps tls.suspFrame (%child) rooted across OpCoroAllocFrame, stores header +
//     per-site direct live spills + DeadPtrSlot zeroes, publishes tls.suspFrame = frame
//     strictly AFTER frame.Child = %child, emits OpCoroSuspend, and returns undef R.
func lowerInitialFunc(
	work *goir.Package,
	fn goir.Func,
	plan *funcPlan,
	h *coroHelpers,
	framePtrTID goir.TypeID,
	slotTIDs []goir.TypeID,
) error {
	rpo := plan.dt.RPO()
	nOrigBlocks := fn.NumBlocks()
	rw := newCoroCFGRewriter(work, fn, rpo)
	fb := rw.fb()

	symResume := h.internSym(plan.layout.resumeSym)
	var sharedSusp *sharedSuspCollector
	if canUseSharedSuspendBlock(plan) {
		sharedSusp = newSharedSuspCollector(fb, fn, plan, true)
	} else if len(plan.sites) >= 3 {
		sharedSusp = newSharedSuspCollector(fb, fn, plan, false)
	}
	tlsAtExit := make([]ssa.ValueID, nOrigBlocks)
	suspSlotAtExit := make([]ssa.ValueID, nOrigBlocks)

	siteByEndPos := func(bid ssa.BlockID) map[int]int {
		idxs := plan.sitesByBlock[bid]
		if len(idxs) == 0 {
			return nil
		}
		m := make(map[int]int, len(idxs))
		for _, si := range idxs {
			m[plan.sites[si].splitEndPos] = si
		}
		return m
	}

	for _, origB := range rpo {
		ob := fn.Block(origB)
		curBlk, curMem, err := rw.beginBlock(origB, nil)
		if err != nil {
			return err
		}

		// Reuse dominating %tls / &tls.suspFrame in O(1): because blocks are
		// visited in RPO, idom(origB) already propagated its own or inherited
		// dominating %tls into tlsAtExit[idom(origB)].
		var curTLS, curSuspSlot ssa.ValueID
		if origB != 0 {
			if dom := plan.dt.IDom(origB); dom != ssa.NoBlock && dom != origB {
				curTLS = tlsAtExit[dom]
				curSuspSlot = suspSlotAtExit[dom]
			}
		}

		endMap := siteByEndPos(origB)

		for pos := range ob.NumValues() {
			vid := ob.ValueID(pos)
			v := fn.Value(vid)
			if v.Op() == goir.OpInitMem || v.Op() == goir.OpParam || v.Op() == goir.OpPhi {
				continue
			}

			if _, curMem, err = rw.clone(curBlk, v, curMem, plan.promotedAllocs[vid], nil); err != nil {
				return err
			}

			if endMap != nil {
				if si, ok := endMap[pos]; ok {
					// Emit lazy TLS base lookup at the first reached suspend site along
					// this dominating path (reused at subsequent dominated sites).
					if curTLS == ssa.NoValue {
						tlsRes, mTLS := fb.Block(curBlk).AddCall(curMem, h.symTLSPtr, []goir.TypeID{h.uptrTID})
						curMem = mTLS.ID()
						curTLS = fb.Block(curBlk).AddOp(goir.OpConvert, h.tlsPtrTID, ssa.NoValue, 0, 0, h.tlsPtrTID, tlsRes[0].ID()).ID()
						curSuspSlot = fb.Block(curBlk).AddOp(goir.OpFieldAddr, h.ptrTo(h.uptrTID), ssa.NoValue, 1, 0, 0, curTLS).ID()
					}

					// Check tls.suspFrame != nil on the cold branch.
					childRes, mLoad := fb.Block(curBlk).AddMemOp(goir.OpLoad, curMem, 0, 0, 0, []goir.TypeID{h.uptrTID}, curSuspSlot)
					curMem = mLoad.ID()
					childVal := childRes[0].ID()
					nilUptr := fb.AddConstNil(curBlk, h.uptrTID)
					isSuspVal := fb.Block(curBlk).AddOp(goir.OpCmpNE, h.boolTID, ssa.NoValue, 0, 0, 0, childVal, nilUptr)
					isSuspVal.AddFlags(goir.FlagUnlikely)
					isSusp := isSuspVal.ID()

					bSusp := fb.AddBlock()
					bCont := fb.AddBlock()
					fb.SetBlock(curBlk, goir.If(isSusp, bSusp, bCont))

					if sharedSusp != nil {
						if err := sharedSusp.addEdge(fb, bSusp, curMem, curSuspSlot, childVal, si, fn, plan, h, framePtrTID, slotTIDs, rw.lookup); err != nil {
							return err
						}
					} else if err := emitInitialColdSuspend(fb, bSusp, curMem, curSuspSlot, childVal, si, fn, plan, h, framePtrTID, slotTIDs, symResume, rw.lookup); err != nil {
						return err
					}

					curBlk = bCont
				}
			}
		}

		tlsAtExit[origB] = curTLS
		suspSlotAtExit[origB] = curSuspSlot

		if err := rw.finishBlock(origB, curBlk, curMem); err != nil {
			return err
		}
	}

	if sharedSusp != nil {
		if err := sharedSusp.finalize(fb, fn, plan, h, framePtrTID, slotTIDs, symResume); err != nil {
			return err
		}
	}

	rw.finish(nil)
	return nil
}

// emitInitialColdSuspend builds the cold suspend block in pkg.F for site si:
//  1. Keeps tls.suspFrame (%child) untouched & GC-rooted across OpCoroAllocFrame.
//  2. Stores frame.Child = %child, frame.Resume = @pkg.F$resume, frame.State = StateID, frame.Flags.
//  3. Directly spills ONLY values in site.LiveAcross.
//  4. Zeroes all site.DeadPtrSlot pointer slots.
//  5. Atomically publishes tls.suspFrame = frame (strictly AFTER frame.Child = %child!).
//  6. Emits OpCoroSuspend and returns OpUndef for each original Go return result.
func emitInitialColdSuspend(
	fb *goir.FuncBuilder,
	bSusp ssa.BlockID,
	curMem ssa.ValueID,
	suspSlot ssa.ValueID,
	childVal ssa.ValueID,
	si int,
	fn goir.Func,
	plan *funcPlan,
	h *coroHelpers,
	framePtrTID goir.TypeID,
	slotTIDs []goir.TypeID,
	symResume goir.SymID,
	lookupVal func(ssa.ValueID) (ssa.ValueID, error),
) error {
	fl := plan.layout
	site := &fl.Sites[si]
	b := fb.Block(bSusp)

	// 1. Lazy frame allocation with tls.suspFrame == %child still rooted!
	allocRes, mAlloc := b.AddMemOp(goir.OpCoroAllocFrame, curMem, fl.Size, 0, 0, []goir.TypeID{framePtrTID})
	m := mAlloc.ID()
	framePtr := allocRes[0].ID()

	// 2. Initialize CoroFrameHeader: Child @0, Resume @ws, State @2*ws, Flags @2*ws+4.
	childField := b.AddOp(goir.OpFieldAddr, h.ptrTo(h.uptrTID), ssa.NoValue, 0, 0, 0, framePtr)
	_, mChild := b.AddMemOp(goir.OpStore, m, 0, 0, 0, nil, childField.ID(), childVal)
	m = emitFrameHeaderResumeAndFlags(fb, bSusp, mChild.ID(), framePtr, ssa.NoValue, site.StateID, true, symResume, fn, plan, h)

	// 3 & 4. Per-site direct spills of live values + dead pointer slot zeroing.
	// If fn has a stack-allocated $deferState live across this suspend site,
	// copy it inline into the coroutine frame when eligible (zero heap alloc),
	// or lazily promote a heap copy for >64B defer state.
	var heapDeferState ssa.ValueID
	if plan.deferStateVal != ssa.NoValue {
		for _, origV := range site.LiveAcross {
			if origV != plan.deferStateVal {
				continue
			}
			if stTID, stPtrTID, ok := deferStatePromoteInfo(h.pkg, fn, plan); ok {
				dsVal, err := lookupVal(origV)
				if err != nil {
					return err
				}
				heapDeferState, m = emitDeferStatePromote(fb, bSusp, m, framePtr, dsVal, stTID, stPtrTID, plan.valToSlot[origV], slotTIDs, plan, h, false)
			}
			break
		}
	}
	// OpCoroAllocFrame returns zero-initialized frame memory, so dead pointer
	// slots are already nil on initial suspend.
	var skipSpill func(ssa.ValueID) bool
	if plan.deferStateInline {
		skipSpill = func(origV ssa.ValueID) bool { return origV == plan.deferStateVal }
	}
	var err error
	m, err = emitSpillAndZeroDead(h, fb, bSusp, m, framePtr, site, plan, slotTIDs, skipSpill, func(int32) bool { return true }, func(origV ssa.ValueID) (ssa.ValueID, error) {
		if origV == plan.deferStateVal && heapDeferState != ssa.NoValue {
			return heapDeferState, nil
		}
		return lookupVal(origV)
	})
	if err != nil {
		return err
	}

	// 5 & 6. Publish tls.suspFrame = frame, emit OpCoroSuspend, and return undef.
	emitPublishAndSuspend(fb, bSusp, m, framePtr, suspSlot, int64(site.StateID), fn.Sig(), h)
	return nil
}

// computeInitialFrameFlags packs static frame metadata into CoroFrameHeader.Flags
// (cframe pool eligibility, active defer presence, O(1) activeFrame cursor
// eligibility, and return payload byte size for completion/zero-recover handoff).
func computeInitialFrameFlags(fn goir.Func, plan *funcPlan, h *coroHelpers) uint32 {
	var flags uint32
	if plan.layout.UsesCFrame() {
		flags |= FrameHeaderFlagCFrame
	}
	if plan.deferUnwindSym != "" && plan.deferStateVal != ssa.NoValue {
		if _, ok := plan.valToSlot[plan.deferStateVal]; ok {
			flags |= FrameHeaderFlagHasDefer
		}
	}
	if isSelfUnwindFunc(fn) {
		flags |= FrameHeaderFlagDeferUnwind
	}
	if plan.layout.hasDStackAnchor {
		wordOff := plan.layout.dstackAnchorOffset / plan.layout.ABI.WordSize
		if wordOff > 0 && wordOff <= 127 {
			flags |= FrameHeaderFlagHasDStack | (uint32(wordOff) << FrameHeaderDStackOffShift)
		}
	}
	sig := fn.Sig()
	retSize, _ := goir.MultiResultLayout(sig)
	retAlign := int64(1)
	for i := range sig.NumResults() {
		if a := sig.Result(i).Align(); a > retAlign {
			retAlign = a
		}
	}
	if !plan.deferStateByParam && retSize >= 0 && retSize <= CoroCursorMaxRetBytes && retAlign <= h.pkg.WordSize() {
		flags |= FrameHeaderFlagCursorOK | (uint32(retSize) << FrameHeaderRetSizeShift)
	} else if retSize > 0 && retSize <= CoroMaxEncodedRetBytes {
		flags |= uint32(retSize) << FrameHeaderRetSizeShift
	}
	return flags
}
