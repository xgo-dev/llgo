package ipa

import (
	"cmp"
	"slices"

	"github.com/xgo-dev/llgo/internal/goir"
)

type paramIfaceSlotRef struct {
	slotKey       string
	viaTypeAssert bool
}

// paramIfaceIndex precomputes per-function parametric interface-receiver slots
// (e.g. `w.Write(...)` on `OpParam(0)` in `fmt.Fprintf` or `bisect.PrintMarker`
// and across `ForwardParams` chains) and concrete receiver sets for multi-method
// interface-set qualifiers (`#hash`, e.g. `fmt.State` passed to `fmt.Fprintf`).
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
			if cur[i].slotKey == ref.slotKey {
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
			})
		}
	}

	// Propagate interface-receiver slot requirements backward across ForwardParams
	// (e.g. bisect.PrintMarker(w) <- Matcher.stack(w) <- Matcher.Stack(w)), skipping
	// parameters already narrowed at the call site via IfaceArgs.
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
					if _, hasIfaceArg := findIfaceArg(e.IfaceArgs, pf.CalleeParam); hasIfaceArg {
						continue
					}
					slots := funcSlots[cid][pf.CalleeParam]
					if len(slots) == 0 {
						continue
					}
					for _, ref := range slots {
						if addSlot(uid, pf.CallerParam, ref) {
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
				return cmp.Compare(x.slotKey, y.slotKey)
			})
			m[pIdx] = slots
		}
	}

	// Precompute concrete receivers matching each `#hash` interface-set entry.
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

func (a *analyzeState) ifaceSlotMaySuspForRecv(
	ref paramIfaceSlotRef,
	concreteRecv string,
	funcID map[string]int,
	slotID map[string]int,
	maySusp []bool,
	slotMaySusp []bool,
) (susp bool, traceLabel string, traceKey string) {
	bare := bareSlotKeyOf(ref.slotKey)
	rmap := a.liveRecvSlots[concreteRecv]
	if rmap == nil {
		return true, "iface-unknown-recv:" + concreteRecv, ""
	}
	// If the call is qualified by a multi-method interface set (e.g. fmt.State U ByteWriter)
	// and concreteRecv does not implement all required slots, the call cannot dispatch to it.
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
		// Boxed concrete types have their complete static method set recorded in
		// liveRecvSlots; a missing method on a type-asserted interface check
		// (`if sw, ok := w.(io.StringWriter); ok`) is guaranteed false for concreteRecv.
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
		if maySusp[tid] {
			return true, "iface-cb:" + tgt.method, "fn:" + tgt.method
		}
		return false, "", ""
	}
	if tgt.embeddedSlot != "" {
		esi, okS := slotID[tgt.embeddedSlot]
		if !okS {
			return true, "iface-unindexed-emb:" + tgt.embeddedSlot, ""
		}
		if slotMaySusp[esi] {
			return true, "iface-emb:" + tgt.embeddedSlot, "slot:" + tgt.embeddedSlot
		}
		return false, "", ""
	}
	return true, "iface-empty-target:" + concreteRecv, ""
}

func (a *analyzeState) ifaceSlotMaySuspForSetHash(
	pi *paramIfaceIndex,
	ref paramIfaceSlotRef,
	ifaceSetHash string,
	funcID map[string]int,
	slotID map[string]int,
	maySusp []bool,
	slotMaySusp []bool,
) (susp bool, traceLabel string, traceKey string) {
	key := "#" + ifaceSetHash
	if _, known := a.ifaceMethodSets[key]; !known {
		if si, ok := slotID[ref.slotKey]; ok && !slotMaySusp[si] {
			return false, "", ""
		}
		return true, "iface:" + ref.slotKey, "slot:" + ref.slotKey
	}
	recvs := pi.ifaceSetRecvs[key]
	for _, recv := range recvs {
		if s, lbl, tk := a.ifaceSlotMaySuspForRecv(ref, recv, funcID, slotID, maySusp, slotMaySusp); s {
			return true, lbl, tk
		}
	}
	return false, "", ""
}

func (s *maySuspendSolver) applyCalleeParamArgs(uid, cid int, calleeLabel string, args goir.ParamCallEdge, mask uint64) bool {
	didChange := false
	cIfaceMap := s.paramIface.funcSlots[cid]
	for j := uint8(0); mask != 0 && j < 64; j++ {
		bit := uint64(1) << j
		if mask&bit == 0 {
			continue
		}
		mask &^= bit
		if ifaceSlots := cIfaceMap[j]; len(ifaceSlots) > 0 {
			if s.applyCalleeIfaceArg(uid, cid, j, bit, args, ifaceSlots) {
				didChange = true
			}
			continue
		}
		if s.applyCalleeFuncArg(uid, cid, calleeLabel, j, bit, args) {
			didChange = true
		}
	}
	return didChange
}

func (s *maySuspendSolver) applyCalleeIfaceArg(
	uid, cid int,
	j uint8,
	bit uint64,
	args goir.ParamCallEdge,
	ifaceSlots []paramIfaceSlotRef,
) bool {
	didChange := false
	if ia, hasIface := findIfaceArg(args.IfaceArgs, j); hasIface {
		if ia.ConcreteRecv == "" && ia.IfaceSetHash == "" {
			return false // Literal nil interface panics without suspending.
		}
		for _, ref := range ifaceSlots {
			var susp bool
			var lbl, tk string
			if ia.ConcreteRecv != "" {
				susp, lbl, tk = s.a.ifaceSlotMaySuspForRecv(ref, ia.ConcreteRecv, s.funcID, s.slotID, s.maySusp, s.slotMaySusp)
			} else {
				susp, lbl, tk = s.a.ifaceSlotMaySuspForSetHash(&s.paramIface, ref, ia.IfaceSetHash, s.funcID, s.slotID, s.maySusp, s.slotMaySusp)
			}
			if susp {
				if s.markParamArgSusp(cid, j, lbl, tk) {
					didChange = true
				}
				if s.setBase(uid, lbl, tk) {
					didChange = true
				}
				break
			}
		}
		return didChange
	}
	if pf, hasFwd := findForwardParam(args.ForwardParams, j); hasFwd {
		pBit := uint64(1) << pf.CallerParam
		if s.paramSuspMask[uid]&pBit == 0 {
			s.paramSuspMask[uid] |= pBit
			didChange = true
		}
		if s.forwardParamArgSusp(uid, pf.CallerParam, cid, j) {
			didChange = true
		}
		return didChange
	}
	for _, ref := range ifaceSlots {
		si, okS := s.slotID[ref.slotKey]
		if !okS || s.slotMaySusp[si] {
			nextPrefix := ""
			if okS {
				nextPrefix = "slot:"
			}
			if s.markParamArgSuspParts(cid, j, "iface:", ref.slotKey, nextPrefix, ref.slotKey) {
				didChange = true
			}
			if s.setBaseParts(uid, "iface:", ref.slotKey, nextPrefix, ref.slotKey) {
				didChange = true
			}
			break
		}
	}
	return didChange
}

func (s *maySuspendSolver) applyCalleeFuncArg(
	uid, cid int,
	calleeLabel string,
	j uint8,
	bit uint64,
	args goir.ParamCallEdge,
) bool {
	didChange := false
	if sa, hasStatic := findStaticArg(args.StaticArgs, j); hasStatic {
		targetSym, resolved := s.resolveStaticSym(sa)
		if !resolved {
			suspSig, sk := s.paramSigIsSusp(cid, j)
			if suspSig {
				lblPrefix, lblSym, nextPrefix, nextSym := "dynamic-cb:", calleeLabel, "", ""
				if sk != "" {
					lblPrefix, lblSym, nextPrefix, nextSym = "funcsig:", sk, "sig:", sk
				}
				if s.markParamArgSuspParts(cid, j, lblPrefix, lblSym, nextPrefix, nextSym) {
					didChange = true
				}
				if s.setBaseParts(uid, lblPrefix, lblSym, nextPrefix, nextSym) {
					didChange = true
				}
			}
			return didChange
		}
		if targetSym == "" {
			return false
		}
		tid, okT := s.funcID[targetSym]
		if !okT {
			if s.markParamArgSuspParts(cid, j, "unknown-cb:", targetSym, "", "") {
				didChange = true
			}
			if s.setBaseParts(uid, "unknown-cb:", targetSym, "", "") {
				didChange = true
			}
			return didChange
		}
		if s.maySusp[tid] && s.markParamArgSuspParts(cid, j, "cb:", targetSym, "fn:", targetSym) {
			didChange = true
		}
		if s.baseMaySusp[tid] {
			if s.setBaseParts(uid, "cb:", targetSym, "fn:", targetSym) {
				didChange = true
			}
		} else if s.factoryOwner[tid] >= 0 && s.factoryOwnerMask[tid] != 0 {
			if s.mergeFactoryOwner(uid, s.factoryOwner[tid], s.factoryOwnerMask[tid]) {
				didChange = true
			}
		} else if s.maySusp[tid] {
			if s.setBaseParts(uid, "cb:", targetSym, "fn:", targetSym) {
				didChange = true
			}
		}
		return didChange
	}
	if pf, hasFwd := findForwardParam(args.ForwardParams, j); hasFwd {
		pBit := uint64(1) << pf.CallerParam
		if s.paramSuspMask[uid]&pBit == 0 {
			s.paramSuspMask[uid] |= pBit
			didChange = true
		}
		if s.forwardParamArgSusp(uid, pf.CallerParam, cid, j) {
			didChange = true
		}
		return didChange
	}
	suspSig, sk := s.paramSigIsSusp(cid, j)
	if suspSig {
		lblPrefix, lblSym, nextPrefix, nextSym := "dynamic-cb:", calleeLabel, "", ""
		if sk != "" {
			lblPrefix, lblSym, nextPrefix, nextSym = "funcsig:", sk, "sig:", sk
		}
		if s.markParamArgSuspParts(cid, j, lblPrefix, lblSym, nextPrefix, nextSym) {
			didChange = true
		}
		if s.setBaseParts(uid, lblPrefix, lblSym, nextPrefix, nextSym) {
			didChange = true
		}
	}
	return didChange
}

func (s *maySuspendSolver) feedFactoryArgs(uid, cid int, fMask uint64, e goir.ParamCallEdge) bool {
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
				if s.actualArgMaySusp[cid]&bit == 0 {
					s.actualArgMaySusp[cid] |= bit
					changed = true
				}
				continue
			}
			if targetSym == "" {
				continue
			}
			tid, okT := s.funcID[targetSym]
			if !okT {
				if s.markParamArgSuspParts(cid, j, "unknown-cb:", targetSym, "", "") {
					changed = true
				}
			} else if s.maySusp[tid] {
				if s.markParamArgSuspParts(cid, j, "cb:", targetSym, "fn:", targetSym) {
					changed = true
				}
			}
		} else if pf, hasFwd := findForwardParam(e.ForwardParams, j); hasFwd {
			if s.forwardParamArgSusp(uid, pf.CallerParam, cid, j) {
				changed = true
			}
		} else if s.actualArgMaySusp[cid]&bit == 0 {
			s.actualArgMaySusp[cid] |= bit
			changed = true
		}
	}
	return changed
}

func (s *maySuspendSolver) stepFactoryCallSite(uid int, rec funcRecord, isShared bool, fc goir.FactoryCallSite) bool {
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
		} else if s.sigMaySusp[gi] {
			return s.setBase(uid, "funcsig:"+sk, "sig:"+sk)
		}
		return false
	}
	if s.baseMaySusp[c1ID] && s.setBase(uid, "factory-closure:"+c1Sym, "fn:"+c1Sym) {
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
				} else if s.maySusp[tid] && s.setBase(uid, "factory-cb:"+targetSym, "fn:"+targetSym) {
					changed = true
				}
			} else if pf, hasFwd := findForwardParam(fc.FactoryEdge.ForwardParams, j); hasFwd {
				pBit := uint64(1) << pf.CallerParam
				if s.paramSuspMask[uid]&pBit == 0 {
					s.paramSuspMask[uid] |= pBit
					changed = true
				}
			} else if s.setBase(uid, "dynamic-factory-cb:"+fc.FactoryEdge.Callee, "") {
				changed = true
			}
		}
	} else if s.factoryOwner[c1ID] >= 0 && s.maySusp[c1ID] {
		if s.setBase(uid, "factory-closure:"+c1Sym, "fn:"+c1Sym) {
			changed = true
		}
	}
	if mask := s.paramSuspMask[c1ID]; mask != 0 {
		if s.applyCalleeParamArgs(uid, c1ID, c1Sym, fc.CallArgs, mask) {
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

func findForwardParam(fwds []goir.ParamForward, calleeIdx uint8) (goir.ParamForward, bool) {
	for _, f := range fwds {
		if f.CalleeParam == calleeIdx {
			return f, true
		}
	}
	return goir.ParamForward{}, false
}

func findIfaceArg(args []goir.ParamIfaceArg, idx uint8) (goir.ParamIfaceArg, bool) {
	for _, a := range args {
		if a.ParamIdx == idx {
			return a, true
		}
	}
	return goir.ParamIfaceArg{}, false
}
