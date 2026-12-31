package ipa

import (
	"slices"

	"github.com/xgo-dev/llgo/internal/goir"
)

func (a *analyzeState) propagateCallFacts() {
	reachFuncs := make([]funcRecord, 0, len(a.funcReachable))
	seenSym := make(map[string]bool, len(a.funcBySym))
	for _, pkgPath := range a.sortedPkgPaths {
		s := a.pkgByPath[pkgPath]
		for i := range s.Funcs {
			sym := s.Funcs[i].Sym
			if sym == "" || seenSym[sym] {
				continue
			}
			seenSym[sym] = true
			rec := a.funcBySym[sym]
			if a.funcReachable[sym] {
				reachFuncs = append(reachFuncs, rec)
			} else {
				// Record unreachable functions with conservative unknownFuncFacts
				// while remaining independent of dead callees for SliceHash stability.
				a.pf.funcs[sym] = unknownFuncFacts
			}
		}
	}

	numFuncs := len(reachFuncs)
	funcID := make(map[string]int, numFuncs)
	for i, rec := range reachFuncs {
		funcID[rec.fs.Sym] = i
	}

	a.validImmutableGlobals = a.computeValidImmutableGlobals(reachFuncs)
	escRes := a.computeEscapeFacts(reachFuncs, funcID)

	var calledSlots []string
	if !a.isOpenIfaceWorld() {
		slotSet := make(map[string]struct{}, len(a.slotCalled)+len(a.slotHasEmbeddedDeleg))
		for sl := range a.slotCalled {
			slotSet[sl] = struct{}{}
		}
		for sl := range a.slotHasEmbeddedDeleg {
			slotSet[sl] = struct{}{}
		}
		calledSlots = make([]string, 0, len(slotSet))
		for sl := range slotSet {
			calledSlots = append(calledSlots, sl)
		}
		slices.Sort(calledSlots)
	}
	slotID := make(map[string]int, len(calledSlots))
	for i, sl := range calledSlots {
		slotID[sl] = i
	}

	funcSigIdx := a.collectClosedFuncSigs(reachFuncs, funcID, numFuncs+len(calledSlots), escRes.noEsc)
	sigIdxByKey := make(map[string]int, len(funcSigIdx.sigs))
	for i, sk := range funcSigIdx.sigs {
		sigIdxByKey[sk] = i
	}

	// Precompute slot delegation integer edges.
	slotDelegIDs := make([][]int, len(calledSlots))
	for si, sl := range calledSlots {
		if dset := a.slotDelegations[sl]; len(dset) > 0 {
			ids := make([]int, 0, len(dset))
			for emb := range dset {
				if esi, ok := slotID[emb]; ok && esi != si {
					ids = append(ids, esi)
				}
			}
			slices.Sort(ids)
			slotDelegIDs[si] = ids
		}
	}

	paramMeta := a.buildParamCallMeta(reachFuncs, funcID, calledSlots, funcSigIdx, sigIdxByKey, escRes)
	paramIface := a.buildParamIfaceIndex(reachFuncs, funcID)

	// 1. Solve whole-program parametric atomic-operation reachability to resolve
	//    LoopsNoSuspendIfNoAtomicCall and LoopExitParamMask without
	//    misclassifying wrapped atomic spins or poisoning non-atomic helpers.
	loopsNoSusp := a.solveLoopsNoSuspend(
		reachFuncs, funcID, calledSlots, slotID, slotDelegIDs, funcSigIdx, sigIdxByKey, &paramMeta, &paramIface,
	)

	// 2. Solve MaySafepoint, MayPanic, MayRecover, and MayAlloc via flat O(V+E) CSR worklist.
	spBits := a.solveSafepointAndPanic(
		reachFuncs, funcID, calledSlots, slotID, slotDelegIDs, funcSigIdx, sigIdxByKey,
	)
	if a.attrTrace != nil {
		a.recordAttrProvenance(reachFuncs, funcID, calledSlots, slotID, slotDelegIDs, funcSigIdx, sigIdxByKey)
	}

	// 3. Solve parametric and closure-factory MaySuspend fixed point.
	suspRes := a.solveParametricEffect(
		effectModeSuspend,
		reachFuncs, funcID, calledSlots, slotID, slotDelegIDs, funcSigIdx, sigIdxByKey, loopsNoSusp, &paramMeta, &paramIface,
	)

	slotBase := numFuncs
	sigBase := numFuncs + len(calledSlots)
	for si, sl := range calledSlots {
		a.slotMaySusp[sl] = suspRes.slotMay[si]
		a.slotMayPanic[sl] = spBits[slotBase+si]&spBitPanic != 0
		a.slotMayRecover[sl] = spBits[slotBase+si]&spBitRecover != 0
	}

	// Public FuncSigMaySuspendForPkg / FuncSigMayPanicForPkg are queried by
	// downstream coro and LIR lowering passes for ALL OpCallIndirect and
	// indirect OpDeferPush sites of signature sk, including OpParam(k),
	// factory-captured, and non-escaping closure calls whose targets were
	// scoped out of global FuncValSigs during IPA. Include ScopedFuncValSigs
	// targets when publishing funcSigNoSuspend/funcSigNoPanic so coro lowering
	// never drops a suspend site and LIR lowering never adds false nounwind.
	scopedSigSusp := make(map[string]bool)
	scopedSigPanic := make(map[string]bool)
	for _, rec := range reachFuncs {
		for _, sv := range rec.fs.ScopedFuncValSigs {
			if sv.SigKey == "" {
				continue
			}
			tid, ok := funcID[sv.TargetSym]
			if !ok || suspRes.may[tid] {
				scopedSigSusp[sv.SigKey] = true
			}
			if !ok || spBits[tid]&spBitPanic != 0 {
				scopedSigPanic[sv.SigKey] = true
			}
		}
	}

	for gi, sk := range funcSigIdx.sigs {
		if !suspRes.sigMay[gi] && !scopedSigSusp[sk] {
			if a.pf.funcSigNoSuspend == nil {
				a.pf.funcSigNoSuspend = make(map[string]bool)
			}
			a.pf.funcSigNoSuspend[sk] = true
		}
		if spBits[sigBase+gi]&spBitPanic == 0 && !scopedSigPanic[sk] {
			if a.pf.funcSigNoPanic == nil {
				a.pf.funcSigNoPanic = make(map[string]bool)
			}
			a.pf.funcSigNoPanic[sk] = true
		}
	}

	for uid, rec := range reachFuncs {
		fs := rec.fs
		ms := suspRes.may[uid]
		b := spBits[uid]
		sp := b&spBitSafepoint != 0 || ms
		pureLeaf := !sp && (fs.IsLocallyPureLeaf() || isPureStdIntrinsic(fs.Sym) || (fs.IsDecl && isArchSIMDIntrinsic(fs.Sym)))
		a.pf.funcs[fs.Sym] = FuncFacts{
			reachable:         true,
			maySuspend:        ms,
			maySafepoint:      sp,
			mayPanic:          b&spBitPanic != 0,
			mayRecover:        b&spBitRecover != 0,
			mayAlloc:          b&spBitAlloc != 0,
			noNormalSafepoint: pureLeaf,
			baseMaySuspend:    suspRes.base[uid],
			paramSuspendMask:  suspRes.paramMask[uid],
			paramCount:        fs.ParamCount,
			escape:            escRes.summaryFor(uid, fs.Escape),
		}
	}
	a.publishParametricFacts(reachFuncs, funcID, slotID, &paramMeta, &paramIface, suspRes)
}

// publishParametricFacts exports the minimal parametric interface/factory/invoke
// metadata needed by ipa.ValueMaySuspend so coro call-site classification
// matches IPA's parametric MaySuspend solver identically.
func (a *analyzeState) publishParametricFacts(
	reachFuncs []funcRecord,
	funcID map[string]int,
	slotID map[string]int,
	paramMeta *paramCallMeta,
	paramIface *paramIfaceIndex,
	suspRes parametricEffectResult,
) {
	if a.isOpenIfaceWorld() || a.anyMissingReach {
		return
	}
	neededSuspSlots := make(map[string]bool)
	for uid, rec := range reachFuncs {
		fs := rec.fs
		if a.effectiveSharedStd[rec.pkgPath] {
			continue
		}
		if fs.FactoryClosureSym != "" && fs.FactoryClosureParamMask == 0 {
			if c1ID, ok := funcID[fs.FactoryClosureSym]; ok && !suspRes.base[c1ID] {
				if a.pf.factoryClosures == nil {
					a.pf.factoryClosures = make(map[string]string)
				}
				a.pf.factoryClosures[fs.Sym] = fs.FactoryClosureSym
			}
		}
		if suspRes.base[uid] || suspRes.paramMask[uid] == 0 {
			continue
		}
		// Publish read-only-verified parametric interface slots.
		if slotMap := paramIface.funcSlots[uid]; len(slotMap) > 0 {
			var list []ParamIfaceSlotFact
			for pIdx, refs := range slotMap {
				if suspRes.paramMask[uid]&(uint64(1)<<pIdx) == 0 {
					continue
				}
				allSound := true
				for _, ref := range refs {
					if !paramMeta.paramSlotSound(uid, pIdx, ref.viaSliceElem, ref.fieldIdxPlus1) {
						allSound = false
						break
					}
				}
				if !allSound {
					continue
				}
				for _, ref := range refs {
					list = append(list, ParamIfaceSlotFact{
						ParamIdx:      pIdx,
						FieldIdxPlus1: ref.fieldIdxPlus1,
						ViaTypeAssert: ref.viaTypeAssert,
						ViaSliceElem:  ref.viaSliceElem,
						SlotKey:       ref.slotKey,
					})
					if si, ok := slotID[ref.slotKey]; ok && suspRes.slotMay[si] {
						neededSuspSlots[ref.slotKey] = true
					}
				}
			}
			if len(list) > 0 {
				slices.SortFunc(list, func(x, y ParamIfaceSlotFact) int {
					if x.ParamIdx != y.ParamIdx {
						return int(x.ParamIdx) - int(y.ParamIdx)
					}
					if x.FieldIdxPlus1 != y.FieldIdxPlus1 {
						return int(x.FieldIdxPlus1) - int(y.FieldIdxPlus1)
					}
					if x.SlotKey < y.SlotKey {
						return -1
					}
					if x.SlotKey > y.SlotKey {
						return 1
					}
					return 0
				})
				if a.pf.paramIfaceSlots == nil {
					a.pf.paramIfaceSlots = make(map[string][]ParamIfaceSlotFact)
				}
				a.pf.paramIfaceSlots[fs.Sym] = list
			}
		}
		// Publish pure-invoke bits for complete 2nd-order callback consumers
		// (e.g. slices.Sorted / slices.AppendSeq passing a pure yield).
		var pureMask uint64
		for pIdx := uint8(0); pIdx < 64; pIdx++ {
			bit := uint64(1) << pIdx
			if suspRes.paramMask[uid]&bit == 0 {
				continue
			}
			if len(paramIface.funcSlots[uid][pIdx]) > 0 {
				continue
			}
			sites, complete := paramMeta.paramInvokeComplete(uid, pIdx)
			if !complete {
				continue
			}
			allPure := true
			for _, site := range sites {
				if len(site.callArgs.ForwardParams) > 0 || len(site.callArgs.IfaceArgs) > 0 || len(site.callArgs.StaticArgs) == 0 {
					allPure = false
					break
				}
				for _, sa := range site.callArgs.StaticArgs {
					sym, ok := paramMeta.resolveStaticSym(sa)
					if !ok {
						allPure = false
						break
					}
					if sym == "" {
						continue
					}
					if tid, okT := funcID[sym]; !okT || suspRes.may[tid] {
						allPure = false
						break
					}
				}
				if !allPure {
					break
				}
			}
			if allPure {
				pureMask |= bit
			}
		}
		if pureMask != 0 {
			if a.pf.paramPureInvoke == nil {
				a.pf.paramPureInvoke = make(map[string]uint64)
			}
			a.pf.paramPureInvoke[fs.Sym] = pureMask
		}
	}
	for sl := range neededSuspSlots {
		var recvs []string
		ref := paramIfaceSlotRef{slotKey: sl, viaTypeAssert: true}
		for recv := range a.liveRecvSlots {
			if eff, _, _ := a.ifaceSlotEffectForRecv(ref, recv, funcID, slotID, suspRes.may, suspRes.slotMay, paramMeta.boxedConcrete); eff {
				recvs = append(recvs, recv)
			}
		}
		slices.Sort(recvs)
		if a.pf.slotSuspRecvs == nil {
			a.pf.slotSuspRecvs = make(map[string][]string)
		}
		a.pf.slotSuspRecvs[sl] = recvs
	}
}

// computeValidImmutableGlobals determines which defining-package ImmutableGlobals
// candidates remain genuinely immutable across the entire reachable program.
// Any reachable function in any package writing or taking an escaping address
// of an unexported global (including generic instantiations and //go:linkname),
// or any assembly reference, disqualifies that global.
func (a *analyzeState) computeValidImmutableGlobals(reachFuncs []funcRecord) map[string]goir.ImmutableGlobalBinding {
	if a.isOpenIfaceWorld() || a.anyMissingReach {
		return nil
	}
	written := make(map[string]bool)
	for _, rec := range reachFuncs {
		for _, g := range rec.fs.WrittenUnexportedGlobals {
			written[g] = true
		}
	}
	for _, pkgPath := range a.sortedPkgPaths {
		if !a.pkgReachable[pkgPath] {
			continue
		}
		if r := a.pkgByPath[pkgPath].Reach; r != nil {
			for _, sym := range r.AsmRefs {
				written[sym] = true
			}
		}
	}
	valid := make(map[string]goir.ImmutableGlobalBinding)
	for _, pkgPath := range a.sortedPkgPaths {
		if !a.pkgReachable[pkgPath] || a.effectiveSharedStd[pkgPath] {
			continue
		}
		s := a.pkgByPath[pkgPath]
		if s == nil || len(s.ImmutableGlobals) == 0 {
			continue
		}
		initReach := a.pkgInitReachable[pkgPath]
		for _, b := range s.ImmutableGlobals {
			if written[b.Sym] {
				continue
			}
			if !initReach && b.Kind != goir.ImmutableGlobalNil {
				valid[b.Sym] = goir.ImmutableGlobalBinding{
					Sym:     b.Sym,
					Kind:    goir.ImmutableGlobalNil,
					IsIface: b.IsIface,
				}
				continue
			}
			valid[b.Sym] = b
		}
	}
	return valid
}

const (
	spBitSafepoint uint8 = 1 << iota
	spBitPanic
	spBitRecover
	spBitAlloc
	spBitAll = spBitSafepoint | spBitPanic | spBitRecover | spBitAlloc
)

type revEdgePair struct {
	src int32
	dst int32
}

type revCSR struct {
	off   []int
	edges []int32
}

func (g revCSR) parents(nid int) []int32 {
	return g.edges[g.off[nid]:g.off[nid+1]]
}

func buildRevCSR(total int, pairs []revEdgePair) revCSR {
	deg := make([]int, total)
	for _, p := range pairs {
		deg[p.src]++
	}
	off := make([]int, total+1)
	for i := range total {
		off[i+1] = off[i] + deg[i]
	}
	edges := make([]int32, off[total])
	cur := make([]int, total)
	copy(cur, off[:total])
	for _, p := range pairs {
		edges[cur[p.src]] = p.dst
		cur[p.src]++
	}
	return revCSR{off: off, edges: edges}
}

// walkSafepointGraph enumerates local seeds and reverse call/slot/signature
// propagation edges once so solveSafepointAndPanic and attr provenance tracing
// share an identical graph and seed classifier.
func (a *analyzeState) walkSafepointGraph(
	reachFuncs []funcRecord,
	funcID map[string]int,
	calledSlots []string,
	slotID map[string]int,
	slotDelegIDs [][]int,
	funcSigIdx closedFuncSigIndex,
	sigIdxByKey map[string]int,
	onSeed func(nid int, bits uint8, tag, detail string),
	onEdge func(src, dst int, tag, detail string),
) {
	slotBase := len(reachFuncs)
	sigBase := slotBase + len(calledSlots)

	for si, sl := range calledSlots {
		nid := slotBase + si
		targets := a.sortedSlotTargets[sl]
		if a.slotHasEmbeddedDeleg[sl] {
			onSeed(nid, spBitAll, "embedded interface delegation", "")
		}
		if len(targets) == 0 && !a.slotHasEmbeddedDeleg[sl] {
			onSeed(nid, spBitSafepoint|spBitPanic|spBitAlloc, "no closed-world concrete target", "")
			continue
		}
		for _, tgt := range targets {
			if tid, ok := funcID[tgt]; ok {
				onEdge(tid, nid, "impl", tgt)
			} else {
				onSeed(nid, spBitAll, "unresolved impl", tgt)
			}
		}
		for _, esi := range slotDelegIDs[si] {
			onEdge(slotBase+esi, nid, "delegates to", calledSlots[esi])
		}
	}

	for gi, sk := range funcSigIdx.sigs {
		nid := sigBase + gi
		onSeed(nid, spBitSafepoint, "indirect function call", "")
		if funcSigIdx.unknown[sk] {
			onSeed(nid, spBitPanic|spBitRecover|spBitAlloc, "open indirect signature", "")
			continue
		}
		if funcSigIdx.mayPanic[sk] {
			onSeed(nid, spBitPanic, "reflect pointer-promoted method", sk)
		}
		for _, tid := range funcSigIdx.targets[sk] {
			onEdge(tid, nid, "target", reachFuncs[tid].fs.Sym)
		}
	}

	for uid, rec := range reachFuncs {
		fs := rec.fs
		if isPureStdIntrinsic(fs.Sym) {
			if isStdIntrinsicMayPanic(fs.Sym) {
				onSeed(uid, spBitPanic, "std intrinsic trap", "")
			}
			continue
		}
		if fs.IsDecl && isArchSIMDIntrinsic(fs.Sym) {
			if isArchSIMDMayPanic(fs.Sym) {
				onSeed(uid, spBitPanic, "SIMD intrinsic trap", "")
			}
			continue
		}
		isShared := a.effectiveSharedStd[rec.pkgPath]
		s := a.pkgByPath[rec.pkgPath]
		if fs.LocalAlloc {
			onSeed(uid, spBitAlloc, "local heap allocation", "")
		}
		if fs.LocalSafepoint {
			onSeed(uid, spBitSafepoint, "local GC safepoint", "")
		} else if fs.LocalSuspend {
			onSeed(uid, spBitSafepoint, "local suspend point", "")
		} else if a.pf.loopPreemptActive && !fs.IsDecl && fs.HasLoop &&
			!fs.SuppressLoopPreempt && !a.pkgSuppressLoopPreempt[rec.pkgPath] {
			onSeed(uid, spBitSafepoint, "loop preemption poll", "")
		}
		if fs.LocalMayPanic {
			onSeed(uid, spBitPanic, "local panic/trap/check", "")
		} else if s == nil || s.Reach == nil {
			onSeed(uid, spBitPanic, "missing package reach summary", "")
		}
		if fs.LocalRecover {
			onSeed(uid, spBitRecover, "local recover", "")
		}
		if fs.HasIndirectCall {
			onSeed(uid, spBitAll, "unresolved indirect call", "")
		} else if fs.ParamCallMask != 0 {
			onSeed(uid, spBitAll, "calls callback parameter", "")
		} else if len(fs.ParamIfaceCalls) > 0 {
			onSeed(uid, spBitAll, "calls interface parameter", "")
		} else if len(fs.FactoryClosureCalls) > 0 || fs.FactoryOwnerParamMask != 0 {
			onSeed(uid, spBitAll, "calls factory closure", "")
		} else if len(fs.GlobalFuncCalls) > 0 {
			onSeed(uid, spBitAll, "calls mutable global func", "")
		}

		for _, c := range fs.DirectCalls {
			if c == "" || isPureStdIntrinsic(c) {
				if isStdIntrinsicMayPanic(c) {
					onSeed(uid, spBitPanic, "std intrinsic trap", c)
				}
				continue
			}
			if goir.IsNoReturnTrapSym(c) {
				onSeed(uid, spBitSafepoint, "trap call", c)
				if goir.IsDirectPanicTrapSym(c) {
					onSeed(uid, spBitPanic, "direct panic trap", c)
				}
				continue
			}
			if cid, ok := funcID[c]; ok {
				onEdge(cid, uid, "calls", c)
			} else if isArchSIMDIntrinsic(c) {
				if isArchSIMDMayPanic(c) {
					onSeed(uid, spBitPanic, "SIMD intrinsic trap", c)
				}
			} else {
				onSeed(uid, spBitAll, "unresolved call", c)
			}
		}
		visitIfaceSlot := func(sl string) {
			if sl == "" {
				return
			}
			if a.isOpenIfaceWorld() || isShared {
				onSeed(uid, spBitAll, "open-world iface call", sl)
			} else if si, ok := slotID[sl]; ok {
				onEdge(slotBase+si, uid, "iface call", sl)
			} else {
				onSeed(uid, spBitAll, "unindexed iface call", sl)
			}
		}
		for _, sl := range fs.IfaceCallSlots {
			visitIfaceSlot(sl)
		}
		for _, pic := range fs.ParamIfaceCalls {
			visitIfaceSlot(pic.SlotKey)
		}
		for _, sk := range fs.IndirectCallSigs {
			if sk == "" {
				continue
			}
			if isNonSuspendingRuntimeSig(fs.Sym, rec.pkgPath, sk) {
				onSeed(uid, spBitSafepoint|spBitPanic, "runtime indirect hook", sk)
				continue
			}
			if !funcSigIdx.enabled || isShared || rec.pkgPath == "runtime" {
				onSeed(uid, spBitAll, "open indirect call", sk)
			} else if gi, ok := sigIdxByKey[sk]; ok {
				onEdge(sigBase+gi, uid, "indirect call", sk)
			} else {
				onSeed(uid, spBitAll, "open indirect call", sk)
			}
		}
	}
}

func (a *analyzeState) solveSafepointAndPanic(
	reachFuncs []funcRecord,
	funcID map[string]int,
	calledSlots []string,
	slotID map[string]int,
	slotDelegIDs [][]int,
	funcSigIdx closedFuncSigIndex,
	sigIdxByKey map[string]int,
) []uint8 {
	total := len(reachFuncs) + len(calledSlots) + len(funcSigIdx.sigs)
	bits := make([]uint8, total)
	pairs := make([]revEdgePair, 0, total*2)

	a.walkSafepointGraph(
		reachFuncs, funcID, calledSlots, slotID, slotDelegIDs, funcSigIdx, sigIdxByKey,
		func(nid int, b uint8, _, _ string) { bits[nid] |= b },
		func(src, dst int, _, _ string) {
			pairs = append(pairs, revEdgePair{src: int32(src), dst: int32(dst)})
		},
	)

	csr := buildRevCSR(total, pairs)
	queue := make([]int, 0, total)
	inQueue := make([]bool, total)
	for id := range total {
		if bits[id] != 0 {
			inQueue[id] = true
			queue = append(queue, id)
		}
	}
	for head := 0; head < len(queue); head++ {
		nid := queue[head]
		inQueue[nid] = false
		nb := bits[nid]
		for _, p32 := range csr.parents(nid) {
			parent := int(p32)
			if merged := bits[parent] | nb; merged != bits[parent] {
				bits[parent] = merged
				if !inQueue[parent] {
					inQueue[parent] = true
					queue = append(queue, parent)
				}
			}
		}
	}
	return bits
}
