package summary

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

func (w *sumWriter) u32Slice(vals []uint32) {
	w.WriteCount(len(vals))
	for _, v := range vals {
		w.WriteUvarint(uint64(v))
	}
}

func (r *sumReader) u32Slice() []uint32 {
	n := r.ReadCountMin(1)
	if r.Err() != nil || n == 0 {
		return nil
	}
	out := make([]uint32, n)
	for i := range n {
		v := r.ReadUvarint()
		if r.Err() != nil {
			return nil
		}
		if v > uint64(^uint32(0)) {
			r.Failf("u32 overflow %d", v)
			return nil
		}
		out[i] = uint32(v)
	}
	return out
}

func (w *sumWriter) boxedTypeNodes(nodes []BoxedTypeNode) {
	w.WriteCount(len(nodes))
	for i := range nodes {
		w.ifaceImpls(nodes[i].Impls)
		w.u32Slice(nodes[i].Children)
	}
}

func (r *sumReader) boxedTypeNodes() []BoxedTypeNode {
	n := r.ReadCountMin(2)
	if r.Err() != nil || n == 0 {
		return nil
	}
	out := make([]BoxedTypeNode, n)
	for i := range n {
		out[i] = BoxedTypeNode{
			Impls:    r.ifaceImpls(),
			Children: r.u32Slice(),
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
		tag := uint8(g.Kind) & 0x07
		if g.IsIface {
			tag |= 0x80
		}
		w.WriteUint8(tag)
		switch g.Kind {
		case ImmutableGlobalFunc, ImmutableGlobalIfaceConcrete:
			w.WriteInternedString(g.StaticSym)
		case ImmutableGlobalFactory:
			w.paramCallEdge(&g.FactoryEdge)
		case ImmutableGlobalFuncSet:
			w.WriteInternedStrings(g.StaticSyms)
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
		if r.Err() == nil && tag & ^uint8(0x87) != 0 {
			r.Failf("invalid immutable global tag 0x%x", tag)
			return nil
		}
		kind := ImmutableGlobalKind(tag & 0x07)
		if r.Err() == nil && kind > ImmutableGlobalFuncSet {
			r.Failf("invalid immutable global kind %d", kind)
			return nil
		}
		b := ImmutableGlobalBinding{
			Sym:     sym,
			Kind:    kind,
			IsIface: tag&0x80 != 0,
		}
		switch kind {
		case ImmutableGlobalFunc, ImmutableGlobalIfaceConcrete:
			b.StaticSym = r.ReadInternedString()
		case ImmutableGlobalFactory:
			b.FactoryEdge = r.paramCallEdge()
		case ImmutableGlobalFuncSet:
			b.StaticSyms = r.ReadInternedStrings()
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

func (w *sumWriter) scopedFuncSigTargets(fvts []ScopedFuncSigTarget) {
	w.WriteCount(len(fvts))
	for i := range fvts {
		w.WriteInternedString(fvts[i].SigKey)
		w.WriteInternedString(fvts[i].TargetSym)
		w.WriteInternedString(fvts[i].Callee)
		pb := fvts[i].ParamIdx
		if fvts[i].ViaFactoryRet {
			pb |= 0x80
		}
		w.WriteUint8(pb)
	}
}

func (r *sumReader) scopedFuncSigTargets() []ScopedFuncSigTarget {
	n := r.ReadCountMin(4)
	if r.Err() != nil || n == 0 {
		return nil
	}
	out := make([]ScopedFuncSigTarget, n)
	for i := range n {
		sigKey := r.ReadInternedString()
		targetSym := r.ReadInternedString()
		callee := r.ReadInternedString()
		pb := r.ReadUint8()
		out[i] = ScopedFuncSigTarget{
			SigKey:        sigKey,
			TargetSym:     targetSym,
			Callee:        callee,
			ParamIdx:      pb & 0x7f,
			ViaFactoryRet: pb&0x80 != 0,
		}
		if r.Err() != nil {
			return nil
		}
	}
	return out
}

func (w *sumWriter) paramSigs(items []ParamSig) {
	w.WriteCount(len(items))
	for i := range items {
		w.WriteUint8(items[i].ParamIdx)
		w.WriteInternedString(items[i].SigKey)
	}
}

func (r *sumReader) paramSigs() []ParamSig {
	n := r.ReadCountMin(2)
	if r.Err() != nil || n == 0 {
		return nil
	}
	out := make([]ParamSig, n)
	for i := range n {
		out[i] = ParamSig{
			ParamIdx: r.ReadUint8(),
			SigKey:   r.ReadInternedString(),
		}
		if r.Err() != nil {
			return nil
		}
	}
	return out
}

func (r *sumReader) readU16() uint16 {
	v := r.ReadUvarint()
	if r.Err() != nil {
		return 0
	}
	if v > uint64(^uint16(0)) {
		r.Failf("u16 overflow %d", v)
		return 0
	}
	return uint16(v)
}

func (w *sumWriter) paramInvokeEdges(edges []ParamInvokeEdge) {
	w.WriteCount(len(edges))
	for i := range edges {
		w.WriteUint8(edges[i].ParamIdx)
		w.paramCallEdge(&edges[i].CallArgs)
	}
}

func (r *sumReader) paramInvokeEdges() []ParamInvokeEdge {
	n := r.ReadCountMin(4)
	if r.Err() != nil || n == 0 {
		return nil
	}
	out := make([]ParamInvokeEdge, n)
	for i := range n {
		out[i] = ParamInvokeEdge{
			ParamIdx: r.ReadUint8(),
			CallArgs: r.paramCallEdge(),
		}
		if r.Err() != nil {
			return nil
		}
	}
	return out
}

func (w *sumWriter) paramIfaceCalls(items []ParamIfaceCall) {
	w.WriteCount(len(items))
	for i := range items {
		f := uint8(0)
		if items[i].ViaTypeAssert {
			f |= 1 << 0
		}
		if items[i].ViaSliceElem {
			f |= 1 << 1
		}
		if items[i].FieldIdxPlus1 != 0 {
			f |= 1 << 2
		}
		w.WriteUint8(f)
		w.WriteUint8(items[i].ParamIdx)
		w.WriteInternedString(items[i].SlotKey)
		if items[i].FieldIdxPlus1 != 0 {
			w.WriteUvarint(uint64(items[i].FieldIdxPlus1))
		}
	}
}

func (r *sumReader) paramIfaceCalls() []ParamIfaceCall {
	n := r.ReadCountMin(3)
	if r.Err() != nil || n == 0 {
		return nil
	}
	out := make([]ParamIfaceCall, n)
	for i := range n {
		f := r.ReadUint8()
		if r.Err() == nil && f & ^uint8(0x07) != 0 {
			r.Failf("invalid param iface call flags 0x%x", f)
			return nil
		}
		c := ParamIfaceCall{
			ParamIdx:      r.ReadUint8(),
			SlotKey:       r.ReadInternedString(),
			ViaTypeAssert: f&(1<<0) != 0,
			ViaSliceElem:  f&(1<<1) != 0,
		}
		if f&(1<<2) != 0 {
			c.FieldIdxPlus1 = r.readU16()
		}
		out[i] = c
		if r.Err() != nil {
			return nil
		}
	}
	return out
}

func (w *sumWriter) funcSigTargets(fvts []FuncSigTarget) {
	w.WriteCount(len(fvts))
	for i := range fvts {
		w.WriteInternedString(fvts[i].SigKey)
		w.WriteInternedString(fvts[i].TargetSym)
	}
}

func (r *sumReader) funcSigTargets() []FuncSigTarget {
	n := r.ReadCountMin(2)
	if r.Err() != nil || n == 0 {
		return nil
	}
	out := make([]FuncSigTarget, n)
	for i := range n {
		out[i] = FuncSigTarget{
			SigKey:    r.ReadInternedString(),
			TargetSym: r.ReadInternedString(),
		}
		if r.Err() != nil {
			return nil
		}
	}
	return out
}

func (w *sumWriter) funcTypes(fts []FuncTypeMeta) {
	w.WriteCount(len(fts))
	for i := range fts {
		w.WriteInternedString(fts[i].TypeKey)
		w.WriteInternedString(fts[i].SigKey)
		w.paramSigs(fts[i].ParamSigs)
	}
}

func (r *sumReader) funcTypes() []FuncTypeMeta {
	n := r.ReadCountMin(3)
	if r.Err() != nil || n == 0 {
		return nil
	}
	out := make([]FuncTypeMeta, n)
	for i := range n {
		out[i] = FuncTypeMeta{
			TypeKey:   r.ReadInternedString(),
			SigKey:    r.ReadInternedString(),
			ParamSigs: r.paramSigs(),
		}
		if r.Err() != nil {
			return nil
		}
	}
	return out
}

func (w *sumWriter) exportedMethodSigs(ms []MethodFuncSig) {
	w.WriteCount(len(ms))
	for i := range ms {
		w.WriteInternedString(ms[i].Receiver)
		w.WriteInternedString(ms[i].NoRecvSigKey)
		w.WriteInternedString(ms[i].RecvSigKey)
		w.WriteInternedString(ms[i].RecvFuncSig)
		w.WriteInternedString(ms[i].TargetSym)
		w.paramSigs(ms[i].ParamSigs)
	}
}

func (r *sumReader) exportedMethodSigs() []MethodFuncSig {
	n := r.ReadCountMin(6)
	if r.Err() != nil || n == 0 {
		return nil
	}
	out := make([]MethodFuncSig, n)
	for i := range n {
		out[i] = MethodFuncSig{
			Receiver:     r.ReadInternedString(),
			NoRecvSigKey: r.ReadInternedString(),
			RecvSigKey:   r.ReadInternedString(),
			RecvFuncSig:  r.ReadInternedString(),
			TargetSym:    r.ReadInternedString(),
			ParamSigs:    r.paramSigs(),
		}
		if r.Err() != nil {
			return nil
		}
	}
	return out
}

func (w *sumWriter) deferOnlyInfo(fs *FuncSummary) {
	f := uint8(0)
	if fs.DeferOnlyHasIndirectCall {
		f |= 1 << 0
	}
	if len(fs.DeferOnlyDirectCalls) > 0 {
		f |= 1 << 1
	}
	if len(fs.DeferOnlyIndirectSigs) > 0 {
		f |= 1 << 2
	}
	if fs.DeferOnlyParamMask != 0 {
		f |= 1 << 3
	}
	w.WriteUint8(f)
	if f&(1<<1) != 0 {
		w.WriteInternedStrings(fs.DeferOnlyDirectCalls)
	}
	if f&(1<<2) != 0 {
		w.WriteInternedStrings(fs.DeferOnlyIndirectSigs)
	}
	if f&(1<<3) != 0 {
		w.WriteUvarint(fs.DeferOnlyParamMask)
	}
}

func (r *sumReader) deferOnlyInfo(fs *FuncSummary) {
	f := r.ReadUint8()
	if r.Err() == nil && f & ^uint8(0x0f) != 0 {
		r.Failf("invalid defer-only flags 0x%x", f)
		return
	}
	fs.DeferOnlyHasIndirectCall = f&(1<<0) != 0
	if f&(1<<1) != 0 {
		fs.DeferOnlyDirectCalls = r.ReadInternedStrings()
	}
	if f&(1<<2) != 0 {
		fs.DeferOnlyIndirectSigs = r.ReadInternedStrings()
	}
	if f&(1<<3) != 0 {
		fs.DeferOnlyParamMask = r.ReadUvarint()
	}
}

func (w *sumWriter) nonNilDirectCalls(items []NonNilCallArgs) {
	w.WriteCount(len(items))
	for i := range items {
		w.WriteInternedString(items[i].Callee)
		w.WriteUvarint(items[i].NonNilArgMask)
	}
}

func (r *sumReader) nonNilDirectCalls() []NonNilCallArgs {
	n := r.ReadCountMin(2)
	if r.Err() != nil || n == 0 {
		return nil
	}
	out := make([]NonNilCallArgs, n)
	for i := range n {
		out[i] = NonNilCallArgs{
			Callee:        r.ReadInternedString(),
			NonNilArgMask: r.ReadUvarint(),
		}
		if r.Err() != nil {
			return nil
		}
	}
	return out
}
