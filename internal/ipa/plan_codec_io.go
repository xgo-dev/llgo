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

func (w *binWriter) funcSummary(fs goir.FuncSummary) {
	hasBodyHash := fs.InlineBodyHash != ([32]byte{})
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
	))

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

func (r *binReader) funcSummary() goir.FuncSummary {
	var fs goir.FuncSummary
	rFlags, rtFlags := r.ReadUint8(), r.ReadUint8()
	bFlags := r.ReadUvarint()
	if r.Err() == nil && bFlags & ^uint64(0x3ff) != 0 {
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

	fs.Sym = r.ReadInternedString()
	fs.MethodSlotKey = r.ReadInternedString()
	fs.DataRefs = r.ReadInternedStrings()
	fs.DirectCalls = r.ReadInternedStrings()
	fs.IfaceCallSlots = r.ReadInternedStrings()
	fs.IfaceMethodNames = r.ReadInternedStrings()
	if nBI := r.ReadCountMin(3); r.Err() == nil && nBI > 0 {
		fs.BoxedImpls = make([]goir.IfaceImpl, nBI)
		for i := range nBI {
			fs.BoxedImpls[i] = goir.IfaceImpl{
				SlotKey:        r.ReadInternedString(),
				ConcreteMethod: r.ReadInternedString(),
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
