package ipa

import (
	"slices"

	"github.com/xgo-dev/llgo/internal/goir"
)

const reflectMakeFuncCBSig = "func([]reflect.Value)->([]reflect.Value)"

// bareRecoverMeta holds closed-world metadata used by safepointSolver to
// compute exact MayBareRecover (excluding OpDeferPush edges and tightening
// MakeFunc / Value.Method / UsesDynamicIfaceMethod dynamic dispatch) and
// caller-discharged LocalNilPanicParamMask checks.
type bareRecoverMeta struct {
	closedWorld         bool
	makeFuncCBTargets   []int
	makeFuncCBUnknown   bool
	dynMethodTargets    []int
	dynMethodUnknown    bool
	runtimeOpenIndFuncs []int
	sharedStdIfaceSlots []sharedStdSlotEdge
	methodValTargets    map[string][]int
	methodValUnknown    map[string]bool
	deferOnlyDirect     []map[string]bool
	deferOnlySig        []map[string]bool
	deferOnlyParamMask  []uint64
	nilParamPanic       []uint64
	nonNilDirect        []map[int]uint64
}

type sharedStdSlotEdge struct {
	uid    int
	slotID int
}

func (a *analyzeState) buildBareRecoverMeta(cr *callResolution) *bareRecoverMeta {
	numFuncs := len(cr.reachFuncs)
	m := &bareRecoverMeta{
		closedWorld:        !a.opts.PluginHostOpenWorld && !a.anyMissingReach,
		deferOnlyDirect:    make([]map[string]bool, numFuncs),
		deferOnlySig:       make([]map[string]bool, numFuncs),
		deferOnlyParamMask: make([]uint64, numFuncs),
		nilParamPanic:      make([]uint64, numFuncs),
		nonNilDirect:       make([]map[int]uint64, numFuncs),
	}

	for uid, rec := range cr.reachFuncs {
		fs := rec.fs
		if len(fs.DeferOnlyDirectCalls) > 0 {
			dm := make(map[string]bool, len(fs.DeferOnlyDirectCalls))
			for _, c := range fs.DeferOnlyDirectCalls {
				dm[c] = true
			}
			m.deferOnlyDirect[uid] = dm
		}
		if len(fs.DeferOnlyIndirectSigs) > 0 {
			sm := make(map[string]bool, len(fs.DeferOnlyIndirectSigs))
			for _, sk := range fs.DeferOnlyIndirectSigs {
				sm[sk] = true
			}
			m.deferOnlySig[uid] = sm
		}
		if fs.DeferOnlyParamMask != 0 {
			ifaceMask := uint64(0)
			for pIdx := range cr.paramIface.funcSlots[uid] {
				if pIdx < 64 {
					ifaceMask |= 1 << pIdx
				}
			}
			m.deferOnlyParamMask[uid] = fs.DeferOnlyParamMask &^ ifaceMask
		}
		if !fs.LocalMayPanic && fs.LocalNilPanicParamMask != 0 {
			m.nilParamPanic[uid] = fs.LocalNilPanicParamMask
		}
		if len(fs.NonNilDirectCalls) > 0 {
			nm := make(map[int]uint64, len(fs.NonNilDirectCalls))
			for _, entry := range fs.NonNilDirectCalls {
				if cid, ok := cr.funcID[entry.Callee]; ok {
					nm[cid] = entry.NonNilArgMask
				}
			}
			if len(nm) > 0 {
				m.nonNilDirect[uid] = nm
			}
		}
	}

	if !m.closedWorld {
		return m
	}

	hasMakeFunc := a.funcReachable["reflect.MakeFunc"]
	hasDynIface := a.pf.caps.UsesDynamicIfaceMethod
	hasMethodVal := len(cr.funcSigIdx.methodValSigs) > 0
	for uid, rec := range cr.reachFuncs {
		isRT := rec.pkgPath == "runtime"
		isSh := a.effectiveSharedStd[rec.pkgPath]
		if !isRT && !isSh {
			continue
		}
		fs := rec.fs
		hasOpen := (fs.HasIndirectCall && !fs.DeferOnlyHasIndirectCall) ||
			(cr.paramFailReason[uid] != "" && !isDeferOnlyParamFailFor(fs))
		if !hasOpen {
			for _, sk := range fs.IndirectCallSigs {
				if sk != "" && !m.isDeferOnlySig(uid, sk) {
					if _, kind, _ := cr.resolveIndirectSig(uid, sk); kind == indirectSigOpen {
						hasOpen = true
						break
					}
				}
			}
		}
		if !hasOpen {
			for _, fc := range fs.FactoryClosureCalls {
				if fres := cr.resolveFactoryCallSite(uid, fc); !fres.resolved {
					if _, kind, _ := cr.resolveIndirectSig(uid, fres.sigKey); kind == indirectSigOpen {
						hasOpen = true
						break
					}
				}
			}
		}
		if !hasOpen {
			for _, gc := range fs.GlobalFuncCalls {
				rg := cr.resolveGlobalFuncCall(uid, gc)
				switch rg.kind {
				case globalFuncFactory:
					if fres := cr.resolveFactoryCallSite(uid, rg.factorySite); !fres.resolved {
						if _, kind, _ := cr.resolveIndirectSig(uid, fres.sigKey); kind == indirectSigOpen {
							hasOpen = true
						}
					}
				case globalFuncSig:
					if _, kind, _ := cr.resolveIndirectSig(uid, rg.sigKey); kind == indirectSigOpen {
						hasOpen = true
					}
				}
				if hasOpen {
					break
				}
			}
		}
		if !hasOpen {
			for _, ffc := range cr.paramFieldFuncs.nonParam[uid] {
				if rg := cr.resolveFieldFuncCall(uid, ffc); rg.kind == globalFuncSig {
					if _, kind, _ := cr.resolveIndirectSig(uid, rg.sigKey); kind == indirectSigOpen {
						hasOpen = true
						break
					}
				}
			}
		}
		if hasOpen {
			m.runtimeOpenIndFuncs = append(m.runtimeOpenIndFuncs, uid)
		}
		if isSh {
			addSharedSlot := func(sl string) {
				if sl == "" {
					return
				}
				if si, ok := cr.slotID[sl]; ok {
					m.sharedStdIfaceSlots = append(m.sharedStdIfaceSlots, sharedStdSlotEdge{uid: uid, slotID: si})
				} else if bare := bareSlotKeyOf(sl); bare != sl {
					if si, ok := cr.slotID[bare]; ok {
						m.sharedStdIfaceSlots = append(m.sharedStdIfaceSlots, sharedStdSlotEdge{uid: uid, slotID: si})
					}
				}
			}
			for _, pic := range fs.ParamIfaceCalls {
				addSharedSlot(pic.SlotKey)
			}
			for _, gic := range fs.GlobalIfaceCalls {
				if cr.resolveGlobalIfaceCall(uid, gic).kind != globalIfaceNil {
					addSharedSlot(gic.SlotKey)
				}
			}
		}
	}
	needDynTargets := hasDynIface || len(m.runtimeOpenIndFuncs) > 0
	if !hasMakeFunc && !needDynTargets && !hasMethodVal {
		return m
	}

	seenMF, seenDyn := make(map[int]bool), make(map[int]bool)
	addTarget := func(sym string, seen map[int]bool, dst *[]int, unk *bool) {
		if sym == "" || a.isKnownNoBareRecoverUnindexed(sym) {
			return
		}
		if tid, ok := cr.funcID[sym]; ok {
			if !seen[tid] {
				seen[tid] = true
				*dst = append(*dst, tid)
			}
		} else {
			*unk = true
		}
	}
	recordFuncVal := func(sym, sigKey string) {
		if hasMakeFunc && sigKey == reflectMakeFuncCBSig {
			addTarget(sym, seenMF, &m.makeFuncCBTargets, &m.makeFuncCBUnknown)
		}
		if needDynTargets {
			addTarget(sym, seenDyn, &m.dynMethodTargets, &m.dynMethodUnknown)
		}
	}

	for _, rec := range cr.reachFuncs {
		for _, fvt := range rec.fs.FuncValSigs {
			recordFuncVal(fvt.TargetSym, fvt.SigKey)
		}
		for _, sv := range rec.fs.ScopedFuncValSigs {
			// Callee == "" entries are non-escaping local OpCallIndirect/OpDeferPush
			// targets that never escape into MakeFunc or dynamic interface methods.
			if sv.Callee != "" {
				recordFuncVal(sv.TargetSym, sv.SigKey)
			}
		}
	}
	for _, pkgPath := range a.sortedPkgPaths {
		if !a.pkgReachable[pkgPath] {
			continue
		}
		s := a.pkgByPath[pkgPath]
		if s == nil || s.Reach == nil {
			continue
		}
		for gSym, list := range s.Reach.GlobalFuncValSigs {
			if !a.symReachable[gSym] {
				continue
			}
			for _, fvt := range list {
				recordFuncVal(fvt.TargetSym, fvt.SigKey)
			}
		}
	}

	visTypes, hasVis := a.callGraphVisibleTypes()
	canSynthPtr := a.pf.caps.UsesReflectTypeSynth || a.pf.caps.NeedsTypeLinks
	isRecvVis := func(rk string) bool {
		if !hasVis || visTypes[rk] {
			return true
		}
		return canSynthPtr && len(rk) > 1 && rk[0] == '*' && visTypes[rk[1:]]
	}
	if hasMethodVal {
		m.methodValTargets = make(map[string][]int, len(cr.funcSigIdx.methodValSigs))
		m.methodValUnknown = make(map[string]bool)
	}
	seenMV := make(map[string]map[int]bool)
	for _, pkgPath := range a.sortedPkgPaths {
		s := a.pkgByPath[pkgPath]
		if s == nil {
			continue
		}
		for _, ms := range s.ExportedMethodSigs {
			if !isRecvVis(ms.Receiver) || ms.TargetSym == "" {
				// ms.TargetSym == "" marks embedded-interface method delegation,
				// whose concrete targets are already tracked via slotBits.
				continue
			}
			if hasMakeFunc && (ms.NoRecvSigKey == reflectMakeFuncCBSig || ms.RecvSigKey == reflectMakeFuncCBSig) {
				addTarget(ms.TargetSym, seenMF, &m.makeFuncCBTargets, &m.makeFuncCBUnknown)
			}
			if needDynTargets {
				addTarget(ms.TargetSym, seenDyn, &m.dynMethodTargets, &m.dynMethodUnknown)
			}
			if hasMethodVal && cr.funcSigIdx.methodValSigs[ms.NoRecvSigKey] {
				sk := ms.NoRecvSigKey
				set := seenMV[sk]
				if set == nil {
					set = make(map[int]bool)
					seenMV[sk] = set
				}
				var targets []int
				unk := m.methodValUnknown[sk]
				targets = m.methodValTargets[sk]
				addTarget(ms.TargetSym, set, &targets, &unk)
				m.methodValTargets[sk] = targets
				if unk {
					m.methodValUnknown[sk] = true
				}
			}
		}
	}
	return m
}

func (m *bareRecoverMeta) isDeferOnlyDirect(uid int, callee string) bool {
	if m == nil || uid < 0 || uid >= len(m.deferOnlyDirect) {
		return false
	}
	return m.deferOnlyDirect[uid][callee]
}

func (m *bareRecoverMeta) isDeferOnlySig(uid int, sk string) bool {
	if m == nil || uid < 0 || uid >= len(m.deferOnlySig) {
		return false
	}
	return m.deferOnlySig[uid][sk]
}

func (m *bareRecoverMeta) nonNilMask(uid, cid int) uint64 {
	if m == nil || uid < 0 || uid >= len(m.nonNilDirect) {
		return 0
	}
	return m.nonNilDirect[uid][cid]
}

func (m *bareRecoverMeta) computeDynBareRecover(totalBits []uint8) (makeFuncBareRec, dynMethodBareRec bool) {
	if m == nil || !m.closedWorld {
		return true, true
	}
	makeFuncBareRec = m.makeFuncCBUnknown
	if !makeFuncBareRec {
		for _, tid := range m.makeFuncCBTargets {
			if totalBits[tid]&spBitBareRecover != 0 {
				makeFuncBareRec = true
				break
			}
		}
	}
	dynMethodBareRec = makeFuncBareRec || m.dynMethodUnknown
	if !dynMethodBareRec {
		for _, tid := range m.dynMethodTargets {
			if totalBits[tid]&spBitBareRecover != 0 {
				dynMethodBareRec = true
				break
			}
		}
	}
	return makeFuncBareRec, dynMethodBareRec
}

func (s *safepointSolver) addCallerBase(uid int, deferOnly bool, bits uint8, tag, detail, nextNode string) bool {
	if deferOnly {
		bits &^= spBitBareRecover
	}
	return s.addBase(uid, bits, tag, detail, nextNode)
}

func (s *safepointSolver) unknownDynCallBits(uid int) uint8 {
	if s.bareMeta.closedWorld {
		if _, dynBare := s.bareMeta.computeDynBareRecover(s.totalBits); !dynBare {
			return spBitNonBareAll
		}
	}
	return spBitAll
}

func (s *safepointSolver) unknownIfaceTargetBits(uid int, slotKey string) uint8 {
	if s.bareMeta.closedWorld {
		if si, ok := s.cr.slotID[slotKey]; ok {
			return spBitNonBareAll | (s.slotBits[si] & spBitBareRecover)
		}
		if bare := bareSlotKeyOf(slotKey); bare != slotKey {
			if si, ok := s.cr.slotID[bare]; ok {
				return spBitNonBareAll | (s.slotBits[si] & spBitBareRecover)
			}
		}
		return s.unknownDynCallBits(uid)
	}
	return spBitAll
}

func (s *safepointSolver) seedIfaceSlot(uid int, sl string) {
	if _, closed, reason := s.cr.resolveIfaceSlot(uid, sl); !closed {
		if s.bareMeta.closedWorld {
			if _, ok := s.cr.slotID[sl]; ok {
				s.addBase(uid, spBitNonBareAll, reason, "", "")
				return
			}
		}
		s.addBase(uid, spBitAll, reason, "", "")
	}
}

func (s *safepointSolver) stepIfaceSlot(uid int, sl string) bool {
	if si, closed, _ := s.cr.resolveIfaceSlot(uid, sl); closed {
		return s.addBase(uid, s.slotBits[si], "iface call", sl, "slot:"+sl)
	}
	if s.bareMeta.closedWorld {
		if si, ok := s.cr.slotID[sl]; ok {
			if sb := s.slotBits[si] & spBitBareRecover; sb != 0 {
				return s.addBase(uid, sb, "iface call", sl, "slot:"+sl)
			}
		}
	}
	return false
}

func (s *safepointSolver) isClosedRuntimeOrShared(uid int) bool {
	if !s.bareMeta.closedWorld {
		return false
	}
	pkgPath := s.cr.reachFuncs[uid].pkgPath
	return pkgPath == "runtime" || s.cr.a.effectiveSharedStd[pkgPath]
}

func (s *safepointSolver) stepOpenSlotsAndUnknownSigs() bool {
	cr := s.cr
	makeFuncBareRec, dynMethodBareRec := s.bareMeta.computeDynBareRecover(s.totalBits)
	changed := false

	for si := range cr.calledSlots {
		if s.slotBits[si] == spBitAll {
			continue
		}
		if !cr.slotClosedUnderDynIface[si] {
			if !s.bareMeta.closedWorld {
				continue
			}
			if dynMethodBareRec {
				if s.addSlotBits(si, spBitBareRecover, "dynamic iface bare recover", cr.calledSlots[si], "") {
					changed = true
				}
				continue
			}
			for _, tid := range cr.slotTargetIDs[si] {
				if s.addSlotBits(si, s.totalBits[tid]&spBitBareRecover, "impl", cr.reachFuncs[tid].fs.Sym, "fn:"+cr.reachFuncs[tid].fs.Sym) {
					changed = true
				}
			}
			for _, esi := range cr.slotDelegIDs[si] {
				if s.addSlotBits(si, s.slotBits[esi]&spBitBareRecover, "delegates to", cr.calledSlots[esi], "slot:"+cr.calledSlots[esi]) {
					changed = true
				}
			}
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
		if s.sigBits[gi] == spBitAll {
			continue
		}
		if !cr.funcSigIdx.unknown[sk] {
			for _, tid := range cr.funcSigIdx.targets[sk] {
				if s.addSigBits(gi, s.totalBits[tid], "target", cr.reachFuncs[tid].fs.Sym, "fn:"+cr.reachFuncs[tid].fs.Sym) {
					changed = true
				}
			}
			continue
		}
		if !s.bareMeta.closedWorld || cr.funcSigIdx.externUnknown[sk] {
			continue
		}
		if (cr.funcSigIdx.makeFuncSigs[sk] && makeFuncBareRec) ||
			(cr.funcSigIdx.methodValSigs[sk] && cr.a.pf.caps.UsesDynamicIfaceMethod && dynMethodBareRec) {
			if s.addSigBits(gi, spBitBareRecover, "dynamic reflect bare recover", sk, "") {
				changed = true
			}
			continue
		}
		for _, tid := range cr.funcSigIdx.targets[sk] {
			if s.addSigBits(gi, s.totalBits[tid]&spBitBareRecover, "target", cr.reachFuncs[tid].fs.Sym, "fn:"+cr.reachFuncs[tid].fs.Sym) {
				changed = true
			}
		}
		if cr.funcSigIdx.methodValSigs[sk] {
			for _, tid := range s.bareMeta.methodValTargets[sk] {
				if s.addSigBits(gi, s.totalBits[tid]&spBitBareRecover, "methodval target", cr.reachFuncs[tid].fs.Sym, "fn:"+cr.reachFuncs[tid].fs.Sym) {
					changed = true
				}
			}
		}
	}
	for _, e := range s.bareMeta.sharedStdIfaceSlots {
		if sb := s.slotBits[e.slotID] & spBitBareRecover; sb != 0 {
			if s.addBase(e.uid, sb, "shared std iface bare recover", cr.calledSlots[e.slotID], "slot:"+cr.calledSlots[e.slotID]) {
				changed = true
			}
		}
	}
	if dynMethodBareRec {
		if !s.dynBarePropagated {
			s.dynBarePropagated = true
			changed = true
		}
		for _, uid := range s.bareMeta.runtimeOpenIndFuncs {
			if s.addBase(uid, spBitBareRecover, "runtime indirect bare recover", "", "") {
				changed = true
			}
		}
	}
	return changed
}

func isDeferOnlyParamFailFor(fs *goir.FuncSummary) bool {
	return fs.DeferOnlyParamMask != 0 &&
		fs.ParamCallMask&^fs.DeferOnlyParamMask == 0 &&
		len(fs.ParamIfaceCalls) == 0 &&
		len(fs.GlobalIfaceCalls) == 0 &&
		len(fs.FactoryClosureCalls) == 0 &&
		fs.FactoryOwnerParamMask == 0
}

func (s *safepointSolver) isDeferOnlyParamFail(uid int, fs *goir.FuncSummary) bool {
	return isDeferOnlyParamFailFor(fs)
}

func (s *safepointSolver) untrackedDeferParamMayBareRecover(uid int, fs *goir.FuncSummary, untracked uint64) bool {
	cr := s.cr
	var covered uint64
	for _, ps := range fs.ParamCallSigs {
		if ps.ParamIdx >= 64 {
			continue
		}
		bit := uint64(1) << ps.ParamIdx
		if untracked&bit == 0 {
			continue
		}
		covered |= bit
		if gi, kind, _ := cr.resolveIndirectSig(uid, ps.SigKey); kind == indirectSigClosed {
			if s.sigBits[gi]&spBitBareRecover != 0 {
				return true
			}
		} else if kind == indirectSigOpen && s.unknownDynCallBits(uid)&spBitBareRecover != 0 {
			return true
		}
	}
	return untracked&^covered != 0 && s.unknownDynCallBits(uid)&spBitBareRecover != 0
}

func (s *safepointSolver) computeDeferBareRecover() []bool {
	cr := s.cr
	a := cr.a
	out := make([]bool, len(cr.reachFuncs))
	for uid, rec := range cr.reachFuncs {
		fs := rec.fs
		if !fs.HasDefer || s.totalBits[uid]&spBitBareRecover != 0 {
			continue
		}
		if fs.DeferOnlyHasIndirectCall && s.unknownDynCallBits(uid)&spBitBareRecover != 0 {
			out[uid] = true
			continue
		}
		if fs.DeferOnlyParamMask != 0 {
			tracked := fs.DeferOnlyParamMask & cr.paramMask[uid]
			if tracked != 0 && s.maskBits(uid, tracked)&spBitBareRecover != 0 {
				out[uid] = true
				continue
			}
			if untracked := fs.DeferOnlyParamMask &^ cr.paramMask[uid]; untracked != 0 {
				if s.untrackedDeferParamMayBareRecover(uid, fs, untracked) {
					out[uid] = true
					continue
				}
			}
		}
		found := false
		for _, c := range fs.DeferOnlyDirectCalls {
			if cid, ok := cr.funcID[c]; ok {
				if s.totalBits[cid]&spBitBareRecover != 0 {
					found = true
					break
				}
			} else if !a.isKnownNoBareRecoverUnindexed(c) {
				found = true
				break
			}
		}
		if !found {
			for _, sk := range fs.DeferOnlyIndirectSigs {
				gi, kind, _ := cr.resolveIndirectSig(uid, sk)
				if kind == indirectSigClosed {
					if s.sigBits[gi]&spBitBareRecover != 0 {
						found = true
						break
					}
				} else if kind == indirectSigOpen && s.unknownDynCallBits(uid)&spBitBareRecover != 0 {
					found = true
					break
				}
			}
		}
		out[uid] = found
	}
	return out
}

func (s *safepointSolver) propagateDirectCallee(uid, cid int, callee string, deferOnly bool) bool {
	bits := s.baseBits[cid]
	if npm := s.bareMeta.nilParamPanic[cid]; npm != 0 && npm&^s.bareMeta.nonNilMask(uid, cid) != 0 {
		bits |= spBitPanic
	}
	return s.addCallerBase(uid, deferOnly, bits, "calls", callee, "fn:"+callee)
}

func mergeSummaryCalleeFacts(ff *FuncFacts, cf FuncFacts, deferOnly bool) bool {
	bare := cf.mayBareRecover && !deferOnly
	deferBare := cf.mayBareRecover && deferOnly
	changed := (!ff.maySuspend && cf.maySuspend) ||
		(!ff.maySafepoint && (cf.maySafepoint || cf.maySuspend)) ||
		(!ff.mayPanic && cf.mayPanic) ||
		(!ff.mayRecover && cf.mayRecover) ||
		(!ff.mayBareRecover && bare) ||
		(!ff.deferBareRecover && deferBare) ||
		(!ff.mayNilFault && cf.mayNilFault)
	ff.maySuspend = ff.maySuspend || cf.maySuspend
	ff.maySafepoint = ff.maySafepoint || cf.maySafepoint || cf.maySuspend
	ff.mayPanic = ff.mayPanic || cf.mayPanic
	ff.mayRecover = ff.mayRecover || cf.mayRecover
	ff.mayBareRecover = ff.mayBareRecover || bare
	ff.deferBareRecover = ff.deferBareRecover || deferBare
	ff.mayNilFault = ff.mayNilFault || cf.mayNilFault
	return changed
}

func seedLocalMayBareRecover(
	fs goir.FuncSummary,
	pkgPath string,
	isShared bool,
	opts PlanOptions,
	unresolvedIfaceConservative bool,
) bool {
	if fs.LocalBareRecover {
		return true
	}
	if fs.HasIndirectCall && !fs.DeferOnlyHasIndirectCall {
		return true
	}
	if fs.ParamCallMask&^fs.DeferOnlyParamMask != 0 ||
		len(fs.ParamIfaceCalls) > 0 ||
		len(fs.FactoryClosureCalls) > 0 ||
		fs.FactoryOwnerParamMask != 0 ||
		len(fs.GlobalFuncCalls) > 0 ||
		len(fs.FieldFuncCalls) > 0 {
		return true
	}
	openIface := unresolvedIfaceConservative || opts.PluginHostOpenWorld || isShared
	if (len(fs.IfaceCallSlots) > 0 || len(fs.GlobalIfaceCalls) > 0) && openIface {
		return true
	}
	if openIface || pkgPath == "runtime" {
		for _, sk := range fs.IndirectCallSigs {
			if sk != "" && !slices.Contains(fs.DeferOnlyIndirectSigs, sk) {
				return true
			}
		}
	}
	return false
}

func (a *analyzeState) isKnownNoBareRecoverUnindexed(sym string) bool {
	if isPureStdIntrinsic(sym) || isArchSIMDIntrinsic(sym) || goir.IsNoReturnTrapSym(sym) {
		return true
	}
	if rec, exists := a.funcBySym[sym]; exists {
		return !a.funcReachable[sym] || rec.fs.IsDecl
	}
	return false
}

func (idx *closedFuncSigIndex) markUnknownSig(sk string, isMakeFunc, isMethodVal bool) {
	idx.unknown[sk] = true
	if idx.makeFuncUnknown == nil {
		idx.makeFuncUnknown = make(map[string]bool)
	}
	idx.makeFuncUnknown[sk] = true
	if isMakeFunc {
		if idx.makeFuncSigs == nil {
			idx.makeFuncSigs = make(map[string]bool)
		}
		idx.makeFuncSigs[sk] = true
		return
	}
	if isMethodVal {
		if idx.methodValSigs == nil {
			idx.methodValSigs = make(map[string]bool)
		}
		idx.methodValSigs[sk] = true
		return
	}
	if idx.externUnknown == nil {
		idx.externUnknown = make(map[string]bool)
	}
	idx.externUnknown[sk] = true
}

func (s *safepointSolver) seedSlotsAndSigs() {
	cr := s.cr
	a := cr.a
	for si, sl := range cr.calledSlots {
		if !cr.slotClosedUnderDynIface[si] {
			if !s.bareMeta.closedWorld {
				s.addSlotBits(si, spBitAll, "open-or-shared-iface", sl, "")
			} else {
				s.addSlotBits(si, spBitNonBareAll, "open-or-shared-iface", sl, "")
				if unres := cr.slotUnresolved[si]; unres != "" && !a.isKnownNoBareRecoverUnindexed(unres) {
					s.addSlotBits(si, spBitBareRecover, "unresolved impl", unres, "")
				}
			}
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
				s.addSlotBits(si, spBitPanic, "value-receiver panicwrap", tgt, "")
			}
		}
		if unres := cr.slotUnresolved[si]; unres != "" {
			s.addSlotBits(si, spBitAll, "unresolved impl", unres, "")
		}
	}

	for gi, sk := range cr.funcSigIdx.sigs {
		if cr.funcSigIdx.unknown[sk] {
			if !s.bareMeta.closedWorld || cr.funcSigIdx.externUnknown[sk] {
				s.addSigBits(gi, spBitAll, "open indirect signature", "", "")
			} else {
				s.addSigBits(gi, spBitNonBareAll, "open indirect signature", "", "")
				if s.bareMeta.methodValUnknown[sk] {
					s.addSigBits(gi, spBitBareRecover, "unresolved methodval", sk, "")
				}
			}
			continue
		}
		if cr.funcSigIdx.mayPanic[sk] {
			s.addSigBits(gi, spBitPanic, "reflect pointer-promoted method", sk, "")
		}
		if len(cr.funcSigIdx.targets[sk]) > 0 {
			s.addSigBits(gi, spBitSafepoint, "indirect function call", "", "")
		}
	}
}
