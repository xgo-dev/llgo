package ipa

import (
	"strings"

	"github.com/xgo-dev/llgo/internal/goir"
)

type globalFuncKind uint8

const (
	globalFuncSig globalFuncKind = iota
	globalFuncNil
	globalFuncDirect
	globalFuncFactory
)

type resolvedGlobalFunc struct {
	kind        globalFuncKind
	targetSym   string
	callArgs    goir.ParamCallEdge
	factorySite goir.FactoryCallSite
	sigKey      string
}

type globalIfaceKind uint8

const (
	globalIfaceSlot globalIfaceKind = iota
	globalIfaceNil
	globalIfaceConcrete
)

type resolvedGlobalIface struct {
	kind         globalIfaceKind
	concreteRecv string
	slotKey      string
}

type indirectSigKind uint8

const (
	indirectSigOpen indirectSigKind = iota
	indirectSigRuntimeHook
	indirectSigClosed
)

type resolvedFactoryCall struct {
	resolved bool
	fid      int
	c1Sym    string
	c1ID     int
	sigKey   string
}

type funcArgKind uint8

const (
	funcArgSig funcArgKind = iota
	funcArgStaticNil
	funcArgStaticFunc
	funcArgStaticUnknown
	funcArgForward
)

type resolvedFuncArg struct {
	kind        funcArgKind
	tid         int
	targetSym   string
	callerParam uint8
	sigID       int
	sigKey      string
	sigClosed   bool
}

type ifaceTargetKind uint8

const (
	ifaceTargetNil ifaceTargetKind = iota
	ifaceTargetFunc
	ifaceTargetFuncWrap // pointer receiver calling promoted value-receiver method (may rtPanicWrap on nil)
	ifaceTargetSlot
	ifaceTargetUnknown
)

func isValueRecvMethodSym(sym string) bool {
	return strings.HasPrefix(sym, "(") && !strings.HasPrefix(sym, "(*")
}

// callResolution is the single-authority whole-program call-target and
// call-site resolution view built once in propagateCallFacts and shared by
// MayAtomic, Safepoint/Panic/Recover/Alloc (with ExplainFuncAttrs / ipa --why),
// MaySuspend, and publishParametricFacts. Every call mechanism (DirectCalls,
// ParamCallEdges, ParamCallMask, ParamIfaceCalls, FactoryClosureCalls,
// FactoryOwnerSym, GlobalFuncCalls, GlobalIfaceCalls, IfaceCallSlots,
// IndirectCallSigs, validImmutableGlobals) resolves through one set of helpers.
type callResolution struct {
	a                *analyzeState
	reachFuncs       []funcRecord
	funcID           map[string]int
	calledSlots      []string
	slotID           map[string]int
	slotDelegIDs     [][]int
	slotTargetIDs    [][]int
	slotUnresolved   []string
	funcSigIdx       closedFuncSigIndex
	sigIdxByKey      map[string]int
	paramMeta        paramCallMeta
	paramIface       paramIfaceIndex
	specialIfaceSlot []map[string]bool

	// Precomputed structural parametric call-graph facts shared by MayAtomic,
	// MaySuspend, and Safepoint/Panic/Recover/Alloc solvers.
	paramMask            []uint64
	paramFailReason      []string
	factoryOwner         []int
	factoryOwnerMask     []uint64
	factoryConflictCalle [][]int
	paramFwdCallee       []map[uint8]int
}

func (a *analyzeState) newCallResolution(
	reachFuncs []funcRecord,
	funcID map[string]int,
	calledSlots []string,
	slotID map[string]int,
	slotDelegIDs [][]int,
	funcSigIdx closedFuncSigIndex,
	sigIdxByKey map[string]int,
	escRes escapeFactsResult,
) *callResolution {
	numFuncs := len(reachFuncs)
	numSlots := len(calledSlots)
	cr := &callResolution{
		a:                    a,
		reachFuncs:           reachFuncs,
		funcID:               funcID,
		calledSlots:          calledSlots,
		slotID:               slotID,
		slotDelegIDs:         slotDelegIDs,
		slotTargetIDs:        make([][]int, numSlots),
		slotUnresolved:       make([]string, numSlots),
		funcSigIdx:           funcSigIdx,
		sigIdxByKey:          sigIdxByKey,
		paramMeta:            a.buildParamCallMeta(reachFuncs, funcID, calledSlots, funcSigIdx, sigIdxByKey, escRes),
		specialIfaceSlot:     make([]map[string]bool, numFuncs),
		paramMask:            make([]uint64, numFuncs),
		paramFailReason:      make([]string, numFuncs),
		factoryOwner:         make([]int, numFuncs),
		factoryOwnerMask:     make([]uint64, numFuncs),
		factoryConflictCalle: make([][]int, numFuncs),
	}
	cr.paramIface = cr.buildParamIfaceIndex()
	if a.attrTrace != nil {
		cr.paramFwdCallee = make([]map[uint8]int, numFuncs)
	}
	for i := range numFuncs {
		cr.factoryOwner[i] = -1
	}

	for si, sl := range calledSlots {
		for _, tgt := range a.sortedSlotTargets[sl] {
			if tid, ok := funcID[tgt]; ok {
				cr.slotTargetIDs[si] = append(cr.slotTargetIDs[si], tid)
			} else if cr.slotUnresolved[si] == "" {
				cr.slotUnresolved[si] = tgt
			}
		}
	}

	cr.initParametricStructure()
	cr.propagateParametricStructure()
	return cr
}

func (cr *callResolution) setParamFail(uid int, reason string) {
	if cr.paramFailReason[uid] == "" && reason != "" {
		cr.paramFailReason[uid] = reason
	}
}

func (cr *callResolution) recordParamFwd(uid int, callerParam uint8, calleeID int) {
	if cr.paramFwdCallee == nil {
		return
	}
	m := cr.paramFwdCallee[uid]
	if m == nil {
		m = make(map[uint8]int, 2)
		cr.paramFwdCallee[uid] = m
	}
	if _, exists := m[callerParam]; !exists {
		m[callerParam] = calleeID
	}
}

func (cr *callResolution) mergeFactoryOwner(uid, owner int, mask uint64, calleeID int) bool {
	if owner < 0 || mask == 0 {
		return false
	}
	if cr.a.effectiveSharedStd[cr.reachFuncs[uid].pkgPath] || cr.a.isOpenIfaceWorld() {
		if cr.paramFailReason[uid] == "" {
			cr.paramFailReason[uid] = "factory-shared"
			return true
		}
		return false
	}
	if cr.factoryOwner[uid] < 0 {
		cr.factoryOwner[uid] = owner
		cr.factoryOwnerMask[uid] = mask
		return true
	}
	if cr.factoryOwner[uid] == owner {
		if cr.factoryOwnerMask[uid]|mask != cr.factoryOwnerMask[uid] {
			cr.factoryOwnerMask[uid] |= mask
			return true
		}
		return false
	}
	// Multiple distinct factory owners reached from uid: record the conflicting
	// callee so effect solvers conservatively merge its full solved effects
	// instead of stamping unrelated bits.
	for _, prev := range cr.factoryConflictCalle[uid] {
		if prev == calleeID {
			return false
		}
	}
	cr.factoryConflictCalle[uid] = append(cr.factoryConflictCalle[uid], calleeID)
	return true
}

func (cr *callResolution) initParametricStructure() {
	a := cr.a
	for uid, rec := range cr.reachFuncs {
		fs := rec.fs
		if isPureStdIntrinsic(fs.Sym) || (fs.IsDecl && isArchSIMDIntrinsic(fs.Sym)) {
			continue
		}
		isShared := a.effectiveSharedStd[rec.pkgPath]
		if fs.ParamCallMask != 0 {
			if !cr.funcSigIdx.enabled || isShared || rec.pkgPath == "runtime" || a.isOpenIfaceWorld() {
				cr.setParamFail(uid, "param-call-conservative")
			} else {
				cr.paramMask[uid] |= fs.ParamCallMask
			}
		}
		if len(fs.ParamIfaceCalls) > 0 || len(fs.GlobalIfaceCalls) > 0 {
			if a.isOpenIfaceWorld() || isShared || a.anyMissingReach {
				sl := ""
				if len(fs.ParamIfaceCalls) > 0 {
					sl = fs.ParamIfaceCalls[0].SlotKey
				} else {
					sl = fs.GlobalIfaceCalls[0].SlotKey
				}
				cr.setParamFail(uid, "open-or-shared-iface:"+sl)
			} else {
				sm := make(map[string]bool, len(fs.ParamIfaceCalls)+len(fs.GlobalIfaceCalls))
				for _, pic := range fs.ParamIfaceCalls {
					if pic.SlotKey == "" {
						continue
					}
					if _, ok := cr.slotID[pic.SlotKey]; !ok {
						cr.setParamFail(uid, "unindexed-iface:"+pic.SlotKey)
					} else if pic.ParamIdx < 64 {
						cr.paramMask[uid] |= 1 << pic.ParamIdx
						sm[pic.SlotKey] = true
					}
				}
				for _, gic := range fs.GlobalIfaceCalls {
					if gic.SlotKey == "" {
						continue
					}
					sm[gic.SlotKey] = true
					rg := cr.resolveGlobalIfaceCall(uid, gic)
					if rg.kind == globalIfaceNil || rg.kind == globalIfaceConcrete {
						continue
					}
					if _, ok := cr.slotID[gic.SlotKey]; !ok {
						cr.setParamFail(uid, "unindexed-iface:"+gic.SlotKey)
					}
				}
				if len(sm) > 0 {
					cr.specialIfaceSlot[uid] = sm
				}
			}
		}
		if fs.FactoryOwnerSym != "" && fs.FactoryOwnerParamMask != 0 {
			if oid, ok := cr.funcID[fs.FactoryOwnerSym]; ok && !isShared && !a.isOpenIfaceWorld() {
				cr.factoryOwner[uid] = oid
				cr.factoryOwnerMask[uid] = fs.FactoryOwnerParamMask
			} else {
				cr.setParamFail(uid, "factory-owner-unknown:"+fs.FactoryOwnerSym)
			}
		}
	}
}

func (cr *callResolution) propagateParametricStructure() {
	var applyArgsStruct func(uid, cid int, args goir.ParamCallEdge, depth int) bool
	applyArgsStruct = func(uid, cid int, args goir.ParamCallEdge, depth int) bool {
		if depth > 4 {
			return false
		}
		changed := false
		mask := cr.paramMask[cid]
		cIfaceMap := cr.paramIface.funcSlots[cid]
		for j := uint8(0); mask != 0 && j < 64; j++ {
			bit := uint64(1) << j
			if mask&bit == 0 {
				continue
			}
			mask &^= bit
			if ifaceSlots := cIfaceMap[j]; len(ifaceSlots) > 0 {
				for _, ref := range ifaceSlots {
					if !cr.paramMeta.paramSlotSound(cid, j, ref.viaSliceElem, ref.fieldIdxPlus1) {
						continue
					}
					if _, hasIface := findIfaceArg(args.IfaceArgs, j, ref.fieldIdxPlus1); hasIface {
						continue
					}
					if pf, hasFwd := findForwardParam(args.ForwardParams, j, ref.fieldIdxPlus1); hasFwd {
						pBit := uint64(1) << pf.CallerParam
						if cr.paramMask[uid]&pBit == 0 {
							cr.paramMask[uid] |= pBit
							cr.recordParamFwd(uid, pf.CallerParam, cid)
							changed = true
						}
					}
				}
				continue
			}
			arg := cr.resolveFuncArg(cid, j, args)
			switch arg.kind {
			case funcArgForward:
				pBit := uint64(1) << arg.callerParam
				if cr.paramMask[uid]&pBit == 0 {
					cr.paramMask[uid] |= pBit
					cr.recordParamFwd(uid, arg.callerParam, cid)
					changed = true
				}
			case funcArgStaticFunc:
				if cr.factoryOwner[arg.tid] >= 0 && cr.factoryOwnerMask[arg.tid] != 0 {
					if cr.mergeFactoryOwner(uid, cr.factoryOwner[arg.tid], cr.factoryOwnerMask[arg.tid], arg.tid) {
						changed = true
					}
				} else if cr.paramMask[arg.tid] != 0 {
					if sites, complete := cr.paramMeta.paramInvokeComplete(cid, j); complete {
						for _, site := range sites {
							if applyArgsStruct(uid, arg.tid, site.callArgs, depth+1) {
								changed = true
							}
						}
					}
				}
			}
		}
		return changed
	}

	stepDirectStruct := func(uid int, callee string, e goir.ParamCallEdge) bool {
		cid, ok := cr.funcID[callee]
		if !ok {
			return false
		}
		changed := false
		if cr.factoryOwner[cid] >= 0 && cr.factoryOwnerMask[cid] != 0 {
			if cr.mergeFactoryOwner(uid, cr.factoryOwner[cid], cr.factoryOwnerMask[cid], cid) {
				changed = true
			}
		}
		if cr.paramMask[cid] != 0 && applyArgsStruct(uid, cid, e, 0) {
			changed = true
		}
		return changed
	}

	stepFactoryStruct := func(uid int, fc goir.FactoryCallSite) bool {
		res := cr.resolveFactoryCallSite(uid, fc)
		if !res.resolved {
			return false
		}
		changed := false
		if cr.factoryOwner[res.c1ID] == res.fid {
			fMask := cr.factoryOwnerMask[res.c1ID]
			for j := uint8(0); fMask != 0 && j < 64; j++ {
				bit := uint64(1) << j
				if fMask&bit == 0 {
					continue
				}
				fMask &^= bit
				if arg := cr.resolveFuncArg(res.fid, j, fc.FactoryEdge); arg.kind == funcArgForward {
					pBit := uint64(1) << arg.callerParam
					if cr.paramMask[uid]&pBit == 0 {
						cr.paramMask[uid] |= pBit
						cr.recordParamFwd(uid, arg.callerParam, res.c1ID)
						changed = true
					}
				}
			}
		}
		if cr.paramMask[res.c1ID] != 0 && applyArgsStruct(uid, res.c1ID, fc.CallArgs, 0) {
			changed = true
		}
		return changed
	}

	for changed := true; changed; {
		changed = false
		for uid, rec := range cr.reachFuncs {
			fs := rec.fs
			if isPureStdIntrinsic(fs.Sym) || (fs.IsDecl && isArchSIMDIntrinsic(fs.Sym)) {
				continue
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
				if cr.factoryOwner[cid] >= 0 && cr.factoryOwnerMask[cid] != 0 {
					if cr.mergeFactoryOwner(uid, cr.factoryOwner[cid], cr.factoryOwnerMask[cid], cid) {
						changed = true
					}
				}
			}
			for _, e := range fs.ParamCallEdges {
				if stepDirectStruct(uid, e.Callee, e) {
					changed = true
				}
			}
			for _, fc := range fs.FactoryClosureCalls {
				if stepFactoryStruct(uid, fc) {
					changed = true
				}
			}
			for _, gc := range fs.GlobalFuncCalls {
				rg := cr.resolveGlobalFuncCall(uid, gc)
				switch rg.kind {
				case globalFuncDirect:
					if stepDirectStruct(uid, rg.targetSym, rg.callArgs) {
						changed = true
					}
				case globalFuncFactory:
					if stepFactoryStruct(uid, rg.factorySite) {
						changed = true
					}
				}
			}
		}
	}
}

func (cr *callResolution) resolveGlobalFuncCall(uid int, gc goir.GlobalFuncCall) resolvedGlobalFunc {
	a := cr.a
	isShared := a.effectiveSharedStd[cr.reachFuncs[uid].pkgPath]
	if b, ok := a.validImmutableGlobals[gc.GlobalSym]; ok && !b.IsIface && !isShared && !a.isOpenIfaceWorld() {
		switch b.Kind {
		case goir.ImmutableGlobalNil:
			return resolvedGlobalFunc{kind: globalFuncNil}
		case goir.ImmutableGlobalFunc:
			return resolvedGlobalFunc{
				kind:      globalFuncDirect,
				targetSym: b.StaticSym,
				callArgs:  gc.CallArgs,
			}
		case goir.ImmutableGlobalFactory:
			return resolvedGlobalFunc{
				kind: globalFuncFactory,
				factorySite: goir.FactoryCallSite{
					FactoryEdge: b.FactoryEdge,
					CallArgs:    gc.CallArgs,
				},
			}
		}
	}
	return resolvedGlobalFunc{
		kind:   globalFuncSig,
		sigKey: gc.SigKey,
	}
}

func (cr *callResolution) resolveGlobalIfaceCall(uid int, gic goir.GlobalIfaceCall) resolvedGlobalIface {
	a := cr.a
	isShared := a.effectiveSharedStd[cr.reachFuncs[uid].pkgPath]
	if b, ok := a.validImmutableGlobals[gic.GlobalSym]; ok && b.IsIface && !isShared && !a.isOpenIfaceWorld() {
		switch b.Kind {
		case goir.ImmutableGlobalNil:
			return resolvedGlobalIface{kind: globalIfaceNil}
		case goir.ImmutableGlobalIfaceConcrete:
			return resolvedGlobalIface{
				kind:         globalIfaceConcrete,
				concreteRecv: b.StaticSym,
				slotKey:      gic.SlotKey,
			}
		}
	}
	return resolvedGlobalIface{
		kind:    globalIfaceSlot,
		slotKey: gic.SlotKey,
	}
}

func (cr *callResolution) resolveIfaceSlot(uid int, sl string) (si int, closed bool, reason string) {
	a := cr.a
	if a.isOpenIfaceWorld() || a.effectiveSharedStd[cr.reachFuncs[uid].pkgPath] {
		return -1, false, "open-or-shared-iface:" + sl
	}
	if si, ok := cr.slotID[sl]; ok {
		return si, true, ""
	}
	return -1, false, "unindexed-iface:" + sl
}

func (cr *callResolution) resolveIndirectSig(uid int, sk string) (gi int, kind indirectSigKind, reason string) {
	rec := cr.reachFuncs[uid]
	if sk == "" {
		return -1, indirectSigOpen, "has-indirect-call"
	}
	if isNonSuspendingRuntimeSig(rec.fs.Sym, rec.pkgPath, sk) {
		return -1, indirectSigRuntimeHook, sk
	}
	isShared := cr.a.effectiveSharedStd[rec.pkgPath]
	if !cr.funcSigIdx.enabled || isShared || rec.pkgPath == "runtime" {
		if rec.pkgPath == "runtime" {
			return -1, indirectSigOpen, "runtime-indirect:" + sk
		}
		if isShared {
			return -1, indirectSigOpen, "shared-indirect:" + sk
		}
		return -1, indirectSigOpen, "indirect-sig-disabled:" + sk
	}
	if gi, ok := cr.sigIdxByKey[sk]; ok {
		return gi, indirectSigClosed, ""
	}
	return -1, indirectSigOpen, "unindexed-indirect-sig:" + sk
}

func (cr *callResolution) resolveParamSig(uid int, pIdx uint8) (gi int, sigKey string, closed bool) {
	rec := cr.reachFuncs[uid]
	if !cr.funcSigIdx.enabled || cr.a.effectiveSharedStd[rec.pkgPath] || rec.pkgPath == "runtime" {
		return -1, "", false
	}
	pm := cr.paramMeta.paramSigID[uid]
	if pm == nil {
		return -1, "", false
	}
	id, ok := pm[pIdx]
	if !ok || id < 0 {
		return -1, "", false
	}
	return id, cr.funcSigIdx.sigs[id], true
}

func (cr *callResolution) resolveFactoryCallSite(_ int, fc goir.FactoryCallSite) resolvedFactoryCall {
	fid, okF := cr.funcID[fc.FactoryEdge.Callee]
	if okF {
		if c1Sym := cr.reachFuncs[fid].fs.FactoryClosureSym; c1Sym != "" {
			if c1ID, okC1 := cr.funcID[c1Sym]; okC1 {
				return resolvedFactoryCall{
					resolved: true,
					fid:      fid,
					c1Sym:    c1Sym,
					c1ID:     c1ID,
				}
			}
		}
	}
	return resolvedFactoryCall{
		resolved: false,
		sigKey:   fc.CallArgs.Callee,
	}
}

func (cr *callResolution) resolveFuncArg(cid int, j uint8, args goir.ParamCallEdge) resolvedFuncArg {
	if sa, hasStatic := findStaticArg(args.StaticArgs, j); hasStatic {
		targetSym, resolved := cr.paramMeta.resolveStaticSym(sa)
		if !resolved {
			gi, sk, closed := cr.resolveParamSig(cid, j)
			return resolvedFuncArg{kind: funcArgSig, sigID: gi, sigKey: sk, sigClosed: closed}
		}
		if targetSym == "" {
			return resolvedFuncArg{kind: funcArgStaticNil}
		}
		if tid, okT := cr.funcID[targetSym]; okT {
			return resolvedFuncArg{kind: funcArgStaticFunc, tid: tid, targetSym: targetSym}
		}
		return resolvedFuncArg{kind: funcArgStaticUnknown, targetSym: targetSym}
	}
	if pf, hasFwd := findForwardParam(args.ForwardParams, j, 0); hasFwd {
		return resolvedFuncArg{kind: funcArgForward, callerParam: pf.CallerParam}
	}
	gi, sk, closed := cr.resolveParamSig(cid, j)
	return resolvedFuncArg{kind: funcArgSig, sigID: gi, sigKey: sk, sigClosed: closed}
}

func (cr *callResolution) visitFallbackSlot(slotKey string, visit func(kind ifaceTargetKind, id int, label, traceKey string) bool) {
	if si, ok := cr.slotID[slotKey]; ok {
		visit(ifaceTargetSlot, si, "iface:"+slotKey, "slot:"+slotKey)
		return
	}
	visit(ifaceTargetUnknown, -1, "iface:"+slotKey, "")
}

// visitIfaceArgTargets resolves one parametric interface call (ref) against
// call-site argument ia (literal nil, concrete receiver, #hash interface set,
// or []any / ...any slice literal) and invokes visit for each target.
// Returning false from visit stops iteration early.
func (cr *callResolution) visitIfaceArgTargets(
	ref paramIfaceSlotRef,
	ia goir.ParamIfaceArg,
	visit func(kind ifaceTargetKind, id int, label, traceKey string) bool,
) {
	if ref.viaSliceElem {
		if !ia.IsSliceLit {
			cr.visitFallbackSlot(ref.slotKey, visit)
			return
		}
		for _, er := range ia.ElemRecvs {
			if er == "" {
				if !visit(ifaceTargetNil, -1, "", "") {
					return
				}
				continue
			}
			stopped := false
			cb := func(k ifaceTargetKind, id int, lbl, tk string) bool {
				if !visit(k, id, lbl, tk) {
					stopped = true
					return false
				}
				return true
			}
			if er[0] == '#' {
				cr.visitIfaceSlotForSetHash(ref, er[1:], cb)
			} else {
				cr.visitIfaceSlotForRecv(ref, er, cb)
			}
			if stopped {
				return
			}
		}
		return
	}
	if ia.IsSliceLit {
		cr.visitFallbackSlot(ref.slotKey, visit)
		return
	}
	if ia.ConcreteRecv == "" && ia.IfaceSetHash == "" {
		visit(ifaceTargetNil, -1, "", "")
		return
	}
	if ia.ConcreteRecv != "" {
		cr.visitIfaceSlotForRecv(ref, ia.ConcreteRecv, visit)
		return
	}
	cr.visitIfaceSlotForSetHash(ref, ia.IfaceSetHash, visit)
}

func (cr *callResolution) visitIfaceSlotForSetHash(
	ref paramIfaceSlotRef,
	ifaceSetHash string,
	visit func(kind ifaceTargetKind, id int, label, traceKey string) bool,
) {
	key := "#" + ifaceSetHash
	if _, known := cr.a.ifaceMethodSets[key]; !known {
		cr.visitFallbackSlot(ref.slotKey, visit)
		return
	}
	for _, recv := range cr.paramIface.ifaceSetRecvs[key] {
		stopped := false
		cr.visitIfaceSlotForRecv(ref, recv, func(kind ifaceTargetKind, id int, label, traceKey string) bool {
			if !visit(kind, id, label, traceKey) {
				stopped = true
				return false
			}
			return true
		})
		if stopped {
			return
		}
	}
}

func (cr *callResolution) visitIfaceSlotForRecv(
	ref paramIfaceSlotRef,
	concreteRecv string,
	visit func(kind ifaceTargetKind, id int, label, traceKey string) bool,
) {
	a := cr.a
	bare := bareSlotKeyOf(ref.slotKey)
	rmap := a.liveRecvSlots[concreteRecv]
	if rmap == nil {
		// Concrete types with zero methods (e.g. int, string, bool, plain data
		// structs) are recorded in boxedConcrete when boxed into `any`, and can
		// never satisfy a non-empty interface type assertion (`v.(fmt.Stringer)`).
		if ref.viaTypeAssert && (cr.paramMeta.boxedConcrete[concreteRecv] || cr.paramMeta.boxedConcrete[canonicalRecvToBoxedKey(concreteRecv)]) {
			return
		}
		visit(ifaceTargetUnknown, -1, "iface-unknown-recv:"+concreteRecv, "")
		return
	}
	if reqSlots := a.ifaceMethodSets[ref.slotKey]; len(reqSlots) > 1 {
		for _, req := range reqSlots {
			if _, ok := rmap[req]; !ok {
				if ref.viaTypeAssert {
					return
				}
				visit(ifaceTargetUnknown, -1, "iface-missing-req:"+concreteRecv+"."+req, "")
				return
			}
		}
	}
	tgt, ok := rmap[bare]
	if !ok {
		if ref.viaTypeAssert {
			return
		}
		visit(ifaceTargetUnknown, -1, "iface-missing-method:"+concreteRecv+"."+bare, "")
		return
	}
	if tgt.method != "" {
		tid, okT := cr.funcID[tgt.method]
		if !okT {
			visit(ifaceTargetUnknown, -1, "iface-unindexed:"+tgt.method, "")
			return
		}
		kind := ifaceTargetFunc
		if strings.HasPrefix(concreteRecv, "*") && isValueRecvMethodSym(tgt.method) {
			kind = ifaceTargetFuncWrap
		}
		visit(kind, tid, "iface-cb:"+tgt.method, "fn:"+tgt.method)
		return
	}
	if tgt.embeddedSlot != "" {
		esi, okS := cr.slotID[tgt.embeddedSlot]
		if !okS {
			visit(ifaceTargetUnknown, -1, "iface-unindexed-emb:"+tgt.embeddedSlot, "")
			return
		}
		visit(ifaceTargetSlot, esi, "iface-emb:"+tgt.embeddedSlot, "slot:"+tgt.embeddedSlot)
		return
	}
	visit(ifaceTargetUnknown, -1, "iface-empty-target:"+concreteRecv, "")
}
