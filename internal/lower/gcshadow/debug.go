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
	if src.Scope != 0 {
		dstFn.SetValueScope(dstID, src.Scope)
	}
}

func copyBlockDebug(dst, src *lir.Block) {
	if tl := src.TermLoc(); tl.FileIdx != 0 || tl.Line != 0 || tl.Col != 0 {
		dst.SetTermLoc(tl)
	}
	if ti := src.TermInlSite(); ti != 0 {
		dst.SetTermInlSite(ti)
	}
	if ts := src.TermScope(); ts != 0 {
		dst.SetTermScope(ts)
	}
}

func remapFuncDebugMeta(src *lir.FuncDebugMeta, valMap []ssa.ValueID, blkMap []ssa.BlockID) *lir.FuncDebugMeta {
	if src == nil {
		return nil
	}
	dst := &lir.FuncDebugMeta{
		Name:         src.Name,
		Loc:          src.Loc,
		IsGlue:       src.IsGlue,
		RetDebugType: src.RetDebugType,
	}
	if len(src.Scopes) > 0 {
		dst.Scopes = append([]lir.DebugLexicalScope(nil), src.Scopes...)
	}
	lookup := func(id ssa.ValueID) ssa.ValueID {
		if id == ssa.NoValue || int(id) >= len(valMap) {
			return ssa.NoValue
		}
		return valMap[id]
	}
	lookupBlk := func(bid ssa.BlockID) ssa.BlockID {
		if bid == ssa.NoBlock || int(bid) >= len(blkMap) {
			return ssa.NoBlock
		}
		return blkMap[bid]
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
			if len(vm.Updates) > 0 {
				ups := make([]lir.DebugVarUpdate, 0, len(vm.Updates))
				for _, u := range vm.Updates {
					mv := lookup(u.ValueID)
					if mv == ssa.NoValue {
						continue
					}
					u.ValueID = mv
					if u.AtBlockEnd {
						mb := lookupBlk(u.AnchorBlk)
						if mb == ssa.NoBlock {
							continue
						}
						u.AnchorID = ssa.NoValue
						u.AnchorBlk = mb
					} else {
						ma := lookup(u.AnchorID)
						if ma == ssa.NoValue {
							continue
						}
						u.AnchorID = ma
					}
					ups = append(ups, u)
				}
				cp.Updates = ups
			} else {
				cp.Updates = nil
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
