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
	if !a.opts.PluginHostOpenWorld {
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

	// Single-authority call-target and parametric call-site resolution view
	// shared across MayAtomic, Safepoint/Panic/Recover/Alloc (with provenance),
	// MaySuspend, and publishParametricFacts.
	cr := a.newCallResolution(reachFuncs, funcID, calledSlots, slotID, slotDelegIDs, funcSigIdx, sigIdxByKey, escRes)

	// 1. Solve whole-program parametric atomic-operation reachability to resolve
	//    LoopsNoSuspendIfNoAtomicCall and LoopExitParamMask without
	//    misclassifying wrapped atomic spins or poisoning non-atomic helpers.
	loopsNoSusp := a.solveLoopsNoSuspend(cr)

	// 2. Solve MaySafepoint, MayPanic, MayRecover, and MayAlloc over the shared
	//    callResolution view (recording attr/diag provenance in the same pass).
	spRes := a.solveSafepointAndPanic(cr)

	// 3. Solve parametric and closure-factory MaySuspend fixed point.
	suspRes := a.solveParametricEffect(effectModeSuspend, cr, loopsNoSusp)

	for si, sl := range calledSlots {
		a.slotMaySusp[sl] = suspRes.slotMay[si]
		a.slotSPBits[sl] = spRes.slotBits[si]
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
			if !ok || spRes.funcBits[tid]&spBitPanic != 0 {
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
		if spRes.sigBits[gi]&spBitPanic == 0 && !scopedSigPanic[sk] {
			if a.pf.funcSigNoPanic == nil {
				a.pf.funcSigNoPanic = make(map[string]bool)
			}
			a.pf.funcSigNoPanic[sk] = true
		}
	}

	for uid, rec := range reachFuncs {
		fs := rec.fs
		ms := suspRes.may[uid]
		b := spRes.funcBits[uid]
		sp := b&spBitSafepoint != 0 || ms
		pureLeaf := !sp && (fs.IsLocallyPureLeaf() || isPureStdIntrinsic(fs.Sym) || (fs.IsDecl && isArchSIMDIntrinsic(fs.Sym)))
		a.pf.funcs[fs.Sym] = FuncFacts{
			reachable:         true,
			maySuspend:        ms,
			maySafepoint:      sp,
			mayPanic:          b&spBitPanic != 0,
			mayNilFault:       b&spBitNilFault != 0,
			mayRecover:        b&spBitRecover != 0,
			mayAlloc:          b&spBitAlloc != 0,
			noNormalSafepoint: pureLeaf,
			baseMaySuspend:    suspRes.base[uid],
			paramSuspendMask:  suspRes.paramMask[uid],
			paramCount:        fs.ParamCount,
			escape:            escRes.summaryFor(uid, fs.Escape),
		}
	}
	a.publishParametricFacts(cr, suspRes)
}

// computeValidImmutableGlobals determines which defining-package ImmutableGlobals
// candidates remain genuinely immutable across the entire reachable program.
// Any reachable function in any package writing or taking an escaping address
// of an unexported global (including generic instantiations and //go:linkname),
// or any assembly reference, disqualifies that global.
func (a *analyzeState) computeValidImmutableGlobals(reachFuncs []funcRecord) map[string]goir.ImmutableGlobalBinding {
	if a.opts.PluginHostOpenWorld || a.anyMissingReach {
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
			if !initReach && b.Kind == goir.ImmutableGlobalFactory {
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
	spBitNilFault
	spNumBits = 5
	spBitAll  = spBitSafepoint | spBitPanic | spBitRecover | spBitAlloc | spBitNilFault
)

type safepointResult struct {
	funcBits []uint8
	slotBits []uint8
	sigBits  []uint8
}

type safepointSolver struct {
	cr            *callResolution
	baseBits      []uint8
	actualArgBits [][spNumBits]uint64
	totalBits     []uint8
	slotBits      []uint8
	sigBits       []uint8
	prov          *attrTraceRecorder
}

func (a *analyzeState) solveSafepointAndPanic(cr *callResolution) safepointResult {
	numFuncs := len(cr.reachFuncs)
	s := &safepointSolver{
		cr:            cr,
		baseBits:      make([]uint8, numFuncs),
		actualArgBits: make([][spNumBits]uint64, numFuncs),
		totalBits:     make([]uint8, numFuncs),
		slotBits:      make([]uint8, len(cr.calledSlots)),
		sigBits:       make([]uint8, len(cr.funcSigIdx.sigs)),
	}
	if a.attrTrace != nil {
		s.prov = newAttrTraceRecorder(numFuncs)
	}
	s.initSeeds()
	s.runFixpoint()
	if s.prov != nil {
		s.prov.finish(a.attrTrace)
	}
	return safepointResult{
		funcBits: s.totalBits,
		slotBits: s.slotBits,
		sigBits:  s.sigBits,
	}
}

func (s *safepointSolver) addBase(uid int, bits uint8, tag, detail, nextNode string) bool {
	if bits == 0 {
		return false
	}
	added := bits &^ s.baseBits[uid]
	if added == 0 {
		return false
	}
	s.baseBits[uid] |= added
	if s.prov != nil {
		s.prov.recordNode("fn:"+s.cr.reachFuncs[uid].fs.Sym, added, formatAttrReason(tag, detail), nextNode)
	}
	return true
}

func (s *safepointSolver) addSlotBits(si int, bits uint8, tag, detail, nextNode string) bool {
	if bits == 0 {
		return false
	}
	added := bits &^ s.slotBits[si]
	if added == 0 {
		return false
	}
	s.slotBits[si] |= added
	if s.prov != nil {
		s.prov.recordNode("slot:"+s.cr.calledSlots[si], added, formatAttrReason(tag, detail), nextNode)
	}
	return true
}

func (s *safepointSolver) addSigBits(gi int, bits uint8, tag, detail, nextNode string) bool {
	if bits == 0 {
		return false
	}
	added := bits &^ s.sigBits[gi]
	if added == 0 {
		return false
	}
	s.sigBits[gi] |= added
	if s.prov != nil {
		s.prov.recordNode("sig:"+s.cr.funcSigIdx.sigs[gi], added, formatAttrReason(tag, detail), nextNode)
	}
	return true
}

func (s *safepointSolver) addActualArg(uid int, pIdx uint8, bits uint8, tag, detail, nextNode string) bool {
	if bits == 0 || pIdx >= 64 {
		return false
	}
	pBit := uint64(1) << pIdx
	var added uint8
	for i := range spNumBits {
		mask := uint8(1) << i
		if bits&mask != 0 && s.actualArgBits[uid][i]&pBit == 0 {
			s.actualArgBits[uid][i] |= pBit
			added |= mask
		}
	}
	if added == 0 {
		return false
	}
	if s.prov != nil {
		s.prov.recordArg(uid, pIdx, added, formatAttrReason(tag, detail), nextNode)
	}
	return true
}

func (s *safepointSolver) forwardActualArg(srcUID int, srcParam uint8, dstUID int, dstParam uint8) bool {
	if srcParam >= 64 || dstParam >= 64 {
		return false
	}
	srcBit := uint64(1) << srcParam
	dstBit := uint64(1) << dstParam
	var added uint8
	for i := range spNumBits {
		if s.actualArgBits[srcUID][i]&srcBit != 0 && s.actualArgBits[dstUID][i]&dstBit == 0 {
			s.actualArgBits[dstUID][i] |= dstBit
			added |= uint8(1) << i
		}
	}
	if added == 0 {
		return false
	}
	if s.prov != nil {
		s.prov.forwardArg(srcUID, srcParam, dstUID, dstParam, added)
	}
	return true
}

func (s *safepointSolver) maskBits(uid int, mask uint64) uint8 {
	if mask == 0 {
		return 0
	}
	var out uint8
	for i := range spNumBits {
		if mask&s.actualArgBits[uid][i] != 0 {
			out |= uint8(1) << i
		}
	}
	return out
}

func (s *safepointSolver) seedIndirectSig(uid int, sk string) {
	_, kind, reason := s.cr.resolveIndirectSig(uid, sk)
	switch kind {
	case indirectSigRuntimeHook:
		s.addBase(uid, spBitSafepoint|spBitPanic, "runtime indirect hook", sk, "")
	case indirectSigOpen:
		s.addBase(uid, spBitAll, reason, "", "")
	}
}

func (s *safepointSolver) initSeeds() {
	cr := s.cr
	a := cr.a

	for si, sl := range cr.calledSlots {
		if !cr.slotClosedUnderDynIface[si] {
			s.addSlotBits(si, spBitAll, "open-or-shared-iface", sl, "")
			continue
		}
		if a.slotHasEmbeddedDeleg[sl] {
			s.addSlotBits(si, spBitPanic, "embedded interface delegation", "", "")
		} else if a.slotNoDevirt[sl] {
			s.addSlotBits(si, spBitPanic, "promoted embedded deref", "", "")
		}
		targets := a.sortedSlotTargets[sl]
		if len(targets) == 0 && !a.slotHasEmbeddedDeleg[sl] {
			if a.anyMissingReach {
				s.addSlotBits(si, spBitAll, "missing reach summary on empty slot", "", "")
			} else {
				s.addSlotBits(si, spBitPanic|spBitNilFault, "no closed-world concrete target", "", "")
			}
			continue
		}
		for _, tgt := range targets {
			if isValueRecvMethodSym(tgt) {
				// Value-receiver methods invoked through an interface (e.g. boxed *T)
				// run a wrapper thunk that calls runtime.rtPanicWrap on nil *T.
				s.addSlotBits(si, spBitPanic, "value-receiver panicwrap", tgt, "")
			}
		}
		if unres := cr.slotUnresolved[si]; unres != "" {
			s.addSlotBits(si, spBitAll, "unresolved impl", unres, "")
		}
	}

	for gi, sk := range cr.funcSigIdx.sigs {
		if cr.funcSigIdx.unknown[sk] {
			s.addSigBits(gi, spBitAll, "open indirect signature", "", "")
			continue
		}
		if cr.funcSigIdx.mayPanic[sk] {
			s.addSigBits(gi, spBitPanic, "reflect pointer-promoted method", sk, "")
		}
		if len(cr.funcSigIdx.targets[sk]) > 0 {
			s.addSigBits(gi, spBitSafepoint, "indirect function call", "", "")
		}
	}

	for uid, rec := range cr.reachFuncs {
		fs := rec.fs
		if isPureStdIntrinsic(fs.Sym) {
			if isStdIntrinsicMayPanic(fs.Sym) {
				s.addBase(uid, spBitPanic, "std intrinsic trap", "", "")
			}
			s.totalBits[uid] = s.baseBits[uid]
			continue
		}
		if fs.IsDecl && isArchSIMDIntrinsic(fs.Sym) {
			if isArchSIMDMayPanic(fs.Sym) {
				s.addBase(uid, spBitPanic, "SIMD intrinsic trap", "", "")
			}
			s.totalBits[uid] = s.baseBits[uid]
			continue
		}
		pkg := a.pkgByPath[rec.pkgPath]
		if fs.LocalAlloc {
			s.addBase(uid, spBitAlloc, "local heap allocation", "", "")
		}
		if fs.LocalSafepoint {
			s.addBase(uid, spBitSafepoint, "local GC safepoint", "", "")
		} else if fs.LocalSuspend {
			s.addBase(uid, spBitSafepoint, "local suspend point", "", "")
		} else if a.pf.loopPreemptActive && !fs.IsDecl && fs.HasLoop &&
			!fs.SuppressLoopPreempt && !a.pkgSuppressLoopPreempt[rec.pkgPath] {
			s.addBase(uid, spBitSafepoint, "loop preemption poll", "", "")
		}
		if fs.LocalMayPanic {
			s.addBase(uid, spBitPanic, "local panic/trap/check", "", "")
		} else if pkg == nil || pkg.Reach == nil {
			s.addBase(uid, spBitPanic|spBitNilFault, "missing package reach summary", "", "")
		}
		if fs.LocalMayNilFault {
			s.addBase(uid, spBitNilFault, "local implicit nil fault", "", "")
		}
		if fs.LocalRecover {
			s.addBase(uid, spBitRecover, "local recover", "", "")
		}
		if fs.HasIndirectCall {
			s.addBase(uid, spBitAll, "unresolved indirect call", "", "")
		}
		if reason := cr.paramFailReason[uid]; reason != "" {
			s.addBase(uid, spBitAll, reason, "", "")
		}

		for _, c := range fs.DirectCalls {
			if c == "" || isPureStdIntrinsic(c) {
				if isStdIntrinsicMayPanic(c) {
					s.addBase(uid, spBitPanic, "std intrinsic trap", c, "")
				}
				continue
			}
			if goir.IsNoReturnTrapSym(c) {
				s.addBase(uid, spBitSafepoint, "trap call", c, "")
				if goir.IsDirectPanicTrapSym(c) {
					s.addBase(uid, spBitPanic, "direct panic trap", c, "")
				}
				continue
			}
			if _, ok := cr.funcID[c]; !ok {
				if a.shouldDeferMakeMethodVal(rec.pkgPath, fs.Sym, c) {
					s.addBase(uid, spBitPanic, "pruned reflect trap", c, "")
				} else if isArchSIMDIntrinsic(c) {
					if isArchSIMDMayPanic(c) {
						s.addBase(uid, spBitPanic, "SIMD intrinsic trap", c, "")
					}
				} else {
					s.addBase(uid, spBitAll, "unresolved call", c, "")
				}
			}
		}

		sOnly := cr.specialIfaceSlot[uid]
		for _, sl := range fs.IfaceCallSlots {
			if sl == "" || sOnly[sl] {
				continue
			}
			if _, closed, reason := cr.resolveIfaceSlot(uid, sl); !closed {
				s.addBase(uid, spBitAll, reason, "", "")
			}
		}
		for _, gic := range fs.GlobalIfaceCalls {
			rg := cr.resolveGlobalIfaceCall(uid, gic)
			if rg.kind == globalIfaceNil || rg.kind == globalIfaceConcrete {
				continue
			}
			if _, closed, reason := cr.resolveIfaceSlot(uid, rg.slotKey); !closed {
				s.addBase(uid, spBitAll, reason, "", "")
			}
		}
		for _, sk := range fs.IndirectCallSigs {
			if sk == "" {
				continue
			}
			s.seedIndirectSig(uid, sk)
		}
		for _, fc := range fs.FactoryClosureCalls {
			if fres := cr.resolveFactoryCallSite(uid, fc); !fres.resolved {
				s.seedIndirectSig(uid, fres.sigKey)
			}
		}
		for _, gc := range fs.GlobalFuncCalls {
			rg := cr.resolveGlobalFuncCall(uid, gc)
			switch rg.kind {
			case globalFuncNil:
			case globalFuncDirect:
				if _, okC := cr.funcID[rg.targetSym]; !okC && !isPureStdIntrinsic(rg.targetSym) && !isArchSIMDIntrinsic(rg.targetSym) {
					s.addBase(uid, spBitAll, "unresolved call", rg.targetSym, "")
				}
			case globalFuncFactory:
				if fres := cr.resolveFactoryCallSite(uid, rg.factorySite); !fres.resolved {
					s.seedIndirectSig(uid, fres.sigKey)
				}
			case globalFuncSig:
				s.seedIndirectSig(uid, rg.sigKey)
			}
		}
		s.totalBits[uid] = s.baseBits[uid]
	}
}

func (s *safepointSolver) runFixpoint() {
	cr := s.cr
	for changed := true; changed; {
		changed = false

		for si := range cr.calledSlots {
			if s.slotBits[si] == spBitAll {
				continue
			}
			for _, tid := range cr.slotTargetIDs[si] {
				if s.addSlotBits(si, s.totalBits[tid], "impl", cr.reachFuncs[tid].fs.Sym, "fn:"+cr.reachFuncs[tid].fs.Sym) {
					changed = true
				}
			}
			for _, esi := range cr.slotDelegIDs[si] {
				if s.addSlotBits(si, s.slotBits[esi], "delegates to", cr.calledSlots[esi], "slot:"+cr.calledSlots[esi]) {
					changed = true
				}
			}
		}

		for gi, sk := range cr.funcSigIdx.sigs {
			if s.sigBits[gi] == spBitAll || cr.funcSigIdx.unknown[sk] {
				continue
			}
			for _, tid := range cr.funcSigIdx.targets[sk] {
				if s.addSigBits(gi, s.totalBits[tid], "target", cr.reachFuncs[tid].fs.Sym, "fn:"+cr.reachFuncs[tid].fs.Sym) {
					changed = true
				}
			}
		}

		for uid, rec := range cr.reachFuncs {
			if s.stepFunc(uid, rec) {
				changed = true
			}
		}
	}
}

func (s *safepointSolver) stepFunc(uid int, rec funcRecord) bool {
	cr := s.cr
	fs := rec.fs
	if isPureStdIntrinsic(fs.Sym) || (fs.IsDecl && isArchSIMDIntrinsic(fs.Sym)) {
		return false
	}
	changed := false

	if s.baseBits[uid] != spBitAll {
		sOnly := cr.specialIfaceSlot[uid]
		for _, sl := range fs.IfaceCallSlots {
			if sl == "" || sOnly[sl] {
				continue
			}
			if si, closed, _ := cr.resolveIfaceSlot(uid, sl); closed {
				if s.addBase(uid, s.slotBits[si], "iface call", sl, "slot:"+sl) {
					changed = true
				}
			}
		}
		for _, gic := range fs.GlobalIfaceCalls {
			rg := cr.resolveGlobalIfaceCall(uid, gic)
			switch rg.kind {
			case globalIfaceNil:
			case globalIfaceConcrete:
				cr.visitIfaceSlotForRecv(paramIfaceSlotRef{slotKey: rg.slotKey}, rg.concreteRecv,
					func(kind ifaceTargetKind, id int, label, traceKey string) bool {
						switch kind {
						case ifaceTargetFunc, ifaceTargetFuncWrap:
							tb := s.totalBits[id]
							if kind == ifaceTargetFuncWrap {
								tb |= spBitPanic
							}
							if s.addBase(uid, tb, label, "", traceKey) {
								changed = true
							}
						case ifaceTargetSlot:
							if s.addBase(uid, s.slotBits[id], label, "", traceKey) {
								changed = true
							}
						case ifaceTargetUnknown:
							if s.addBase(uid, spBitAll, label, "", "") {
								changed = true
							}
						}
						return true
					})
			case globalIfaceSlot:
				if si, closed, _ := cr.resolveIfaceSlot(uid, rg.slotKey); closed {
					if s.addBase(uid, s.slotBits[si], "iface call", rg.slotKey, "slot:"+rg.slotKey) {
						changed = true
					}
				}
			}
		}
		for _, sk := range fs.IndirectCallSigs {
			if sk == "" {
				continue
			}
			if gi, kind, _ := cr.resolveIndirectSig(uid, sk); kind == indirectSigClosed {
				if s.addBase(uid, s.sigBits[gi], "indirect call", sk, "sig:"+sk) {
					changed = true
				}
			}
		}
		for _, cid := range cr.factoryConflictCalle[uid] {
			csym := cr.reachFuncs[cid].fs.Sym
			if s.addBase(uid, s.totalBits[cid], "calls", csym, "fn:"+csym) {
				changed = true
			}
		}
	}

	peMap := cr.paramMeta.paramEdgeCallees[uid]
	for _, c := range fs.DirectCalls {
		if c == "" || isPureStdIntrinsic(c) || goir.IsNoReturnTrapSym(c) {
			continue
		}
		cid, ok := cr.funcID[c]
		if !ok || peMap[cid] {
			continue
		}
		if s.addBase(uid, s.baseBits[cid], "calls", c, "fn:"+c) {
			changed = true
		}
		if cr.paramMask[cid] != 0 {
			if ch, _ := s.applyCalleeParamArgs(uid, cid, c, goir.ParamCallEdge{Callee: c}); ch {
				changed = true
			}
		}
	}

	stepDirectEdge := func(callee string, e goir.ParamCallEdge) {
		cid, ok := cr.funcID[callee]
		if !ok {
			return
		}
		if s.addBase(uid, s.baseBits[cid], "calls", callee, "fn:"+callee) {
			changed = true
		}
		if cr.paramMask[cid] != 0 {
			if ch, _ := s.applyCalleeParamArgs(uid, cid, callee, e); ch {
				changed = true
			}
		}
		if c1Sym := cr.reachFuncs[cid].fs.FactoryClosureSym; c1Sym != "" {
			if c1ID, okC1 := cr.funcID[c1Sym]; okC1 && cr.factoryOwner[c1ID] == cid {
				if s.feedFactoryArgs(uid, cid, cr.factoryOwnerMask[c1ID], e) {
					changed = true
				}
			}
		}
	}
	for _, e := range fs.ParamCallEdges {
		stepDirectEdge(e.Callee, e)
	}
	for _, fc := range fs.FactoryClosureCalls {
		if s.stepFactoryCallSite(uid, fc) {
			changed = true
		}
	}
	for _, gc := range fs.GlobalFuncCalls {
		rg := cr.resolveGlobalFuncCall(uid, gc)
		switch rg.kind {
		case globalFuncDirect:
			stepDirectEdge(rg.targetSym, rg.callArgs)
		case globalFuncFactory:
			if s.stepFactoryCallSite(uid, rg.factorySite) {
				changed = true
			}
		case globalFuncSig:
			if s.baseBits[uid] != spBitAll {
				if gi, kind, _ := cr.resolveIndirectSig(uid, rg.sigKey); kind == indirectSigClosed {
					if s.addBase(uid, s.sigBits[gi], "indirect call", rg.sigKey, "sig:"+rg.sigKey) {
						changed = true
					}
				}
			}
		}
	}

	if cr.paramMeta.dynCalled[uid] && s.stepDynCalled(uid, fs) {
		changed = true
	}

	b := s.baseBits[uid] | s.maskBits(uid, cr.paramMask[uid])
	oid := cr.factoryOwner[uid]
	if oid >= 0 {
		b |= s.maskBits(oid, cr.factoryOwnerMask[uid])
	}
	if added := b &^ s.totalBits[uid]; added != 0 {
		s.totalBits[uid] |= added
		if s.prov != nil {
			s.recordTotalAdded(uid, added)
		}
		changed = true
	}
	return changed
}
