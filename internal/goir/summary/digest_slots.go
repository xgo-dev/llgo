package summary

import (
	"cmp"
	"slices"
)

type digestWriter struct {
	writeU8     func(uint8)
	writeBool   func(bool)
	writeU64    func(uint64)
	writeStr    func(string)
	writeStrSet func([]string)
	normEdge    func(ParamCallEdge) ParamCallEdge
	cmpEdge     func(ParamCallEdge, ParamCallEdge) int
	writeEdge   func(ParamCallEdge)
}

func (dw *digestWriter) writeFieldFuncCalls(raw []FieldFuncCall) {
	if len(raw) == 0 {
		dw.writeU64(0)
		return
	}
	items := make([]FieldFuncCall, len(raw))
	for i, c := range raw {
		items[i] = FieldFuncCall{
			FieldKey:      c.FieldKey,
			SigKey:        c.SigKey,
			ParamIdx:      c.ParamIdx,
			FieldIdxPlus1: c.FieldIdxPlus1,
			CallArgs:      dw.normEdge(c.CallArgs),
		}
	}
	cmpCall := func(a, b FieldFuncCall) int {
		if c := cmp.Or(
			cmp.Compare(a.FieldKey, b.FieldKey),
			cmp.Compare(a.SigKey, b.SigKey),
			cmp.Compare(a.ParamIdx, b.ParamIdx),
			cmp.Compare(a.FieldIdxPlus1, b.FieldIdxPlus1),
		); c != 0 {
			return c
		}
		return dw.cmpEdge(a.CallArgs, b.CallArgs)
	}
	slices.SortFunc(items, cmpCall)
	items = slices.CompactFunc(items, func(a, b FieldFuncCall) bool { return cmpCall(a, b) == 0 })
	dw.writeU64(uint64(len(items)))
	for _, c := range items {
		dw.writeStr(c.FieldKey)
		dw.writeStr(c.SigKey)
		dw.writeU8(c.ParamIdx)
		dw.writeU64(uint64(c.FieldIdxPlus1))
		dw.writeEdge(c.CallArgs)
	}
}

func (dw *digestWriter) writeFuncSlotStores(raw []FuncSlotStore) {
	if len(raw) == 0 {
		dw.writeU64(0)
		return
	}
	items := make([]FuncSlotStore, len(raw))
	for i, st := range raw {
		items[i] = FuncSlotStore{
			SlotKey:     st.SlotKey,
			Kind:        st.Kind,
			TargetSym:   st.TargetSym,
			ParamIdx:    st.ParamIdx,
			FactoryEdge: dw.normEdge(st.FactoryEdge),
		}
	}
	cmpStore := func(a, b FuncSlotStore) int {
		if c := cmp.Or(
			cmp.Compare(a.SlotKey, b.SlotKey),
			cmp.Compare(a.Kind, b.Kind),
			cmp.Compare(a.TargetSym, b.TargetSym),
			cmp.Compare(a.ParamIdx, b.ParamIdx),
		); c != 0 {
			return c
		}
		return dw.cmpEdge(a.FactoryEdge, b.FactoryEdge)
	}
	slices.SortFunc(items, cmpStore)
	items = slices.CompactFunc(items, func(a, b FuncSlotStore) bool { return cmpStore(a, b) == 0 })
	dw.writeU64(uint64(len(items)))
	for _, st := range items {
		dw.writeStr(st.SlotKey)
		dw.writeU8(uint8(st.Kind))
		dw.writeStr(st.TargetSym)
		dw.writeU8(st.ParamIdx)
		dw.writeEdge(st.FactoryEdge)
	}
}

func (dw *digestWriter) writeGlobalAddrCallEdges(raw []GlobalAddrCallEdge) {
	if len(raw) == 0 {
		dw.writeU64(0)
		return
	}
	items := slices.Clone(raw)
	slices.SortFunc(items, func(a, b GlobalAddrCallEdge) int {
		return cmp.Or(
			cmp.Compare(a.GlobalSym, b.GlobalSym),
			cmp.Compare(a.Callee, b.Callee),
			cmp.Compare(a.ParamIdx, b.ParamIdx),
		)
	})
	items = slices.Compact(items)
	dw.writeU64(uint64(len(items)))
	for _, e := range items {
		dw.writeStr(e.GlobalSym)
		dw.writeStr(e.Callee)
		dw.writeU8(e.ParamIdx)
	}
}

func (dw *digestWriter) writeStructFuncFields(raw []StructFuncFieldMeta) {
	if len(raw) == 0 {
		dw.writeU64(0)
		return
	}
	items := make([]StructFuncFieldMeta, len(raw))
	for i, m := range raw {
		syms := slices.Clone(m.InitSyms)
		slices.Sort(syms)
		syms = slices.Compact(syms)
		items[i] = StructFuncFieldMeta{
			FieldKey: m.FieldKey,
			Exported: m.Exported,
			InitSyms: syms,
		}
	}
	cmpMeta := func(a, b StructFuncFieldMeta) int {
		if c := cmp.Compare(a.FieldKey, b.FieldKey); c != 0 {
			return c
		}
		if a.Exported != b.Exported {
			if !a.Exported {
				return -1
			}
			return 1
		}
		return slices.Compare(a.InitSyms, b.InitSyms)
	}
	slices.SortFunc(items, cmpMeta)
	items = slices.CompactFunc(items, func(a, b StructFuncFieldMeta) bool { return cmpMeta(a, b) == 0 })
	dw.writeU64(uint64(len(items)))
	for _, m := range items {
		dw.writeStr(m.FieldKey)
		dw.writeBool(m.Exported)
		dw.writeStrSet(m.InitSyms)
	}
}
