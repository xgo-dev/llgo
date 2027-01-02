package ipa

import (
	"slices"

	"github.com/xgo-dev/llgo/internal/goir"
)

func (s *safepointSolver) stepDynCalled(uid int, fs *goir.FuncSummary) bool {
	cr := s.cr
	changed := false
	uIfaceMap := cr.paramIface.funcSlots[uid]
	uFieldMap := cr.paramFieldFuncs.funcFields[uid]
	if mask := cr.paramMask[uid]; mask != 0 {
		for k := uint8(0); mask != 0 && k < 64; k++ {
			bit := uint64(1) << k
			if mask&bit == 0 {
				continue
			}
			mask &^= bit
			if slots := uIfaceMap[k]; len(slots) > 0 {
				for _, ref := range slots {
					if si, okS := cr.slotID[ref.slotKey]; okS {
						if s.addActualArg(uid, k, s.slotBits[si], "iface call", ref.slotKey, "slot:"+ref.slotKey) {
							changed = true
						}
					} else if s.addActualArg(uid, k, s.unknownIfaceTargetBits(uid, ref.slotKey), "unindexed iface call", ref.slotKey, "") {
						changed = true
					}
				}
			}
			if refs := uFieldMap[k]; len(refs) > 0 {
				if s.stepDynCalledFieldFuncs(uid, k, refs) {
					changed = true
				}
			}
			if cr.paramDirectFuncMask[uid]&bit == 0 {
				continue
			}
			if gi, sk, closed := cr.resolveParamSig(uid, k); closed {
				if s.addActualArg(uid, k, s.sigBits[gi], "indirect call", sk, "sig:"+sk) {
					changed = true
				}
			} else if s.addActualArg(uid, k, s.unknownDynCallBits(uid), "calls callback parameter", "", "") {
				changed = true
			}
		}
	}
	if fs.FactoryClosureSym != "" && fs.FactoryClosureParamMask != 0 {
		fMask := fs.FactoryClosureParamMask
		for k := uint8(0); fMask != 0 && k < 64; k++ {
			bit := uint64(1) << k
			if fMask&bit == 0 {
				continue
			}
			fMask &^= bit
			if gi, sk, closed := cr.resolveParamSig(uid, k); closed {
				if s.addActualArg(uid, k, s.sigBits[gi], "indirect call", sk, "sig:"+sk) {
					changed = true
				}
			} else if s.addActualArg(uid, k, s.unknownDynCallBits(uid), "calls factory closure", "", "") {
				changed = true
			}
		}
	}
	return changed
}

func (s *safepointSolver) recordTotalAdded(uid int, added uint8) {
	cr := s.cr
	oid := cr.factoryOwner[uid]
	for i := range spNumBits {
		bit := uint8(1) << i
		if bit == spBitNilFault || added&bit == 0 || s.baseBits[uid]&bit != 0 {
			continue
		}
		pm := cr.paramMask[uid]
		if bit == spBitBareRecover {
			pm &^= s.bareMeta.deferOnlyParamMask[uid]
		}
		if hit := pm & s.actualArgBits[uid][i]; hit != 0 {
			for k := uint8(0); k < 64; k++ {
				if hit&(uint64(1)<<k) != 0 {
					s.prov.recordParamEffect(cr, uid, k, bit)
					break
				}
			}
			continue
		}
		if oid >= 0 {
			if hit := cr.factoryOwnerMask[uid] & s.actualArgBits[oid][i]; hit != 0 {
				for k := uint8(0); k < 64; k++ {
					if hit&(uint64(1)<<k) != 0 {
						s.prov.recordFactoryEffect(cr, uid, oid, k, bit)
						break
					}
				}
			}
		}
	}
}

func (s *safepointSolver) applyCalleeParamArgs(uid, cid int, calleeLabel string, args goir.ParamCallEdge, deferOnly bool) (bool, uint8) {
	cr := s.cr
	changed := false
	var effBits uint8
	cIfaceMap := cr.paramIface.funcSlots[cid]
	cFieldMap := cr.paramFieldFuncs.funcFields[cid]
	for mask := cr.paramMask[cid]; mask != 0; {
		for j := uint8(0); mask != 0 && j < 64; j++ {
			bit := uint64(1) << j
			if mask&bit == 0 {
				continue
			}
			mask &^= bit
			if ifaceSlots := cIfaceMap[j]; len(ifaceSlots) > 0 {
				ch, eb := s.applyCalleeIfaceArg(uid, cid, j, args, ifaceSlots, deferOnly)
				if ch {
					changed = true
				}
				effBits |= eb
			}
			if fieldRefs := cFieldMap[j]; len(fieldRefs) > 0 {
				ch, eb := s.applyCalleeFieldFuncArgs(uid, cid, j, args, fieldRefs, deferOnly)
				if ch {
					changed = true
				}
				effBits |= eb
			}
			if cr.paramDirectFuncMask[cid]&bit == 0 {
				continue
			}
			ch, eb := s.applyCalleeFuncArg(uid, cid, calleeLabel, j, args, deferOnly)
			if ch {
				changed = true
			}
			effBits |= eb
		}
	}
	return changed, effBits
}

func (s *safepointSolver) applyCalleeIfaceArg(uid, cid int, j uint8, args goir.ParamCallEdge, ifaceSlots []paramIfaceSlotRef, deferOnly bool) (bool, uint8) {
	cr := s.cr
	changed := false
	var effBits uint8
	fallbackSlot := func(ref paramIfaceSlotRef) {
		if si, okS := cr.slotID[ref.slotKey]; okS {
			sb := s.slotBits[si]
			effBits |= sb
			if s.addActualArg(cid, j, sb, "iface call", ref.slotKey, "slot:"+ref.slotKey) {
				changed = true
			}
			if s.addCallerBase(uid, deferOnly, sb, "iface call", ref.slotKey, "slot:"+ref.slotKey) {
				changed = true
			}
		} else {
			ub := s.unknownIfaceTargetBits(uid, ref.slotKey)
			effBits |= ub
			if s.addActualArg(cid, j, ub, "unindexed iface call", ref.slotKey, "") {
				changed = true
			}
			if s.addCallerBase(uid, deferOnly, ub, "unindexed iface call", ref.slotKey, "") {
				changed = true
			}
		}
	}

	for _, ref := range ifaceSlots {
		if !cr.paramMeta.paramSlotSound(cid, j, ref.viaSliceElem, ref.fieldIdxPlus1) {
			fallbackSlot(ref)
			continue
		}
		if ia, hasIface := findIfaceArg(args.IfaceArgs, j, ref.fieldIdxPlus1); hasIface {
			cr.visitIfaceArgTargets(ref, ia, func(kind ifaceTargetKind, id int, label, traceKey string) bool {
				switch kind {
				case ifaceTargetFunc, ifaceTargetFuncWrap:
					tb := s.totalBits[id]
					if kind == ifaceTargetFuncWrap {
						tb |= spBitPanic
					}
					effBits |= tb
					if s.addActualArg(cid, j, tb, label, "", traceKey) {
						changed = true
					}
					if s.addCallerBase(uid, deferOnly, tb, label, "", traceKey) {
						changed = true
					}
				case ifaceTargetSlot:
					sb := s.slotBits[id]
					effBits |= sb
					if s.addActualArg(cid, j, sb, label, "", traceKey) {
						changed = true
					}
					if s.addCallerBase(uid, deferOnly, sb, label, "", traceKey) {
						changed = true
					}
				case ifaceTargetUnknown:
					ub := s.unknownIfaceTargetBits(uid, ref.slotKey)
					effBits |= ub
					if s.addActualArg(cid, j, ub, label, "", "") {
						changed = true
					}
					if s.addCallerBase(uid, deferOnly, ub, label, "", "") {
						changed = true
					}
				}
				return true
			})
			continue
		}
		if pf, hasFwd := findForwardParam(args.ForwardParams, j, ref.fieldIdxPlus1); hasFwd {
			effBits |= s.maskBits(uid, uint64(1)<<pf.CallerParam)
			if s.forwardActualArg(uid, pf.CallerParam, cid, j) {
				changed = true
			}
			continue
		}
		fallbackSlot(ref)
	}
	return changed, effBits
}

func (s *safepointSolver) applyCalleeFuncArg(uid, cid int, calleeLabel string, j uint8, args goir.ParamCallEdge, deferOnly bool) (bool, uint8) {
	cr := s.cr
	changed := false
	arg := cr.resolveFuncArg(cid, j, args)
	switch arg.kind {
	case funcArgStaticNil:
		return false, 0
	case funcArgStaticUnknown:
		if s.addActualArg(cid, j, spBitAll, "unknown callback", arg.targetSym, "") {
			changed = true
		}
		if s.addCallerBase(uid, deferOnly, spBitAll, "unknown callback", arg.targetSym, "") {
			changed = true
		}
		return changed, spBitAll
	case funcArgStaticFunc:
		tid := arg.tid
		if cr.paramMask[tid] != 0 && cr.factoryOwner[tid] < 0 {
			if sites, complete := cr.paramMeta.paramInvokeComplete(cid, j); complete {
				effBits := s.baseBits[tid]
				if s.bareMeta.nilParamPanic[tid] != 0 {
					effBits |= spBitPanic
				}
				if s.addActualArg(cid, j, effBits, "cb", arg.targetSym, "fn:"+arg.targetSym) {
					changed = true
				}
				if s.addCallerBase(uid, deferOnly, effBits, "cb", arg.targetSym, "fn:"+arg.targetSym) {
					changed = true
				}
				for _, site := range sites {
					ch, sb := s.applyCalleeParamArgs(uid, tid, arg.targetSym, site.callArgs, deferOnly)
					if ch {
						changed = true
					}
					if sb != 0 {
						effBits |= sb
						if s.addActualArg(cid, j, sb, "cb", arg.targetSym, "fn:"+arg.targetSym) {
							changed = true
						}
					}
				}
				return changed, effBits
			}
		}
		if s.addActualArg(cid, j, s.totalBits[tid], "cb", arg.targetSym, "fn:"+arg.targetSym) {
			changed = true
		}
		nonFactory := s.baseBits[tid] | s.maskBits(tid, cr.paramMask[tid])
		if s.bareMeta.nilParamPanic[tid] != 0 {
			nonFactory |= spBitPanic
		}
		if s.addCallerBase(uid, deferOnly, nonFactory, "cb", arg.targetSym, "fn:"+arg.targetSym) {
			changed = true
		}
		return changed, s.totalBits[tid]
	case funcArgForward:
		eb := s.maskBits(uid, uint64(1)<<arg.callerParam)
		if s.forwardActualArg(uid, arg.callerParam, cid, j) {
			changed = true
		}
		return changed, eb
	case funcArgSig:
		if arg.sigClosed {
			sb := s.sigBits[arg.sigID]
			if s.addActualArg(cid, j, sb, "indirect call", arg.sigKey, "sig:"+arg.sigKey) {
				changed = true
			}
			if s.addCallerBase(uid, deferOnly, sb, "indirect call", arg.sigKey, "sig:"+arg.sigKey) {
				changed = true
			}
			return changed, sb
		}
		ub := s.unknownDynCallBits(uid)
		if s.addActualArg(cid, j, ub, "dynamic callback", calleeLabel, "") {
			changed = true
		}
		if s.addCallerBase(uid, deferOnly, ub, "dynamic callback", calleeLabel, "") {
			changed = true
		}
		return changed, ub
	}
	return false, 0
}

func (s *safepointSolver) feedFactoryArgs(uid, cid int, fMask uint64, e goir.ParamCallEdge) bool {
	cr := s.cr
	changed := false
	for j := uint8(0); fMask != 0 && j < 64; j++ {
		bit := uint64(1) << j
		if fMask&bit == 0 {
			continue
		}
		fMask &^= bit
		arg := cr.resolveFuncArg(cid, j, e)
		switch arg.kind {
		case funcArgStaticNil:
		case funcArgStaticUnknown:
			if s.addActualArg(cid, j, spBitAll, "unknown factory callback", arg.targetSym, "") {
				changed = true
			}
		case funcArgStaticFunc:
			if s.addActualArg(cid, j, s.totalBits[arg.tid], "factory-cb", arg.targetSym, "fn:"+arg.targetSym) {
				changed = true
			}
		case funcArgForward:
			if cr.paramMask[uid]&(uint64(1)<<arg.callerParam) != 0 {
				if s.forwardActualArg(uid, arg.callerParam, cid, j) {
					changed = true
				}
			} else if gi, sk, closed := cr.resolveParamSig(cid, j); closed {
				if s.addActualArg(cid, j, s.sigBits[gi], "indirect call", sk, "sig:"+sk) {
					changed = true
				}
			} else if s.addActualArg(cid, j, s.unknownDynCallBits(uid), "dynamic factory callback", cr.reachFuncs[cid].fs.Sym, "") {
				changed = true
			}
		case funcArgSig:
			if arg.sigClosed {
				if s.addActualArg(cid, j, s.sigBits[arg.sigID], "indirect call", arg.sigKey, "sig:"+arg.sigKey) {
					changed = true
				}
			} else if s.addActualArg(cid, j, s.unknownDynCallBits(uid), "dynamic factory callback", cr.reachFuncs[cid].fs.Sym, "") {
				changed = true
			}
		}
	}
	return changed
}

func (s *safepointSolver) stepFactoryCallSite(uid int, fc goir.FactoryCallSite) bool {
	cr := s.cr
	changed := false
	res := cr.resolveFactoryCallSite(uid, fc)
	if !res.resolved {
		if s.baseBits[uid] != spBitAll {
			if gi, kind, _ := cr.resolveIndirectSig(uid, res.sigKey); kind == indirectSigClosed {
				if s.addBase(uid, s.sigBits[gi], "indirect call", res.sigKey, "sig:"+res.sigKey) {
					changed = true
				}
			}
		}
		return changed
	}
	c1Base := s.baseBits[res.c1ID]
	if s.bareMeta.nilParamPanic[res.c1ID] != 0 {
		c1Base |= spBitPanic
	}
	if s.addBase(uid, c1Base, "factory closure", res.c1Sym, "fn:"+res.c1Sym) {
		changed = true
	}
	if cr.factoryOwner[res.c1ID] == res.fid {
		fMask := cr.factoryOwnerMask[res.c1ID]
		for j := uint8(0); fMask != 0 && j < 64; j++ {
			bit := uint64(1) << j
			if fMask&bit == 0 {
				continue
			}
			fMask &^= bit
			arg := cr.resolveFuncArg(res.fid, j, fc.FactoryEdge)
			switch arg.kind {
			case funcArgStaticNil:
			case funcArgStaticUnknown:
				if s.addBase(uid, spBitAll, "unknown factory callback", arg.targetSym, "") {
					changed = true
				}
			case funcArgStaticFunc:
				if s.addBase(uid, s.totalBits[arg.tid], "factory-cb", arg.targetSym, "fn:"+arg.targetSym) {
					changed = true
				}
			case funcArgForward:
				if s.forwardActualArg(uid, arg.callerParam, res.fid, j) {
					changed = true
				}
			case funcArgSig:
				if arg.sigClosed {
					if s.addBase(uid, s.sigBits[arg.sigID], "indirect call", arg.sigKey, "sig:"+arg.sigKey) {
						changed = true
					}
				} else if s.addBase(uid, s.unknownDynCallBits(uid), "dynamic factory callback", fc.FactoryEdge.Callee, "") {
					changed = true
				}
			}
		}
	} else if cr.factoryOwner[res.c1ID] >= 0 {
		if s.addBase(uid, s.totalBits[res.c1ID], "factory closure", res.c1Sym, "fn:"+res.c1Sym) {
			changed = true
		}
	}
	if cr.paramMask[res.c1ID] != 0 {
		if ch, _ := s.applyCalleeParamArgs(uid, res.c1ID, res.c1Sym, fc.CallArgs, false); ch {
			changed = true
		}
	}
	return changed
}

// publishParametricFacts exports the minimal parametric interface/factory/invoke
// metadata needed by ipa.ValueMaySuspend so coro call-site classification
// matches IPA's parametric MaySuspend solver identically.
func (a *analyzeState) publishParametricFacts(cr *callResolution, suspRes parametricEffectResult) {
	if a.opts.PluginHostOpenWorld || a.anyMissingReach {
		return
	}
	neededSuspSlots := make(map[string]bool)
	for uid, rec := range cr.reachFuncs {
		fs := rec.fs
		if a.effectiveSharedStd[rec.pkgPath] {
			continue
		}
		if fs.FactoryClosureSym != "" && fs.FactoryClosureParamMask == 0 {
			if c1ID, ok := cr.funcID[fs.FactoryClosureSym]; ok && !suspRes.base[c1ID] {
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
		if slotMap := cr.paramIface.funcSlots[uid]; len(slotMap) > 0 {
			var list []ParamIfaceSlotFact
			for pIdx, refs := range slotMap {
				if suspRes.paramMask[uid]&(uint64(1)<<pIdx) == 0 {
					continue
				}
				allSound := true
				for _, ref := range refs {
					if !cr.paramMeta.paramSlotSound(uid, pIdx, ref.viaSliceElem, ref.fieldIdxPlus1) {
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
					if si, ok := cr.slotID[ref.slotKey]; ok && suspRes.slotMay[si] {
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
			if len(cr.paramIface.funcSlots[uid][pIdx]) > 0 {
				continue
			}
			sites, complete := cr.paramMeta.paramInvokeComplete(uid, pIdx)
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
					sym, ok := cr.paramMeta.resolveStaticSym(sa)
					if !ok {
						allPure = false
						break
					}
					if sym == "" {
						continue
					}
					if tid, okT := cr.funcID[sym]; !okT || suspRes.may[tid] {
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
		var safeRecvs []string
		ref := paramIfaceSlotRef{slotKey: sl, viaTypeAssert: true}
		refDirect := paramIfaceSlotRef{slotKey: sl, viaTypeAssert: false}
		for recv := range a.liveRecvSlots {
			if eff, _, _ := cr.ifaceSlotHasEffectForRecv(ref, recv, suspRes.may, suspRes.slotMay); eff {
				recvs = append(recvs, recv)
			} else if !a.pf.closedTypeDomain {
				if effDir, _, _ := cr.ifaceSlotHasEffectForRecv(refDirect, recv, suspRes.may, suspRes.slotMay); !effDir {
					safeRecvs = append(safeRecvs, recv)
				}
			}
		}
		slices.Sort(recvs)
		if a.pf.slotSuspRecvs == nil {
			a.pf.slotSuspRecvs = make(map[string][]string)
		}
		a.pf.slotSuspRecvs[sl] = recvs
		if len(safeRecvs) > 0 {
			slices.Sort(safeRecvs)
			if a.pf.slotSafeRecvs == nil {
				a.pf.slotSafeRecvs = make(map[string][]string)
			}
			a.pf.slotSafeRecvs[sl] = safeRecvs
		}
	}
	a.publishFuncSlotFacts(cr, suspRes)
}
