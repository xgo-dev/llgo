package gcshadow

import (
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func copyValDebugID(dstFn *lir.Func, dstID ssa.ValueID, src *lir.Value) {
	if src.Loc.FileIdx != 0 || src.Loc.Line != 0 || src.Loc.Col != 0 {
		dstFn.SetValueLoc(dstID, src.Loc)
	}
	if src.InlSite != 0 {
		dstFn.SetValueInlSite(dstID, src.InlSite)
	}
}

func copyBlockDebug(dst, src *lir.Block) {
	if tl := src.TermLoc(); tl.FileIdx != 0 || tl.Line != 0 || tl.Col != 0 {
		dst.SetTermLoc(tl)
	}
	if ti := src.TermInlSite(); ti != 0 {
		dst.SetTermInlSite(ti)
	}
}

func remapFuncDebugMeta(src *lir.FuncDebugMeta, valMap []ssa.ValueID) *lir.FuncDebugMeta {
	if src == nil {
		return nil
	}
	dst := &lir.FuncDebugMeta{
		Name:         src.Name,
		Loc:          src.Loc,
		IsGlue:       src.IsGlue,
		RetDebugType: src.RetDebugType,
	}
	lookup := func(id ssa.ValueID) ssa.ValueID {
		if id == ssa.NoValue || int(id) >= len(valMap) {
			return ssa.NoValue
		}
		return valMap[id]
	}
	if len(src.Vars) > 0 {
		dst.Vars = make([]lir.FuncVarMeta, 0, len(src.Vars))
		for _, vm := range src.Vars {
			cp := vm
			switch vm.LocKind {
			case lir.DebugLocValue:
				cp.ValueID = lookup(vm.ValueID)
				if cp.ValueID == ssa.NoValue && cp.ArgIdx == 0 {
					continue
				}
			case lir.DebugLocAddr:
				cp.ValueID = lookup(vm.ValueID)
				if cp.ValueID == ssa.NoValue {
					continue
				}
			}
			dst.Vars = append(dst.Vars, cp)
		}
	}
	if len(src.InlSites) > 0 {
		dst.InlSites = make([]lir.DebugInlSite, len(src.InlSites))
		for i, inl := range src.InlSites {
			cp := inl
			if cp.CallVal != ssa.NoValue {
				cp.CallVal = lookup(cp.CallVal)
			}
			dst.InlSites[i] = cp
		}
	}
	return dst
}
