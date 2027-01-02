package summary

import "github.com/xgo-dev/llgo/internal/bincodec"

func (w *sumWriter) fieldFuncCalls(cs []FieldFuncCall) {
	w.WriteCount(len(cs))
	for i := range cs {
		c := &cs[i]
		w.WriteInternedString(c.FieldKey)
		w.WriteInternedString(c.SigKey)
		f := bincodec.PackBits8(c.FieldIdxPlus1 != 0)
		w.WriteUint8(f)
		if c.FieldIdxPlus1 != 0 {
			w.WriteUint8(c.ParamIdx)
			w.WriteUvarint(uint64(c.FieldIdxPlus1))
		}
		w.paramCallEdge(&c.CallArgs)
	}
}

func (r *sumReader) fieldFuncCalls() []FieldFuncCall {
	n := r.ReadCountMin(3)
	if r.Err() != nil || n == 0 {
		return nil
	}
	out := make([]FieldFuncCall, n)
	for i := range n {
		c := FieldFuncCall{
			FieldKey: r.ReadInternedString(),
			SigKey:   r.ReadInternedString(),
		}
		f := r.ReadUint8()
		if r.Err() == nil && f & ^uint8(0x01) != 0 {
			r.Failf("invalid field func call flags 0x%x", f)
			return nil
		}
		if f&(1<<0) != 0 {
			c.ParamIdx = r.ReadUint8()
			c.FieldIdxPlus1 = r.readU16()
		}
		c.CallArgs = r.paramCallEdge()
		if r.Err() != nil {
			return nil
		}
		out[i] = c
	}
	return out
}

func (w *sumWriter) funcSlotStores(ss []FuncSlotStore) {
	w.WriteCount(len(ss))
	for i := range ss {
		st := &ss[i]
		w.WriteInternedString(st.SlotKey)
		w.WriteUint8(uint8(st.Kind))
		switch st.Kind {
		case FuncStoreStatic:
			w.WriteInternedString(st.TargetSym)
		case FuncStoreFactory:
			w.paramCallEdge(&st.FactoryEdge)
		case FuncStoreParam:
			w.WriteUint8(st.ParamIdx)
		}
	}
}

func (r *sumReader) funcSlotStores() []FuncSlotStore {
	n := r.ReadCountMin(2)
	if r.Err() != nil || n == 0 {
		return nil
	}
	out := make([]FuncSlotStore, n)
	for i := range n {
		slotKey := r.ReadInternedString()
		kind := FuncStoreKind(r.ReadUint8())
		if r.Err() == nil && kind > FuncStoreParam {
			r.Failf("invalid func slot store kind %d", kind)
			return nil
		}
		st := FuncSlotStore{SlotKey: slotKey, Kind: kind}
		switch kind {
		case FuncStoreStatic:
			st.TargetSym = r.ReadInternedString()
		case FuncStoreFactory:
			st.FactoryEdge = r.paramCallEdge()
		case FuncStoreParam:
			st.ParamIdx = r.ReadUint8()
		}
		if r.Err() != nil {
			return nil
		}
		out[i] = st
	}
	return out
}

func (w *sumWriter) globalAddrCallEdges(es []GlobalAddrCallEdge) {
	w.WriteCount(len(es))
	for i := range es {
		w.WriteInternedString(es[i].GlobalSym)
		w.WriteInternedString(es[i].Callee)
		w.WriteUint8(es[i].ParamIdx)
	}
}

func (r *sumReader) globalAddrCallEdges() []GlobalAddrCallEdge {
	n := r.ReadCountMin(3)
	if r.Err() != nil || n == 0 {
		return nil
	}
	out := make([]GlobalAddrCallEdge, n)
	for i := range n {
		out[i] = GlobalAddrCallEdge{
			GlobalSym: r.ReadInternedString(),
			Callee:    r.ReadInternedString(),
			ParamIdx:  r.ReadUint8(),
		}
		if r.Err() != nil {
			return nil
		}
	}
	return out
}

func (w *sumWriter) structFuncFields(ms []StructFuncFieldMeta) {
	w.WriteCount(len(ms))
	for i := range ms {
		w.WriteInternedString(ms[i].FieldKey)
		w.WriteUint8(bincodec.PackBits8(ms[i].Exported, len(ms[i].InitSyms) > 0))
		if len(ms[i].InitSyms) > 0 {
			w.WriteInternedStrings(ms[i].InitSyms)
		}
	}
}

func (r *sumReader) structFuncFields() []StructFuncFieldMeta {
	n := r.ReadCountMin(2)
	if r.Err() != nil || n == 0 {
		return nil
	}
	out := make([]StructFuncFieldMeta, n)
	for i := range n {
		fk := r.ReadInternedString()
		f := r.ReadUint8()
		if r.Err() == nil && f & ^uint8(0x03) != 0 {
			r.Failf("invalid struct func field flags 0x%x", f)
			return nil
		}
		m := StructFuncFieldMeta{
			FieldKey: fk,
			Exported: f&(1<<0) != 0,
		}
		if f&(1<<1) != 0 {
			m.InitSyms = r.ReadInternedStrings()
		}
		if r.Err() != nil {
			return nil
		}
		out[i] = m
	}
	return out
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
