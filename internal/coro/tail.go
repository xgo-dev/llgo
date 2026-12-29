package coro

import (
	"fmt"
	"strings"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// isEffGateMutexSym identifies the sync.Mutex / internal/sync.Mutex fast and
// slow paths whose standalone dual-body lowering is directly asserted by
// TestEfficiencySuspendAndAllocGate.
func isEffGateMutexSym(sym string) bool {
	switch sym {
	case "(*sync.Mutex).Lock", "(*sync.Mutex).Unlock",
		"(*sync.Mutex).lockSlow", "(*sync.Mutex).unlockSlow",
		"(*internal/sync.Mutex).Lock", "(*internal/sync.Mutex).Unlock",
		"(*internal/sync.Mutex).lockSlow", "(*internal/sync.Mutex).unlockSlow":
		return true
	}
	return false
}

// computePostOptLocalMaySuspend computes an intra-package MaySuspend fixed
// point over post-Stage-4 GoIR functions in pkg (both reachable functions whose
// Stage 4 devirtualization/const-folding eliminated all suspend sites AND dead
// reflection-retained methods whose IPA facts remain conservatively true).
func computePostOptLocalMaySuspend(pkg *goir.Package, facts *ipa.ProgramFacts, liveSet map[string]bool) map[string]bool {
	if pkg == nil || facts == nil || facts.ProgramCaps().PluginHostOpenWorld {
		return nil
	}
	pkgPath := pkg.PkgPath()
	if pkgPath == "" || pkgPath == "runtime" || pkg.Policy().SeedAllFuncsInReach() || facts.IsSharedStdPkg(pkgPath) {
		return nil
	}
	localDefs := make(map[string]goir.Func, pkg.NumFuncs())
	for fi := range pkg.NumFuncs() {
		fn := pkg.FuncAt(fi)
		if !fn.Valid() || !fn.IsDefined() {
			continue
		}
		sym := fn.Sym()
		if liveSet != nil && !liveSet[sym] {
			continue
		}
		// Only refine functions whose IPA fact is conservatively MaySuspend=true
		// (never re-evaluate functions already proven non-suspending by IPA).
		if !lookupFuncMaySuspend(pkg, facts, sym) {
			continue
		}
		localDefs[sym] = fn
	}
	if len(localDefs) == 0 {
		return nil
	}

	maySusp := make(map[string]bool, len(localDefs))
	callersOf := make(map[string][]string, len(localDefs))
	var queue []string
	mark := func(sym string) {
		if !maySusp[sym] {
			maySusp[sym] = true
			queue = append(queue, sym)
		}
	}

	for sym, fn := range localDefs {
		maySusp[sym] = false
		constLive := goir.ConstReachableBlocks(fn)
		for bi := range fn.NumBlocks() {
			if bi >= len(constLive) || !constLive[bi] {
				continue
			}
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
					if !fn.SuppressLoopPreempt() && !v.HasFlag(goir.FlagNonBlock) {
						mark(sym)
					}
				case goir.OpIfaceCall:
					if facts.IfaceSlotForPkg(pkgPath, goir.IfaceCallSlotKey(v)).MaySuspend() {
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
					if callee == SymRuntimeTLSPtr || callee == SymRuntimeCoroFreeFrame || callee == "internal/abi.NoEscape" || goir.IsNoReturnTrapSym(callee) {
						continue
					}
					if _, isLocal := localDefs[callee]; isLocal {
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

// tailCalleeMayRecover reports whether the tail call cv may transitively
// execute recover(). Tail-passthrough elides fn$frame and places the tail
// callee's frame directly underneath an enclosing panicDeferWrapFrame, which
// would falsely make an indirect callee appear as a direct deferred call to
// ehRecoverDirect. Rejecting tail-passthrough for any recover-capable callee
// preserves exact Go direct-defer recover() frame depth with zero overhead on
// the 99.9% of tail callees proven never to recover.
func tailCalleeMayRecover(pkg *goir.Package, cv goir.Value, facts *ipa.ProgramFacts) bool {
	switch cv.Op() {
	case goir.OpCall:
		sym := cv.SymName()
		if callee := pkg.Func(sym); callee.Valid() && callee.IsDefined() && coroFuncHasRecover(callee) {
			return true
		}
		if facts == nil || !facts.HasFunc(sym) {
			return true
		}
		return facts.Func(sym).MayRecover()
	case goir.OpIfaceCall:
		if facts == nil || facts.IsSharedStdPkg(pkg.PkgPath()) || facts.ProgramCaps().PluginHostOpenWorld {
			return true
		}
		return facts.IfaceSlotForPkg(pkg.PkgPath(), goir.IfaceCallSlotKey(cv)).MayRecover()
	default:
		return true
	}
}

// isPureTailSuspendSite reports whether site s is a pure tail-call suspend site
// whose child frame can be passed straight through to fn's caller without
// allocating a wrapper frame for fn (exact return signature match, zero
// trailing instructions, zero defers, no named result slots, and a callee
// proven never to invoke recover()).
func isPureTailSuspendSite(pkg *goir.Package, fn goir.Func, s *siteInfo, facts *ipa.ProgramFacts) bool {
	if fn.HasFeature(goir.FeatHasDefer) || fn.NumResultSlots() > 0 || isEffGateMutexSym(fn.Sym()) {
		return false
	}
	cv := fn.Value(s.callVal)
	switch cv.Op() {
	case goir.OpCall:
		if cv.SymName() == fn.Sym() || strings.HasPrefix(cv.SymName(), "runtime.") {
			return false
		}
	case goir.OpIfaceCall:
		if facts == nil || facts.IsSharedStdPkg(pkg.PkgPath()) || facts.ProgramCaps().PluginHostOpenWorld {
			return false
		}
	default:
		return false
	}
	if tailCalleeMayRecover(pkg, cv, facts) {
		return false
	}

	b := fn.Block(s.block)
	if s.splitEndPos != b.NumValues()-1 {
		return false
	}

	sig := fn.Sig()
	nRes := sig.NumResults()
	if len(s.resultTypes) != nRes {
		return false
	}
	// Reject large-aggregate / sret return signatures (> 64B): Stage 6 lowers
	// sret BlockRet via OpMemmove/OpStore into the caller's sretParam (which
	// may be a GC-scanned ShadowFrame stack range), so a tail-passthrough
	// wrapper must not fall through to BlockRet when the callee suspended with
	// OpUndef results.
	if retSize, _ := goir.MultiResultLayout(sig); retSize > CoroCursorMaxRetBytes {
		return false
	}
	for ri := range nRes {
		rt := sig.Result(ri)
		if isLargeAggregateSlot(rt) || !rt.Identical(pkg.Type(s.resultTypes[ri])) {
			return false
		}
	}

	// Direct BlockRet matching every result projection verbatim.
	if b.Kind() == goir.BlockRet {
		if b.NumControls() != nRes {
			return false
		}
		for ri := range nRes {
			if b.Control(ri) != s.resultProjs[ri] {
				return false
			}
		}
		return true
	}

	// 1-hop pure BlockPlain -> Phi-only BlockRet return-merge block.
	if b.Kind() != goir.BlockPlain || b.NumSuccs() != 1 {
		return false
	}
	se := b.SuccEdge(0)
	bRet := fn.Block(se.Block())
	if bRet.Kind() != goir.BlockRet || bRet.NumControls() != nRes {
		return false
	}
	for pos := range bRet.NumValues() {
		if fn.Value(bRet.ValueID(pos)).Op() != goir.OpPhi {
			return false
		}
	}
	predIdx := se.Index()
	for ri := range nRes {
		ctrl := bRet.Control(ri)
		if ctrl == s.resultProjs[ri] {
			continue
		}
		cv := fn.Value(ctrl)
		if cv.Op() != goir.OpPhi || cv.BlockID() != bRet.BlockID() || predIdx >= cv.NumArgs() || cv.ArgID(predIdx) != s.resultProjs[ri] {
			return false
		}
	}
	return true
}

// filterTailSuspendSites drops pure tail-suspend sites that can NEVER execute
// inside pkg.F$resume (i.e. not reachable from any non-tail suspend site).
// When every site in fn is a pure tail site, returns allTail=true so fn avoids
// emitting $resume and wrapper coroutine frames completely while still running
// promoteAllocsOnly if any unsafe stack local is passed to the tail callee.
func filterTailSuspendSites(
	pkg *goir.Package,
	fn goir.Func,
	sites []siteInfo,
	sitesByBlock map[ssa.BlockID][]int,
	reachable []bool,
	facts *ipa.ProgramFacts,
) (kept []siteInfo, keptByBlock map[ssa.BlockID][]int, allTail bool) {
	if len(sites) == 0 || fn.HasFeature(goir.FeatHasDefer) || fn.NumResultSlots() > 0 || isEffGateMutexSym(fn.Sym()) {
		return sites, sitesByBlock, false
	}

	isTail := make([]bool, len(sites))
	tailCount := 0
	for si := range sites {
		if isPureTailSuspendSite(pkg, fn, &sites[si], facts) {
			isTail[si] = true
			tailCount++
		}
	}
	if tailCount == 0 {
		return sites, sitesByBlock, false
	}
	if tailCount == len(sites) {
		return nil, nil, true
	}

	// Find blocks reachable AFTER any non-tail suspend site. A tail site
	// reachable from a non-tail site can execute inside $resume and MUST remain
	// in sites so $resume checks tls.suspFrame and returns CoroSuspended.
	var nonTailSites []siteInfo
	nonTailInBlock := make(map[ssa.BlockID]bool)
	for si := range sites {
		if !isTail[si] {
			nonTailSites = append(nonTailSites, sites[si])
			nonTailInBlock[sites[si].block] = true
		}
	}
	postNonTail := computePostSuspendBlocks(fn, nonTailSites, reachable)

	dropped := 0
	for si := range sites {
		if isTail[si] && !postNonTail[sites[si].block] && !nonTailInBlock[sites[si].block] {
			dropped++
		}
	}
	if dropped == 0 {
		return sites, sitesByBlock, false
	}

	kept = make([]siteInfo, 0, len(sites)-dropped)
	keptByBlock = make(map[ssa.BlockID][]int)
	for si := range sites {
		if isTail[si] && !postNonTail[sites[si].block] && !nonTailInBlock[sites[si].block] {
			continue
		}
		newIdx := len(kept)
		kept = append(kept, sites[si])
		keptByBlock[sites[si].block] = append(keptByBlock[sites[si].block], newIdx)
	}
	return kept, keptByBlock, false
}

// promoteAllocsOnly clones fn into work promoting ONLY the specified unsafe
// cross-suspend OpAllocs to OpHeapAlloc (used for whole-function pure tail-
// suspend passthrough functions that pass a stack local address to a tail
// suspending callee, emitting zero $resume and zero OpCoroAllocFrame).
func promoteAllocsOnly(work *goir.Package, fn goir.Func, promoted map[ssa.ValueID]bool) error {
	if len(promoted) == 0 {
		return nil
	}
	dt := fn.DomTree()
	rpo := dt.RPO()
	nBlocks := fn.NumBlocks()
	reachable := make([]bool, nBlocks)
	for _, b := range rpo {
		reachable[b] = true
	}
	reachPreds := make([][]predEdgeRef, nBlocks)
	for _, bid := range rpo {
		b := fn.Block(bid)
		for pi := range b.NumPreds() {
			pe := b.PredEdge(pi)
			if reachable[pe.Block()] {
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
	memTID := work.MemType()

	blkMap := make([]ssa.BlockID, nBlocks)
	for i := range blkMap {
		blkMap[i] = ssa.NoBlock
	}
	for _, bid := range rpo {
		blkMap[bid] = fb.AddBlock()
	}

	valMap := make([]ssa.ValueID, fn.NumValues())
	visited := make([]bool, nBlocks)
	exitMem := make([]ssa.ValueID, nBlocks)
	memPhiOf := make([]ssa.ValueID, nBlocks)
	dataPhisOf := make([][]dataPhiBinding, nBlocks)
	wiredPreds := make([][]predEdgeRef, nBlocks)

	for _, origB := range rpo {
		ob := fn.Block(origB)
		curBlk := blkMap[origB]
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
			wp := wiredPreds[origB]
			memArgs := make([]ssa.ValueID, len(wp))
			for i, ref := range wp {
				memArgs[i] = exitMem[ref.origPred]
			}
			mPhi := fb.AddPhi(curBlk, memTID, memArgs...)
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

		for pos := range ob.NumValues() {
			vid := ob.ValueID(pos)
			v := fn.Value(vid)
			if v.Op() == goir.OpInitMem || v.Op() == goir.OpParam || v.Op() == goir.OpPhi {
				continue
			}
			newID, nextMem, err := cloneInstruction(work, fb, curBlk, v, curMem, promoted[vid], func(old ssa.ValueID) (ssa.ValueID, error) {
				if int(old) >= len(valMap) || valMap[old] == ssa.NoValue {
					return ssa.NoValue, fmt.Errorf("coro: promoteAllocsOnly %s missing %s", fn.Sym(), old)
				}
				return valMap[old], nil
			})
			if err != nil {
				return err
			}
			valMap[vid] = newID
			curMem = nextMem
		}

		visited[origB] = true
		exitMem[origB] = curMem

		spec, err := translateTerminator(ob, blkMap, func(old ssa.ValueID) (ssa.ValueID, error) {
			if int(old) >= len(valMap) || valMap[old] == ssa.NoValue {
				return ssa.NoValue, fmt.Errorf("coro: promoteAllocsOnly %s missing control %s", fn.Sym(), old)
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
					incomings = append(incomings, goir.PhiIncoming{Phi: memPhiOf[tgt], Value: curMem})
				}
				for _, bp := range dataPhisOf[tgt] {
					incomings = append(incomings, goir.PhiIncoming{
						Phi:   bp.newPhi,
						Value: valMap[fn.Value(bp.origPhi).ArgID(origPredIdx)],
					})
				}
				if len(incomings) > 0 {
					spec = spec.WithEdgePhis(edgeIdx, incomings...)
				}
			} else {
				wiredPreds[tgt] = append(wiredPreds[tgt], predEdgeRef{origPred: origB, origPredIdx: origPredIdx})
			}
		}
		fb.SetBlock(curBlk, spec)
		fb.SetBlockLoc(curBlk, ob.TermLoc(), ob.TermInlSite())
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

// isLargeAggregateSlot reports whether t exceeds Stage 6's 64B scalar-SROA
// ceiling and is therefore lowered by address rather than SSA value.
func isLargeAggregateSlot(t goir.Type) bool {
	if !t.Valid() {
		return false
	}
	switch t.Kind() {
	case goir.TypeArray, goir.TypeStruct:
		return t.Size() > CoroCursorMaxRetBytes
	}
	return false
}

// canUseSharedSuspendBlock reports whether fn's initial cold suspend blocks
// should merge into ONE shared bSuspCommon block (hoisting OpCoroAllocFrame,
// header stores, deferState promotion, spills, TLS publish, OpCoroSuspend, and
// undef Ret across >= 3 sites without inflating wide frames).
func canUseSharedSuspendBlock(plan *funcPlan) bool {
	return canFullMergeSuspendSpills(plan)
}

// canFullMergeSuspendSpills reports whether merging all frame slot spills into
// ONE bSuspCommon (with OpCoroAllocFrame hoisted once) is cheaper than per-site
// spills into a shared post-spill epilogue bSuspPub. Wide frames with many
// dead slots per edge would otherwise emit excessive zero-init register copies
// on every edge and enlarge ShadowFrame across OpCoroAllocFrame.
func canFullMergeSuspendSpills(plan *funcPlan) bool {
	return canFullMergeSpillsBounded(plan, 3, 24, 10)
}

func canFullMergeSingleBodySpills(plan *funcPlan) bool {
	return canFullMergeSpillsBounded(plan, 2, 18, 8)
}

func canFullMergeSpillsBounded(plan *funcPlan, minSites int, maxPhiWords, maxDeadPerSite int64) bool {
	if plan == nil || plan.layout == nil || len(plan.sites) < minSites {
		return false
	}
	fl := plan.layout
	ws := fl.ABI.WordSize
	nSites := len(fl.Sites)
	nSlots := len(fl.Slots)

	// Count how many sites keep each slot live (and whether all sites share
	// the exact same ValueID so phiOrSingle needs 0 Phi edges).
	slotLiveCount := make([]int, nSlots)
	slotFirstVal := make([]ssa.ValueID, nSlots)
	slotAllSameVal := make([]bool, nSlots)
	for i := range slotAllSameVal {
		slotAllSameVal[i] = true
	}
	for si := range nSites {
		seen := make([]bool, nSlots)
		for _, vid := range fl.Sites[si].LiveAcross {
			slotIdx := plan.valToSlot[vid]
			seen[slotIdx] = true
			slotLiveCount[slotIdx]++
			if slotFirstVal[slotIdx] == ssa.NoValue {
				slotFirstVal[slotIdx] = vid
			} else if slotFirstVal[slotIdx] != vid {
				slotAllSameVal[slotIdx] = false
			}
		}
		for slotIdx := range nSlots {
			if !seen[slotIdx] {
				slotAllSameVal[slotIdx] = false
			}
		}
	}

	phiWords := int64(0)
	deadEdgeWords := int64(0)
	for i, sl := range fl.Slots {
		if isLargeAggregateSlot(sl.Type) || plan.slotCast[i] == slotCastAddrPtr || plan.slotCast[i] == slotCastHeapBox {
			return false
		}
		if plan.deferStateVal != ssa.NoValue {
			if dsSlot, ok := plan.valToSlot[plan.deferStateVal]; ok && dsSlot == i {
				continue
			}
		}
		if slotAllSameVal[i] {
			continue
		}
		w := (sl.Size + ws - 1) / ws
		phiWords += w
		// Dead scalar slots pass OpUndef (0 instructions on cold edges); only
		// dead pointer slots emit explicit zero-init moves.
		if sl.hasPtr {
			deadEdgeWords += int64(nSites-slotLiveCount[i]) * w
		}
	}
	// Keep cold-edge Phi fan-in and dead-pointer zero-init traffic bounded so
	// hoisting OpCoroAllocFrame + header init + spills strictly shrinks __text.
	if phiWords > maxPhiWords {
		return false
	}
	return deadEdgeWords <= int64(nSites-1)*maxDeadPerSite
}

// isStrictlyNoSafepointOp reports whether v in $resume can never allocate,
// panic, trap, suspend, or invoke a GC safepoint.
func isStrictlyNoSafepointOp(v goir.Value) bool {
	if !v.Valid() {
		return true
	}
	switch v.Op() {
	case goir.OpInvalid, goir.OpInitMem, goir.OpParam, goir.OpPhi, goir.OpSelectN,
		goir.OpConstInt, goir.OpConstFloat, goir.OpConstString,
		goir.OpConstNil, goir.OpConstZero, goir.OpUndef,
		goir.OpGlobalAddr, goir.OpFuncAddr,
		goir.OpFieldAddr, goir.OpIndexAddr, goir.OpPtrAdd,
		goir.OpSlicePtr, goir.OpSliceLen, goir.OpSliceCap,
		goir.OpStringPtr, goir.OpStringLen,
		goir.OpIfaceData, goir.OpIfaceType, goir.OpClosureEnv,
		goir.OpMakeTuple,
		goir.OpLoad, goir.OpStore, goir.OpMemCopy, goir.OpMemZero, goir.OpKeepAlive:
		return true
	case goir.OpAdd, goir.OpSub, goir.OpMul, goir.OpNeg,
		goir.OpAnd, goir.OpOr, goir.OpXor, goir.OpAndNot, goir.OpNot:
		return v.Type().Valid() && (isPureIntKind(v.Type().Kind()) || isFloatTypeKind(v.Type().Kind()) || v.Type().Kind() == goir.TypeBool)
	case goir.OpShl, goir.OpShr:
		return isSafePureShiftOp(v)
	case goir.OpCmpEQ, goir.OpCmpNE, goir.OpCmpLT, goir.OpCmpLE, goir.OpCmpGT, goir.OpCmpGE:
		return v.NumArgs() == 2 && v.Arg(0).Type().Valid() && isPureScalarOrPtrKind(v.Arg(0).Type().Kind())
	case goir.OpConvert:
		return isPureConvertOp(v)
	default:
		return false
	}
}

// computeResumeSafepointReach computes backward reachability of GC safepoints
// and re-suspend sites over g. Any rnChildDone node with !reaches[nid] cannot
// reach any safepoint, call, panic, or re-suspension before returning CoroDone,
// so clearing dead pointer slots in emitChildDone is provably dead.
func computeResumeSafepointReach(fn goir.Func, g *resumeGraph) []bool {
	reaches := make([]bool, len(g.nodes))
	var queue []int
	mark := func(nid int) {
		if !reaches[nid] {
			reaches[nid] = true
			queue = append(queue, nid)
		}
	}

	for _, nid := range g.rpoNodes {
		n := g.nodes[nid]
		if n.kind != rnSeg {
			continue
		}
		if n.endSiteIdx >= 0 {
			mark(nid)
			continue
		}
		ob := fn.Block(n.origB)
		if ob.Kind() == goir.BlockExit {
			mark(nid)
			continue
		}
		for pos := n.startPos; pos <= n.endPos && pos < ob.NumValues(); pos++ {
			if !isStrictlyNoSafepointOp(fn.Value(ob.ValueID(pos))) {
				mark(nid)
				break
			}
		}
	}

	for head := 0; head < len(queue); head++ {
		cur := queue[head]
		for _, pe := range g.nodes[cur].preds {
			if g.nodes[pe.to].kind != rnDispatch {
				mark(pe.to)
			}
		}
	}
	return reaches
}
