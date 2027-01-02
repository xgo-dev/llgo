package ipa

import "github.com/xgo-dev/llgo/internal/goir"

// isRuntimeSyncPollSym reports whether a package-runtime symbol explicitly
// observes or drives global scheduler/GC state in a way user code may poll in
// a spin-wait loop (e.g. `for runtime.NumGoroutine() > 1 {}`). Internal runtime
// infrastructure locks and caches (allocator, PC-to-line cache, runtime.Frames)
// are excluded so user iterator loops that allocate or walk stack frames are
// not misclassified as atomic spin-waits.
func isRuntimeSyncPollSym(sym string) bool {
	return sym == "runtime.NumGoroutine" || sym == "runtime.GC" || sym == "runtime.ReadMemStats"
}

type paramInvokeSite struct {
	ownerUID int
	callArgs goir.ParamCallEdge
}

// paramCallMeta holds shared per-function callback/parameter metadata built
// once in propagateCallFacts and reused by BOTH parametric MayAtomic and
// parametric MaySuspend passes (single authority).
type paramCallMeta struct {
	a                *analyzeState
	reachFuncs       []funcRecord
	funcID           map[string]int
	funcSigIdx       closedFuncSigIndex
	escRes           escapeFactsResult
	dynCalled        []bool
	paramSigID       []map[uint8]int
	paramEdgeCallees []map[int]bool
	paramInvokeSites []map[uint8][]paramInvokeSite
	invokeIncomplete []uint64
	boxedConcrete    map[string]bool
}

func (m *paramCallMeta) resolveStaticSym(sa goir.ParamStaticArg) (string, bool) {
	if !sa.IsFactoryRet {
		return sa.TargetSym, true
	}
	if fid, ok := m.funcID[sa.TargetSym]; ok {
		ffs := m.reachFuncs[fid].fs
		if ffs.FactoryClosureSym != "" && ffs.FactoryClosureParamMask == 0 {
			return ffs.FactoryClosureSym, true
		}
	}
	return "", false
}

func (m *paramCallMeta) paramReadOnly(uid int, pIdx uint8) bool {
	return uid >= 0 && uid < len(m.escRes.ro) && pIdx < 64 && m.escRes.ro[uid]&(uint64(1)<<pIdx) != 0
}

func (m *paramCallMeta) paramNoEscape(uid int, pIdx uint8) bool {
	return uid >= 0 && uid < len(m.escRes.noEsc) && pIdx < 64 && m.escRes.noEsc[uid]&(uint64(1)<<pIdx) != 0
}

// paramSlotSound enforces the single-authority soundness guard for slice-element
// (non-escaping []Iface whose backing array is locally proven unmodified) and
// scratch receiver-field (non-escaping receiver whose field is loaded before
// any call/mutation) parametric interface slots.
func (m *paramCallMeta) paramSlotSound(uid int, pIdx uint8, viaSliceElem bool, fieldIdxPlus1 uint16) bool {
	if viaSliceElem || fieldIdxPlus1 != 0 {
		return m.paramNoEscape(uid, pIdx)
	}
	return true
}

func (m *paramCallMeta) paramInvokeComplete(uid int, pIdx uint8) ([]paramInvokeSite, bool) {
	if uid < 0 || uid >= len(m.invokeIncomplete) || pIdx >= 64 {
		return nil, false
	}
	if m.invokeIncomplete[uid]&(uint64(1)<<pIdx) != 0 {
		return nil, false
	}
	sites := m.paramInvokeSites[uid][pIdx]
	return sites, len(sites) > 0
}

func canonicalRecvToBoxedKey(recv string) string {
	if recv == "" {
		return ""
	}
	if goir.IsBasicTypeKey(recv) {
		return recv
	}
	ptr := ""
	base := recv
	if len(base) > 0 && base[0] == '*' {
		ptr = "*"
		base = base[1:]
	}
	if isNamedFuncSigFrag(base) {
		return ptr + `N("` + base + `")`
	}
	return recv
}

func (a *analyzeState) buildParamCallMeta(
	reachFuncs []funcRecord,
	funcID map[string]int,
	calledSlots []string,
	funcSigIdx closedFuncSigIndex,
	sigIdxByKey map[string]int,
	escRes escapeFactsResult,
) paramCallMeta {
	numFuncs := len(reachFuncs)
	meta := paramCallMeta{
		a:                a,
		reachFuncs:       reachFuncs,
		funcID:           funcID,
		funcSigIdx:       funcSigIdx,
		escRes:           escRes,
		dynCalled:        make([]bool, numFuncs),
		paramSigID:       make([]map[uint8]int, numFuncs),
		paramEdgeCallees: make([]map[int]bool, numFuncs),
		paramInvokeSites: make([]map[uint8][]paramInvokeSite, numFuncs),
		invokeIncomplete: make([]uint64, numFuncs),
		boxedConcrete:    make(map[string]bool),
	}
	markDyn := func(sym string) {
		if tid, ok := funcID[sym]; ok {
			meta.dynCalled[tid] = true
		}
	}
	markStaticArgs := func(args []goir.ParamStaticArg) {
		for _, sa := range args {
			if sym, ok := meta.resolveStaticSym(sa); ok {
				markDyn(sym)
			}
		}
	}

	for _, sl := range calledSlots {
		for _, tgt := range a.sortedSlotTargets[sl] {
			markDyn(tgt)
		}
	}
	for _, sk := range funcSigIdx.sigs {
		for _, tid := range funcSigIdx.targets[sk] {
			meta.dynCalled[tid] = true
		}
	}
	for recv := range a.liveRecvSlots {
		meta.boxedConcrete[recv] = true
	}

	for uid, rec := range reachFuncs {
		fs := rec.fs
		for _, bt := range fs.BoxedTypes {
			if bt != "" {
				meta.boxedConcrete[bt] = true
			}
		}
		for _, fvt := range fs.FuncValSigs {
			markDyn(fvt.TargetSym)
		}
		for _, sv := range fs.ScopedFuncValSigs {
			if sv.Callee != "" {
				markDyn(sv.TargetSym)
			}
		}
		for _, e := range fs.ParamCallEdges {
			markStaticArgs(e.StaticArgs)
		}
		for _, ie := range fs.ParamInvokeEdges {
			markStaticArgs(ie.CallArgs.StaticArgs)
		}
		for _, fc := range fs.FactoryClosureCalls {
			markStaticArgs(fc.FactoryEdge.StaticArgs)
			markStaticArgs(fc.CallArgs.StaticArgs)
		}
		for _, gc := range fs.GlobalFuncCalls {
			markStaticArgs(gc.CallArgs.StaticArgs)
			if b, ok := a.validImmutableGlobals[gc.GlobalSym]; ok && !b.IsIface {
				switch b.Kind {
				case goir.ImmutableGlobalFunc:
					markDyn(b.StaticSym)
				case goir.ImmutableGlobalFuncSet:
					for _, sym := range b.StaticSyms {
						markDyn(sym)
					}
				case goir.ImmutableGlobalFactory:
					markStaticArgs(b.FactoryEdge.StaticArgs)
				}
			}
		}
		for _, ffc := range fs.FieldFuncCalls {
			markStaticArgs(ffc.CallArgs.StaticArgs)
		}
		for _, st := range fs.FuncSlotStores {
			switch st.Kind {
			case goir.FuncStoreStatic:
				markDyn(st.TargetSym)
			case goir.FuncStoreFactory:
				markStaticArgs(st.FactoryEdge.StaticArgs)
			}
		}
		if isPureStdIntrinsic(fs.Sym) || (fs.IsDecl && isArchSIMDIntrinsic(fs.Sym)) {
			continue
		}
		if fs.IsRoot || fs.IsDecl || a.effectiveSharedStd[rec.pkgPath] || a.opts.PluginHostOpenWorld || a.anyMissingReach ||
			(a.allMTActivated && a.isReflectCallableMethod(fs)) {
			meta.dynCalled[uid] = true
		}
		if len(fs.ParamCallSigs) > 0 {
			m := make(map[uint8]int, len(fs.ParamCallSigs))
			for _, ps := range fs.ParamCallSigs {
				if gi, ok := sigIdxByKey[ps.SigKey]; ok {
					m[ps.ParamIdx] = gi
				} else {
					m[ps.ParamIdx] = -1
				}
			}
			meta.paramSigID[uid] = m
		}
		if len(fs.ParamCallEdges) > 0 {
			m := make(map[int]bool, len(fs.ParamCallEdges))
			for _, e := range fs.ParamCallEdges {
				if cid, ok := funcID[e.Callee]; ok {
					m[cid] = true
				}
			}
			meta.paramEdgeCallees[uid] = m
		}
		meta.invokeIncomplete[uid] = fs.ParamInvokeIncompleteMask
		if a.effectiveSharedStd[rec.pkgPath] || a.opts.PluginHostOpenWorld || a.anyMissingReach || fs.IsDecl {
			meta.invokeIncomplete[uid] = ^uint64(0)
		} else {
			// Any function parameter that escapes cannot rely on closed invoke-site enumeration.
			meta.invokeIncomplete[uid] |= ^escRes.noEsc[uid]
			for _, ie := range fs.ParamInvokeEdges {
				if ie.ParamIdx < 64 {
					if meta.paramInvokeSites[uid] == nil {
						meta.paramInvokeSites[uid] = make(map[uint8][]paramInvokeSite)
					}
					meta.paramInvokeSites[uid][ie.ParamIdx] = append(meta.paramInvokeSites[uid][ie.ParamIdx], paramInvokeSite{
						ownerUID: uid,
						callArgs: ie.CallArgs,
					})
				}
			}
		}
	}
	for _, pkgPath := range a.sortedPkgPaths {
		if !a.pkgReachable[pkgPath] {
			continue
		}
		if pkg := a.pkgByPath[pkgPath]; pkg != nil {
			for _, ig := range pkg.ImmutableGlobals {
				if ig.IsIface {
					continue
				}
				switch ig.Kind {
				case goir.ImmutableGlobalFunc:
					markDyn(ig.StaticSym)
				case goir.ImmutableGlobalFuncSet:
					for _, sym := range ig.StaticSyms {
						markDyn(sym)
					}
				case goir.ImmutableGlobalFactory:
					markStaticArgs(ig.FactoryEdge.StaticArgs)
				}
			}
			for _, sff := range pkg.StructFuncFields {
				for _, sym := range sff.InitSyms {
					markDyn(sym)
				}
			}
		}
		if pkg := a.pkgByPath[pkgPath]; pkg != nil && pkg.Reach != nil {
			for _, sym := range pkg.Reach.AsmRefs {
				markDyn(sym)
			}
			for gSym, list := range pkg.Reach.GlobalFuncValSigs {
				if !a.symReachable[gSym] {
					continue
				}
				for _, fvt := range list {
					markDyn(fvt.TargetSym)
				}
			}
			for gSym, list := range pkg.Reach.GlobalBoxedTypes {
				if !a.symReachable[gSym] {
					continue
				}
				for _, bt := range list {
					if bt != "" {
						meta.boxedConcrete[bt] = true
					}
				}
			}
		}
	}

	// Backward-propagate ParamCallSigs and ParamInvokeSites across direct
	// func-param ForwardParams chains (e.g. slices.Sorted -> slices.AppendSeq).
	for fwdChanged := true; fwdChanged; {
		fwdChanged = false
		for uid, rec := range reachFuncs {
			for _, e := range rec.fs.ParamCallEdges {
				cid, ok := funcID[e.Callee]
				if !ok {
					for _, pf := range e.ForwardParams {
						if !pf.ViaSliceElem && pf.FieldIdxPlus1 == 0 && pf.CalleeFieldP1 == 0 && pf.CallerParam < 64 {
							bit := uint64(1) << pf.CallerParam
							if meta.invokeIncomplete[uid]&bit == 0 {
								meta.invokeIncomplete[uid] |= bit
								fwdChanged = true
							}
						}
					}
					continue
				}
				for _, pf := range e.ForwardParams {
					if pf.ViaSliceElem || pf.FieldIdxPlus1 != 0 || pf.CalleeFieldP1 != 0 || pf.CallerParam >= 64 || pf.CalleeParam >= 64 {
						continue
					}
					if meta.paramSigID[cid] != nil {
						if gi, okSig := meta.paramSigID[cid][pf.CalleeParam]; okSig {
							if meta.paramSigID[uid] == nil {
								meta.paramSigID[uid] = make(map[uint8]int)
							}
							if prev, exists := meta.paramSigID[uid][pf.CallerParam]; !exists {
								meta.paramSigID[uid][pf.CallerParam] = gi
								fwdChanged = true
							} else if prev != gi && prev >= 0 {
								meta.paramSigID[uid][pf.CallerParam] = -1
								fwdChanged = true
							}
						}
					}
					cBit := uint64(1) << pf.CalleeParam
					uBit := uint64(1) << pf.CallerParam
					if meta.invokeIncomplete[cid]&cBit != 0 {
						if meta.invokeIncomplete[uid]&uBit == 0 {
							meta.invokeIncomplete[uid] |= uBit
							fwdChanged = true
						}
						continue
					}
					for _, site := range meta.paramInvokeSites[cid][pf.CalleeParam] {
						// Only compose sites whose invoked args don't depend on cid's own ForwardParams.
						if len(site.callArgs.ForwardParams) > 0 {
							if meta.invokeIncomplete[uid]&uBit == 0 {
								meta.invokeIncomplete[uid] |= uBit
								fwdChanged = true
							}
							continue
						}
						if meta.paramInvokeSites[uid] == nil {
							meta.paramInvokeSites[uid] = make(map[uint8][]paramInvokeSite)
						}
						cur := meta.paramInvokeSites[uid][pf.CallerParam]
						dup := false
						for _, existing := range cur {
							if sameParamInvokeSite(existing, site) {
								dup = true
								break
							}
						}
						if !dup {
							meta.paramInvokeSites[uid][pf.CallerParam] = append(cur, site)
							fwdChanged = true
						}
					}
				}
			}
		}
	}
	return meta
}

func sameParamInvokeSite(a, b paramInvokeSite) bool {
	if a.ownerUID != b.ownerUID || a.callArgs.Callee != b.callArgs.Callee ||
		len(a.callArgs.StaticArgs) != len(b.callArgs.StaticArgs) ||
		len(a.callArgs.ForwardParams) != len(b.callArgs.ForwardParams) ||
		len(a.callArgs.IfaceArgs) != len(b.callArgs.IfaceArgs) {
		return false
	}
	for i := range a.callArgs.StaticArgs {
		if a.callArgs.StaticArgs[i] != b.callArgs.StaticArgs[i] {
			return false
		}
	}
	for i := range a.callArgs.ForwardParams {
		if a.callArgs.ForwardParams[i] != b.callArgs.ForwardParams[i] {
			return false
		}
	}
	for i := range a.callArgs.IfaceArgs {
		ai, bi := a.callArgs.IfaceArgs[i], b.callArgs.IfaceArgs[i]
		if ai.ParamIdx != bi.ParamIdx || ai.ConcreteRecv != bi.ConcreteRecv ||
			ai.IfaceSetHash != bi.IfaceSetHash || ai.IsSliceLit != bi.IsSliceLit ||
			ai.FieldIdxPlus1 != bi.FieldIdxPlus1 || len(ai.ElemRecvs) != len(bi.ElemRecvs) {
			return false
		}
		for k := range ai.ElemRecvs {
			if ai.ElemRecvs[k] != bi.ElemRecvs[k] {
				return false
			}
		}
	}
	return true
}

// solveLoopsNoSuspend runs the unified parametric solver in atomic-effect mode
// to resolve LoopsNoSuspendIfNoAtomicCall and LoopExitParamMask accurately
// (e.g. keeping os.ignoringEINTR non-atomic when every caller passes non-atomic
// syscall closures, while staying sound whenever any caller passes an atomic spin).
func (a *analyzeState) solveLoopsNoSuspend(cr *callResolution) []bool {
	atRes := a.solveParametricEffect(effectModeAtomic, cr, nil)
	if a.diag != nil {
		a.recordAtomicDiag(cr.reachFuncs, atRes)
	}

	numFuncs := len(cr.reachFuncs)
	loopsNoSusp := make([]bool, numFuncs)
	for uid, rec := range cr.reachFuncs {
		fs := rec.fs
		if fs.LoopsNoSuspend {
			loopsNoSusp[uid] = true
			continue
		}
		if fs.LoopsNoSuspendIfNoAtomicCall && !fs.LoopExitDynamic {
			allNoAtomic := true
			for _, c := range fs.LoopExitDirectCalls {
				cid, ok := cr.funcID[c]
				if !ok || atRes.may[cid] {
					allNoAtomic = false
					break
				}
			}
			if allNoAtomic && fs.LoopExitParamMask != 0 {
				if atRes.actualArg[uid]&fs.LoopExitParamMask != 0 {
					allNoAtomic = false
				}
			}
			loopsNoSusp[uid] = allNoAtomic
		}
	}
	return loopsNoSusp
}
