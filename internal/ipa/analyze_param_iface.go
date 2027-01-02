package ipa

import (
	"cmp"
	"slices"

	"github.com/xgo-dev/llgo/internal/goir"
)

type paramIfaceSlotRef struct {
	slotKey       string
	viaTypeAssert bool
	viaSliceElem  bool
	fieldIdxPlus1 uint16
}

// paramIfaceIndex precomputes per-function parametric interface-receiver slots
// (including single interfaces, `any`, read-only `[]any` / `...any` slice
// elements, and non-shared scratch receiver fields propagated across
// ForwardParams chains) and concrete receiver sets for `#hash` interface-set
// qualifiers.
type paramIfaceIndex struct {
	funcSlots     []map[uint8][]paramIfaceSlotRef
	ifaceSetRecvs map[string][]string
}

func (cr *callResolution) buildParamIfaceIndex() paramIfaceIndex {
	a := cr.a
	reachFuncs := cr.reachFuncs
	funcID := cr.funcID
	numFuncs := len(reachFuncs)
	funcSlots := make([]map[uint8][]paramIfaceSlotRef, numFuncs)

	addSlot := func(uid int, pIdx uint8, ref paramIfaceSlotRef) bool {
		if ref.slotKey == "" || pIdx >= 64 {
			return false
		}
		m := funcSlots[uid]
		if m == nil {
			m = make(map[uint8][]paramIfaceSlotRef)
			funcSlots[uid] = m
		}
		cur := m[pIdx]
		for i := range cur {
			if cur[i].slotKey == ref.slotKey &&
				cur[i].viaSliceElem == ref.viaSliceElem &&
				cur[i].fieldIdxPlus1 == ref.fieldIdxPlus1 {
				// A direct (non-type-asserted) call dominates an optional type-asserted one.
				if cur[i].viaTypeAssert && !ref.viaTypeAssert {
					cur[i].viaTypeAssert = false
					return true
				}
				return false
			}
		}
		m[pIdx] = append(cur, ref)
		return true
	}

	for uid, rec := range reachFuncs {
		if a.effectiveSharedStd[rec.pkgPath] || a.opts.PluginHostOpenWorld || a.anyMissingReach {
			continue
		}
		for _, pic := range rec.fs.ParamIfaceCalls {
			addSlot(uid, pic.ParamIdx, paramIfaceSlotRef{
				slotKey:       pic.SlotKey,
				viaTypeAssert: pic.ViaTypeAssert,
				viaSliceElem:  pic.ViaSliceElem,
				fieldIdxPlus1: pic.FieldIdxPlus1,
			})
		}
	}

	propagateEdge := func(uid, cid int, e goir.ParamCallEdge) bool {
		if len(funcSlots[cid]) == 0 {
			return false
		}
		edgeChanged := false
		for _, pf := range e.ForwardParams {
			if _, hasIfaceArg := findIfaceArg(e.IfaceArgs, pf.CalleeParam, pf.CalleeFieldP1); hasIfaceArg {
				continue
			}
			slots := funcSlots[cid][pf.CalleeParam]
			if len(slots) == 0 {
				continue
			}
			for _, ref := range slots {
				if ref.fieldIdxPlus1 != pf.CalleeFieldP1 {
					continue
				}
				if pf.CalleeFieldP1 != 0 && ref.viaSliceElem {
					continue
				}
				prop := paramIfaceSlotRef{
					slotKey:       ref.slotKey,
					viaTypeAssert: ref.viaTypeAssert,
					viaSliceElem:  ref.viaSliceElem || pf.ViaSliceElem,
					fieldIdxPlus1: pf.FieldIdxPlus1,
				}
				if addSlot(uid, pf.CallerParam, prop) {
					edgeChanged = true
				}
			}
		}
		return edgeChanged
	}

	// Propagate interface-receiver slot requirements backward across ForwardParams
	// on direct ParamCallEdges, resolved FactoryClosureCalls, and resolved
	// GlobalFuncCalls (including []any element forwarding and local struct field
	// pass-through), skipping parameters/fields narrowed via IfaceArgs.
	for changed := true; changed; {
		changed = false
		for uid, rec := range reachFuncs {
			if a.effectiveSharedStd[rec.pkgPath] || a.opts.PluginHostOpenWorld || a.anyMissingReach {
				continue
			}
			for _, e := range rec.fs.ParamCallEdges {
				if cid, ok := funcID[e.Callee]; ok && propagateEdge(uid, cid, e) {
					changed = true
				}
			}
			for _, fc := range rec.fs.FactoryClosureCalls {
				if rf := cr.resolveFactoryCallSite(uid, fc); rf.resolved && propagateEdge(uid, rf.c1ID, fc.CallArgs) {
					changed = true
				}
			}
			for _, gc := range rec.fs.GlobalFuncCalls {
				rg := cr.resolveGlobalFuncCall(uid, gc)
				switch rg.kind {
				case globalFuncDirect:
					if cid, ok := funcID[rg.targetSym]; ok && propagateEdge(uid, cid, rg.callArgs) {
						changed = true
					}
				case globalFuncFactory:
					if rf := cr.resolveFactoryCallSite(uid, rg.factorySite); rf.resolved && propagateEdge(uid, rf.c1ID, rg.factorySite.CallArgs) {
						changed = true
					}
				case globalFuncSet:
					for _, sym := range rg.targets {
						if cid, ok := funcID[sym]; ok && propagateEdge(uid, cid, rg.callArgs) {
							changed = true
						}
					}
					for _, fsite := range rg.factorySites {
						if rf := cr.resolveFactoryCallSite(uid, fsite); rf.resolved && propagateEdge(uid, rf.c1ID, fsite.CallArgs) {
							changed = true
						}
					}
				}
			}
		}
	}
	for _, m := range funcSlots {
		for pIdx, slots := range m {
			slices.SortFunc(slots, func(x, y paramIfaceSlotRef) int {
				return cmp.Or(
					cmp.Compare(x.fieldIdxPlus1, y.fieldIdxPlus1),
					cmp.Compare(x.slotKey, y.slotKey),
				)
			})
			m[pIdx] = slots
		}
	}

	var ifaceSetRecvs map[string][]string
	for key, reqSlots := range a.ifaceMethodSets {
		if len(key) == 0 || key[0] != '#' || len(reqSlots) == 0 {
			continue
		}
		var recvs []string
		for recv, rmap := range a.liveRecvSlots {
			if len(rmap) < len(reqSlots) {
				continue
			}
			allMatch := true
			for _, req := range reqSlots {
				if _, ok := rmap[req]; !ok {
					allMatch = false
					break
				}
			}
			if allMatch {
				recvs = append(recvs, recv)
			}
		}
		slices.Sort(recvs)
		if ifaceSetRecvs == nil {
			ifaceSetRecvs = make(map[string][]string)
		}
		ifaceSetRecvs[key] = recvs
	}

	return paramIfaceIndex{
		funcSlots:     funcSlots,
		ifaceSetRecvs: ifaceSetRecvs,
	}
}

func (cr *callResolution) ifaceSlotHasEffectForRecv(ref paramIfaceSlotRef, concreteRecv string, may, slotMay []bool) (eff bool, lbl, tk string) {
	cr.visitIfaceSlotForRecv(ref, concreteRecv, func(kind ifaceTargetKind, id int, label, traceKey string) bool {
		switch kind {
		case ifaceTargetFunc, ifaceTargetFuncWrap:
			if may[id] {
				eff, lbl, tk = true, label, traceKey
				return false
			}
		case ifaceTargetSlot:
			if slotMay[id] {
				eff, lbl, tk = true, label, traceKey
				return false
			}
		case ifaceTargetUnknown:
			eff, lbl, tk = true, label, traceKey
			return false
		}
		return true
	})
	return eff, lbl, tk
}

func (s *parametricEffectSolver) applyCalleeParamArgs(uid, cid int, calleeLabel string, args goir.ParamCallEdge, mask uint64) (didChange bool, tainted bool) {
	cIfaceMap := s.cr.paramIface.funcSlots[cid]
	cFieldMap := s.cr.paramFieldFuncs.funcFields[cid]
	for j := uint8(0); mask != 0 && j < 64; j++ {
		bit := uint64(1) << j
		if mask&bit == 0 {
			continue
		}
		mask &^= bit
		if ifaceSlots := cIfaceMap[j]; len(ifaceSlots) > 0 {
			ch, tn := s.applyCalleeIfaceArg(uid, cid, j, args, ifaceSlots)
			if ch {
				didChange = true
			}
			if tn {
				tainted = true
			}
		}
		if fieldRefs := cFieldMap[j]; len(fieldRefs) > 0 {
			ch, tn := s.applyCalleeFieldFuncArgs(uid, cid, j, args, fieldRefs)
			if ch {
				didChange = true
			}
			if tn {
				tainted = true
			}
		}
		if s.cr.paramDirectFuncMask[cid]&bit == 0 {
			continue
		}
		ch, tn := s.applyCalleeFuncArg(uid, cid, calleeLabel, j, args)
		if ch {
			didChange = true
		}
		if tn {
			tainted = true
		}
	}
	return didChange, tainted
}

func (s *parametricEffectSolver) applyCalleeIfaceArg(
	uid, cid int,
	j uint8,
	args goir.ParamCallEdge,
	ifaceSlots []paramIfaceSlotRef,
) (didChange bool, tainted bool) {
	cr := s.cr
	fallbackSlot := func(ref paramIfaceSlotRef) {
		si, okS := cr.slotID[ref.slotKey]
		if !okS || s.slotMay[si] {
			tainted = true
			nextPrefix := ""
			if okS {
				nextPrefix = "slot:"
			}
			if s.markParamArgParts(cid, j, "iface:", ref.slotKey, nextPrefix, ref.slotKey) {
				didChange = true
			}
			if s.setBaseParts(uid, "iface:", ref.slotKey, nextPrefix, ref.slotKey) {
				didChange = true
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
				hit := false
				switch kind {
				case ifaceTargetFunc, ifaceTargetFuncWrap:
					hit = s.may[id]
				case ifaceTargetSlot:
					hit = s.slotMay[id]
				case ifaceTargetUnknown:
					hit = true
				}
				if hit {
					tainted = true
					if s.markParamArg(cid, j, label, traceKey) {
						didChange = true
					}
					if s.setBase(uid, label, traceKey) {
						didChange = true
					}
					return false
				}
				return true
			})
			continue
		}
		if pf, hasFwd := findForwardParam(args.ForwardParams, j, ref.fieldIdxPlus1); hasFwd {
			pBit := uint64(1) << pf.CallerParam
			if s.actualArg[uid]&pBit != 0 {
				tainted = true
				if s.forwardParamArg(uid, pf.CallerParam, cid, j) {
					didChange = true
				}
			}
			continue
		}
		fallbackSlot(ref)
	}
	return didChange, tainted
}

func (s *parametricEffectSolver) applyCalleeFuncArg(
	uid, cid int,
	calleeLabel string,
	j uint8,
	args goir.ParamCallEdge,
) (didChange bool, tainted bool) {
	cr := s.cr
	arg := cr.resolveFuncArg(cid, j, args)
	switch arg.kind {
	case funcArgStaticNil:
		return false, false
	case funcArgStaticUnknown:
		tainted = true
		if s.markParamArgParts(cid, j, "unknown-cb:", arg.targetSym, "", "") {
			didChange = true
		}
		if s.setBaseParts(uid, "unknown-cb:", arg.targetSym, "", "") {
			didChange = true
		}
	case funcArgStaticFunc:
		tid := arg.tid
		// 2nd-order higher-order callback resolution (e.g. slices.Sorted(maps.Keys(m))):
		// When targetSym is itself a pure parametric function (!base[tid],
		// paramMask[tid] != 0, no unapplied factoryOwner) AND cid's invocations
		// of param j are completely enumerated in paramInvokeSites[cid][j],
		// evaluate targetSym strictly against cid's actual call-site arguments
		// rather than tainting uid from unrelated callers of targetSym.
		if !s.base[tid] && cr.paramMask[tid] != 0 && cr.factoryOwner[tid] < 0 {
			if sites, complete := cr.paramMeta.paramInvokeComplete(cid, j); complete {
				for _, site := range sites {
					ch, tn := s.applyCalleeParamArgs(uid, tid, arg.targetSym, site.callArgs, cr.paramMask[tid])
					if ch {
						didChange = true
					}
					if tn {
						tainted = true
					}
				}
				if tainted && s.markParamArgParts(cid, j, "cb:", arg.targetSym, "fn:", arg.targetSym) {
					didChange = true
				}
				return didChange, tainted
			}
		}
		if s.may[tid] {
			tainted = true
			if s.markParamArgParts(cid, j, "cb:", arg.targetSym, "fn:", arg.targetSym) {
				didChange = true
			}
		}
		if s.base[tid] {
			tainted = true
			if s.setBaseParts(uid, "cb:", arg.targetSym, "fn:", arg.targetSym) {
				didChange = true
			}
		} else if cr.factoryOwner[tid] >= 0 && cr.factoryOwnerMask[tid] != 0 {
			// Ownership propagation is already folded into cr.factoryOwner/factoryConflictCalle.
		} else if s.may[tid] {
			tainted = true
			if s.setBaseParts(uid, "cb:", arg.targetSym, "fn:", arg.targetSym) {
				didChange = true
			}
		}
	case funcArgForward:
		pBit := uint64(1) << arg.callerParam
		if s.actualArg[uid]&pBit != 0 {
			tainted = true
			if s.forwardParamArg(uid, arg.callerParam, cid, j) {
				didChange = true
			}
		}
	case funcArgSig:
		if !arg.sigClosed || s.sigMay[arg.sigID] {
			tainted = true
			lblPrefix, lblSym, nextPrefix, nextSym := "dynamic-cb:", calleeLabel, "", ""
			if arg.sigClosed {
				lblPrefix, lblSym, nextPrefix, nextSym = "funcsig:", arg.sigKey, "sig:", arg.sigKey
			}
			if s.markParamArgParts(cid, j, lblPrefix, lblSym, nextPrefix, nextSym) {
				didChange = true
			}
			if s.setBaseParts(uid, lblPrefix, lblSym, nextPrefix, nextSym) {
				didChange = true
			}
		}
	}
	return didChange, tainted
}

func (s *parametricEffectSolver) feedFactoryArgs(uid, cid int, fMask uint64, e goir.ParamCallEdge) bool {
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
			if s.markParamArgParts(cid, j, "unknown-cb:", arg.targetSym, "", "") {
				changed = true
			}
		case funcArgStaticFunc:
			if s.may[arg.tid] && s.markParamArgParts(cid, j, "cb:", arg.targetSym, "fn:", arg.targetSym) {
				changed = true
			}
		case funcArgForward:
			if cr.paramMask[uid]&(uint64(1)<<arg.callerParam) != 0 {
				if s.forwardParamArg(uid, arg.callerParam, cid, j) {
					changed = true
				}
			} else if gi, sk, closed := cr.resolveParamSig(cid, j); !closed || s.sigMay[gi] {
				if closed {
					if s.markParamArgParts(cid, j, "funcsig:", sk, "sig:", sk) {
						changed = true
					}
				} else if s.markParamArg(cid, j, "factory-param-susp", "") {
					changed = true
				}
			}
		case funcArgSig:
			if !arg.sigClosed || s.sigMay[arg.sigID] {
				if arg.sigClosed {
					if s.markParamArgParts(cid, j, "funcsig:", arg.sigKey, "sig:", arg.sigKey) {
						changed = true
					}
				} else if s.markParamArg(cid, j, "factory-param-susp", "") {
					changed = true
				}
			}
		}
	}
	return changed
}

func (s *parametricEffectSolver) stepFactoryCallSite(uid int, fc goir.FactoryCallSite) bool {
	cr := s.cr
	changed := false
	res := cr.resolveFactoryCallSite(uid, fc)
	if !res.resolved {
		gi, kind, reason := cr.resolveIndirectSig(uid, res.sigKey)
		if kind == indirectSigOpen {
			if reason == "has-indirect-call" {
				reason = "non-factory:" + fc.FactoryEdge.Callee
			}
			return s.setBase(uid, reason, "")
		}
		if kind == indirectSigClosed && s.sigMay[gi] {
			return s.setBaseParts(uid, "funcsig:", res.sigKey, "sig:", res.sigKey)
		}
		return false
	}
	if s.base[res.c1ID] && s.setBaseParts(uid, "factory-closure:", res.c1Sym, "fn:", res.c1Sym) {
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
				if s.setBaseParts(uid, "unknown-factory-cb:", arg.targetSym, "", "") {
					changed = true
				}
			case funcArgStaticFunc:
				if s.may[arg.tid] && s.setBaseParts(uid, "factory-cb:", arg.targetSym, "fn:", arg.targetSym) {
					changed = true
				}
			case funcArgForward:
				if s.actualArg[uid]&(uint64(1)<<arg.callerParam) != 0 {
					if s.forwardParamArg(uid, arg.callerParam, res.fid, j) {
						changed = true
					}
				}
			case funcArgSig:
				if !arg.sigClosed || s.sigMay[arg.sigID] {
					if arg.sigClosed {
						if s.setBaseParts(uid, "funcsig:", arg.sigKey, "sig:", arg.sigKey) {
							changed = true
						}
					} else if s.setBaseParts(uid, "dynamic-factory-cb:", fc.FactoryEdge.Callee, "", "") {
						changed = true
					}
				}
			}
		}
	} else if cr.factoryOwner[res.c1ID] >= 0 && s.may[res.c1ID] {
		if s.setBaseParts(uid, "factory-closure:", res.c1Sym, "fn:", res.c1Sym) {
			changed = true
		}
	}
	if mask := cr.paramMask[res.c1ID]; mask != 0 {
		if ch, _ := s.applyCalleeParamArgs(uid, res.c1ID, res.c1Sym, fc.CallArgs, mask); ch {
			changed = true
		}
	}
	return changed
}

func findStaticArg(args []goir.ParamStaticArg, idx uint8) (goir.ParamStaticArg, bool) {
	for _, a := range args {
		if a.ParamIdx == idx && a.FieldIdxPlus1 == 0 {
			return a, true
		}
	}
	return goir.ParamStaticArg{}, false
}

func findForwardParam(fwds []goir.ParamForward, calleeIdx uint8, calleeFieldP1 uint16) (goir.ParamForward, bool) {
	for _, f := range fwds {
		if f.CalleeParam == calleeIdx && f.CalleeFieldP1 == calleeFieldP1 {
			return f, true
		}
	}
	return goir.ParamForward{}, false
}

func findIfaceArg(args []goir.ParamIfaceArg, idx uint8, fieldIdxPlus1 uint16) (goir.ParamIfaceArg, bool) {
	for _, a := range args {
		if a.ParamIdx == idx && a.FieldIdxPlus1 == fieldIdxPlus1 {
			return a, true
		}
	}
	return goir.ParamIfaceArg{}, false
}

func (s *parametricEffectSolver) markParamArg(uid int, pIdx uint8, label, nextKey string) bool {
	bit := uint64(1) << pIdx
	if s.actualArg[uid]&bit != 0 {
		return false
	}
	s.actualArg[uid] |= bit
	if s.trace != nil && label != "" {
		s.storeParamArgTrace(uid, pIdx, label, nextKey)
	}
	return true
}

func (s *parametricEffectSolver) markParamArgParts(uid int, pIdx uint8, lblPrefix, lblSym, nextPrefix, nextSym string) bool {
	bit := uint64(1) << pIdx
	if s.actualArg[uid]&bit != 0 {
		return false
	}
	s.actualArg[uid] |= bit
	if s.trace != nil && lblPrefix != "" {
		nextKey := ""
		if nextPrefix != "" {
			nextKey = nextPrefix + nextSym
		}
		s.storeParamArgTrace(uid, pIdx, lblPrefix+lblSym, nextKey)
	}
	return true
}

func (s *parametricEffectSolver) storeParamArgTrace(uid int, pIdx uint8, label, nextKey string) {
	k := (uint64(uid) << 6) | uint64(pIdx)
	if s.paramArgLabel == nil {
		s.paramArgLabel = make(map[uint64]string)
		s.paramArgNext = make(map[uint64]string)
	}
	if _, exists := s.paramArgLabel[k]; !exists {
		s.paramArgLabel[k] = label
		s.paramArgNext[k] = nextKey
	}
}

func (s *parametricEffectSolver) setBaseParts(uid int, lblPrefix, lblSym, nextPrefix, nextSym string) bool {
	if s.base[uid] {
		return false
	}
	s.base[uid] = true
	if s.trace != nil {
		lbl := lblPrefix + lblSym
		if nextPrefix == "" {
			s.trace.recordFuncSeed(s.cr.reachFuncs[uid].fs.Sym, lbl)
		} else {
			s.trace.recordFuncEdge(s.cr.reachFuncs[uid].fs.Sym, lbl, nextPrefix+nextSym)
		}
	}
	return true
}

func (s *parametricEffectSolver) forwardParamArg(uid int, uIdx uint8, cid int, cIdx uint8) bool {
	if s.actualArg[uid]&(1<<uIdx) == 0 {
		return false
	}
	lbl, nextKey := "param-cb-susp", ""
	if s.trace != nil {
		uk := (uint64(uid) << 6) | uint64(uIdx)
		if l := s.paramArgLabel[uk]; l != "" {
			lbl = l
			nextKey = s.paramArgNext[uk]
		}
	}
	return s.markParamArg(cid, cIdx, lbl, nextKey)
}

func (s *parametricEffectSolver) lookupParamArgTrace(uid int, mask uint64) (string, string) {
	if s.trace == nil || s.paramArgLabel == nil || mask == 0 {
		return "", ""
	}
	for k := uint8(0); mask != 0 && k < 64; k++ {
		bit := uint64(1) << k
		if mask&bit == 0 {
			continue
		}
		mask &^= bit
		key := (uint64(uid) << 6) | uint64(k)
		if lbl := s.paramArgLabel[key]; lbl != "" {
			return lbl, s.paramArgNext[key]
		}
	}
	return "", ""
}
