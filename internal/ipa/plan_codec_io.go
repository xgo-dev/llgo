package ipa

import (
	"github.com/xgo-dev/llgo/internal/bincodec"
	"github.com/xgo-dev/llgo/internal/goir"
)

type binWriter struct {
	*bincodec.Encoder
}

func (w *binWriter) escapeSummary(es EscapeSummary) {
	mask := bincodec.PackBits8(
		es.known,
		es.noEscapeParamMask != 0,
		es.readOnlyParamMask != 0,
		es.retAliasParamMask != 0,
		es.envFieldNoEscapeMask != 0,
		len(es.retSlotParamMasks) > 0,
	)
	w.WriteUint8(mask)
	if mask&(1<<1) != 0 {
		w.WriteUvarint(es.noEscapeParamMask)
	}
	if mask&(1<<2) != 0 {
		w.WriteUvarint(es.readOnlyParamMask)
	}
	if mask&(1<<3) != 0 {
		w.WriteUvarint(es.retAliasParamMask)
	}
	if mask&(1<<4) != 0 {
		w.WriteUvarint(es.envFieldNoEscapeMask)
	}
	if mask&(1<<5) != 0 {
		w.WriteUvarintSlice(es.retSlotParamMasks)
	}
}

func (w *binWriter) paramCallEdge(e goir.ParamCallEdge) {
	w.WriteInternedString(e.Callee)
	w.WriteCount(len(e.StaticArgs))
	for _, a := range e.StaticArgs {
		pb := a.ParamIdx
		if a.IsFactoryRet {
			pb |= 0x80
		}
		w.WriteUint8(pb)
		w.WriteInternedString(a.TargetSym)
	}
	w.WriteCount(len(e.ForwardParams))
	for _, pf := range e.ForwardParams {
		w.WriteUint8(pf.CallerParam)
		w.WriteUint8(pf.CalleeParam)
	}
	w.WriteCount(len(e.IfaceArgs))
	for _, ia := range e.IfaceArgs {
		w.WriteUint8(ia.ParamIdx)
		w.WriteInternedString(ia.ConcreteRecv)
		w.WriteInternedString(ia.IfaceSetHash)
	}
}

func (w *binWriter) paramCallEdges(edges []goir.ParamCallEdge) {
	w.WriteCount(len(edges))
	for _, e := range edges {
		w.paramCallEdge(e)
	}
}

func (w *binWriter) factoryCallSites(sites []goir.FactoryCallSite) {
	w.WriteCount(len(sites))
	for _, s := range sites {
		w.paramCallEdge(s.FactoryEdge)
		w.paramCallEdge(s.CallArgs)
	}
}

func (w *binWriter) funcSummary(fs goir.FuncSummary) {
	hasBodyHash := fs.InlineBodyHash != ([32]byte{})
	hasParamData := fs.ParamCallMask != 0 || len(fs.ParamCallSigs) > 0 ||
		len(fs.ParamIfaceCalls) > 0 || len(fs.ParamCallEdges) > 0 || len(fs.ScopedFuncValSigs) > 0
	hasFactoryData := fs.FactoryClosureSym != "" || fs.FactoryClosureParamMask != 0 ||
		len(fs.FactoryClosureCalls) > 0 || fs.FactoryOwnerSym != "" || fs.FactoryOwnerParamMask != 0
	hasLoopExitCalls := len(fs.LoopExitDirectCalls) > 0 || fs.LoopExitParamMask != 0
	hasGlobalData := len(fs.WrittenUnexportedGlobals) > 0 || len(fs.GlobalFuncCalls) > 0 || len(fs.GlobalIfaceCalls) > 0
	w.WriteUint8(bincodec.PackBits8(
		fs.UsesReflect,
		fs.UsesMethodMetadata,
		fs.UsesDynamicIfaceAssert,
		fs.UsesTypeLinks,
		fs.UsesStructOf,
		fs.UsesDirectTypeLinks,
		fs.UsesReflectTypeSynth,
		hasBodyHash,
	))
	w.WriteUint8(uint8(fs.RuntimeInit))
	w.WriteUvarint(bincodec.PackBits(
		fs.HasIndirectCall,
		fs.LocalSuspend,
		fs.LocalSafepoint,
		fs.LocalMayPanic,
		fs.HasLoop,
		fs.IsRoot,
		fs.InlineCandidate,
		fs.SuppressLoopPreempt,
		fs.LoopsNoSuspend,
		fs.NoInterface,
		fs.LoopsNoSuspendIfNoAtomicCall,
		fs.LoopExitDynamic,
		fs.HasAtomicOp,
		hasParamData,
		hasFactoryData,
		hasLoopExitCalls,
		hasGlobalData,
		fs.IsNoSplit,
		fs.IsNoWriteBarrier,
		fs.IsNoWriteBarrierRec,
		fs.ParamCount > 0,
		fs.LocalAlloc,
		fs.MakeFuncInParamMask != 0,
		fs.LocalRecover,
		fs.UsesDynamicIfaceMethod,
	))
	if fs.ParamCount > 0 {
		w.WriteUint8(fs.ParamCount)
	}
	if fs.MakeFuncInParamMask != 0 {
		w.WriteUvarint(fs.MakeFuncInParamMask)
	}

	w.WriteInternedString(fs.Sym)
	w.WriteInternedString(fs.MethodSlotKey)
	w.WriteInternedStrings(fs.DataRefs)
	w.WriteInternedStrings(fs.DirectCalls)
	w.WriteInternedStrings(fs.IfaceCallSlots)
	w.WriteInternedStrings(fs.IfaceMethodNames)
	w.WriteCount(len(fs.BoxedImpls))
	for _, bi := range fs.BoxedImpls {
		w.WriteInternedString(bi.SlotKey)
		w.WriteInternedString(bi.ConcreteMethod)
		w.WriteInternedString(bi.EmbeddedSlot)
		w.WriteInternedString(bi.Receiver)
	}
	w.WriteInternedStrings(fs.BoxedTypes)
	w.WriteInternedStrings(fs.TypeAssertTypes)
	w.WriteCount(len(fs.FuncValSigs))
	for _, fvt := range fs.FuncValSigs {
		w.WriteInternedString(fvt.SigKey)
		w.WriteInternedString(fvt.TargetSym)
	}
	w.WriteInternedStrings(fs.IndirectCallSigs)
	if hasParamData {
		w.WriteUvarint(fs.ParamCallMask)
		w.WriteCount(len(fs.ParamCallSigs))
		for _, ps := range fs.ParamCallSigs {
			w.WriteUint8(ps.ParamIdx)
			w.WriteInternedString(ps.SigKey)
		}
		w.WriteCount(len(fs.ParamIfaceCalls))
		for _, pic := range fs.ParamIfaceCalls {
			pb := pic.ParamIdx
			if pic.ViaTypeAssert {
				pb |= 0x80
			}
			w.WriteUint8(pb)
			w.WriteInternedString(pic.SlotKey)
		}
		w.paramCallEdges(fs.ParamCallEdges)
		w.WriteCount(len(fs.ScopedFuncValSigs))
		for _, sv := range fs.ScopedFuncValSigs {
			w.WriteInternedString(sv.SigKey)
			w.WriteInternedString(sv.TargetSym)
			w.WriteInternedString(sv.Callee)
			pb := sv.ParamIdx
			if sv.ViaFactoryRet {
				pb |= 0x80
			}
			w.WriteUint8(pb)
		}
	}
	if hasFactoryData {
		w.WriteInternedString(fs.FactoryClosureSym)
		w.WriteUvarint(fs.FactoryClosureParamMask)
		w.factoryCallSites(fs.FactoryClosureCalls)
		w.WriteInternedString(fs.FactoryOwnerSym)
		w.WriteUvarint(fs.FactoryOwnerParamMask)
	}
	if hasLoopExitCalls {
		w.WriteInternedStrings(fs.LoopExitDirectCalls)
		w.WriteUvarint(fs.LoopExitParamMask)
	}
	if hasGlobalData {
		w.WriteInternedStrings(fs.WrittenUnexportedGlobals)
		w.WriteCount(len(fs.GlobalFuncCalls))
		for _, gc := range fs.GlobalFuncCalls {
			w.WriteInternedString(gc.GlobalSym)
			w.WriteInternedString(gc.SigKey)
			w.paramCallEdge(gc.CallArgs)
		}
		w.WriteCount(len(fs.GlobalIfaceCalls))
		for _, gi := range fs.GlobalIfaceCalls {
			w.WriteInternedString(gi.GlobalSym)
			w.WriteInternedString(gi.SlotKey)
		}
	}
	w.escapeSummary(EscapeSummary{
		noEscapeParamMask:    fs.Escape.NoEscapeParamMask,
		readOnlyParamMask:    fs.Escape.ReadOnlyParamMask,
		retAliasParamMask:    fs.Escape.RetAliasParamMask,
		envFieldNoEscapeMask: fs.Escape.EnvFieldNoEscapeMask,
		retSlotParamMasks:    fs.Escape.RetSlotParamMasks,
	})
	w.WriteInternedString(fs.FactoryReturnType)
	w.WriteVarint(int64(fs.InlineCost))
	if hasBodyHash {
		w.WriteRaw(fs.InlineBodyHash[:])
	}
}

type binReader struct {
	*bincodec.Decoder
}

func (r *binReader) readStringSet() map[string]bool {
	items := r.ReadInternedStrings()
	if len(items) == 0 {
		return nil
	}
	out := make(map[string]bool, len(items))
	for _, s := range items {
		out[s] = true
	}
	return out
}

func (r *binReader) escapeSummary() EscapeSummary {
	var es EscapeSummary
	mask := r.ReadUint8()
	if r.Err() != nil {
		return es
	}
	if mask & ^uint8(0x3f) != 0 {
		r.Failf("invalid escape mask 0x%x", mask)
		return es
	}
	es.known = mask&(1<<0) != 0
	if mask&(1<<1) != 0 {
		es.noEscapeParamMask = r.ReadUvarint()
	}
	if mask&(1<<2) != 0 {
		es.readOnlyParamMask = r.ReadUvarint()
	}
	if mask&(1<<3) != 0 {
		es.retAliasParamMask = r.ReadUvarint()
	}
	if mask&(1<<4) != 0 {
		es.envFieldNoEscapeMask = r.ReadUvarint()
	}
	if mask&(1<<5) != 0 {
		es.retSlotParamMasks = r.ReadUvarintSlice()
	}
	return es
}

func (r *binReader) paramCallEdge() goir.ParamCallEdge {
	e := goir.ParamCallEdge{
		Callee: r.ReadInternedString(),
	}
	if na := r.ReadCountMin(2); r.Err() == nil && na > 0 {
		e.StaticArgs = make([]goir.ParamStaticArg, na)
		for j := range na {
			pb := r.ReadUint8()
			e.StaticArgs[j] = goir.ParamStaticArg{
				ParamIdx:     pb & 0x7f,
				TargetSym:    r.ReadInternedString(),
				IsFactoryRet: pb&0x80 != 0,
			}
			if r.Err() != nil {
				return goir.ParamCallEdge{}
			}
		}
	}
	if nf := r.ReadCountMin(2); r.Err() == nil && nf > 0 {
		e.ForwardParams = make([]goir.ParamForward, nf)
		for j := range nf {
			e.ForwardParams[j] = goir.ParamForward{
				CallerParam: r.ReadUint8(),
				CalleeParam: r.ReadUint8(),
			}
			if r.Err() != nil {
				return goir.ParamCallEdge{}
			}
		}
	}
	if nia := r.ReadCountMin(3); r.Err() == nil && nia > 0 {
		e.IfaceArgs = make([]goir.ParamIfaceArg, nia)
		for j := range nia {
			e.IfaceArgs[j] = goir.ParamIfaceArg{
				ParamIdx:     r.ReadUint8(),
				ConcreteRecv: r.ReadInternedString(),
				IfaceSetHash: r.ReadInternedString(),
			}
			if r.Err() != nil {
				return goir.ParamCallEdge{}
			}
		}
	}
	return e
}

func (r *binReader) paramCallEdges() []goir.ParamCallEdge {
	n := r.ReadCountMin(3)
	if r.Err() != nil || n == 0 {
		return nil
	}
	out := make([]goir.ParamCallEdge, n)
	for i := range n {
		out[i] = r.paramCallEdge()
		if r.Err() != nil {
			return nil
		}
	}
	return out
}

func (r *binReader) factoryCallSites() []goir.FactoryCallSite {
	n := r.ReadCountMin(6)
	if r.Err() != nil || n == 0 {
		return nil
	}
	out := make([]goir.FactoryCallSite, n)
	for i := range n {
		out[i] = goir.FactoryCallSite{
			FactoryEdge: r.paramCallEdge(),
			CallArgs:    r.paramCallEdge(),
		}
		if r.Err() != nil {
			return nil
		}
	}
	return out
}

func (r *binReader) funcSummary() goir.FuncSummary {
	var fs goir.FuncSummary
	rFlags, rtFlags := r.ReadUint8(), r.ReadUint8()
	bFlags := r.ReadUvarint()
	if r.Err() == nil && bFlags & ^uint64(0x1ffffff) != 0 {
		r.Failf("invalid FuncSummary flags 0x%x", bFlags)
		return fs
	}
	fs.UsesReflect = rFlags&(1<<0) != 0
	fs.UsesMethodMetadata = rFlags&(1<<1) != 0
	fs.UsesDynamicIfaceAssert = rFlags&(1<<2) != 0
	fs.UsesTypeLinks = rFlags&(1<<3) != 0
	fs.UsesStructOf = rFlags&(1<<4) != 0
	fs.UsesDirectTypeLinks = rFlags&(1<<5) != 0
	fs.UsesReflectTypeSynth = rFlags&(1<<6) != 0
	hasBodyHash := rFlags&(1<<7) != 0
	fs.RuntimeInit = goir.RuntimeInitFlags(rtFlags)
	fs.HasIndirectCall = bFlags&(1<<0) != 0
	fs.LocalSuspend = bFlags&(1<<1) != 0
	fs.LocalSafepoint = bFlags&(1<<2) != 0
	fs.LocalMayPanic = bFlags&(1<<3) != 0
	fs.HasLoop = bFlags&(1<<4) != 0
	fs.IsRoot = bFlags&(1<<5) != 0
	fs.InlineCandidate = bFlags&(1<<6) != 0
	fs.SuppressLoopPreempt = bFlags&(1<<7) != 0
	fs.LoopsNoSuspend = bFlags&(1<<8) != 0
	fs.NoInterface = bFlags&(1<<9) != 0
	fs.LoopsNoSuspendIfNoAtomicCall = bFlags&(1<<10) != 0
	fs.LoopExitDynamic = bFlags&(1<<11) != 0
	fs.HasAtomicOp = bFlags&(1<<12) != 0
	hasParamData := bFlags&(1<<13) != 0
	hasFactoryData := bFlags&(1<<14) != 0
	hasLoopExitCalls := bFlags&(1<<15) != 0
	hasGlobalData := bFlags&(1<<16) != 0
	fs.IsNoSplit = bFlags&(1<<17) != 0
	fs.IsNoWriteBarrier = bFlags&(1<<18) != 0
	fs.IsNoWriteBarrierRec = bFlags&(1<<19) != 0
	if bFlags&(1<<20) != 0 {
		fs.ParamCount = r.ReadUint8()
	}
	fs.LocalAlloc = bFlags&(1<<21) != 0
	if bFlags&(1<<22) != 0 {
		fs.MakeFuncInParamMask = r.ReadUvarint()
	}
	fs.LocalRecover = bFlags&(1<<23) != 0
	fs.UsesDynamicIfaceMethod = bFlags&(1<<24) != 0

	fs.Sym = r.ReadInternedString()
	fs.MethodSlotKey = r.ReadInternedString()
	fs.DataRefs = r.ReadInternedStrings()
	fs.DirectCalls = r.ReadInternedStrings()
	fs.IfaceCallSlots = r.ReadInternedStrings()
	fs.IfaceMethodNames = r.ReadInternedStrings()
	if nBI := r.ReadCountMin(4); r.Err() == nil && nBI > 0 {
		fs.BoxedImpls = make([]goir.IfaceImpl, nBI)
		for i := range nBI {
			fs.BoxedImpls[i] = goir.IfaceImpl{
				SlotKey:        r.ReadInternedString(),
				ConcreteMethod: r.ReadInternedString(),
				EmbeddedSlot:   r.ReadInternedString(),
				Receiver:       r.ReadInternedString(),
			}
			if r.Err() != nil {
				return fs
			}
		}
	}
	fs.BoxedTypes = r.ReadInternedStrings()
	fs.TypeAssertTypes = r.ReadInternedStrings()
	if nFVT := r.ReadCountMin(2); r.Err() == nil && nFVT > 0 {
		fs.FuncValSigs = make([]goir.FuncSigTarget, nFVT)
		for i := range nFVT {
			fs.FuncValSigs[i] = goir.FuncSigTarget{
				SigKey:    r.ReadInternedString(),
				TargetSym: r.ReadInternedString(),
			}
			if r.Err() != nil {
				return fs
			}
		}
	}
	fs.IndirectCallSigs = r.ReadInternedStrings()
	if hasParamData {
		fs.ParamCallMask = r.ReadUvarint()
		if nPS := r.ReadCountMin(2); r.Err() == nil && nPS > 0 {
			fs.ParamCallSigs = make([]goir.ParamSig, nPS)
			for i := range nPS {
				fs.ParamCallSigs[i] = goir.ParamSig{
					ParamIdx: r.ReadUint8(),
					SigKey:   r.ReadInternedString(),
				}
				if r.Err() != nil {
					return fs
				}
			}
		}
		if nPIC := r.ReadCountMin(2); r.Err() == nil && nPIC > 0 {
			fs.ParamIfaceCalls = make([]goir.ParamIfaceCall, nPIC)
			for i := range nPIC {
				pb := r.ReadUint8()
				fs.ParamIfaceCalls[i] = goir.ParamIfaceCall{
					ParamIdx:      pb & 0x7f,
					SlotKey:       r.ReadInternedString(),
					ViaTypeAssert: pb&0x80 != 0,
				}
				if r.Err() != nil {
					return fs
				}
			}
		}
		fs.ParamCallEdges = r.paramCallEdges()
		if nSV := r.ReadCountMin(4); r.Err() == nil && nSV > 0 {
			fs.ScopedFuncValSigs = make([]goir.ScopedFuncSigTarget, nSV)
			for i := range nSV {
				sigKey := r.ReadInternedString()
				targetSym := r.ReadInternedString()
				callee := r.ReadInternedString()
				pb := r.ReadUint8()
				fs.ScopedFuncValSigs[i] = goir.ScopedFuncSigTarget{
					SigKey:        sigKey,
					TargetSym:     targetSym,
					Callee:        callee,
					ParamIdx:      pb & 0x7f,
					ViaFactoryRet: pb&0x80 != 0,
				}
				if r.Err() != nil {
					return fs
				}
			}
		}
	}
	if hasFactoryData {
		fs.FactoryClosureSym = r.ReadInternedString()
		fs.FactoryClosureParamMask = r.ReadUvarint()
		fs.FactoryClosureCalls = r.factoryCallSites()
		fs.FactoryOwnerSym = r.ReadInternedString()
		fs.FactoryOwnerParamMask = r.ReadUvarint()
	}
	if hasLoopExitCalls {
		fs.LoopExitDirectCalls = r.ReadInternedStrings()
		fs.LoopExitParamMask = r.ReadUvarint()
	}
	if hasGlobalData {
		fs.WrittenUnexportedGlobals = r.ReadInternedStrings()
		if nGFC := r.ReadCountMin(3); r.Err() == nil && nGFC > 0 {
			fs.GlobalFuncCalls = make([]goir.GlobalFuncCall, nGFC)
			for i := range nGFC {
				fs.GlobalFuncCalls[i] = goir.GlobalFuncCall{
					GlobalSym: r.ReadInternedString(),
					SigKey:    r.ReadInternedString(),
					CallArgs:  r.paramCallEdge(),
				}
				if r.Err() != nil {
					return fs
				}
			}
		}
		if nGIC := r.ReadCountMin(2); r.Err() == nil && nGIC > 0 {
			fs.GlobalIfaceCalls = make([]goir.GlobalIfaceCall, nGIC)
			for i := range nGIC {
				fs.GlobalIfaceCalls[i] = goir.GlobalIfaceCall{
					GlobalSym: r.ReadInternedString(),
					SlotKey:   r.ReadInternedString(),
				}
				if r.Err() != nil {
					return fs
				}
			}
		}
	}
	es := r.escapeSummary()
	fs.Escape.NoEscapeParamMask = es.noEscapeParamMask
	fs.Escape.ReadOnlyParamMask = es.readOnlyParamMask
	fs.Escape.RetAliasParamMask = es.retAliasParamMask
	fs.Escape.EnvFieldNoEscapeMask = es.envFieldNoEscapeMask
	fs.Escape.RetSlotParamMasks = es.retSlotParamMasks
	fs.FactoryReturnType = r.ReadInternedString()
	ic := r.ReadVarint()
	if r.Err() == nil && (ic < -1<<31 || ic > 1<<31-1) {
		r.Failf("inline cost %d overflows int32", ic)
		return fs
	}
	fs.InlineCost = int32(ic)
	if hasBodyHash {
		if rawHash := r.ReadRaw(32); r.Err() == nil {
			copy(fs.InlineBodyHash[:], rawHash)
		}
	}
	return fs
}
