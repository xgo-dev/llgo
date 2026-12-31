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

func (a *analyzeState) buildParamIfaceIndex(
	reachFuncs []funcRecord,
	funcID map[string]int,
) paramIfaceIndex {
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
		if a.effectiveSharedStd[rec.pkgPath] || a.isOpenIfaceWorld() || a.anyMissingReach {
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

	// Propagate interface-receiver slot requirements backward across ForwardParams
	// (including []any element forwarding and local struct field pass-through),
	// skipping parameters/fields already narrowed at the call site via IfaceArgs.
	for changed := true; changed; {
		changed = false
		for uid, rec := range reachFuncs {
			if a.effectiveSharedStd[rec.pkgPath] || a.isOpenIfaceWorld() || a.anyMissingReach {
				continue
			}
			for _, e := range rec.fs.ParamCallEdges {
				cid, ok := funcID[e.Callee]
				if !ok || len(funcSlots[cid]) == 0 {
					continue
				}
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

func (a *analyzeState) ifaceSlotEffectForRecv(
	ref paramIfaceSlotRef,
	concreteRecv string,
	funcID map[string]int,
	slotID map[string]int,
	may []bool,
	slotMay []bool,
	boxedConcrete map[string]bool,
) (eff bool, traceLabel string, traceKey string) {
	bare := bareSlotKeyOf(ref.slotKey)
	rmap := a.liveRecvSlots[concreteRecv]
	if rmap == nil {
		// Concrete types with zero methods (e.g. int, string, bool, plain data
		// structs) are recorded in boxedConcrete when boxed into `any`, and can
		// never satisfy a non-empty interface type assertion (`v.(fmt.Stringer)`).
		if ref.viaTypeAssert && (boxedConcrete[concreteRecv] || boxedConcrete[canonicalRecvToBoxedKey(concreteRecv)]) {
			return false, "", ""
		}
		return true, "iface-unknown-recv:" + concreteRecv, ""
	}
	if reqSlots := a.ifaceMethodSets[ref.slotKey]; len(reqSlots) > 1 {
		for _, req := range reqSlots {
			if _, ok := rmap[req]; !ok {
				if ref.viaTypeAssert {
					return false, "", ""
				}
				return true, "iface-missing-req:" + concreteRecv + "." + req, ""
			}
		}
	}
	tgt, ok := rmap[bare]
	if !ok {
		if ref.viaTypeAssert {
			return false, "", ""
		}
		return true, "iface-missing-method:" + concreteRecv + "." + bare, ""
	}
	if tgt.method != "" {
		tid, okT := funcID[tgt.method]
		if !okT {
			return true, "iface-unindexed:" + tgt.method, ""
		}
		if may[tid] {
			return true, "iface-cb:" + tgt.method, "fn:" + tgt.method
		}
		return false, "", ""
	}
	if tgt.embeddedSlot != "" {
		esi, okS := slotID[tgt.embeddedSlot]
		if !okS {
			return true, "iface-unindexed-emb:" + tgt.embeddedSlot, ""
		}
		if slotMay[esi] {
			return true, "iface-emb:" + tgt.embeddedSlot, "slot:" + tgt.embeddedSlot
		}
		return false, "", ""
	}
	return true, "iface-empty-target:" + concreteRecv, ""
}

func (a *analyzeState) ifaceSlotEffectForSetHash(
	pi *paramIfaceIndex,
	ref paramIfaceSlotRef,
	ifaceSetHash string,
	funcID map[string]int,
	slotID map[string]int,
	may []bool,
	slotMay []bool,
	boxedConcrete map[string]bool,
) (eff bool, traceLabel string, traceKey string) {
	key := "#" + ifaceSetHash
	if _, known := a.ifaceMethodSets[key]; !known {
		if si, ok := slotID[ref.slotKey]; ok && !slotMay[si] {
			return false, "", ""
		}
		return true, "iface:" + ref.slotKey, "slot:" + ref.slotKey
	}
	recvs := pi.ifaceSetRecvs[key]
	for _, recv := range recvs {
		if e, lbl, tk := a.ifaceSlotEffectForRecv(ref, recv, funcID, slotID, may, slotMay, boxedConcrete); e {
			return true, lbl, tk
		}
	}
	return false, "", ""
}

func (s *parametricEffectSolver) applyCalleeParamArgs(uid, cid int, calleeLabel string, args goir.ParamCallEdge, mask uint64) (didChange bool, tainted bool) {
	cIfaceMap := s.paramIface.funcSlots[cid]
	for j := uint8(0); mask != 0 && j < 64; j++ {
		bit := uint64(1) << j
		if mask&bit == 0 {
			continue
		}
		mask &^= bit
		if ifaceSlots := cIfaceMap[j]; len(ifaceSlots) > 0 {
			ch, tn := s.applyCalleeIfaceArg(uid, cid, j, bit, args, ifaceSlots)
			if ch {
				didChange = true
			}
			if tn {
				tainted = true
			}
			continue
		}
		ch, tn := s.applyCalleeFuncArg(uid, cid, calleeLabel, j, bit, args)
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
	bit uint64,
	args goir.ParamCallEdge,
	ifaceSlots []paramIfaceSlotRef,
) (didChange bool, tainted bool) {
	fallbackSlot := func(ref paramIfaceSlotRef) {
		si, okS := s.slotID[ref.slotKey]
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

	// Group checks per slot ref because a *Struct parameter may carry distinct
	// field indices (fieldIdxPlus1) while direct/slice params have fieldIdxPlus1==0.
	for _, ref := range ifaceSlots {
		if !s.paramMeta.paramSlotSound(cid, j, ref.viaSliceElem, ref.fieldIdxPlus1) {
			fallbackSlot(ref)
			continue
		}
		if ia, hasIface := findIfaceArg(args.IfaceArgs, j, ref.fieldIdxPlus1); hasIface {
			if ref.viaSliceElem {
				if !ia.IsSliceLit {
					fallbackSlot(ref)
					continue
				}
				for _, er := range ia.ElemRecvs {
					if er == "" {
						continue // nil element panics without suspending
					}
					var eff bool
					var lbl, tk string
					if er[0] == '#' {
						eff, lbl, tk = s.a.ifaceSlotEffectForSetHash(s.paramIface, ref, er[1:], s.funcID, s.slotID, s.may, s.slotMay, s.paramMeta.boxedConcrete)
					} else {
						eff, lbl, tk = s.a.ifaceSlotEffectForRecv(ref, er, s.funcID, s.slotID, s.may, s.slotMay, s.paramMeta.boxedConcrete)
					}
					if eff {
						tainted = true
						if s.markParamArg(cid, j, lbl, tk) {
							didChange = true
						}
						if s.setBase(uid, lbl, tk) {
							didChange = true
						}
						break
					}
				}
				continue
			}
			if ia.IsSliceLit {
				fallbackSlot(ref)
				continue
			}
			if ia.ConcreteRecv == "" && ia.IfaceSetHash == "" {
				continue // Literal nil interface panics without suspending.
			}
			var eff bool
			var lbl, tk string
			if ia.ConcreteRecv != "" {
				eff, lbl, tk = s.a.ifaceSlotEffectForRecv(ref, ia.ConcreteRecv, s.funcID, s.slotID, s.may, s.slotMay, s.paramMeta.boxedConcrete)
			} else {
				eff, lbl, tk = s.a.ifaceSlotEffectForSetHash(s.paramIface, ref, ia.IfaceSetHash, s.funcID, s.slotID, s.may, s.slotMay, s.paramMeta.boxedConcrete)
			}
			if eff {
				tainted = true
				if s.markParamArg(cid, j, lbl, tk) {
					didChange = true
				}
				if s.setBase(uid, lbl, tk) {
					didChange = true
				}
			}
			continue
		}
		if pf, hasFwd := findForwardParam(args.ForwardParams, j, ref.fieldIdxPlus1); hasFwd {
			pBit := uint64(1) << pf.CallerParam
			if s.paramMask[uid]&pBit == 0 {
				s.paramMask[uid] |= pBit
				didChange = true
			}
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
	bit uint64,
	args goir.ParamCallEdge,
) (didChange bool, tainted bool) {
	if sa, hasStatic := findStaticArg(args.StaticArgs, j); hasStatic {
		targetSym, resolved := s.resolveStaticSym(sa)
		if !resolved {
			effSig, sk := s.paramSigHasEffect(cid, j)
			if effSig {
				tainted = true
				lblPrefix, lblSym, nextPrefix, nextSym := "dynamic-cb:", calleeLabel, "", ""
				if sk != "" {
					lblPrefix, lblSym, nextPrefix, nextSym = "funcsig:", sk, "sig:", sk
				}
				if s.markParamArgParts(cid, j, lblPrefix, lblSym, nextPrefix, nextSym) {
					didChange = true
				}
				if s.setBaseParts(uid, lblPrefix, lblSym, nextPrefix, nextSym) {
					didChange = true
				}
			}
			return didChange, tainted
		}
		if targetSym == "" {
			return false, false
		}
		tid, okT := s.funcID[targetSym]
		if !okT {
			tainted = true
			if s.markParamArgParts(cid, j, "unknown-cb:", targetSym, "", "") {
				didChange = true
			}
			if s.setBaseParts(uid, "unknown-cb:", targetSym, "", "") {
				didChange = true
			}
			return didChange, tainted
		}
		// 2nd-order higher-order callback resolution (e.g. slices.Sorted(maps.Keys(m))):
		// When targetSym is itself a pure parametric function (!base[tid],
		// paramMask[tid] != 0, no unapplied factoryOwner) AND cid's invocations
		// of param j are completely enumerated in paramInvokeSites[cid][j],
		// evaluate targetSym strictly against cid's actual call-site arguments
		// rather than tainting uid from unrelated callers of targetSym.
		if !s.base[tid] && s.paramMask[tid] != 0 && s.factoryOwner[tid] < 0 {
			if sites, complete := s.paramMeta.paramInvokeComplete(cid, j); complete {
				for _, site := range sites {
					ch, tn := s.applyCalleeParamArgs(uid, tid, targetSym, site.callArgs, s.paramMask[tid])
					if ch {
						didChange = true
					}
					if tn {
						tainted = true
					}
				}
				if tainted && s.markParamArgParts(cid, j, "cb:", targetSym, "fn:", targetSym) {
					didChange = true
				}
				return didChange, tainted
			}
		}
		if s.may[tid] {
			tainted = true
			if s.markParamArgParts(cid, j, "cb:", targetSym, "fn:", targetSym) {
				didChange = true
			}
		}
		if s.base[tid] {
			tainted = true
			if s.setBaseParts(uid, "cb:", targetSym, "fn:", targetSym) {
				didChange = true
			}
		} else if s.factoryOwner[tid] >= 0 && s.factoryOwnerMask[tid] != 0 {
			if s.mergeFactoryOwner(uid, s.factoryOwner[tid], s.factoryOwnerMask[tid]) {
				didChange = true
			}
		} else if s.may[tid] {
			tainted = true
			if s.setBaseParts(uid, "cb:", targetSym, "fn:", targetSym) {
				didChange = true
			}
		}
		return didChange, tainted
	}
	if pf, hasFwd := findForwardParam(args.ForwardParams, j, 0); hasFwd {
		pBit := uint64(1) << pf.CallerParam
		if s.paramMask[uid]&pBit == 0 {
			s.paramMask[uid] |= pBit
			didChange = true
		}
		if s.actualArg[uid]&pBit != 0 {
			tainted = true
			if s.forwardParamArg(uid, pf.CallerParam, cid, j) {
				didChange = true
			}
		}
		return didChange, tainted
	}
	effSig, sk := s.paramSigHasEffect(cid, j)
	if effSig {
		tainted = true
		lblPrefix, lblSym, nextPrefix, nextSym := "dynamic-cb:", calleeLabel, "", ""
		if sk != "" {
			lblPrefix, lblSym, nextPrefix, nextSym = "funcsig:", sk, "sig:", sk
		}
		if s.markParamArgParts(cid, j, lblPrefix, lblSym, nextPrefix, nextSym) {
			didChange = true
		}
		if s.setBaseParts(uid, lblPrefix, lblSym, nextPrefix, nextSym) {
			didChange = true
		}
	}
	return didChange, tainted
}

func (s *parametricEffectSolver) feedFactoryArgs(uid, cid int, fMask uint64, e goir.ParamCallEdge) bool {
	changed := false
	for j := uint8(0); fMask != 0 && j < 64; j++ {
		bit := uint64(1) << j
		if fMask&bit == 0 {
			continue
		}
		fMask &^= bit
		if sa, hasStatic := findStaticArg(e.StaticArgs, j); hasStatic {
			targetSym, resolved := s.resolveStaticSym(sa)
			if !resolved {
				if s.actualArg[cid]&bit == 0 {
					s.actualArg[cid] |= bit
					changed = true
				}
				continue
			}
			if targetSym == "" {
				continue
			}
			tid, okT := s.funcID[targetSym]
			if !okT {
				if s.markParamArgParts(cid, j, "unknown-cb:", targetSym, "", "") {
					changed = true
				}
			} else if s.may[tid] {
				if s.markParamArgParts(cid, j, "cb:", targetSym, "fn:", targetSym) {
					changed = true
				}
			}
		} else if pf, hasFwd := findForwardParam(e.ForwardParams, j, 0); hasFwd {
			if s.forwardParamArg(uid, pf.CallerParam, cid, j) {
				changed = true
			}
		} else if s.actualArg[cid]&bit == 0 {
			s.actualArg[cid] |= bit
			changed = true
		}
	}
	return changed
}

func (s *parametricEffectSolver) stepFactoryCallSite(uid int, rec funcRecord, isShared bool, fc goir.FactoryCallSite) bool {
	changed := false
	fid, okF := s.funcID[fc.FactoryEdge.Callee]
	c1Sym := ""
	if okF {
		c1Sym = s.reachFuncs[fid].fs.FactoryClosureSym
	}
	c1ID, okC1 := s.funcID[c1Sym]
	if !okF || c1Sym == "" || !okC1 {
		sk := fc.CallArgs.Callee
		if sk == "" || !s.funcSigIdx.enabled || isShared || rec.pkgPath == "runtime" {
			return s.setBase(uid, "non-factory:"+fc.FactoryEdge.Callee, "")
		}
		if gi, okG := s.sigIdxByKey[sk]; !okG {
			return s.setBase(uid, "unindexed-indirect-sig:"+sk, "")
		} else if s.sigMay[gi] {
			return s.setBase(uid, "funcsig:"+sk, "sig:"+sk)
		}
		return false
	}
	if s.base[c1ID] && s.setBase(uid, "factory-closure:"+c1Sym, "fn:"+c1Sym) {
		changed = true
	}
	if s.factoryOwner[c1ID] == fid {
		fMask := s.factoryOwnerMask[c1ID]
		for j := uint8(0); fMask != 0 && j < 64; j++ {
			bit := uint64(1) << j
			if fMask&bit == 0 {
				continue
			}
			fMask &^= bit
			if sa, hasStatic := findStaticArg(fc.FactoryEdge.StaticArgs, j); hasStatic {
				targetSym, resolved := s.resolveStaticSym(sa)
				if !resolved {
					if s.setBase(uid, "dynamic-factory-cb:"+fc.FactoryEdge.Callee, "") {
						changed = true
					}
					continue
				}
				if targetSym == "" {
					continue
				}
				tid, okT := s.funcID[targetSym]
				if !okT {
					if s.setBase(uid, "unknown-factory-cb:"+targetSym, "") {
						changed = true
					}
				} else if s.may[tid] && s.setBase(uid, "factory-cb:"+targetSym, "fn:"+targetSym) {
					changed = true
				}
			} else if pf, hasFwd := findForwardParam(fc.FactoryEdge.ForwardParams, j, 0); hasFwd {
				pBit := uint64(1) << pf.CallerParam
				if s.paramMask[uid]&pBit == 0 {
					s.paramMask[uid] |= pBit
					changed = true
				}
			} else if s.setBase(uid, "dynamic-factory-cb:"+fc.FactoryEdge.Callee, "") {
				changed = true
			}
		}
	} else if s.factoryOwner[c1ID] >= 0 && s.may[c1ID] {
		if s.setBase(uid, "factory-closure:"+c1Sym, "fn:"+c1Sym) {
			changed = true
		}
	}
	if mask := s.paramMask[c1ID]; mask != 0 {
		if ch, _ := s.applyCalleeParamArgs(uid, c1ID, c1Sym, fc.CallArgs, mask); ch {
			changed = true
		}
	}
	return changed
}

func findStaticArg(args []goir.ParamStaticArg, idx uint8) (goir.ParamStaticArg, bool) {
	for _, a := range args {
		if a.ParamIdx == idx {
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
			s.trace.recordFuncSeed(s.reachFuncs[uid].fs.Sym, lbl)
		} else {
			s.trace.recordFuncEdge(s.reachFuncs[uid].fs.Sym, lbl, nextPrefix+nextSym)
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
