package lower

import (
	"fmt"
	"strings"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func isNonLocOp(op lir.Op) bool {
	switch op {
	case lir.OpParam, lir.OpStackAlloc, lir.OpPhi,
		lir.OpConstInt, lir.OpConstFloat, lir.OpConstNull, lir.OpConstZero, lir.OpUndef:
		return true
	}
	return false
}

func isAlwaysDominatingLIRVal(op lir.Op) bool {
	switch op {
	case lir.OpParam, lir.OpConstInt, lir.OpConstFloat, lir.OpConstNull, lir.OpConstZero, lir.OpUndef:
		return true
	}
	return false
}

func (fl *funcLowerer) recordLoweredValueSpan(v goir.Value, beforeVals int) {
	if !fl.pl.opts.DebugInfo || fl.pl.opts.LineTablesOnly {
		return
	}
	afterVals := fl.lirFn.NumValues()
	if afterVals <= beforeVals {
		return
	}
	id := int(v.ID())
	if fl.goValFirstLIR == nil {
		n := fl.goFn.NumValues()
		fl.goValFirstLIR = make([]ssa.ValueID, n)
		fl.goValLastLIR = make([]ssa.ValueID, n)
	}
	if id > 0 && id < len(fl.goValFirstLIR) {
		fl.goValFirstLIR[id] = ssa.ValueID(beforeVals)
		fl.goValLastLIR[id] = ssa.ValueID(afterVals - 1)
	}
}

func (fl *funcLowerer) stampLoweredLoc(beforeVals int, v goir.Value) {
	if !fl.pl.opts.DebugInfo {
		return
	}
	loc := fl.pl.mapLoc(v.Loc())
	inl := v.InlSite()
	var sc int32
	if !fl.pl.opts.LineTablesOnly && inl == 0 {
		if raw := v.Scope(); raw > 0 && int(raw) <= fl.goFn.NumScopes() {
			sc = raw
		}
	}
	if !loc.IsValid() && loc.FileIdx == 0 && loc.Line == 0 && inl == 0 && sc == 0 {
		return
	}
	for lid := ssa.ValueID(beforeVals); int(lid) < fl.lirFn.NumValues(); lid++ {
		lv := fl.lirFn.Value(lid)
		if isNonLocOp(lv.Op) {
			if sc != 0 && lv.Scope == 0 && lv.Op != lir.OpParam && lv.Op != lir.OpStackAlloc {
				lv.SetScope(sc)
			}
			continue
		}
		if lv.Loc.FileIdx == 0 && lv.Loc.Line == 0 {
			lv.SetLoc(loc)
		}
		if lv.InlSite == 0 && inl != 0 {
			lv.SetInlSite(inl)
		}
		if lv.Scope == 0 && sc != 0 {
			lv.SetScope(sc)
		}
	}
}

func (fl *funcLowerer) setValDebug(id ssa.ValueID, v goir.Value) {
	if !fl.pl.opts.DebugInfo || id == ssa.NoValue {
		return
	}
	lv := fl.lirFn.Value(id)
	if loc := fl.pl.mapLoc(v.Loc()); loc.FileIdx != 0 || loc.Line != 0 || loc.Col != 0 {
		lv.SetLoc(loc)
	}
	if inl := v.InlSite(); inl != 0 {
		lv.SetInlSite(inl)
	}
	if !fl.pl.opts.LineTablesOnly && v.InlSite() == 0 {
		if sc := v.Scope(); sc > 0 && int(sc) <= fl.goFn.NumScopes() {
			lv.SetScope(sc)
		}
	}
}

func (fl *funcLowerer) setBlockDebug(gb goir.Block) {
	if !fl.pl.opts.DebugInfo {
		return
	}
	blk := fl.lirFn.Block(fl.curBlk)
	if tl := fl.pl.mapLoc(gb.TermLoc()); tl.FileIdx != 0 || tl.Line != 0 || tl.Col != 0 {
		blk.SetTermLoc(tl)
	}
	if ti := gb.TermInlSite(); ti != 0 {
		blk.SetTermInlSite(ti)
	}
	if !fl.pl.opts.LineTablesOnly && gb.TermInlSite() == 0 {
		if ts := gb.TermScope(); ts > 0 && int(ts) <= fl.goFn.NumScopes() {
			blk.SetTermScope(ts)
		}
	}
}

func (fl *funcLowerer) recordBlockExit(bid ssa.BlockID) {
	if !fl.pl.opts.DebugInfo || fl.pl.opts.LineTablesOnly {
		return
	}
	if fl.exitBlk == nil {
		fl.exitBlk = make([]ssa.BlockID, fl.goFn.NumBlocks())
		for i := range fl.exitBlk {
			fl.exitBlk[i] = ssa.NoBlock
		}
	}
	if int(bid) >= 0 && int(bid) < len(fl.exitBlk) {
		fl.exitBlk[bid] = fl.curBlk
	}
}

func (fl *funcLowerer) resolveUpdateAnchorLIR(u goir.VarUpdate) (ssa.ValueID, ssa.BlockID, bool) {
	aid := int(u.AnchorID)
	goVal := fl.goFn.Value(u.AnchorID)
	lookupSpan := func(id int) ssa.ValueID {
		if u.Before {
			if id > 0 && id < len(fl.goValFirstLIR) && fl.goValFirstLIR[id] != ssa.NoValue {
				return fl.goValFirstLIR[id]
			}
			return ssa.NoValue
		}
		if id > 0 && id < len(fl.goValLastLIR) && fl.goValLastLIR[id] != ssa.NoValue {
			return fl.goValLastLIR[id]
		}
		return ssa.NoValue
	}
	if !u.Before && u.AnchorID == u.ValueID && goVal.Op() == goir.OpPhi {
		if mapped, ok := fl.valMap[u.AnchorID]; ok {
			return mapped, ssa.NoBlock, false
		}
		return ssa.NoValue, ssa.NoBlock, false
	}
	if lid := lookupSpan(aid); lid != ssa.NoValue {
		return lid, ssa.NoBlock, false
	}
	if goVal.Op() == goir.OpSelectN && goVal.NumArgs() == 1 {
		if lid := lookupSpan(int(goVal.ArgID(0))); lid != ssa.NoValue {
			return lid, ssa.NoBlock, false
		}
	}
	if mapped, ok := fl.valMap[u.AnchorID]; ok && mapped != ssa.NoValue {
		// If a pre-allocated slot in b0 represents an OpAlloc/OpSelectN from a
		// non-entry GoIR block, anchor at that block's exit instead of hoisting
		// a conditional debug update unconditionally into entry b0.
		if origBlk := goVal.BlockID(); origBlk != 0 && fl.lirFn.ValOp(mapped) == lir.OpStackAlloc && fl.lirFn.ValueBlock(mapped) == 0 {
			if int(origBlk) < len(fl.exitBlk) && fl.exitBlk[origBlk] != ssa.NoBlock {
				return ssa.NoValue, fl.exitBlk[origBlk], true
			}
		}
		return mapped, ssa.NoBlock, false
	}
	return ssa.NoValue, ssa.NoBlock, false
}

func (fl *funcLowerer) populateFuncDebugMeta() {
	if !fl.pl.opts.DebugInfo {
		return
	}
	goFn := fl.goFn
	dbgName := fl.lirFn.Spec.Sym
	if fl.lirFn.Spec.OwnerSym != "" {
		dbgName = fl.lirFn.Spec.OwnerSym
	}
	dm := &lir.FuncDebugMeta{
		Name: dbgName,
		Loc:  fl.pl.mapLoc(goFn.Loc()),
	}
	if nInl := goFn.NumInlSites(); nInl > 0 {
		dm.InlSites = make([]lir.DebugInlSite, nInl)
		for i := range nInl {
			s := goFn.InlSite(i)
			callLoc := fl.pl.mapLoc(s.CallLoc)
			var callScope int32
			if !fl.pl.opts.LineTablesOnly && s.Parent < 0 && s.CallScope > 0 && int(s.CallScope) <= goFn.NumScopes() {
				callScope = s.CallScope
			}
			dm.InlSites[i] = lir.DebugInlSite{
				CalleeSym: s.CalleeSym,
				CalleeLoc: fl.pl.mapLoc(s.CalleeLoc),
				CallLoc:   callLoc,
				Parent:    s.Parent,
				Line:      callLoc.Line,
				CallScope: callScope,
			}
		}
	}
	if fl.pl.opts.LineTablesOnly {
		fl.lirFn.DebugMeta = dm
		return
	}
	if nScopes := goFn.NumScopes(); nScopes > 0 {
		dm.Scopes = make([]lir.DebugLexicalScope, nScopes)
		for i := range nScopes {
			sc := goFn.Scope(i)
			dm.Scopes[i] = lir.DebugLexicalScope{
				Parent: sc.Parent,
				Loc:    fl.pl.mapLoc(sc.Loc),
			}
		}
	}
	if sig := goFn.Sig(); sig.Valid() && sig.NumResults() == 1 {
		dm.RetDebugType = fl.pl.debugTypeOf(sig.Result(0))
	}

	var domTree *ssa.DomTree
	var valPosInBlk []int
	dominatesBlock := func(valID ssa.ValueID, targetBlk ssa.BlockID) bool {
		if valID == ssa.NoValue || targetBlk == ssa.NoBlock {
			return false
		}
		if isAlwaysDominatingLIRVal(fl.lirFn.ValOp(valID)) {
			return true
		}
		vBlk := fl.lirFn.ValueBlock(valID)
		if vBlk == targetBlk {
			return true
		}
		if domTree == nil {
			domTree = fl.lirFn.DomTree()
		}
		return domTree.Dominates(vBlk, targetBlk)
	}
	dominatesAnchor := func(valID, ancID ssa.ValueID, before bool) bool {
		if valID == ssa.NoValue || ancID == ssa.NoValue {
			return false
		}
		if isAlwaysDominatingLIRVal(fl.lirFn.ValOp(valID)) {
			return true
		}
		vBlk := fl.lirFn.ValueBlock(valID)
		aBlk := fl.lirFn.ValueBlock(ancID)
		if vBlk == aBlk {
			if valPosInBlk == nil {
				valPosInBlk = make([]int, fl.lirFn.NumValues())
				for bi := range fl.lirFn.NumBlocks() {
					b := fl.lirFn.BlockAt(bi)
					for vi := range b.NumValues() {
						valPosInBlk[b.ValueID(vi)] = vi
					}
				}
			}
			if before {
				return valPosInBlk[valID] < valPosInBlk[ancID]
			}
			return valPosInBlk[valID] <= valPosInBlk[ancID]
		}
		if domTree == nil {
			domTree = fl.lirFn.DomTree()
		}
		return domTree.Dominates(vBlk, aBlk)
	}

	if nVars := goFn.NumVars(); nVars > 0 {
		dm.Vars = make([]lir.FuncVarMeta, 0, nVars)
		for i := range nVars {
			vd := goFn.Var(i)
			if vd.Name == "" || vd.Name == "_" {
				continue
			}
			gt := fl.pl.pkg.Type(vd.TypeID)
			if !gt.Valid() || gt.Kind() == goir.TypeVoid || gt.Kind() == goir.TypeMem {
				continue
			}
			physT, err := fl.tl.lowerMemType(gt.ID())
			if err != nil {
				continue
			}
			dt := fl.pl.debugTypeOf(gt)
			mapped, hasMapped := fl.valMap[vd.ValueID]
			if !hasMapped {
				if vd.ArgIdx > 0 {
					dm.Vars = append(dm.Vars, lir.FuncVarMeta{
						Name:      vd.Name,
						TypeID:    physT,
						DebugType: dt,
						ArgIdx:    vd.ArgIdx,
						Loc:       fl.pl.mapLoc(vd.Loc),
						Scope:     vd.Scope,
						LocKind:   lir.DebugLocValue,
						ValueID:   ssa.NoValue,
					})
				}
				continue
			}
			locKind := lir.DebugLocValue
			if vd.IsAddr {
				if fl.lirFn.Value(mapped).Type().Kind() == lir.PhysPtr {
					locKind = lir.DebugLocAddr
				}
			} else if isLargeAggregate(gt) && fl.lirFn.Value(mapped).Type().Kind() == lir.PhysPtr {
				// Large (>64B) Go-ABI aggregates are held by address in LIR.
				if vd.ArgIdx == 0 {
					locKind = lir.DebugLocAddr
				}
			}
			var updates []lir.DebugVarUpdate
			if locKind == lir.DebugLocValue && len(vd.Updates) > 0 {
				updates = make([]lir.DebugVarUpdate, 0, len(vd.Updates))
				for _, u := range vd.Updates {
					mv, ok := fl.valMap[u.ValueID]
					if !ok || mv == ssa.NoValue || fl.lirFn.ValType(mv).Kind() == lir.PhysVoid {
						continue
					}
					if u.AtBlockEnd {
						var lirBlk ssa.BlockID = ssa.NoBlock
						if int(u.AnchorBlk) >= 0 && int(u.AnchorBlk) < len(fl.exitBlk) {
							lirBlk = fl.exitBlk[u.AnchorBlk]
						}
						if lirBlk == ssa.NoBlock && int(u.AnchorBlk) >= 0 && int(u.AnchorBlk) < len(fl.entryBlk) {
							lirBlk = fl.entryBlk[u.AnchorBlk]
						}
						if lirBlk == ssa.NoBlock || !dominatesBlock(mv, lirBlk) {
							continue
						}
						updates = append(updates, lir.DebugVarUpdate{
							ValueID:    mv,
							AnchorID:   ssa.NoValue,
							AnchorBlk:  lirBlk,
							AtBlockEnd: true,
							Loc:        fl.pl.mapLoc(u.Loc),
							Scope:      u.Scope,
						})
						continue
					}
					ma, mBlk, mAtEnd := fl.resolveUpdateAnchorLIR(u)
					if mAtEnd {
						if mBlk == ssa.NoBlock || !dominatesBlock(mv, mBlk) {
							continue
						}
						updates = append(updates, lir.DebugVarUpdate{
							ValueID:    mv,
							AnchorID:   ssa.NoValue,
							AnchorBlk:  mBlk,
							AtBlockEnd: true,
							Loc:        fl.pl.mapLoc(u.Loc),
							Scope:      u.Scope,
						})
						continue
					}
					if ma == ssa.NoValue {
						continue
					}
					if !dominatesAnchor(mv, ma, u.Before) {
						continue
					}
					updates = append(updates, lir.DebugVarUpdate{
						ValueID:   mv,
						AnchorID:  ma,
						AnchorBlk: ssa.NoBlock,
						Before:    u.Before,
						Loc:       fl.pl.mapLoc(u.Loc),
						Scope:     u.Scope,
					})
				}
			}
			dm.Vars = append(dm.Vars, lir.FuncVarMeta{
				Name:      vd.Name,
				TypeID:    physT,
				DebugType: dt,
				ArgIdx:    vd.ArgIdx,
				Loc:       fl.pl.mapLoc(vd.Loc),
				Scope:     vd.Scope,
				LocKind:   locKind,
				ValueID:   mapped,
				Updates:   updates,
			})
		}
	}
	fl.lirFn.DebugMeta = dm
}

func (pl *pkgLowerer) populateCWrapperDebugMeta(
	fn *lir.Func,
	srcFn *goir.Func,
	sigType goir.Type,
	cSig loweredSig,
	cParams []ssa.ValueID,
) {
	if !pl.opts.DebugInfo || pl.opts.LineTablesOnly {
		return
	}
	if srcFn == nil {
		fn.DebugMeta = &lir.FuncDebugMeta{
			Name:   fn.Spec.Sym,
			IsGlue: true,
		}
		return
	}
	dm := &lir.FuncDebugMeta{
		Name: fn.Spec.Sym,
		Loc:  pl.mapLoc(srcFn.Loc()),
	}
	if sigType.NumResults() == 1 {
		dm.RetDebugType = pl.debugTypeOf(sigType.Result(0))
	}
	// Map 1-based user parameter names and decl locations from GoIR VarDebug.
	paramVar := make(map[int32]goir.VarDebug, sigType.NumParams())
	for vi := range srcFn.NumVars() {
		vd := srcFn.Var(vi)
		if vd.ArgIdx > 0 {
			paramVar[vd.ArgIdx] = vd
		}
	}
	for i := range sigType.NumParams() {
		argIdx := int32(i + 1)
		pt := sigType.Param(i)
		physT, err := pl.tl.lowerMemType(pt.ID())
		if err != nil {
			continue
		}
		name := fmt.Sprintf("p%d", i)
		var loc lir.SrcLoc
		if vd, ok := paramVar[argIdx]; ok {
			if vd.Name != "" && vd.Name != "_" {
				name = vd.Name
			}
			loc = pl.mapLoc(vd.Loc)
		}
		dm.Vars = append(dm.Vars, lir.FuncVarMeta{
			Name:      name,
			TypeID:    physT,
			DebugType: pl.debugTypeOf(pt),
			ArgIdx:    argIdx,
			Loc:       loc,
			LocKind:   lir.DebugLocValue,
			ValueID:   cParams[cSig.paramOffset+i],
		})
	}
	fn.DebugMeta = dm
}

func (pl *pkgLowerer) collectDebugGlobals(prunedGlobals map[string]bool) {
	if !pl.opts.DebugInfo || pl.opts.LineTablesOnly {
		return
	}
	defIdx := make(map[string]int, len(pl.cgu.Globals))
	for i := range pl.cgu.Globals {
		lg := &pl.cgu.Globals[i]
		if !lg.ExternDecl && lg.Linkage != lir.LinkExternWeak {
			defIdx[lg.Sym] = i
		}
	}
	prefix := pl.pkg.PkgPath() + "."
	seen := make(map[string]bool, pl.pkg.NumGlobals())
	for i := range pl.pkg.NumGlobals() {
		g := pl.pkg.Global(i)
		if prunedGlobals[g.Sym] || g.External || g.Internal || g.ElemCount > 0 || seen[g.Sym] {
			continue
		}
		gi, ok := defIdx[g.Sym]
		if !ok {
			continue
		}
		name, hasPrefix := strings.CutPrefix(g.Sym, prefix)
		if !hasPrefix || name == "" || name == "_" || name[0] == '.' || strings.ContainsRune(name, '$') {
			continue
		}
		seen[g.Sym] = true
		lg := &pl.cgu.Globals[gi]
		isLocal := lg.Linkage == lir.LinkInternal || lg.Linkage == lir.LinkPrivate
		pl.cgu.DebugGlobals = append(pl.cgu.DebugGlobals, lir.DebugGlobal{
			Sym:       g.Sym,
			Name:      name,
			TypeID:    lg.TypeID,
			DebugType: pl.debugTypeOf(pl.pkg.Type(g.TypeID)),
			IsLocal:   isLocal,
		})
	}
}

func copyRetFlagValDebug(dst, src *lir.Value) {
	if src.Loc.FileIdx != 0 || src.Loc.Line != 0 || src.Loc.Col != 0 {
		dst.SetLoc(src.Loc)
	}
	if src.InlSite != 0 {
		dst.SetInlSite(src.InlSite)
	}
	if src.Scope != 0 {
		dst.SetScope(src.Scope)
	}
}

func copyRetFlagBlockDebug(dst, src *lir.Block) {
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

func remapRetFlagDebugMeta(src *lir.FuncDebugMeta, valMap []ssa.ValueID, blkMap []ssa.BlockID) *lir.FuncDebugMeta {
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
			if vm.LocKind == lir.DebugLocValue || vm.LocKind == lir.DebugLocAddr {
				cp.ValueID = lookup(vm.ValueID)
				if cp.ValueID == ssa.NoValue && (vm.LocKind == lir.DebugLocAddr || cp.ArgIdx == 0) {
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
			if inl.CallVal != ssa.NoValue {
				inl.CallVal = lookup(inl.CallVal)
			}
			dst.InlSites[i] = inl
		}
	}
	return dst
}

// rewriteLIRDebugMetaValues updates ValueID references inside DebugMeta after
// a value-replacement pass such as GC stack range rewriting.
func rewriteLIRDebugMetaValues(meta *lir.FuncDebugMeta, repl map[ssa.ValueID]ssa.ValueID) {
	if meta == nil {
		return
	}
	for i := range meta.Vars {
		if nid, ok := repl[meta.Vars[i].ValueID]; ok {
			meta.Vars[i].ValueID = nid
		}
		for j := range meta.Vars[i].Updates {
			u := &meta.Vars[i].Updates[j]
			if nid, ok := repl[u.ValueID]; ok {
				u.ValueID = nid
			}
			if !u.AtBlockEnd {
				if nid, ok := repl[u.AnchorID]; ok {
					u.AnchorID = nid
				}
			}
		}
	}
	for i := range meta.InlSites {
		if nid, ok := repl[meta.InlSites[i].CallVal]; ok {
			meta.InlSites[i].CallVal = nid
		}
	}
}
