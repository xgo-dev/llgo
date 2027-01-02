package ipa

import (
	"cmp"
	"slices"

	"github.com/xgo-dev/llgo/internal/goir"
)

// resolveFieldFuncCall resolves a non-parametric FieldFuncCall against its
// closed struct-field registry before falling back to SigKey.
func (cr *callResolution) resolveFieldFuncCall(uid int, ffc goir.FieldFuncCall) resolvedGlobalFunc {
	a := cr.a
	if a.effectiveSharedStd[cr.reachFuncs[uid].pkgPath] || a.opts.PluginHostOpenWorld {
		return resolvedGlobalFunc{kind: globalFuncSig, sigKey: ffc.SigKey}
	}
	sl := cr.funcSlots.resolveFieldSlot(ffc.FieldKey)
	return slotToResolvedGlobalFunc(sl, ffc.SigKey, ffc.CallArgs)
}

func (cr *callResolution) propagateFieldFuncFwd(uid, cid int, j uint8, args goir.ParamCallEdge, fieldRefs []paramFieldFuncRef) bool {
	changed := false
	for _, ref := range fieldRefs {
		if ref.fieldIdxPlus1 != 0 && !cr.paramFuncFieldSound(cid, j, ref.fieldKey) {
			continue
		}
		if _, hasSA := findStaticArgField(args.StaticArgs, j, ref.fieldIdxPlus1); hasSA {
			continue
		}
		if pf, hasFwd := findStructFieldForwardParam(args.ForwardParams, j, ref.fieldIdxPlus1); hasFwd {
			pBit := uint64(1) << pf.CallerParam
			if cr.paramMask[uid]&pBit == 0 {
				cr.paramMask[uid] |= pBit
				cr.recordParamFwd(uid, pf.CallerParam, cid)
				changed = true
			}
		}
	}
	return changed
}

func (cr *callResolution) stepResolvedFuncCallsStruct(
	uid int,
	fs *goir.FuncSummary,
	stepDirectStruct func(uid int, callee string, e goir.ParamCallEdge) bool,
	stepFactoryStruct func(uid int, fc goir.FactoryCallSite) bool,
) bool {
	changed := false
	stepOne := func(rg resolvedGlobalFunc) {
		switch rg.kind {
		case globalFuncDirect:
			if stepDirectStruct(uid, rg.targetSym, rg.callArgs) {
				changed = true
			}
		case globalFuncFactory:
			if stepFactoryStruct(uid, rg.factorySite) {
				changed = true
			}
		case globalFuncSet:
			for _, sym := range rg.targets {
				if stepDirectStruct(uid, sym, rg.callArgs) {
					changed = true
				}
			}
			for _, fsite := range rg.factorySites {
				if stepFactoryStruct(uid, fsite) {
					changed = true
				}
			}
		}
	}
	for _, gc := range fs.GlobalFuncCalls {
		stepOne(cr.resolveGlobalFuncCall(uid, gc))
	}
	for _, ffc := range cr.paramFieldFuncs.nonParam[uid] {
		stepOne(cr.resolveFieldFuncCall(uid, ffc))
	}
	return changed
}

func slotToResolvedGlobalFunc(sl resolvedFuncSlot, sigKey string, callArgs goir.ParamCallEdge) resolvedGlobalFunc {
	if !sl.closed {
		return resolvedGlobalFunc{kind: globalFuncSig, sigKey: sigKey}
	}
	if len(sl.targets) == 0 && len(sl.factories) == 0 {
		return resolvedGlobalFunc{kind: globalFuncNil}
	}
	if len(sl.targets) == 1 && len(sl.factories) == 0 {
		return resolvedGlobalFunc{
			kind:      globalFuncDirect,
			targetSym: sl.targets[0],
			callArgs:  callArgs,
		}
	}
	if len(sl.targets) == 0 && len(sl.factories) == 1 {
		return resolvedGlobalFunc{
			kind: globalFuncFactory,
			factorySite: goir.FactoryCallSite{
				FactoryEdge: sl.factories[0],
				CallArgs:    callArgs,
			},
		}
	}
	sites := make([]goir.FactoryCallSite, len(sl.factories))
	for i, fe := range sl.factories {
		sites[i] = goir.FactoryCallSite{FactoryEdge: fe, CallArgs: callArgs}
	}
	return resolvedGlobalFunc{
		kind:         globalFuncSet,
		targets:      sl.targets,
		factorySites: sites,
		callArgs:     callArgs,
		sigKey:       sigKey,
	}
}

// --- parametricEffectSolver (MaySuspend / MayAtomic) bridge ---

func (s *parametricEffectSolver) seedResolvedFuncCall(uid int, rg resolvedGlobalFunc) {
	cr := s.cr
	switch rg.kind {
	case globalFuncNil, globalFuncFactory:
	case globalFuncDirect:
		if _, okC := cr.funcID[rg.targetSym]; !okC && !isPureStdIntrinsic(rg.targetSym) && !isArchSIMDIntrinsic(rg.targetSym) {
			s.setBase(uid, "unknown-callee:"+rg.targetSym, "")
		}
	case globalFuncSet:
		for _, sym := range rg.targets {
			if _, okC := cr.funcID[sym]; !okC && !isPureStdIntrinsic(sym) && !isArchSIMDIntrinsic(sym) {
				s.setBase(uid, "unknown-callee:"+sym, "")
			}
		}
	case globalFuncSig:
		if _, kind, reason := cr.resolveIndirectSig(uid, rg.sigKey); kind == indirectSigOpen {
			s.setBase(uid, reason, "")
		}
	}
}

func (s *parametricEffectSolver) seedFieldFuncCalls(uid int) {
	for _, ffc := range s.cr.paramFieldFuncs.nonParam[uid] {
		s.seedResolvedFuncCall(uid, s.cr.resolveFieldFuncCall(uid, ffc))
	}
}

func (s *parametricEffectSolver) stepResolvedFuncCall(
	uid int,
	rg resolvedGlobalFunc,
	stepDirectEdge func(callee string, e goir.ParamCallEdge),
) bool {
	cr := s.cr
	changed := false
	switch rg.kind {
	case globalFuncNil:
	case globalFuncDirect:
		stepDirectEdge(rg.targetSym, rg.callArgs)
	case globalFuncFactory:
		if s.stepFactoryCallSite(uid, rg.factorySite) {
			changed = true
		}
	case globalFuncSet:
		for _, sym := range rg.targets {
			stepDirectEdge(sym, rg.callArgs)
		}
		for _, fs := range rg.factorySites {
			if s.stepFactoryCallSite(uid, fs) {
				changed = true
			}
		}
	case globalFuncSig:
		if !s.base[uid] {
			if gi, kind, _ := cr.resolveIndirectSig(uid, rg.sigKey); kind == indirectSigClosed && s.sigMay[gi] {
				if s.setBaseParts(uid, "funcsig:", rg.sigKey, "sig:", rg.sigKey) {
					changed = true
				}
			}
		}
	}
	return changed
}

func (s *parametricEffectSolver) stepFieldFuncCalls(uid int, stepDirectEdge func(callee string, e goir.ParamCallEdge)) bool {
	changed := false
	for _, ffc := range s.cr.paramFieldFuncs.nonParam[uid] {
		if s.stepResolvedFuncCall(uid, s.cr.resolveFieldFuncCall(uid, ffc), stepDirectEdge) {
			changed = true
		}
	}
	return changed
}

func (s *parametricEffectSolver) checkFuncSlotEffect(uid int, sl resolvedFuncSlot, sigKey string) (eff bool, label, traceKey string) {
	cr := s.cr
	if !sl.closed {
		gi, kind, reason := cr.resolveIndirectSig(uid, sigKey)
		if kind == indirectSigOpen {
			return true, reason, ""
		}
		if kind == indirectSigClosed && s.sigMay[gi] {
			return true, "funcsig:" + sigKey, "sig:" + sigKey
		}
		return false, "", ""
	}
	for _, sym := range sl.targets {
		tid, ok := cr.funcID[sym]
		if !ok {
			if !isPureStdIntrinsic(sym) && !isArchSIMDIntrinsic(sym) {
				return true, "unknown-cb:" + sym, ""
			}
			continue
		}
		if s.may[tid] {
			return true, "cb:" + sym, "fn:" + sym
		}
	}
	for _, fe := range sl.factories {
		rf := cr.resolveFactoryCallSite(uid, goir.FactoryCallSite{FactoryEdge: fe})
		if !rf.resolved {
			gi, kind, reason := cr.resolveIndirectSig(uid, sigKey)
			if kind == indirectSigOpen {
				return true, reason, ""
			}
			if kind == indirectSigClosed && s.sigMay[gi] {
				return true, "funcsig:" + sigKey, "sig:" + sigKey
			}
			continue
		}
		if s.may[rf.c1ID] {
			return true, "factory:" + rf.c1Sym, "fn:" + rf.c1Sym
		}
	}
	return false, "", ""
}

func (s *parametricEffectSolver) applyCalleeFieldFuncArgs(
	uid, cid int,
	j uint8,
	args goir.ParamCallEdge,
	refs []paramFieldFuncRef,
) (didChange bool, tainted bool) {
	cr := s.cr
	applySlot := func(sl resolvedFuncSlot, sigKey string) {
		if eff, lbl, tk := s.checkFuncSlotEffect(uid, sl, sigKey); eff {
			tainted = true
			if s.markParamArg(cid, j, lbl, tk) {
				didChange = true
			}
			if s.setBase(uid, lbl, tk) {
				didChange = true
			}
		}
	}

	for _, ref := range refs {
		if ref.fieldIdxPlus1 != 0 && !cr.paramFuncFieldSound(cid, j, ref.fieldKey) {
			applySlot(cr.funcSlots.resolveFieldSlot(ref.fieldKey), ref.sigKey)
			continue
		}
		if sa, hasSA := findStaticArgField(args.StaticArgs, j, ref.fieldIdxPlus1); hasSA {
			if sa.IsGlobalSlot {
				sl := cr.funcSlots.resolveGlobalStructFieldSlot(sa.TargetSym, ref.fieldKey)
				if sl.closed {
					applySlot(sl, ref.sigKey)
				} else {
					applySlot(cr.funcSlots.resolveFieldSlot(ref.fieldKey), ref.sigKey)
				}
				continue
			}
			sym, ok := cr.paramMeta.resolveStaticSym(sa)
			if !ok {
				applySlot(cr.funcSlots.resolveFieldSlot(ref.fieldKey), ref.sigKey)
				continue
			}
			if sym == "" {
				continue
			}
			applySlot(resolvedFuncSlot{closed: true, targets: []string{sym}}, ref.sigKey)
			continue
		}
		if pf, hasFwd := findStructFieldForwardParam(args.ForwardParams, j, ref.fieldIdxPlus1); hasFwd {
			pBit := uint64(1) << pf.CallerParam
			if s.actualArg[uid]&pBit != 0 {
				tainted = true
				if s.forwardParamArg(uid, pf.CallerParam, cid, j) {
					didChange = true
				}
			}
			continue
		}
		applySlot(cr.funcSlots.resolveFieldSlot(ref.fieldKey), ref.sigKey)
	}
	return didChange, tainted
}

func (s *parametricEffectSolver) stepDynCalledFieldFuncs(uid int, k uint8, refs []paramFieldFuncRef) bool {
	changed := false
	for _, ref := range refs {
		sl := s.cr.funcSlots.resolveFieldSlot(ref.fieldKey)
		if eff, lbl, tk := s.checkFuncSlotEffect(uid, sl, ref.sigKey); eff {
			if s.markParamArg(uid, k, lbl, tk) {
				changed = true
			}
			break
		}
	}
	return changed
}

// --- safepointSolver (Safepoint / Panic / Recover / BareRecover / Alloc) bridge ---

func (s *safepointSolver) seedResolvedFuncCall(uid int, rg resolvedGlobalFunc) {
	cr := s.cr
	switch rg.kind {
	case globalFuncNil:
	case globalFuncDirect:
		if _, okC := cr.funcID[rg.targetSym]; !okC && !isPureStdIntrinsic(rg.targetSym) && !isArchSIMDIntrinsic(rg.targetSym) {
			s.addBase(uid, spBitAll, "unresolved call", rg.targetSym, "")
		}
	case globalFuncFactory:
		if fres := cr.resolveFactoryCallSite(uid, rg.factorySite); !fres.resolved {
			s.seedIndirectSig(uid, fres.sigKey, false)
		}
	case globalFuncSet:
		for _, sym := range rg.targets {
			if _, okC := cr.funcID[sym]; !okC && !isPureStdIntrinsic(sym) && !isArchSIMDIntrinsic(sym) {
				s.addBase(uid, spBitAll, "unresolved call", sym, "")
			}
		}
		for _, fs := range rg.factorySites {
			if fres := cr.resolveFactoryCallSite(uid, fs); !fres.resolved {
				s.seedIndirectSig(uid, fres.sigKey, false)
			}
		}
	case globalFuncSig:
		s.seedIndirectSig(uid, rg.sigKey, false)
	}
}

func (s *safepointSolver) seedFieldFuncCalls(uid int) {
	for _, ffc := range s.cr.paramFieldFuncs.nonParam[uid] {
		s.seedResolvedFuncCall(uid, s.cr.resolveFieldFuncCall(uid, ffc))
	}
}

func (s *safepointSolver) stepResolvedFuncCall(
	uid int,
	rg resolvedGlobalFunc,
	stepDirectEdge func(callee string, e goir.ParamCallEdge, allowNonNil, deferOnly bool),
) bool {
	cr := s.cr
	changed := false
	switch rg.kind {
	case globalFuncDirect:
		stepDirectEdge(rg.targetSym, rg.callArgs, false, false)
	case globalFuncFactory:
		if s.stepFactoryCallSite(uid, rg.factorySite) {
			changed = true
		}
	case globalFuncSet:
		for _, sym := range rg.targets {
			stepDirectEdge(sym, rg.callArgs, false, false)
		}
		for _, fs := range rg.factorySites {
			if s.stepFactoryCallSite(uid, fs) {
				changed = true
			}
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
	return changed
}

func (s *safepointSolver) stepFieldFuncCalls(uid int, stepDirectEdge func(callee string, e goir.ParamCallEdge, allowNonNil, deferOnly bool)) bool {
	changed := false
	for _, ffc := range s.cr.paramFieldFuncs.nonParam[uid] {
		if s.stepResolvedFuncCall(uid, s.cr.resolveFieldFuncCall(uid, ffc), stepDirectEdge) {
			changed = true
		}
	}
	return changed
}

func (s *safepointSolver) evalFuncSlotBits(uid int, sl resolvedFuncSlot, sigKey string) (bits uint8, tag, detail, nextNode string) {
	cr := s.cr
	if !sl.closed {
		gi, kind, reason := cr.resolveIndirectSig(uid, sigKey)
		switch kind {
		case indirectSigClosed:
			return s.sigBits[gi], "indirect call", sigKey, "sig:" + sigKey
		case indirectSigRuntimeHook:
			return spBitSafepoint | spBitPanic, "runtime indirect hook", sigKey, ""
		default:
			return s.unknownDynCallBits(uid), reason, "", ""
		}
	}
	for _, sym := range sl.targets {
		tid, ok := cr.funcID[sym]
		if !ok {
			if !isPureStdIntrinsic(sym) && !isArchSIMDIntrinsic(sym) {
				return spBitAll, "unknown callback", sym, ""
			}
			continue
		}
		if tb := s.totalBits[tid]; tb != 0 {
			if bits == 0 {
				tag, detail, nextNode = "cb", sym, "fn:"+sym
			}
			bits |= tb
		}
	}
	for _, fe := range sl.factories {
		rf := cr.resolveFactoryCallSite(uid, goir.FactoryCallSite{FactoryEdge: fe})
		if !rf.resolved {
			gi, kind, reason := cr.resolveIndirectSig(uid, sigKey)
			if kind == indirectSigClosed {
				bits |= s.sigBits[gi]
				if tag == "" {
					tag, detail, nextNode = "indirect call", sigKey, "sig:"+sigKey
				}
			} else {
				bits |= s.unknownDynCallBits(uid)
				if tag == "" {
					tag = reason
				}
			}
			continue
		}
		if tb := s.totalBits[rf.c1ID]; tb != 0 {
			if tag == "" {
				tag, detail, nextNode = "factory closure", rf.c1Sym, "fn:"+rf.c1Sym
			}
			bits |= tb
		}
	}
	return bits, tag, detail, nextNode
}

func (s *safepointSolver) applyCalleeFieldFuncArgs(
	uid, cid int,
	j uint8,
	args goir.ParamCallEdge,
	refs []paramFieldFuncRef,
	deferOnly bool,
) (bool, uint8) {
	cr := s.cr
	changed := false
	var effBits uint8
	applySlot := func(sl resolvedFuncSlot, sigKey string) {
		b, tag, detail, nextNode := s.evalFuncSlotBits(uid, sl, sigKey)
		if b == 0 {
			return
		}
		effBits |= b
		if s.addActualArg(cid, j, b, tag, detail, nextNode) {
			changed = true
		}
		if s.addCallerBase(uid, deferOnly, b, tag, detail, nextNode) {
			changed = true
		}
	}

	for _, ref := range refs {
		if ref.fieldIdxPlus1 != 0 && !cr.paramFuncFieldSound(cid, j, ref.fieldKey) {
			applySlot(cr.funcSlots.resolveFieldSlot(ref.fieldKey), ref.sigKey)
			continue
		}
		if sa, hasSA := findStaticArgField(args.StaticArgs, j, ref.fieldIdxPlus1); hasSA {
			if sa.IsGlobalSlot {
				sl := cr.funcSlots.resolveGlobalStructFieldSlot(sa.TargetSym, ref.fieldKey)
				if sl.closed {
					applySlot(sl, ref.sigKey)
				} else {
					applySlot(cr.funcSlots.resolveFieldSlot(ref.fieldKey), ref.sigKey)
				}
				continue
			}
			sym, ok := cr.paramMeta.resolveStaticSym(sa)
			if !ok {
				applySlot(cr.funcSlots.resolveFieldSlot(ref.fieldKey), ref.sigKey)
				continue
			}
			if sym == "" {
				continue
			}
			applySlot(resolvedFuncSlot{closed: true, targets: []string{sym}}, ref.sigKey)
			continue
		}
		if pf, hasFwd := findStructFieldForwardParam(args.ForwardParams, j, ref.fieldIdxPlus1); hasFwd {
			effBits |= s.maskBits(uid, uint64(1)<<pf.CallerParam)
			if s.forwardActualArg(uid, pf.CallerParam, cid, j) {
				changed = true
			}
			continue
		}
		applySlot(cr.funcSlots.resolveFieldSlot(ref.fieldKey), ref.sigKey)
	}
	return changed, effBits
}

func (s *safepointSolver) stepDynCalledFieldFuncs(uid int, k uint8, refs []paramFieldFuncRef) bool {
	changed := false
	for _, ref := range refs {
		sl := s.cr.funcSlots.resolveFieldSlot(ref.fieldKey)
		if b, tag, detail, nextNode := s.evalFuncSlotBits(uid, sl, ref.sigKey); b != 0 {
			if s.addActualArg(uid, k, b, tag, detail, nextNode) {
				changed = true
			}
		}
	}
	return changed
}

// publishFuncSlotFacts exports parametric struct func-field metadata and
// referenced closed global struct-field targets onto ProgramFacts so
// ipa.ValueMaySuspend matches IPA's parametric MaySuspend solver identically.
func (a *analyzeState) publishFuncSlotFacts(cr *callResolution, suspRes parametricEffectResult) {
	if a.opts.PluginHostOpenWorld || a.anyMissingReach || !cr.funcSlots.enabled {
		return
	}
	neededGlobalSlots := make(map[string]string) // globalSlotSym -> fieldKey
	for uid, rec := range cr.reachFuncs {
		if a.effectiveSharedStd[rec.pkgPath] {
			continue
		}
		fs := rec.fs
		for _, e := range fs.ParamCallEdges {
			cid, ok := cr.funcID[e.Callee]
			if !ok || suspRes.base[cid] || suspRes.paramMask[cid] == 0 {
				continue
			}
			cFields := cr.paramFieldFuncs.funcFields[cid]
			if len(cFields) == 0 {
				continue
			}
			for _, sa := range e.StaticArgs {
				if !sa.IsGlobalSlot || sa.FieldIdxPlus1 == 0 {
					continue
				}
				for _, ref := range cFields[sa.ParamIdx] {
					if ref.fieldIdxPlus1 == sa.FieldIdxPlus1 {
						neededGlobalSlots[sa.TargetSym] = ref.fieldKey
					}
				}
			}
		}
		if suspRes.base[uid] || suspRes.paramMask[uid] == 0 {
			continue
		}
		fMap := cr.paramFieldFuncs.funcFields[uid]
		if len(fMap) == 0 {
			continue
		}
		var list []ParamFuncFieldFact
		for pIdx, refs := range fMap {
			if suspRes.paramMask[uid]&(uint64(1)<<pIdx) == 0 {
				continue
			}
			for _, ref := range refs {
				if ref.fieldIdxPlus1 == 0 || !cr.paramFuncFieldSound(uid, pIdx, ref.fieldKey) {
					continue
				}
				sl := cr.funcSlots.resolveFieldSlot(ref.fieldKey)
				fieldMaySusp := true
				if sl.closed {
					fieldMaySusp = false
					for _, sym := range sl.targets {
						if tid, ok := cr.funcID[sym]; !ok || suspRes.may[tid] {
							fieldMaySusp = true
							break
						}
					}
					if !fieldMaySusp {
						for _, fe := range sl.factories {
							rf := cr.resolveFactoryCallSite(uid, goir.FactoryCallSite{FactoryEdge: fe})
							if !rf.resolved || suspRes.may[rf.c1ID] {
								fieldMaySusp = true
								break
							}
						}
					}
				} else if gi, kind, _ := cr.resolveIndirectSig(uid, ref.sigKey); kind == indirectSigClosed && !suspRes.sigMay[gi] {
					fieldMaySusp = false
				}
				list = append(list, ParamFuncFieldFact{
					ParamIdx:        pIdx,
					FieldIdxPlus1:   ref.fieldIdxPlus1,
					FieldMaySuspend: fieldMaySusp,
				})
			}
		}
		if len(list) > 0 {
			slices.SortFunc(list, func(x, y ParamFuncFieldFact) int {
				return cmp.Or(
					cmp.Compare(x.ParamIdx, y.ParamIdx),
					cmp.Compare(x.FieldIdxPlus1, y.FieldIdxPlus1),
				)
			})
			if a.pf.paramFuncFields == nil {
				a.pf.paramFuncFields = make(map[string][]ParamFuncFieldFact)
			}
			a.pf.paramFuncFields[fs.Sym] = list
		}
	}
	for slotSym, fk := range neededGlobalSlots {
		sl := cr.funcSlots.resolveGlobalStructFieldSlot(slotSym, fk)
		if !sl.closed || len(sl.factories) > 0 {
			continue
		}
		if a.pf.globalFuncTargets == nil {
			a.pf.globalFuncTargets = make(map[string][]string)
		}
		if len(sl.targets) == 0 {
			a.pf.globalFuncTargets[slotSym] = []string{}
		} else {
			a.pf.globalFuncTargets[slotSym] = slices.Clone(sl.targets)
		}
	}
}
