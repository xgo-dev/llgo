package summary

func (w *sumWriter) ifaceImpls(impls []IfaceImpl) {
	w.WriteCount(len(impls))
	for i := range impls {
		w.WriteInternedString(impls[i].SlotKey)
		w.WriteInternedString(impls[i].ConcreteMethod)
		w.WriteInternedString(impls[i].Receiver)
		w.WriteInternedString(impls[i].EmbeddedSlot)
	}
}

func (r *sumReader) ifaceImpls() []IfaceImpl {
	n := r.ReadCountMin(4)
	if r.Err() != nil || n == 0 {
		return nil
	}
	out := make([]IfaceImpl, n)
	for i := range n {
		out[i] = IfaceImpl{
			SlotKey:        r.ReadInternedString(),
			ConcreteMethod: r.ReadInternedString(),
			Receiver:       r.ReadInternedString(),
			EmbeddedSlot:   r.ReadInternedString(),
		}
		if r.Err() != nil {
			return nil
		}
	}
	return out
}

func (w *sumWriter) immutableGlobals(gs []ImmutableGlobalBinding) {
	w.WriteCount(len(gs))
	for i := range gs {
		g := &gs[i]
		w.WriteInternedString(g.Sym)
		tag := uint8(g.Kind) & 0x03
		if g.IsIface {
			tag |= 0x80
		}
		w.WriteUint8(tag)
		switch g.Kind {
		case ImmutableGlobalFunc:
			w.WriteInternedString(g.StaticSym)
		case ImmutableGlobalFactory:
			w.paramCallEdge(&g.FactoryEdge)
		}
	}
}

func (r *sumReader) immutableGlobals() []ImmutableGlobalBinding {
	n := r.ReadCountMin(2)
	if r.Err() != nil || n == 0 {
		return nil
	}
	out := make([]ImmutableGlobalBinding, n)
	for i := range n {
		sym := r.ReadInternedString()
		tag := r.ReadUint8()
		if r.Err() == nil && tag & ^uint8(0x83) != 0 {
			r.Failf("invalid immutable global tag 0x%x", tag)
			return nil
		}
		kind := ImmutableGlobalKind(tag & 0x03)
		if r.Err() == nil && kind > ImmutableGlobalFactory {
			r.Failf("invalid immutable global kind %d", kind)
			return nil
		}
		b := ImmutableGlobalBinding{
			Sym:     sym,
			Kind:    kind,
			IsIface: tag&0x80 != 0,
		}
		switch kind {
		case ImmutableGlobalFunc:
			b.StaticSym = r.ReadInternedString()
		case ImmutableGlobalFactory:
			b.FactoryEdge = r.paramCallEdge()
		}
		if r.Err() != nil {
			return nil
		}
		out[i] = b
	}
	return out
}

func (w *sumWriter) globalFuncCalls(cs []GlobalFuncCall) {
	w.WriteCount(len(cs))
	for i := range cs {
		w.WriteInternedString(cs[i].GlobalSym)
		w.WriteInternedString(cs[i].SigKey)
		w.paramCallEdge(&cs[i].CallArgs)
	}
}

func (r *sumReader) globalFuncCalls() []GlobalFuncCall {
	n := r.ReadCountMin(3)
	if r.Err() != nil || n == 0 {
		return nil
	}
	out := make([]GlobalFuncCall, n)
	for i := range n {
		out[i] = GlobalFuncCall{
			GlobalSym: r.ReadInternedString(),
			SigKey:    r.ReadInternedString(),
			CallArgs:  r.paramCallEdge(),
		}
		if r.Err() != nil {
			return nil
		}
	}
	return out
}

func (w *sumWriter) globalIfaceCalls(cs []GlobalIfaceCall) {
	w.WriteCount(len(cs))
	for i := range cs {
		w.WriteInternedString(cs[i].GlobalSym)
		w.WriteInternedString(cs[i].SlotKey)
	}
}

func (r *sumReader) globalIfaceCalls() []GlobalIfaceCall {
	n := r.ReadCountMin(2)
	if r.Err() != nil || n == 0 {
		return nil
	}
	out := make([]GlobalIfaceCall, n)
	for i := range n {
		out[i] = GlobalIfaceCall{
			GlobalSym: r.ReadInternedString(),
			SlotKey:   r.ReadInternedString(),
		}
		if r.Err() != nil {
			return nil
		}
	}
	return out
}
