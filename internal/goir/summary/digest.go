package summary

import (
	"cmp"
	"crypto/sha256"
	"encoding/binary"
	"slices"
)

// Digest identifies the metadata read by IPA. Store it in the L2 index
// beside the encoded summary so looking up a plan never decodes GoIR.
// The zero digest denotes a missing summary. Hash identifies the enclosing
// artifact and is excluded. Initializer order is significant. References
// and interface implementations are sets.
func (s *RawSummary) Digest() [32]byte {
	if s == nil {
		return [32]byte{}
	}
	h := sha256.New()
	var buf [8]byte
	writeU8 := func(v uint8) {
		buf[0] = v
		h.Write(buf[:1])
	}
	writeBool := func(b bool) {
		if b {
			writeU8(1)
		} else {
			writeU8(0)
		}
	}
	writeU64 := func(v uint64) {
		binary.LittleEndian.PutUint64(buf[:8], v)
		h.Write(buf[:8])
	}
	var strBuf []byte
	writeStr := func(str string) {
		writeU64(uint64(len(str)))
		if len(str) > 0 {
			strBuf = append(strBuf[:0], str...)
			h.Write(strBuf)
		}
	}
	writeReachUses := func(u ReachUses) {
		writeBool(u.UsesReflect)
		writeBool(u.UsesMethodMetadata)
		writeBool(u.UsesDynamicIfaceAssert)
		writeBool(u.UsesTypeLinks)
		writeBool(u.UsesStructOf)
		writeBool(u.UsesDirectTypeLinks)
		writeBool(u.UsesReflectTypeSynth)
		writeBool(u.UsesDynamicIfaceMethod)
		writeU8(uint8(u.RuntimeInit))
	}
	var scratch []string
	writeStrSet := func(names []string) {
		if len(names) == 0 {
			writeU64(0)
			return
		}
		scratch = append(scratch[:0], names...)
		slices.Sort(scratch)
		scratch = slices.Compact(scratch)
		writeU64(uint64(len(scratch)))
		for _, name := range scratch {
			writeStr(name)
		}
	}
	writeStrSliceMap := func(m map[string][]string) {
		if len(m) == 0 {
			writeU64(0)
			return
		}
		keys := make([]string, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		writeU64(uint64(len(keys)))
		for _, k := range keys {
			writeStr(k)
			writeStrSet(m[k])
		}
	}
	writeFuncSigTargets := func(raw []FuncSigTarget) {
		if len(raw) == 0 {
			writeU64(0)
			return
		}
		fvts := slices.Clone(raw)
		slices.SortFunc(fvts, func(a, b FuncSigTarget) int {
			return cmp.Or(cmp.Compare(a.SigKey, b.SigKey), cmp.Compare(a.TargetSym, b.TargetSym))
		})
		fvts = slices.Compact(fvts)
		writeU64(uint64(len(fvts)))
		for _, fvt := range fvts {
			writeStr(fvt.SigKey)
			writeStr(fvt.TargetSym)
		}
	}
	writeTrimmedU64Slice := func(vals []uint64) {
		end := len(vals)
		for end > 0 && vals[end-1] == 0 {
			end--
		}
		writeU64(uint64(end))
		for i := range end {
			writeU64(vals[i])
		}
	}
	writeBoxedImpls := func(rawImpls []IfaceImpl) {
		if len(rawImpls) == 0 {
			writeU64(0)
			return
		}
		impls := slices.Clone(rawImpls)
		slices.SortFunc(impls, func(a, b IfaceImpl) int {
			return cmp.Or(
				cmp.Compare(a.SlotKey, b.SlotKey),
				cmp.Compare(a.ConcreteMethod, b.ConcreteMethod),
				cmp.Compare(a.Receiver, b.Receiver),
				cmp.Compare(a.EmbeddedSlot, b.EmbeddedSlot),
			)
		})
		impls = slices.Compact(impls)
		writeU64(uint64(len(impls)))
		for _, bi := range impls {
			writeStr(bi.SlotKey)
			writeStr(bi.ConcreteMethod)
			writeStr(bi.Receiver)
			writeStr(bi.EmbeddedSlot)
		}
	}
	writeParamSigs := func(raw []ParamSig) {
		if len(raw) == 0 {
			writeU64(0)
			return
		}
		items := slices.Clone(raw)
		slices.SortFunc(items, func(a, b ParamSig) int {
			return cmp.Or(cmp.Compare(a.ParamIdx, b.ParamIdx), cmp.Compare(a.SigKey, b.SigKey))
		})
		items = slices.Compact(items)
		writeU64(uint64(len(items)))
		for _, it := range items {
			writeU8(it.ParamIdx)
			writeStr(it.SigKey)
		}
	}
	writeScopedFuncVals := func(raw []ScopedFuncSigTarget) {
		if len(raw) == 0 {
			writeU64(0)
			return
		}
		items := slices.Clone(raw)
		cmpBool := func(a, b bool) int {
			if a == b {
				return 0
			}
			if !a {
				return -1
			}
			return 1
		}
		slices.SortFunc(items, func(a, b ScopedFuncSigTarget) int {
			return cmp.Or(
				cmp.Compare(a.SigKey, b.SigKey),
				cmp.Compare(a.TargetSym, b.TargetSym),
				cmp.Compare(a.Callee, b.Callee),
				cmp.Compare(a.ParamIdx, b.ParamIdx),
				cmpBool(a.ViaFactoryRet, b.ViaFactoryRet),
			)
		})
		items = slices.Compact(items)
		writeU64(uint64(len(items)))
		for _, it := range items {
			writeStr(it.SigKey)
			writeStr(it.TargetSym)
			writeStr(it.Callee)
			writeU8(it.ParamIdx)
			writeBool(it.ViaFactoryRet)
		}
	}
	cmpBoolVal := func(a, b bool) int {
		if a == b {
			return 0
		}
		if !a {
			return -1
		}
		return 1
	}
	cmpStaticArg := func(x, y ParamStaticArg) int {
		return cmp.Or(
			cmp.Compare(x.ParamIdx, y.ParamIdx),
			cmp.Compare(x.FieldIdxPlus1, y.FieldIdxPlus1),
			cmpBoolVal(x.IsFactoryRet, y.IsFactoryRet),
			cmpBoolVal(x.IsGlobalSlot, y.IsGlobalSlot),
			cmp.Compare(x.TargetSym, y.TargetSym),
		)
	}
	writeParamIfaceCalls := func(raw []ParamIfaceCall) {
		if len(raw) == 0 {
			writeU64(0)
			return
		}
		items := slices.Clone(raw)
		slices.SortFunc(items, func(a, b ParamIfaceCall) int {
			return cmp.Or(
				cmp.Compare(a.ParamIdx, b.ParamIdx),
				cmp.Compare(a.SlotKey, b.SlotKey),
				cmpBoolVal(a.ViaTypeAssert, b.ViaTypeAssert),
				cmpBoolVal(a.ViaSliceElem, b.ViaSliceElem),
				cmp.Compare(a.FieldIdxPlus1, b.FieldIdxPlus1),
			)
		})
		items = slices.Compact(items)
		writeU64(uint64(len(items)))
		for _, it := range items {
			writeU8(it.ParamIdx)
			writeStr(it.SlotKey)
			writeBool(it.ViaTypeAssert)
			writeBool(it.ViaSliceElem)
			writeU64(uint64(it.FieldIdxPlus1))
		}
	}
	cmpForwardParam := func(a, b ParamForward) int {
		return cmp.Or(
			cmp.Compare(a.CallerParam, b.CallerParam),
			cmp.Compare(a.CalleeParam, b.CalleeParam),
			cmpBoolVal(a.ViaSliceElem, b.ViaSliceElem),
			cmp.Compare(a.FieldIdxPlus1, b.FieldIdxPlus1),
			cmp.Compare(a.CalleeFieldP1, b.CalleeFieldP1),
		)
	}
	cmpIfaceArg := func(x, y ParamIfaceArg) int {
		return cmp.Or(
			cmp.Compare(x.ParamIdx, y.ParamIdx),
			cmp.Compare(x.FieldIdxPlus1, y.FieldIdxPlus1),
			cmpBoolVal(x.IsSliceLit, y.IsSliceLit),
			cmp.Compare(x.ConcreteRecv, y.ConcreteRecv),
			cmp.Compare(x.IfaceSetHash, y.IfaceSetHash),
			slices.Compare(x.ElemRecvs, y.ElemRecvs),
		)
	}
	normParamCallEdge := func(e ParamCallEdge) ParamCallEdge {
		sa := slices.Clone(e.StaticArgs)
		slices.SortFunc(sa, cmpStaticArg)
		sa = slices.Compact(sa)
		fp := slices.Clone(e.ForwardParams)
		slices.SortFunc(fp, cmpForwardParam)
		fp = slices.Compact(fp)
		var ia []ParamIfaceArg
		if len(e.IfaceArgs) > 0 {
			ia = make([]ParamIfaceArg, len(e.IfaceArgs))
			for i, a := range e.IfaceArgs {
				cp := a.Clone()
				if len(cp.ElemRecvs) > 1 {
					slices.Sort(cp.ElemRecvs)
					cp.ElemRecvs = slices.Compact(cp.ElemRecvs)
				}
				ia[i] = cp
			}
			slices.SortFunc(ia, cmpIfaceArg)
			ia = slices.CompactFunc(ia, func(a, b ParamIfaceArg) bool { return cmpIfaceArg(a, b) == 0 })
		}
		return ParamCallEdge{Callee: e.Callee, StaticArgs: sa, ForwardParams: fp, IfaceArgs: ia}
	}
	cmpParamCallEdge := func(a, b ParamCallEdge) int {
		if c := cmp.Compare(a.Callee, b.Callee); c != 0 {
			return c
		}
		if c := slices.CompareFunc(a.StaticArgs, b.StaticArgs, cmpStaticArg); c != 0 {
			return c
		}
		if c := slices.CompareFunc(a.ForwardParams, b.ForwardParams, cmpForwardParam); c != 0 {
			return c
		}
		return slices.CompareFunc(a.IfaceArgs, b.IfaceArgs, cmpIfaceArg)
	}
	writeOneParamCallEdge := func(e ParamCallEdge) {
		writeStr(e.Callee)
		writeU64(uint64(len(e.StaticArgs)))
		for _, sa := range e.StaticArgs {
			writeU8(sa.ParamIdx)
			writeStr(sa.TargetSym)
			writeBool(sa.IsFactoryRet)
			writeU64(uint64(sa.FieldIdxPlus1))
			writeBool(sa.IsGlobalSlot)
		}
		writeU64(uint64(len(e.ForwardParams)))
		for _, fp := range e.ForwardParams {
			writeU8(fp.CallerParam)
			writeU8(fp.CalleeParam)
			writeBool(fp.ViaSliceElem)
			writeU64(uint64(fp.FieldIdxPlus1))
			writeU64(uint64(fp.CalleeFieldP1))
		}
		writeU64(uint64(len(e.IfaceArgs)))
		for _, ia := range e.IfaceArgs {
			writeU8(ia.ParamIdx)
			writeU64(uint64(ia.FieldIdxPlus1))
			writeBool(ia.IsSliceLit)
			if ia.IsSliceLit {
				writeStrSet(ia.ElemRecvs)
			} else {
				writeStr(ia.ConcreteRecv)
				writeStr(ia.IfaceSetHash)
			}
		}
	}
	writeParamInvokeEdges := func(raw []ParamInvokeEdge) {
		if len(raw) == 0 {
			writeU64(0)
			return
		}
		items := make([]ParamInvokeEdge, len(raw))
		for i, it := range raw {
			items[i] = ParamInvokeEdge{
				ParamIdx: it.ParamIdx,
				CallArgs: normParamCallEdge(it.CallArgs),
			}
		}
		cmpInv := func(a, b ParamInvokeEdge) int {
			if c := cmp.Compare(a.ParamIdx, b.ParamIdx); c != 0 {
				return c
			}
			return cmpParamCallEdge(a.CallArgs, b.CallArgs)
		}
		slices.SortFunc(items, cmpInv)
		items = slices.CompactFunc(items, func(a, b ParamInvokeEdge) bool { return cmpInv(a, b) == 0 })
		writeU64(uint64(len(items)))
		for _, it := range items {
			writeU8(it.ParamIdx)
			writeOneParamCallEdge(it.CallArgs)
		}
	}
	writeParamCallEdges := func(raw []ParamCallEdge) {
		if len(raw) == 0 {
			writeU64(0)
			return
		}
		edges := make([]ParamCallEdge, len(raw))
		for i, e := range raw {
			edges[i] = normParamCallEdge(e)
		}
		slices.SortFunc(edges, cmpParamCallEdge)
		edges = slices.CompactFunc(edges, func(a, b ParamCallEdge) bool { return cmpParamCallEdge(a, b) == 0 })
		writeU64(uint64(len(edges)))
		for _, e := range edges {
			writeOneParamCallEdge(e)
		}
	}
	writeFactoryCallSites := func(raw []FactoryCallSite) {
		if len(raw) == 0 {
			writeU64(0)
			return
		}
		sites := make([]FactoryCallSite, len(raw))
		for i, s := range raw {
			sites[i] = FactoryCallSite{
				FactoryEdge: normParamCallEdge(s.FactoryEdge),
				CallArgs:    normParamCallEdge(s.CallArgs),
			}
		}
		cmpSite := func(a, b FactoryCallSite) int {
			if c := cmpParamCallEdge(a.FactoryEdge, b.FactoryEdge); c != 0 {
				return c
			}
			return cmpParamCallEdge(a.CallArgs, b.CallArgs)
		}
		slices.SortFunc(sites, cmpSite)
		sites = slices.CompactFunc(sites, func(a, b FactoryCallSite) bool { return cmpSite(a, b) == 0 })
		writeU64(uint64(len(sites)))
		for _, s := range sites {
			writeOneParamCallEdge(s.FactoryEdge)
			writeOneParamCallEdge(s.CallArgs)
		}
	}

	writeU32Set := func(raw []uint32) {
		if len(raw) == 0 {
			writeU64(0)
			return
		}
		vals := slices.Clone(raw)
		slices.Sort(vals)
		vals = slices.Compact(vals)
		writeU64(uint64(len(vals)))
		for _, v := range vals {
			writeU64(uint64(v))
		}
	}
	dw := digestWriter{
		writeU8:     writeU8,
		writeBool:   writeBool,
		writeU64:    writeU64,
		writeStr:    writeStr,
		writeStrSet: writeStrSet,
		normEdge:    normParamCallEdge,
		cmpEdge:     cmpParamCallEdge,
		writeEdge:   writeOneParamCallEdge,
	}
	h.Write([]byte("llgo-goir-raw-summary-v25\x00"))
	writeStr(s.PkgPath)
	writeBool(s.HasCCallback)
	writeBool(s.HasFuncBoxedImpls)

	if r := s.Reach; r == nil {
		writeU8(0)
	} else {
		writeU8(1)
		writeReachUses(r.ReachUses)
		writeStrSet(r.Imports)
		writeStrSet(r.AsmRefs)
		writeBool(r.InitPure)
		writeStrSliceMap(r.SymbolRefs)
		if len(r.GlobalFuncValSigs) == 0 {
			writeU64(0)
		} else {
			syms := make([]string, 0, len(r.GlobalFuncValSigs))
			for sym := range r.GlobalFuncValSigs {
				syms = append(syms, sym)
			}
			slices.Sort(syms)
			writeU64(uint64(len(syms)))
			for _, sym := range syms {
				writeStr(sym)
				writeFuncSigTargets(r.GlobalFuncValSigs[sym])
			}
		}
		if len(r.GlobalBoxedTypeRoots) == 0 {
			writeU64(0)
		} else {
			syms := make([]string, 0, len(r.GlobalBoxedTypeRoots))
			for sym := range r.GlobalBoxedTypeRoots {
				syms = append(syms, sym)
			}
			slices.Sort(syms)
			writeU64(uint64(len(syms)))
			for _, sym := range syms {
				writeStr(sym)
				writeU32Set(r.GlobalBoxedTypeRoots[sym])
			}
		}
		writeStrSliceMap(r.GlobalBoxedTypes)
		writeU64(uint64(len(r.InitStmts)))
		for i := range r.InitStmts {
			st := &r.InitStmts[i]
			writeReachUses(st.ReachUses)
			writeBool(st.Pure)
			writeStr(st.InitFuncSym)
			writeStrSet(st.Defines)
			writeStrSet(st.Refs)
		}
	}

	funcOrder := make([]int, len(s.Funcs))
	for i := range funcOrder {
		funcOrder[i] = i
	}
	slices.SortStableFunc(funcOrder, func(a, b int) int {
		return cmp.Compare(s.Funcs[a].Sym, s.Funcs[b].Sym)
	})
	writeU64(uint64(len(funcOrder)))
	for _, idx := range funcOrder {
		f := &s.Funcs[idx]
		writeReachUses(f.ReachUses)
		writeStr(f.Sym)
		writeStr(f.MethodSlotKey)
		writeStrSet(f.DataRefs)
		writeStrSet(f.DirectCalls)
		writeStrSet(f.IfaceCallSlots)
		writeStrSet(f.IfaceMethodNames)
		writeBoxedImpls(f.BoxedImpls)
		writeU32Set(f.BoxedTypeRoots)
		writeStrSet(f.BoxedTypes)
		writeStrSet(f.TypeAssertTypes)
		writeFuncSigTargets(f.FuncValSigs)
		writeScopedFuncVals(f.ScopedFuncValSigs)
		writeStrSet(f.IndirectCallSigs)
		writeU64(f.ParamCallMask)
		writeParamSigs(f.ParamCallSigs)
		writeParamIfaceCalls(f.ParamIfaceCalls)
		writeParamCallEdges(f.ParamCallEdges)
		writeParamInvokeEdges(f.ParamInvokeEdges)
		writeU64(f.ParamInvokeIncompleteMask)
		writeStr(f.FactoryClosureSym)
		writeU64(f.FactoryClosureParamMask)
		writeFactoryCallSites(f.FactoryClosureCalls)
		writeStr(f.FactoryOwnerSym)
		writeU64(f.FactoryOwnerParamMask)
		writeStrSet(f.WrittenUnexportedGlobals)
		writeU64(uint64(len(f.GlobalFuncCalls)))
		for _, gc := range f.GlobalFuncCalls {
			writeStr(gc.GlobalSym)
			writeStr(gc.SigKey)
			writeOneParamCallEdge(gc.CallArgs)
		}
		writeU64(uint64(len(f.GlobalIfaceCalls)))
		for _, gi := range f.GlobalIfaceCalls {
			writeStr(gi.GlobalSym)
			writeStr(gi.SlotKey)
		}
		dw.writeFieldFuncCalls(f.FieldFuncCalls)
		dw.writeFuncSlotStores(f.FuncSlotStores)
		writeStrSet(f.OpenStructFuncFields)
		dw.writeGlobalAddrCallEdges(f.GlobalAddrCallEdges)
		writeU64(f.MakeFuncInParamMask)
		writeBool(f.HasIndirectCall)
		writeBool(f.LocalSuspend)
		writeBool(f.LocalSafepoint)
		writeBool(f.LocalMayPanic)
		writeBool(f.LocalMayNilFault)
		writeBool(f.LocalRecover)
		writeBool(f.LocalBareRecover)
		writeBool(f.HasDefer)
		writeStrSet(f.DeferOnlyDirectCalls)
		writeStrSet(f.DeferOnlyIndirectSigs)
		writeU64(f.DeferOnlyParamMask)
		writeBool(f.DeferOnlyHasIndirectCall)
		writeU64(f.LocalNilPanicParamMask)
		if len(f.NonNilDirectCalls) == 0 {
			writeU64(0)
		} else {
			nncs := slices.Clone(f.NonNilDirectCalls)
			slices.SortFunc(nncs, func(a, b NonNilCallArgs) int {
				return cmp.Or(cmp.Compare(a.Callee, b.Callee), cmp.Compare(a.NonNilArgMask, b.NonNilArgMask))
			})
			nncs = slices.Compact(nncs)
			writeU64(uint64(len(nncs)))
			for _, nc := range nncs {
				writeStr(nc.Callee)
				writeU64(nc.NonNilArgMask)
			}
		}
		writeBool(f.LocalAlloc)
		writeBool(f.HasLoop)
		writeBool(f.LoopsNoSuspend)
		writeBool(f.LoopsNoSuspendIfNoAtomicCall)
		writeBool(f.LoopExitDynamic)
		writeStrSet(f.LoopExitDirectCalls)
		writeU64(f.LoopExitParamMask)
		writeBool(f.HasAtomicOp)
		writeBool(f.SuppressLoopPreempt)
		writeBool(f.IsNoSplit)
		writeBool(f.IsNoRace)
		writeU8(f.ParamCount)
		writeBool(f.IsRoot)
		writeBool(f.IsDecl)
		writeBool(f.NoInterface)
		writeU64(f.Escape.NoEscapeParamMask)
		writeU64(f.Escape.ReadOnlyParamMask)
		writeU64(f.Escape.RetAliasParamMask)
		writeTrimmedU64Slice(f.Escape.RetSlotParamMasks)
		writeU64(f.Escape.EnvFieldNoEscapeMask)
		writeU64(f.Escape.ContentEscapeParamMask)
		if len(f.Escape.CallEdges) > 0 {
			writeU64(f.Escape.BaseNoEscapeMask)
			writeU64(f.Escape.BaseReadOnlyMask)
			writeU64(f.Escape.BaseRetAliasMask)
			writeTrimmedU64Slice(f.Escape.BaseRetSlotMasks)
			writeU64(f.Escape.BaseContentEscapeMask)
			writeU64(uint64(len(f.Escape.CallEdges)))
			for _, ce := range f.Escape.CallEdges {
				writeStr(ce.Callee)
				writeU64(uint64(len(ce.ArgParamMasks)))
				for _, m := range ce.ArgParamMasks {
					writeU64(m)
				}
				writeU64(uint64(len(ce.ArgDerefParamMasks)))
				for _, m := range ce.ArgDerefParamMasks {
					writeU64(m)
				}
				writeU64(uint64(len(ce.ArgElemParamMasks)))
				for _, m := range ce.ArgElemParamMasks {
					writeU64(m)
				}
				writeBool(ce.RetEscapes)
				writeBool(ce.RetMutated)
				writeU64(ce.RetSlotMask)
			}
		} else {
			writeU64(0)
		}
		writeStr(f.FactoryReturnType)
		writeBool(f.InlineCandidate)
		if f.InlineCandidate {
			h.Write(f.InlineBodyHash[:])
		} else {
			var zero [32]byte
			h.Write(zero[:])
		}
	}

	writeBoxedImpls(s.BoxedImpls)
	writeU64(uint64(len(s.BoxedTypeNodes)))
	for i := range s.BoxedTypeNodes {
		writeBoxedImpls(s.BoxedTypeNodes[i].Impls)
		writeU32Set(s.BoxedTypeNodes[i].Children)
	}
	writeStrSliceMap(s.IfaceMethodSets)
	writeStrSliceMap(s.TypeChildren)
	writeStrSliceMap(s.EmbeddedFields)

	if len(s.MethodTypeChildren) == 0 {
		writeU64(0)
	} else {
		edges := make([]MethodTypeEdge, len(s.MethodTypeChildren))
		for i, e := range s.MethodTypeChildren {
			ts := slices.Clone(e.Types)
			slices.Sort(ts)
			ts = slices.Compact(ts)
			edges[i] = MethodTypeEdge{Receiver: e.Receiver, MethodKey: e.MethodKey, Types: ts}
		}
		slices.SortFunc(edges, func(a, b MethodTypeEdge) int {
			return cmp.Or(
				cmp.Compare(a.Receiver, b.Receiver),
				cmp.Compare(a.MethodKey, b.MethodKey),
				slices.Compare(a.Types, b.Types),
			)
		})
		edges = slices.CompactFunc(edges, func(a, b MethodTypeEdge) bool {
			return a.Receiver == b.Receiver && a.MethodKey == b.MethodKey && slices.Equal(a.Types, b.Types)
		})
		writeU64(uint64(len(edges)))
		for _, e := range edges {
			writeStr(e.Receiver)
			writeStr(e.MethodKey)
			writeStrSet(e.Types)
		}
	}

	writeStrSet(s.StructTypes)
	writeStrSet(s.TypelinkLeafTypes)
	if len(s.FuncTypes) == 0 {
		writeU64(0)
	} else {
		fts := make([]FuncTypeMeta, len(s.FuncTypes))
		for i, ft := range s.FuncTypes {
			fts[i] = ft.Clone()
		}
		slices.SortFunc(fts, func(a, b FuncTypeMeta) int {
			return cmp.Or(cmp.Compare(a.TypeKey, b.TypeKey), cmp.Compare(a.SigKey, b.SigKey))
		})
		writeU64(uint64(len(fts)))
		for _, ft := range fts {
			writeStr(ft.TypeKey)
			writeStr(ft.SigKey)
			writeParamSigs(ft.ParamSigs)
		}
	}
	if len(s.ExportedMethodSigs) == 0 {
		writeU64(0)
	} else {
		ems := make([]MethodFuncSig, len(s.ExportedMethodSigs))
		for i, em := range s.ExportedMethodSigs {
			ems[i] = em.Clone()
		}
		slices.SortFunc(ems, func(a, b MethodFuncSig) int {
			return cmp.Or(
				cmp.Compare(a.Receiver, b.Receiver),
				cmp.Compare(a.NoRecvSigKey, b.NoRecvSigKey),
				cmp.Compare(a.RecvSigKey, b.RecvSigKey),
				cmp.Compare(a.RecvFuncSig, b.RecvFuncSig),
				cmp.Compare(a.TargetSym, b.TargetSym),
			)
		})
		writeU64(uint64(len(ems)))
		for _, em := range ems {
			writeStr(em.Receiver)
			writeStr(em.NoRecvSigKey)
			writeStr(em.RecvSigKey)
			writeStr(em.RecvFuncSig)
			writeStr(em.TargetSym)
			writeParamSigs(em.ParamSigs)
		}
	}
	writeU64(uint64(len(s.ImmutableGlobals)))
	for _, ig := range s.ImmutableGlobals {
		writeStr(ig.Sym)
		writeU8(uint8(ig.Kind))
		writeBool(ig.IsIface)
		writeStr(ig.StaticSym)
		writeStrSet(ig.StaticSyms)
		writeOneParamCallEdge(ig.FactoryEdge)
	}
	dw.writeStructFuncFields(s.StructFuncFields)
	writeBool(s.HasTypelinks)

	var out [32]byte
	h.Sum(out[:0])
	return out
}
