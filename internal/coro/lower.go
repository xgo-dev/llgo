package coro

import (
	"fmt"
	"strings"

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
	case ModeStackful, ModePthread:
		// Clean pass-through: zero splitting, zero cloning!
		return nil
	default:
		return fmt.Errorf("coro: unsupported mode %d", opts.Mode)
	}

	origCount := work.NumFuncs()
	liveSet := computeCoroLiveFuncs(work, facts)
	deadSusp := computeDeadMethodMaySuspend(work, facts, liveSet)
	var helpers *coroHelpers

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
		if deadSusp != nil {
			if ms, isDead := deadSusp[fn.Sym()]; isDead {
				if !ms {
					continue
				}
			} else if !lookupFuncMaySuspend(work, facts, fn.Sym()) {
				continue
			}
		} else if !lookupFuncMaySuspend(work, facts, fn.Sym()) {
			// Proven non-suspending: skip with zero cloning!
			continue
		}

		// If fn contains defers AND has at least one suspend site, desugar
		// OpDeferPush/OpDeferRun into coroutine-frame-tracked SSA bitmask/args
		// + LIFO drain before splitting so pre-suspend, conditional, and
		// multi-suspending defers execute in strict LIFO order across resumes.
		if fn.HasFeature(goir.FeatHasDefer) && fn.HasFeature(goir.FeatHasSuspendOp) {
			if rpo := fn.DomTree().RPO(); len(rpo) > 0 {
				preScan := scanFuncSuspendInfo(work, fn, rpo, facts)
				if len(preScan.sites) == 0 {
					continue
				}
				if shouldDesugarCoroDefers(fn, preScan) {
					if helpers == nil {
						helpers = newCoroHelpers(work)
					}
					desugared, changed, err := desugarCoroDefers(work, fn, helpers)
					if err != nil {
						return fmt.Errorf("coro: desugar defers %s: %w", fn.Sym(), err)
					}
					if changed {
						fn = desugared
					}
				}
			}
		}

		plan, err := analyzeFunc(work, fn, facts, opts)
		if err != nil {
			return fmt.Errorf("coro: analyze %s: %w", fn.Sym(), err)
		}
		if plan == nil || len(plan.sites) == 0 {
			continue
		}

		if helpers == nil {
			helpers = newCoroHelpers(work)
		}
		_, framePtrTID, slotTIDs := helpers.buildFrameStructType(fn.Sym(), plan)

		if err := lowerInitialFunc(work, fn, plan, helpers, framePtrTID, slotTIDs); err != nil {
			return fmt.Errorf("coro: lower initial %s: %w", fn.Sym(), err)
		}
		if err := buildResumeFunc(work, fn, plan, helpers, framePtrTID, slotTIDs); err != nil {
			return fmt.Errorf("coro: build resume %s: %w", fn.Sym(), err)
		}

		work.SetCoroFrameMeta(fn.Sym(), plan.layout.toGoIRMeta(fn.Sym()))
		if opts.Layouts != nil {
			opts.Layouts[fn.Sym()] = plan.layout
		}
		if opts.RecordLayout != nil {
			opts.RecordLayout(fn.Sym(), plan.layout)
		}
	}
	return nil
}

func isCoroInitSym(pkgPath, sym string) bool {
	if sym == pkgPath+".init" {
		return true
	}
	if rest, ok := strings.CutPrefix(sym, pkgPath+".init"); ok && len(rest) > 0 {
		return rest[0] == '#' || rest[0] == '.'
	}
	return false
}

func isCoroExportedMethodSym(sym string) bool {
	if !strings.HasPrefix(sym, "(") {
		return false
	}
	idx := strings.LastIndex(sym, ").")
	if idx < 0 || idx+2 >= len(sym) {
		return false
	}
	mname := sym[idx+2:]
	if strings.ContainsAny(mname, "$./()") {
		return false
	}
	c := mname[0]
	return c >= 'A' && c <= 'Z'
}

// computeDeadMethodMaySuspend computes an intra-package MaySuspend fixed point
// for functions retained solely for reflection method tables (HasFunc && !Reachable).
// Because IPA stores conservative unknownFuncFacts (MaySuspend=true) for
// unreachable symbols to keep SliceHash independent of dead code, evaluating
// these reflect-retained functions locally avoids emitting bogus $resume state
// machines for pure arithmetic/getter methods (e.g. math/big.Float.Abs/Copy).
func computeDeadMethodMaySuspend(pkg *goir.Package, facts *ipa.ProgramFacts, liveSet map[string]bool) map[string]bool {
	if pkg == nil || facts == nil || facts.ProgramCaps().PluginHostOpenWorld {
		return nil
	}
	pkgPath := pkg.PkgPath()
	if pkgPath == "" || pkgPath == "runtime" || pkg.Policy().SeedAllFuncsInReach() || facts.IsSharedStdPkg(pkgPath) {
		return nil
	}
	deadFuncs := make(map[string]goir.Func)
	for fi := range pkg.NumFuncs() {
		fn := pkg.FuncAt(fi)
		if !fn.Valid() || !fn.IsDefined() {
			continue
		}
		sym := fn.Sym()
		if liveSet != nil && !liveSet[sym] {
			continue
		}
		if facts.HasFunc(sym) && !facts.Func(sym).Reachable() {
			deadFuncs[sym] = fn
		}
	}
	if len(deadFuncs) == 0 {
		return nil
	}
	maySusp := make(map[string]bool, len(deadFuncs))
	callersOf := make(map[string][]string, len(deadFuncs))
	var queue []string
	mark := func(sym string) {
		if !maySusp[sym] {
			maySusp[sym] = true
			queue = append(queue, sym)
		}
	}
	for sym, fn := range deadFuncs {
		maySusp[sym] = false
		for bi := range fn.NumBlocks() {
			b := fn.BlockAt(bi)
			for vi := range b.NumValues() {
				v := fn.Value(b.ValueID(vi))
				switch v.Op() {
				case goir.OpChanSend, goir.OpChanRecv, goir.OpChanSelect:
					if !v.HasFlag(goir.FlagNonBlock) {
						mark(sym)
					}
				case goir.OpCoroSuspend:
					mark(sym)
				case goir.OpPreemptCheck:
					if !fn.SuppressLoopPreempt() {
						mark(sym)
					}
				case goir.OpIfaceCall:
					if facts.IsSharedStdPkg(pkgPath) || facts.IfaceSlotForPkg(pkgPath, v.SymName()).MaySuspend() {
						mark(sym)
					}
				case goir.OpCallIndirect:
					if v.HasFlag(goir.FlagDirectCall) || v.NumArgs() == 0 ||
						facts.FuncSigMaySuspendForPkg(pkgPath, goir.CanonicalFuncSigKey(v.Arg(0).Type())) {
						mark(sym)
					}
				case goir.OpCall, goir.OpDeferPush:
					callee := v.SymName()
					if callee == "" {
						if v.Op() == goir.OpDeferPush && v.NumArgs() > 0 {
							if !facts.FuncSigMaySuspendForPkg(pkgPath, goir.CanonicalFuncSigKey(v.Arg(0).Type())) {
								continue
							}
						}
						mark(sym)
						continue
					}
					if callee == SymRuntimeTLSPtr || callee == SymRuntimeCoroFreeFrame {
						continue
					}
					if _, isDeadLocal := deadFuncs[callee]; isDeadLocal {
						callersOf[callee] = append(callersOf[callee], sym)
					} else if lookupFuncMaySuspend(pkg, facts, callee) {
						mark(sym)
					}
				}
			}
		}
	}
	for head := 0; head < len(queue); head++ {
		c := queue[head]
		for _, caller := range callersOf[c] {
			mark(caller)
		}
	}
	return maySusp
}

// computeCoroLiveFuncs returns the intra-package live defined-function set when
// closed-world IPA facts allow safely skipping provably dead functions. Returns
// nil when conservative full-package lowering is required.
func computeCoroLiveFuncs(pkg *goir.Package, facts *ipa.ProgramFacts) map[string]bool {
	if pkg == nil || facts == nil || facts.ProgramCaps().PluginHostOpenWorld {
		return nil
	}
	pkgPath := pkg.PkgPath()
	if pkgPath == "" || pkgPath == "runtime" || pkg.Policy().SeedAllFuncsInReach() || facts.IsSharedStdPkg(pkgPath) {
		return nil
	}
	pf, ok := facts.PkgFacts(pkgPath)
	if !ok || !pf.Reachable {
		return nil
	}
	needsAllMT := facts.NeedsAllMethodTablesForPkg(pkgPath)
	defined := make(map[string]goir.Func, pkg.NumFuncs())
	live := make(map[string]bool, pkg.NumFuncs())
	var queue []string
	enqueue := func(sym string) {
		if live[sym] {
			return
		}
		live[sym] = true
		queue = append(queue, sym)
	}
	for fi := range pkg.NumFuncs() {
		fn := pkg.FuncAt(fi)
		if !fn.Valid() || !fn.IsDefined() {
			continue
		}
		sym := fn.Sym()
		defined[sym] = fn
		if !facts.HasFunc(sym) || facts.Func(sym).Reachable() ||
			fn.IsExported() || fn.WasmExportName() != "" ||
			isCoroInitSym(pkgPath, sym) ||
			sym == "main.main" || sym == pkgPath+".main" ||
			(needsAllMT && isCoroExportedMethodSym(sym)) {
			enqueue(sym)
		}
	}
	if len(live) == len(defined) {
		return nil
	}
	for head := 0; head < len(queue); head++ {
		fn := defined[queue[head]]
		for bi := range fn.NumBlocks() {
			blk := fn.BlockAt(bi)
			for vi := range blk.NumValues() {
				v := fn.Value(blk.ValueID(vi))
				switch v.Op() {
				case goir.OpCall, goir.OpFuncAddr, goir.OpMakeClosure, goir.OpGoSpawn, goir.OpDeferPush:
					if sym := v.SymName(); sym != "" {
						if _, isDef := defined[sym]; isDef {
							enqueue(sym)
						}
					}
				}
			}
		}
	}
	return live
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

	// Allocate entry segment BlockID for each reachable original block (b0 -> 0).
	entrySeg := make([]ssa.BlockID, nOrigBlocks)
	for i := range entrySeg {
		entrySeg[i] = ssa.NoBlock
	}
	for _, bid := range rpo {
		entrySeg[bid] = fb.AddBlock()
	}

	symResume := h.internSym(plan.layout.resumeSym)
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
					isSusp := fb.Block(curBlk).AddOp(goir.OpCmpNE, h.boolTID, ssa.NoValue, 0, 0, 0, childVal, nilUptr).ID()

					bSusp := fb.AddBlock()
					bCont := fb.AddBlock()
					fb.SetBlock(curBlk, goir.If(isSusp, bSusp, bCont))

					if err := emitInitialColdSuspend(fb, bSusp, curMem, curSuspSlot, childVal, si, fn, plan, h, framePtrTID, slotTIDs, symResume, valMap); err != nil {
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
	}

	fn.RemapResultSlots(fb, func(id ssa.ValueID) ssa.ValueID {
		if int(id) < len(valMap) {
			return valMap[id]
		}
		return ssa.NoValue
	})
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

	var flagsVal int64
	if fl.UsesCFrame() {
		flagsVal = int64(FrameHeaderFlagCFrame)
	}
	flagsConst := fb.AddConstInt(bSusp, h.u32TID, flagsVal)
	flagsField := b.AddOp(goir.OpFieldAddr, h.ptrTo(h.u32TID), ssa.NoValue, 3, 0, 0, framePtr)
	_, mFlags := b.AddMemOp(goir.OpStore, m, 0, 0, 0, nil, flagsField.ID(), flagsConst)
	m = mFlags.ID()

	// 3 & 4. Per-site direct spills of live values + dead pointer slot zeroing.
	// If fn has a stack-allocated $deferState live across this suspend site,
	// lazily promote a heap copy on this cold suspend edge before spilling it.
	var heapDeferState ssa.ValueID
	if plan.deferStateVal != ssa.NoValue {
		for _, origV := range site.LiveAcross {
			if origV != plan.deferStateVal {
				continue
			}
			stOrig := fn.Value(origV)
			if stOrig.Op() == goir.OpSelectN && stOrig.NumArgs() > 0 && stOrig.Arg(0).Op() == goir.OpAlloc {
				stTID := stOrig.Arg(0).AuxType()
				stPtrTID := stOrig.TypeID()
				heapRes, mHeap := b.AddMemOp(goir.OpHeapAlloc, m, 0, 0, stTID, []goir.TypeID{stPtrTID})
				if stTID != 0 && !h.pkg.Type(stTID).HasPointers() {
					heapRes[0].Arg(0).AddFlags(goir.FlagNoScan)
				}
				heapDeferState = heapRes[0].ID()
				stSz := h.pkg.Type(stTID).Size()
				_, mCopy := b.AddMemOp(goir.OpMemCopy, mHeap.ID(), stSz, 0, 0, nil, heapDeferState, valMap[origV])
				m = mCopy.ID()
			}
			break
		}
	}
	var err error
	m, err = emitSpillAndZeroDead(h, fb, bSusp, m, framePtr, site, plan, slotTIDs, func(origV ssa.ValueID) (ssa.ValueID, error) {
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
