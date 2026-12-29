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
			if rpo := fn.DomTree().RPO(); len(rpo) > 0 {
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

		// Lower eligible cross-suspend non-escaping allocations into a Per-G
		// LIFO dstack frame (or emit an entry dstackTop anchor for defers).
		if canUseDStack(work, opts) {
			if helpers == nil {
				helpers = newCoroHelpers(work)
			}
			if dfn, dchanged, err := lowerDStackForFunc(work, fn, helpers, facts, localMaySusp, opts); err != nil {
				return fmt.Errorf("coro: dstack %s: %w", fn.Sym(), err)
			} else if dchanged {
				fn = dfn
			}
		}

		plan, err := analyzeFunc(work, fn, facts, opts, localMaySusp)
		if err != nil {
			return fmt.Errorf("coro: analyze %s: %w", fn.Sym(), err)
		}
		if plan == nil {
			continue
		}
		if plan.tailPassthrough {
			// Whole-function pure tail-suspend passthrough: zero $resume and
			// zero wrapper frame, while still promoting unsafe stack locals
			// passed into the tail-suspending callee.
			if len(plan.promotedAllocs) > 0 {
				if err := promoteAllocsOnly(work, fn, plan.promotedAllocs); err != nil {
					return fmt.Errorf("coro: promote tail allocs %s: %w", fn.Sym(), err)
				}
			}
			continue
		}
		if len(plan.sites) == 0 {
			continue
		}

		if helpers == nil {
			helpers = newCoroHelpers(work)
		}
		_, framePtrTID, slotTIDs := helpers.buildFrameStructType(fn, plan)

		if applySingleBodyLayout(work, baseOccupied, fn, plan, opts) {
			if err := lowerSingleBodyFunc(work, fn, plan, helpers, framePtrTID, slotTIDs, baseOccupied); err != nil {
				return fmt.Errorf("coro: lower single-body %s: %w", fn.Sym(), err)
			}
		} else {
			plan.layout.resumeSym = allocateResumeSym(baseOccupied, fn.Sym(), false)
			if err := lowerInitialFunc(work, fn, plan, helpers, framePtrTID, slotTIDs); err != nil {
				return fmt.Errorf("coro: lower initial %s: %w", fn.Sym(), err)
			}
			if err := buildResumeFunc(work, fn, plan, helpers, framePtrTID, slotTIDs, baseOccupied); err != nil {
				return fmt.Errorf("coro: build resume %s: %w", fn.Sym(), err)
			}
		}

		work.SetCoroFrameMeta(fn.Sym(), plan.layout.toGoIRMeta(fn.Sym()))
		if opts.Layouts != nil {
			opts.Layouts[fn.Sym()] = plan.layout
		}
		if opts.RecordLayout != nil {
			opts.RecordLayout(fn.Sym(), plan.layout)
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
		if canUseDStack(work, opts) {
			if helpers == nil {
				helpers = newCoroHelpers(work)
			}
			if dfn, dchanged, err := lowerDStackForFunc(work, ufn, helpers, facts, localMaySusp, opts); err != nil {
				return fmt.Errorf("coro: dstack %s: %w", ufn.Sym(), err)
			} else if dchanged {
				ufn = dfn
			}
		}
		plan, err := analyzeFunc(work, ufn, facts, opts, localMaySusp)
		if err != nil {
			return fmt.Errorf("coro: analyze %s: %w", ufn.Sym(), err)
		}
		if plan == nil || plan.tailPassthrough || len(plan.sites) == 0 {
			continue
		}
		if helpers == nil {
			helpers = newCoroHelpers(work)
		}
		_, framePtrTID, slotTIDs := helpers.buildFrameStructType(ufn, plan)
		plan.layout.resumeSym = allocateResumeSym(baseOccupied, ufn.Sym(), false)
		if err := lowerInitialFunc(work, ufn, plan, helpers, framePtrTID, slotTIDs); err != nil {
			return fmt.Errorf("coro: lower initial %s: %w", ufn.Sym(), err)
		}
		if err := buildResumeFunc(work, ufn, plan, helpers, framePtrTID, slotTIDs, baseOccupied); err != nil {
			return fmt.Errorf("coro: build resume %s: %w", ufn.Sym(), err)
		}
		work.SetCoroFrameMeta(ufn.Sym(), plan.layout.toGoIRMeta(ufn.Sym()))
		if opts.Layouts != nil {
			opts.Layouts[ufn.Sym()] = plan.layout
		}
		if opts.RecordLayout != nil {
			opts.RecordLayout(ufn.Sym(), plan.layout)
		}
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

type predEdgeRef struct {
	origPred    ssa.BlockID
	origPredIdx int
}

type dataPhiBinding struct {
	origPhi ssa.ValueID
	newPhi  ssa.ValueID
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

	// Precompute reachable incoming edges for every reachable original block.
	reachPreds := make([][]predEdgeRef, nOrigBlocks)
	for _, bid := range rpo {
		b := fn.Block(bid)
		for pi := range b.NumPreds() {
			pe := b.PredEdge(pi)
			if plan.reachable[pe.Block()] {
				reachPreds[bid] = append(reachPreds[bid], predEdgeRef{
					origPred:    pe.Block(),
					origPredIdx: pi,
				})
			}
		}
	}

	fb := fn.CloneInto(work)
	fb.ResetCFG()
	fn.CopyInlSites(fb)

	// Allocate entry segment BlockID for each reachable original block (b0 -> 0).
	entrySeg := make([]ssa.BlockID, nOrigBlocks)
	for i := range entrySeg {
		entrySeg[i] = ssa.NoBlock
	}
	for _, bid := range rpo {
		entrySeg[bid] = fb.AddBlock()
	}

	symResume := h.internSym(plan.layout.resumeSym)
	var sharedSusp *sharedSuspCollector
	if canUseSharedSuspendBlock(plan) {
		sharedSusp = newSharedSuspCollector(fb, fn, plan, true)
	} else if len(plan.sites) >= 3 {
		sharedSusp = newSharedSuspCollector(fb, fn, plan, false)
	}
	valMap := make([]ssa.ValueID, fn.NumValues())
	visited := make([]bool, nOrigBlocks)
	exitMem := make([]ssa.ValueID, nOrigBlocks)
	tlsAtExit := make([]ssa.ValueID, nOrigBlocks)
	suspSlotAtExit := make([]ssa.ValueID, nOrigBlocks)

	memPhiOf := make([]ssa.ValueID, nOrigBlocks)
	dataPhisOf := make([][]dataPhiBinding, nOrigBlocks)
	wiredPreds := make([][]predEdgeRef, nOrigBlocks)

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
		curBlk := entrySeg[origB]
		var curMem ssa.ValueID

		if origB == 0 {
			curMem = fb.InitMem()
			for pos := range ob.NumValues() {
				vid := ob.ValueID(pos)
				v := fn.Value(vid)
				switch v.Op() {
				case goir.OpInitMem:
					valMap[vid] = curMem
				case goir.OpParam:
					valMap[vid] = fb.Param(int(v.AuxInt()))
				}
			}
		} else if len(reachPreds[origB]) == 1 {
			p := reachPreds[origB][0]
			curMem = exitMem[p.origPred]
			for pos := range ob.NumValues() {
				vid := ob.ValueID(pos)
				v := fn.Value(vid)
				if v.Op() != goir.OpPhi {
					break
				}
				if v.IsMemory() {
					valMap[vid] = curMem
				} else {
					valMap[vid] = valMap[v.ArgID(p.origPredIdx)]
				}
			}
		} else {
			// Multi-pred block: create memory Phi and all original data Phis using
			// already-wired forward predecessors (back-edges fill via WithEdgePhis).
			wp := wiredPreds[origB]
			memArgs := make([]ssa.ValueID, len(wp))
			for i, ref := range wp {
				memArgs[i] = exitMem[ref.origPred]
			}
			mPhi := fb.AddPhi(curBlk, h.memTID, memArgs...)
			memPhiOf[origB] = mPhi
			curMem = mPhi

			for pos := range ob.NumValues() {
				vid := ob.ValueID(pos)
				v := fn.Value(vid)
				if v.Op() != goir.OpPhi {
					break
				}
				if v.IsMemory() {
					valMap[vid] = mPhi
					continue
				}
				args := make([]ssa.ValueID, len(wp))
				for i, ref := range wp {
					args[i] = valMap[v.ArgID(ref.origPredIdx)]
				}
				newPhi := fb.AddPhi(curBlk, v.TypeID(), args...)
				valMap[vid] = newPhi
				dataPhisOf[origB] = append(dataPhisOf[origB], dataPhiBinding{
					origPhi: vid,
					newPhi:  newPhi,
				})
			}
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

			newID, nextMem, err := cloneInstruction(work, fb, curBlk, v, curMem, plan.promotedAllocs[vid], func(old ssa.ValueID) (ssa.ValueID, error) {
				if int(old) >= len(valMap) || valMap[old] == ssa.NoValue {
					return ssa.NoValue, fmt.Errorf("coro: %s missing SSA binding for %s", fn.Sym(), old)
				}
				return valMap[old], nil
			})
			if err != nil {
				return err
			}
			valMap[vid] = newID
			curMem = nextMem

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
						if err := sharedSusp.addEdge(fb, bSusp, curMem, curSuspSlot, childVal, si, fn, plan, h, framePtrTID, slotTIDs, valMap); err != nil {
							return err
						}
					} else if err := emitInitialColdSuspend(fb, bSusp, curMem, curSuspSlot, childVal, si, fn, plan, h, framePtrTID, slotTIDs, symResume, valMap); err != nil {
						return err
					}

					curBlk = bCont
				}
			}
		}

		visited[origB] = true
		exitMem[origB] = curMem
		tlsAtExit[origB] = curTLS
		suspSlotAtExit[origB] = curSuspSlot

		// Translate original terminator onto curBlk, attaching WithEdgePhis for any
		// already-visited successor blocks (loop back-edges / irreducible cross-edges).
		spec, err := translateTerminator(ob, entrySeg, func(old ssa.ValueID) (ssa.ValueID, error) {
			if int(old) >= len(valMap) || valMap[old] == ssa.NoValue {
				return ssa.NoValue, fmt.Errorf("coro: %s missing SSA binding for terminator control %s", fn.Sym(), old)
			}
			return valMap[old], nil
		})
		if err != nil {
			return err
		}
		for edgeIdx := range ob.NumSuccs() {
			se := ob.SuccEdge(edgeIdx)
			tgt := se.Block()
			origPredIdx := se.Index()
			if visited[tgt] {
				var incomings []goir.PhiIncoming
				if memPhiOf[tgt] != ssa.NoValue {
					incomings = append(incomings, goir.PhiIncoming{
						Phi:   memPhiOf[tgt],
						Value: curMem,
					})
				}
				for _, bp := range dataPhisOf[tgt] {
					origPhiVal := fn.Value(bp.origPhi)
					incomings = append(incomings, goir.PhiIncoming{
						Phi:   bp.newPhi,
						Value: valMap[origPhiVal.ArgID(origPredIdx)],
					})
				}
				if len(incomings) > 0 {
					spec = spec.WithEdgePhis(edgeIdx, incomings...)
				}
			} else {
				wiredPreds[tgt] = append(wiredPreds[tgt], predEdgeRef{
					origPred:    origB,
					origPredIdx: origPredIdx,
				})
			}
		}
		fb.SetBlock(curBlk, spec)
		fb.SetBlockLoc(curBlk, ob.TermLoc(), ob.TermInlSite())
	}

	if sharedSusp != nil {
		if err := sharedSusp.finalize(fb, fn, plan, h, framePtrTID, slotTIDs, symResume); err != nil {
			return err
		}
	}

	remap := func(id ssa.ValueID) ssa.ValueID {
		if int(id) < len(valMap) {
			return valMap[id]
		}
		return ssa.NoValue
	}
	fn.RemapResultSlots(fb, remap)
	fn.RemapVars(fb, remap)
	work.ReplaceFunc(fb)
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
	valMap []ssa.ValueID,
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
	m = mChild.ID()

	resumeFnAddr := b.AddOp(goir.OpFuncAddr, h.resumeSigTID, ssa.NoValue, 0, symResume, 0)
	resumePC := b.AddOp(goir.OpConvert, h.uintptrTID, ssa.NoValue, 0, 0, h.uintptrTID, resumeFnAddr.ID())
	resumeField := b.AddOp(goir.OpFieldAddr, h.ptrTo(h.uintptrTID), ssa.NoValue, 1, 0, 0, framePtr)
	_, mResume := b.AddMemOp(goir.OpStore, m, 0, 0, 0, nil, resumeField.ID(), resumePC.ID())
	m = mResume.ID()

	stateConst := fb.AddConstInt(bSusp, h.i32TID, int64(site.StateID))
	stateField := b.AddOp(goir.OpFieldAddr, h.ptrTo(h.i32TID), ssa.NoValue, 2, 0, 0, framePtr)
	_, mState := b.AddMemOp(goir.OpStore, m, 0, 0, 0, nil, stateField.ID(), stateConst)
	m = mState.ID()

	frameFlags := computeInitialFrameFlags(fn, plan, h)
	if frameFlags != 0 {
		flagsConst := fb.AddConstInt(bSusp, h.u32TID, int64(frameFlags))
		flagsField := b.AddOp(goir.OpFieldAddr, h.ptrTo(h.u32TID), ssa.NoValue, 3, 0, 0, framePtr)
		_, mFlags := b.AddMemOp(goir.OpStore, m, 0, 0, 0, nil, flagsField.ID(), flagsConst)
		m = mFlags.ID()
	}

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
				stSz := h.pkg.Type(stTID).Size()
				if plan.deferStateInline {
					dsSlot := plan.valToSlot[origV]
					dstPtr := b.AddOp(goir.OpFieldAddr, stPtrTID, ssa.NoValue, int64(4+dsSlot), 0, 0, framePtr).ID()
					_, mCopy := b.AddMemOp(goir.OpMemCopy, m, stSz, 0, 0, nil, dstPtr, valMap[origV])
					m = mCopy.ID()
				} else {
					heapRes, mHeap := b.AddMemOp(goir.OpHeapAlloc, m, 0, 0, stTID, []goir.TypeID{stPtrTID})
					if stTID != 0 && !h.pkg.Type(stTID).HasPointers() {
						heapRes[0].Arg(0).AddFlags(goir.FlagNoScan)
					}
					heapDeferState = heapRes[0].ID()
					_, mCopy := b.AddMemOp(goir.OpMemCopy, mHeap.ID(), stSz, 0, 0, nil, heapDeferState, valMap[origV])
					m = mCopy.ID()
				}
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
		if int(origV) >= len(valMap) || valMap[origV] == ssa.NoValue {
			return ssa.NoValue, fmt.Errorf("coro: %s missing SSA binding for live spill %s", fn.Sym(), origV)
		}
		return valMap[origV], nil
	})
	if err != nil {
		return err
	}

	// 5. Atomically publish tls.suspFrame = frame (zero unrooted GC window!).
	frameRaw := b.AddOp(goir.OpConvert, h.uptrTID, ssa.NoValue, 0, 0, h.uptrTID, framePtr).ID()
	_, mPub := b.AddMemOp(goir.OpStore, m, 0, 0, 0, nil, suspSlot, frameRaw)
	m = mPub.ID()

	// 6. Stage 5 suspend handoff marker + immediate undef return.
	_, _ = b.AddMemOp(goir.OpCoroSuspend, m, int64(site.StateID), 0, 0, nil, frameRaw)

	sig := fn.Sig()
	nRes := sig.NumResults()
	var rets []ssa.ValueID
	if nRes > 0 {
		rets = make([]ssa.ValueID, nRes)
		for ri := range nRes {
			rets[ri] = fb.AddUndef(bSusp, sig.ResultID(ri))
		}
	}
	fb.SetBlock(bSusp, goir.Ret(rets...))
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
	if plan.layout.hasDStackAnchor && plan.layout.dstackOwnsFrame {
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
