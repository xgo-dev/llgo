package summary

import (
	"errors"
	"maps"
	"slices"

	"github.com/xgo-dev/llgo/internal/bincodec"
)

var (
	rawSummaryCodecMagic = [8]byte{'L', 'L', 'G', 'O', 'S', 'U', 'M', '1'}
	errCorruptSummary    = errors.New("goir: corrupt serialized RawSummary")
)

const rawSummaryCodecVersion uint32 = 19

func packReachUses(u ReachUses, extraBit bool) uint64 {
	return bincodec.PackBits(
		u.UsesReflect,
		u.UsesMethodMetadata,
		u.UsesDynamicIfaceAssert,
		u.UsesTypeLinks,
		u.UsesStructOf,
		u.UsesDirectTypeLinks,
		u.UsesReflectTypeSynth,
		extraBit,
		u.UsesDynamicIfaceMethod,
	)
}

func (r *sumReader) readReachUses() (ReachUses, bool) {
	b, rt := r.ReadUvarint(), r.ReadUint8()
	if r.Err() == nil && b & ^uint64(0x1ff) != 0 {
		r.Failf("invalid reach uses flags 0x%x", b)
	}
	return ReachUses{
		UsesReflect:            b&(1<<0) != 0,
		UsesMethodMetadata:     b&(1<<1) != 0,
		UsesDynamicIfaceAssert: b&(1<<2) != 0,
		UsesTypeLinks:          b&(1<<3) != 0,
		UsesStructOf:           b&(1<<4) != 0,
		UsesDirectTypeLinks:    b&(1<<5) != 0,
		UsesReflectTypeSynth:   b&(1<<6) != 0,
		UsesDynamicIfaceMethod: b&(1<<8) != 0,
		RuntimeInit:            RuntimeInitFlags(rt),
	}, b&(1<<7) != 0
}

// Encode deterministically encodes a frozen RawSummary into a compact,
// versioned binary representation with a deduplicated string table so repeated
// package, symbol, and canonical type strings are stored once.
func Encode(s *RawSummary) ([]byte, error) {
	if s == nil {
		return nil, errors.New("goir: cannot encode nil RawSummary")
	}

	w := sumWriter{Encoder: bincodec.NewInternedEncoder(4096, 256)}
	w.WriteInternedString(s.PkgPath)
	w.WriteRaw(s.Hash[:])
	w.WriteUvarint(bincodec.PackBits(
		s.Reach != nil,
		s.HasFuncBoxedImpls,
		s.HasCCallback,
		s.HasTypelinks,
		len(s.ImmutableGlobals) > 0,
		len(s.FuncTypes) > 0,
		len(s.ExportedMethodSigs) > 0,
		len(s.BoxedTypeNodes) > 0,
		len(s.EmbeddedFields) > 0,
	))

	if s.Reach != nil {
		w.reachSummary(s.Reach)
	}

	w.WriteCount(len(s.Funcs))
	for i := range s.Funcs {
		w.funcSummary(&s.Funcs[i])
	}

	w.ifaceImpls(s.BoxedImpls)
	w.WriteInternedStringSliceMap(s.IfaceMethodSets)
	w.WriteInternedStringSliceMap(s.TypeChildren)

	w.WriteCount(len(s.MethodTypeChildren))
	for i := range s.MethodTypeChildren {
		e := &s.MethodTypeChildren[i]
		w.WriteInternedString(e.Receiver)
		w.WriteInternedString(e.MethodKey)
		w.WriteInternedStrings(e.Types)
	}

	w.WriteInternedStrings(s.StructTypes)
	w.WriteInternedStrings(s.TypelinkLeafTypes)
	if len(s.ImmutableGlobals) > 0 {
		w.immutableGlobals(s.ImmutableGlobals)
	}
	if len(s.FuncTypes) > 0 {
		w.funcTypes(s.FuncTypes)
	}
	if len(s.ExportedMethodSigs) > 0 {
		w.exportedMethodSigs(s.ExportedMethodSigs)
	}
	if len(s.BoxedTypeNodes) > 0 {
		w.boxedTypeNodes(s.BoxedTypeNodes)
	}
	if len(s.EmbeddedFields) > 0 {
		w.WriteInternedStringSliceMap(s.EmbeddedFields)
	}
	return w.FinishEnvelope(rawSummaryCodecMagic[:], rawSummaryCodecVersion)
}

// Decode decodes a binary RawSummary produced by Encode.
func Decode(data []byte) (*RawSummary, error) {
	d := bincodec.NewDecoder(data, errCorruptSummary)
	if !d.ReadEnvelopeHeader(rawSummaryCodecMagic[:], rawSummaryCodecVersion) {
		return nil, d.Err()
	}
	r := sumReader{Decoder: d}

	s := &RawSummary{PkgPath: r.ReadInternedString()}
	if rawHash := r.ReadRaw(32); r.Err() == nil {
		copy(s.Hash[:], rawHash)
	}

	topFlags := r.ReadUvarint()
	if r.Err() == nil && topFlags&^uint64(0x1ff) != 0 {
		r.Failf("invalid top summary flags 0x%x", topFlags)
	}
	s.HasFuncBoxedImpls = topFlags&(1<<1) != 0
	s.HasCCallback = topFlags&(1<<2) != 0
	s.HasTypelinks = topFlags&(1<<3) != 0
	hasImmGlobals := topFlags&(1<<4) != 0
	hasFuncTypes := topFlags&(1<<5) != 0
	hasExportedMethodSigs := topFlags&(1<<6) != 0
	hasBoxedTypeNodes := topFlags&(1<<7) != 0
	hasEmbeddedFields := topFlags&(1<<8) != 0

	if r.Err() == nil && topFlags&(1<<0) != 0 {
		s.Reach = r.reachSummary()
	}

	// Each FuncSummary needs at least 12 bytes (flags + varint fields).
	if nFuncs := r.ReadCountMin(12); r.Err() == nil && nFuncs > 0 {
		s.Funcs = make([]FuncSummary, nFuncs)
		for i := range nFuncs {
			r.funcSummary(&s.Funcs[i])
			if r.Err() != nil {
				break
			}
		}
	}

	s.BoxedImpls = r.ifaceImpls()
	s.IfaceMethodSets = r.ReadInternedStringSliceMap()
	s.TypeChildren = r.ReadInternedStringSliceMap()

	if nMTC := r.ReadCountMin(3); r.Err() == nil && nMTC > 0 {
		s.MethodTypeChildren = make([]MethodTypeEdge, nMTC)
		for i := range nMTC {
			s.MethodTypeChildren[i] = MethodTypeEdge{
				Receiver:  r.ReadInternedString(),
				MethodKey: r.ReadInternedString(),
				Types:     r.ReadInternedStrings(),
			}
			if r.Err() != nil {
				break
			}
		}
	}

	s.StructTypes = r.ReadInternedStrings()
	s.TypelinkLeafTypes = r.ReadInternedStrings()
	if hasImmGlobals {
		s.ImmutableGlobals = r.immutableGlobals()
	}
	if hasFuncTypes {
		s.FuncTypes = r.funcTypes()
	}
	if hasExportedMethodSigs {
		s.ExportedMethodSigs = r.exportedMethodSigs()
	}
	if hasBoxedTypeNodes {
		s.BoxedTypeNodes = r.boxedTypeNodes()
	}
	if hasEmbeddedFields {
		s.EmbeddedFields = r.ReadInternedStringSliceMap()
	}
	if err := r.ExpectEOF(); err != nil {
		return nil, err
	}
	return s, nil
}

// EncodeFuncSummary encodes fs into enc using the canonical summary binary
// layout so both RawSummary and IPA ProgramFacts codecs share one serializer.
func EncodeFuncSummary(enc *bincodec.Encoder, fs *FuncSummary) {
	(&sumWriter{Encoder: enc}).funcSummary(fs)
}

// DecodeFuncSummary decodes a FuncSummary previously written by
// EncodeFuncSummary from dec into fs.
func DecodeFuncSummary(dec *bincodec.Decoder, fs *FuncSummary) {
	(&sumReader{Decoder: dec}).funcSummary(fs)
}

type sumWriter struct {
	*bincodec.Encoder
}

func (w *sumWriter) paramCallEdge(e *ParamCallEdge) {
	w.WriteInternedString(e.Callee)
	w.WriteCount(len(e.StaticArgs))
	for _, sa := range e.StaticArgs {
		pb := sa.ParamIdx
		if sa.IsFactoryRet {
			pb |= 0x80
		}
		w.WriteUint8(pb)
		w.WriteInternedString(sa.TargetSym)
	}
	w.WriteCount(len(e.ForwardParams))
	for _, fp := range e.ForwardParams {
		f := bincodec.PackBits8(fp.ViaSliceElem, fp.FieldIdxPlus1 != 0, fp.CalleeFieldP1 != 0)
		w.WriteUint8(f)
		w.WriteUint8(fp.CallerParam)
		w.WriteUint8(fp.CalleeParam)
		if fp.FieldIdxPlus1 != 0 {
			w.WriteUvarint(uint64(fp.FieldIdxPlus1))
		}
		if fp.CalleeFieldP1 != 0 {
			w.WriteUvarint(uint64(fp.CalleeFieldP1))
		}
	}
	w.WriteCount(len(e.IfaceArgs))
	for _, ia := range e.IfaceArgs {
		f := bincodec.PackBits8(ia.IsSliceLit, ia.FieldIdxPlus1 != 0)
		w.WriteUint8(f)
		w.WriteUint8(ia.ParamIdx)
		if ia.FieldIdxPlus1 != 0 {
			w.WriteUvarint(uint64(ia.FieldIdxPlus1))
		}
		if ia.IsSliceLit {
			w.WriteInternedStrings(ia.ElemRecvs)
		} else {
			w.WriteInternedString(ia.ConcreteRecv)
			w.WriteInternedString(ia.IfaceSetHash)
		}
	}
}

func (w *sumWriter) paramCallEdges(edges []ParamCallEdge) {
	w.WriteCount(len(edges))
	for i := range edges {
		w.paramCallEdge(&edges[i])
	}
}

func (w *sumWriter) factoryCallSites(sites []FactoryCallSite) {
	w.WriteCount(len(sites))
	for i := range sites {
		w.paramCallEdge(&sites[i].FactoryEdge)
		w.paramCallEdge(&sites[i].CallArgs)
	}
}

func (w *sumWriter) reachSummary(r *ReachSummary) {
	w.WriteUvarint(packReachUses(r.ReachUses, r.InitPure))
	w.WriteUint8(uint8(r.RuntimeInit))
	w.WriteInternedStrings(r.Imports)
	w.WriteInternedStrings(r.AsmRefs)
	w.WriteInternedStringSliceMap(r.SymbolRefs)
	if len(r.GlobalFuncValSigs) == 0 {
		w.WriteUvarint(0)
	} else {
		keys := slices.Sorted(maps.Keys(r.GlobalFuncValSigs))
		w.WriteCount(len(keys))
		for _, k := range keys {
			w.WriteInternedString(k)
			w.funcSigTargets(r.GlobalFuncValSigs[k])
		}
	}
	if len(r.GlobalBoxedTypeRoots) == 0 {
		w.WriteUvarint(0)
	} else {
		keys := slices.Sorted(maps.Keys(r.GlobalBoxedTypeRoots))
		w.WriteCount(len(keys))
		for _, k := range keys {
			w.WriteInternedString(k)
			w.u32Slice(r.GlobalBoxedTypeRoots[k])
		}
	}
	w.WriteInternedStringSliceMap(r.GlobalBoxedTypes)
	w.WriteCount(len(r.InitStmts))
	for i := range r.InitStmts {
		st := &r.InitStmts[i]
		w.WriteUvarint(packReachUses(st.ReachUses, st.Pure))
		w.WriteUint8(uint8(st.RuntimeInit))
		w.WriteInternedStrings(st.Defines)
		w.WriteInternedStrings(st.Refs)
	}
}

func (w *sumWriter) optUvar(v uint64) {
	if v != 0 {
		w.WriteUvarint(v)
	}
}

func (w *sumWriter) optU64Slice(vs []uint64) {
	if len(vs) > 0 {
		w.WriteUvarintSlice(vs)
	}
}

func (w *sumWriter) localEscape(le *LocalEscape) {
	mask := bincodec.PackBits(
		le.NoEscapeParamMask != 0,
		le.ReadOnlyParamMask != 0,
		le.RetAliasParamMask != 0,
		len(le.RetSlotParamMasks) > 0,
		le.EnvFieldNoEscapeMask != 0,
		le.BaseNoEscapeMask != 0,
		le.BaseReadOnlyMask != 0,
		le.BaseRetAliasMask != 0,
		len(le.BaseRetSlotMasks) > 0,
		len(le.CallEdges) > 0,
		le.ContentEscapeParamMask != 0,
		le.BaseContentEscapeMask != 0,
	)
	w.WriteUvarint(mask)
	w.optUvar(le.NoEscapeParamMask)
	w.optUvar(le.ReadOnlyParamMask)
	w.optUvar(le.RetAliasParamMask)
	w.optU64Slice(le.RetSlotParamMasks)
	w.optUvar(le.EnvFieldNoEscapeMask)
	w.optUvar(le.BaseNoEscapeMask)
	w.optUvar(le.BaseReadOnlyMask)
	w.optUvar(le.BaseRetAliasMask)
	w.optU64Slice(le.BaseRetSlotMasks)
	if mask&(1<<9) != 0 {
		w.WriteCount(len(le.CallEdges))
		for i := range le.CallEdges {
			ce := &le.CallEdges[i]
			w.WriteInternedString(ce.Callee)
			w.WriteUvarintSlice(ce.ArgParamMasks)
			w.WriteUint8(bincodec.PackBits8(ce.RetEscapes, ce.RetMutated, ce.RetSlotMask != 0, len(ce.ArgDerefParamMasks) > 0, len(ce.ArgElemParamMasks) > 0))
			w.optUvar(ce.RetSlotMask)
			if len(ce.ArgDerefParamMasks) > 0 {
				w.WriteUvarintSlice(ce.ArgDerefParamMasks)
			}
			if len(ce.ArgElemParamMasks) > 0 {
				w.WriteUvarintSlice(ce.ArgElemParamMasks)
			}
		}
	}
	w.optUvar(le.ContentEscapeParamMask)
	w.optUvar(le.BaseContentEscapeMask)
}

func (w *sumWriter) funcSummary(fs *FuncSummary) {
	hasBodyHash := fs.InlineBodyHash != ([32]byte{})
	hasParamInfo := fs.ParamCallMask != 0 || len(fs.ParamCallSigs) > 0 ||
		len(fs.ParamIfaceCalls) > 0 || len(fs.ParamCallEdges) > 0 || len(fs.ScopedFuncValSigs) > 0 ||
		len(fs.ParamInvokeEdges) > 0 || fs.ParamInvokeIncompleteMask != 0
	hasFactoryInfo := fs.FactoryClosureSym != "" || fs.FactoryClosureParamMask != 0 || len(fs.FactoryClosureCalls) > 0 ||
		fs.FactoryOwnerSym != "" || fs.FactoryOwnerParamMask != 0
	hasLoopExitInfo := len(fs.LoopExitDirectCalls) > 0 || fs.LoopExitParamMask != 0
	hasGlobalInfo := len(fs.WrittenUnexportedGlobals) > 0 || len(fs.GlobalFuncCalls) > 0 || len(fs.GlobalIfaceCalls) > 0
	w.WriteUvarint(packReachUses(fs.ReachUses, hasBodyHash))
	w.WriteUint8(uint8(fs.RuntimeInit))
	w.WriteUvarint(bincodec.PackBits(
		fs.HasIndirectCall,
		fs.LocalSuspend,
		fs.LocalSafepoint,
		fs.LocalMayPanic,
		fs.HasLoop,
		fs.IsRoot,
		fs.IsDecl,
		fs.InlineCandidate,
		fs.SuppressLoopPreempt,
		fs.LoopsNoSuspend,
		fs.NoInterface,
		fs.HasAtomicOp,
		fs.LoopsNoSuspendIfNoAtomicCall,
		fs.LoopExitDynamic,
		hasParamInfo,
		hasFactoryInfo,
		hasLoopExitInfo,
		hasGlobalInfo,
		fs.IsNoSplit,
		fs.ParamCount > 0,
		fs.LocalAlloc,
		fs.MakeFuncInParamMask != 0,
		fs.LocalRecover,
		len(fs.BoxedTypeRoots) > 0,
		fs.IsNoRace,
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
	w.ifaceImpls(fs.BoxedImpls)
	if len(fs.BoxedTypeRoots) > 0 {
		w.u32Slice(fs.BoxedTypeRoots)
	}
	w.WriteInternedStrings(fs.BoxedTypes)
	w.WriteInternedStrings(fs.TypeAssertTypes)
	w.funcSigTargets(fs.FuncValSigs)
	w.WriteInternedStrings(fs.IndirectCallSigs)
	if hasParamInfo {
		w.scopedFuncSigTargets(fs.ScopedFuncValSigs)
		w.WriteUvarint(fs.ParamCallMask)
		w.paramSigs(fs.ParamCallSigs)
		w.paramIfaceCalls(fs.ParamIfaceCalls)
		w.paramCallEdges(fs.ParamCallEdges)
		w.paramInvokeEdges(fs.ParamInvokeEdges)
		w.WriteUvarint(fs.ParamInvokeIncompleteMask)
	}
	if hasFactoryInfo {
		w.WriteInternedString(fs.FactoryClosureSym)
		w.WriteUvarint(fs.FactoryClosureParamMask)
		w.factoryCallSites(fs.FactoryClosureCalls)
		w.WriteInternedString(fs.FactoryOwnerSym)
		w.WriteUvarint(fs.FactoryOwnerParamMask)
	}
	if hasLoopExitInfo {
		w.WriteInternedStrings(fs.LoopExitDirectCalls)
		w.WriteUvarint(fs.LoopExitParamMask)
	}
	if hasGlobalInfo {
		w.WriteInternedStrings(fs.WrittenUnexportedGlobals)
		w.globalFuncCalls(fs.GlobalFuncCalls)
		w.globalIfaceCalls(fs.GlobalIfaceCalls)
	}
	w.localEscape(&fs.Escape)
	w.WriteInternedString(fs.FactoryReturnType)
	if hasBodyHash {
		w.WriteRaw(fs.InlineBodyHash[:])
	}
}

type sumReader struct {
	*bincodec.Decoder
}

func (r *sumReader) paramCallEdge() ParamCallEdge {
	e := ParamCallEdge{Callee: r.ReadInternedString()}
	if nSA := r.ReadCountMin(2); r.Err() == nil && nSA > 0 {
		e.StaticArgs = make([]ParamStaticArg, nSA)
		for j := range nSA {
			pb := r.ReadUint8()
			e.StaticArgs[j] = ParamStaticArg{
				ParamIdx:     pb & 0x7f,
				TargetSym:    r.ReadInternedString(),
				IsFactoryRet: pb&0x80 != 0,
			}
			if r.Err() != nil {
				return ParamCallEdge{}
			}
		}
	}
	if nFP := r.ReadCountMin(3); r.Err() == nil && nFP > 0 {
		e.ForwardParams = make([]ParamForward, nFP)
		for j := range nFP {
			f := r.ReadUint8()
			if r.Err() == nil && f & ^uint8(0x07) != 0 {
				r.Failf("invalid param forward flags 0x%x", f)
				return ParamCallEdge{}
			}
			fp := ParamForward{
				CallerParam:  r.ReadUint8(),
				CalleeParam:  r.ReadUint8(),
				ViaSliceElem: f&(1<<0) != 0,
			}
			if f&(1<<1) != 0 {
				fp.FieldIdxPlus1 = r.readU16()
			}
			if f&(1<<2) != 0 {
				fp.CalleeFieldP1 = r.readU16()
			}
			e.ForwardParams[j] = fp
			if r.Err() != nil {
				return ParamCallEdge{}
			}
		}
	}
	if nIA := r.ReadCountMin(3); r.Err() == nil && nIA > 0 {
		e.IfaceArgs = make([]ParamIfaceArg, nIA)
		for j := range nIA {
			f := r.ReadUint8()
			if r.Err() == nil && f & ^uint8(0x03) != 0 {
				r.Failf("invalid param iface arg flags 0x%x", f)
				return ParamCallEdge{}
			}
			ia := ParamIfaceArg{
				ParamIdx:   r.ReadUint8(),
				IsSliceLit: f&(1<<0) != 0,
			}
			if f&(1<<1) != 0 {
				ia.FieldIdxPlus1 = r.readU16()
			}
			if ia.IsSliceLit {
				ia.ElemRecvs = r.ReadInternedStrings()
			} else {
				ia.ConcreteRecv = r.ReadInternedString()
				ia.IfaceSetHash = r.ReadInternedString()
			}
			e.IfaceArgs[j] = ia
			if r.Err() != nil {
				return ParamCallEdge{}
			}
		}
	}
	return e
}

func (r *sumReader) paramCallEdges() []ParamCallEdge {
	n := r.ReadCountMin(3)
	if r.Err() != nil || n == 0 {
		return nil
	}
	out := make([]ParamCallEdge, n)
	for i := range n {
		out[i] = r.paramCallEdge()
		if r.Err() != nil {
			return nil
		}
	}
	return out
}

func (r *sumReader) factoryCallSites() []FactoryCallSite {
	n := r.ReadCountMin(6)
	if r.Err() != nil || n == 0 {
		return nil
	}
	out := make([]FactoryCallSite, n)
	for i := range n {
		out[i] = FactoryCallSite{
			FactoryEdge: r.paramCallEdge(),
			CallArgs:    r.paramCallEdge(),
		}
		if r.Err() != nil {
			return nil
		}
	}
	return out
}

func (r *sumReader) reachSummary() *ReachSummary {
	ru, initPure := r.readReachUses()
	out := &ReachSummary{
		ReachUses:  ru,
		InitPure:   initPure,
		Imports:    r.ReadInternedStrings(),
		AsmRefs:    r.ReadInternedStrings(),
		SymbolRefs: r.ReadInternedStringSliceMap(),
	}
	if nGFV := r.ReadCountMin(2); r.Err() == nil && nGFV > 0 {
		out.GlobalFuncValSigs = make(map[string][]FuncSigTarget, nGFV)
		for range nGFV {
			k, v := r.ReadInternedString(), r.funcSigTargets()
			if r.Err() != nil {
				return nil
			}
			out.GlobalFuncValSigs[k] = v
		}
	}
	if nGBR := r.ReadCountMin(2); r.Err() == nil && nGBR > 0 {
		out.GlobalBoxedTypeRoots = make(map[string][]uint32, nGBR)
		for range nGBR {
			k, v := r.ReadInternedString(), r.u32Slice()
			if r.Err() != nil {
				return nil
			}
			out.GlobalBoxedTypeRoots[k] = v
		}
	}
	out.GlobalBoxedTypes = r.ReadInternedStringSliceMap()
	if nStmts := r.ReadCountMin(4); r.Err() == nil && nStmts > 0 {
		out.InitStmts = make([]InitStmtSummary, nStmts)
		for i := range nStmts {
			sru, pure := r.readReachUses()
			out.InitStmts[i] = InitStmtSummary{
				ReachUses: sru,
				Pure:      pure,
				Defines:   r.ReadInternedStrings(),
				Refs:      r.ReadInternedStrings(),
			}
			if r.Err() != nil {
				return nil
			}
		}
	}
	return out
}

func (r *sumReader) optUvar(mask uint64, bit uint) uint64 {
	if mask&(1<<bit) != 0 {
		return r.ReadUvarint()
	}
	return 0
}

func (r *sumReader) optU64Slice(mask uint64, bit uint) []uint64 {
	if mask&(1<<bit) != 0 {
		return r.ReadUvarintSlice()
	}
	return nil
}

func (r *sumReader) localEscape() LocalEscape {
	var le LocalEscape
	mask := r.ReadUvarint()
	if r.Err() != nil {
		return le
	}
	if mask & ^uint64(0xfff) != 0 {
		r.Failf("invalid escape mask 0x%x", mask)
		return le
	}
	le.NoEscapeParamMask = r.optUvar(mask, 0)
	le.ReadOnlyParamMask = r.optUvar(mask, 1)
	le.RetAliasParamMask = r.optUvar(mask, 2)
	le.RetSlotParamMasks = r.optU64Slice(mask, 3)
	le.EnvFieldNoEscapeMask = r.optUvar(mask, 4)
	le.BaseNoEscapeMask = r.optUvar(mask, 5)
	le.BaseReadOnlyMask = r.optUvar(mask, 6)
	le.BaseRetAliasMask = r.optUvar(mask, 7)
	le.BaseRetSlotMasks = r.optU64Slice(mask, 8)
	if mask&(1<<9) != 0 {
		if nEdges := r.ReadCountMin(3); r.Err() == nil && nEdges > 0 {
			le.CallEdges = make([]EscapeCallEdge, nEdges)
			for i := range nEdges {
				ce := &le.CallEdges[i]
				ce.Callee = r.ReadInternedString()
				ce.ArgParamMasks = r.ReadUvarintSlice()
				cf := r.ReadUint8()
				if r.Err() == nil && cf & ^uint8(0x1f) != 0 {
					r.Failf("invalid call edge flags 0x%x", cf)
					return le
				}
				ce.RetEscapes = cf&(1<<0) != 0
				ce.RetMutated = cf&(1<<1) != 0
				ce.RetSlotMask = r.optUvar(uint64(cf), 2)
				if cf&(1<<3) != 0 {
					ce.ArgDerefParamMasks = r.ReadUvarintSlice()
				}
				if cf&(1<<4) != 0 {
					ce.ArgElemParamMasks = r.ReadUvarintSlice()
				}
				if r.Err() != nil {
					return le
				}
			}
		}
	}
	le.ContentEscapeParamMask = r.optUvar(mask, 10)
	le.BaseContentEscapeMask = r.optUvar(mask, 11)
	return le
}

func (r *sumReader) funcSummary(fs *FuncSummary) {
	ru, hasBodyHash := r.readReachUses()
	flags := r.ReadUvarint()
	if r.Err() == nil && flags & ^uint64(0x1ffffff) != 0 {
		r.Failf("invalid func summary flags 0x%x", flags)
		return
	}
	fs.ReachUses = ru
	fs.HasIndirectCall = flags&(1<<0) != 0
	fs.LocalSuspend = flags&(1<<1) != 0
	fs.LocalSafepoint = flags&(1<<2) != 0
	fs.LocalMayPanic = flags&(1<<3) != 0
	fs.HasLoop = flags&(1<<4) != 0
	fs.IsRoot = flags&(1<<5) != 0
	fs.IsDecl = flags&(1<<6) != 0
	fs.InlineCandidate = flags&(1<<7) != 0
	fs.SuppressLoopPreempt = flags&(1<<8) != 0
	fs.LoopsNoSuspend = flags&(1<<9) != 0
	fs.NoInterface = flags&(1<<10) != 0
	fs.HasAtomicOp = flags&(1<<11) != 0
	fs.LoopsNoSuspendIfNoAtomicCall = flags&(1<<12) != 0
	fs.LoopExitDynamic = flags&(1<<13) != 0
	hasParamInfo := flags&(1<<14) != 0
	hasFactoryInfo := flags&(1<<15) != 0
	hasLoopExitCalls := flags&(1<<16) != 0
	hasGlobalInfo := flags&(1<<17) != 0
	fs.IsNoSplit = flags&(1<<18) != 0
	if flags&(1<<19) != 0 {
		fs.ParamCount = r.ReadUint8()
	}
	fs.LocalAlloc = flags&(1<<20) != 0
	if flags&(1<<21) != 0 {
		fs.MakeFuncInParamMask = r.ReadUvarint()
	}
	fs.LocalRecover = flags&(1<<22) != 0
	hasBoxedTypeRoots := flags&(1<<23) != 0
	fs.IsNoRace = flags&(1<<24) != 0

	fs.Sym = r.ReadInternedString()
	fs.MethodSlotKey = r.ReadInternedString()
	fs.DataRefs = r.ReadInternedStrings()
	fs.DirectCalls = r.ReadInternedStrings()
	fs.IfaceCallSlots = r.ReadInternedStrings()
	fs.IfaceMethodNames = r.ReadInternedStrings()
	fs.BoxedImpls = r.ifaceImpls()
	if hasBoxedTypeRoots {
		fs.BoxedTypeRoots = r.u32Slice()
	}
	fs.BoxedTypes = r.ReadInternedStrings()
	fs.TypeAssertTypes = r.ReadInternedStrings()
	fs.FuncValSigs = r.funcSigTargets()
	fs.IndirectCallSigs = r.ReadInternedStrings()
	if hasParamInfo {
		fs.ScopedFuncValSigs = r.scopedFuncSigTargets()
		fs.ParamCallMask = r.ReadUvarint()
		fs.ParamCallSigs = r.paramSigs()
		fs.ParamIfaceCalls = r.paramIfaceCalls()
		fs.ParamCallEdges = r.paramCallEdges()
		fs.ParamInvokeEdges = r.paramInvokeEdges()
		fs.ParamInvokeIncompleteMask = r.ReadUvarint()
	}
	if hasFactoryInfo {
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
	if hasGlobalInfo {
		fs.WrittenUnexportedGlobals = r.ReadInternedStrings()
		fs.GlobalFuncCalls = r.globalFuncCalls()
		fs.GlobalIfaceCalls = r.globalIfaceCalls()
	}
	fs.Escape = r.localEscape()
	fs.FactoryReturnType = r.ReadInternedString()
	if hasBodyHash {
		if rawHash := r.ReadRaw(32); r.Err() == nil {
			copy(fs.InlineBodyHash[:], rawHash)
		}
	}
}
