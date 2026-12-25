package lir

import (
	"fmt"
	"slices"
)

// filterShardDebugFromPlan copies the source DebugInfo header (rewriting UnitName
// to sc.ID), retains the subprograms selected in entry.debugSubprogIdxs, and
// compacts both source-file and logical DebugType tables to entries reachable
// from this shard so each shard's hash remains independent of unrelated shards.
//
// Returns nil when no subprograms are retained (e.g. data-only #data shards) so
// downstream backends do not emit an empty DWARF compile unit.
func filterShardDebugFromPlan(
	srcCGU *CGU,
	sc *CGU,
	subprogIdxs []int,
	tr *typeRemapper,
) (*DebugInfo, error) {
	src := srcCGU.Debug
	if len(subprogIdxs) == 0 {
		// Clear any locations on decl-only funcs in data shards.
		sc.SrcFiles = nil
		sc.srcFileIndex = nil
		sc.DebugTypes = nil
		return nil, nil
	}

	out := *src
	out.UnitName = sc.ID
	out.Files = nil
	out.Types = nil
	out.Subprograms = make([]DebugSubprogram, 0, len(subprogIdxs))

	fileMap := make(map[uint32]uint32)
	mapFile := func(old uint32) uint32 {
		if old == 0 {
			return 0
		}
		if nid, ok := fileMap[old]; ok {
			return nid
		}
		var path string
		if int(old) <= len(src.Files) {
			path = src.Files[old-1]
		} else {
			path = srcCGU.SrcFile(old)
		}
		nid := sc.InternSrcFile(path)
		fileMap[old] = nid
		return nid
	}
	mapLoc := func(loc SrcLoc) SrcLoc {
		if loc.FileIdx != 0 {
			loc.FileIdx = mapFile(loc.FileIdx)
		}
		return loc
	}

	typeMap := make(map[DebugTypeID]DebugTypeID)
	var mapDebugType func(DebugTypeID) DebugTypeID
	mapDebugType = func(old DebugTypeID) DebugTypeID {
		if old == 0 || int(old) > len(src.Types) {
			return 0
		}
		if nid, ok := typeMap[old]; ok {
			return nid
		}
		// Reserve slot first so recursive pointer/struct cycles terminate cleanly.
		orig := src.Types[old-1]
		placeholder := orig
		placeholder.Elem = 0
		placeholder.Fields = nil
		nid := sc.AddDebugType(placeholder)
		typeMap[old] = nid

		mapped := orig
		mapped.Elem = mapDebugType(orig.Elem)
		if len(orig.Fields) > 0 {
			mapped.Fields = make([]DebugField, len(orig.Fields))
			for fi, fld := range orig.Fields {
				fld.Type = mapDebugType(fld.Type)
				mapped.Fields[fi] = fld
			}
		}
		sc.SetDebugType(nid, mapped)
		return nid
	}

	for _, spIdx := range subprogIdxs {
		sp := &src.Subprograms[spIdx]
		cp := *sp
		cp.Loc = mapLoc(sp.Loc)
		cp.RetDebugType = mapDebugType(sp.RetDebugType)
		if len(sp.Vars) > 0 {
			cp.Vars = make([]DebugVar, len(sp.Vars))
			for vi, dv := range sp.Vars {
				dv.TypeID = tr.remap(dv.TypeID)
				dv.DebugType = mapDebugType(dv.DebugType)
				dv.Loc = mapLoc(dv.Loc)
				cp.Vars[vi] = dv
			}
		}
		if len(sp.InlSites) > 0 {
			cp.InlSites = make([]DebugInlSite, len(sp.InlSites))
			for ii, inl := range sp.InlSites {
				inl.CalleeLoc = mapLoc(inl.CalleeLoc)
				inl.CallLoc = mapLoc(inl.CallLoc)
				cp.InlSites[ii] = inl
			}
		}
		out.Subprograms = append(out.Subprograms, cp)
	}

	// Remap all Value.Loc, Block.termLoc, and Func.DebugMeta file/type indices
	// on functions retained in this shard so every FileIdx matches out.Files.
	for _, fn := range sc.Funcs {
		for vi := range fn.values {
			fn.values[vi].Loc = mapLoc(fn.values[vi].Loc)
		}
		for bi := range fn.blocks {
			fn.blocks[bi].termLoc = mapLoc(fn.blocks[bi].termLoc)
		}
		if fn.DebugMeta != nil {
			fn.DebugMeta.Loc = mapLoc(fn.DebugMeta.Loc)
			fn.DebugMeta.RetDebugType = mapDebugType(fn.DebugMeta.RetDebugType)
			for vi := range fn.DebugMeta.Vars {
				fn.DebugMeta.Vars[vi].Loc = mapLoc(fn.DebugMeta.Vars[vi].Loc)
				fn.DebugMeta.Vars[vi].DebugType = mapDebugType(fn.DebugMeta.Vars[vi].DebugType)
			}
			for ii := range fn.DebugMeta.InlSites {
				fn.DebugMeta.InlSites[ii].CalleeLoc = mapLoc(fn.DebugMeta.InlSites[ii].CalleeLoc)
				fn.DebugMeta.InlSites[ii].CallLoc = mapLoc(fn.DebugMeta.InlSites[ii].CallLoc)
			}
		}
	}

	out.Files = slices.Clone(sc.SrcFiles)
	out.Types = slices.Clone(sc.DebugTypes)
	return &out, nil
}

// planShardDebugSubprograms determines which indices into srcCGU.Debug.Subprograms
// belong to shard sIdx, matching filterShardDebug ownership semantics identically.
func planShardDebugSubprograms(
	srcCGU *CGU,
	shardID string,
	sIdx int,
	funcToShard map[string]int,
	repFuncIdxBySym map[string]int,
	needHelper map[string]bool,
	needDecl map[string]bool,
) ([]int, error) {
	if srcCGU.Debug == nil {
		return nil, nil
	}
	var out []int
	for i := range srcCGU.Debug.Subprograms {
		sp := &srcCGU.Debug.Subprograms[i]
		owner, isOwnedDef := funcToShard[sp.Sym]
		_, isReplicated := repFuncIdxBySym[sp.Sym]
		if sp.IsDefined {
			if isReplicated {
				if !needHelper[sp.Sym] {
					continue
				}
			} else if !isOwnedDef {
				return nil, fmt.Errorf("lir: shard %q debug plan failed: defined debug subprogram %q has no owning shard", shardID, sp.Sym)
			} else if owner != sIdx {
				continue
			}
		} else {
			if isOwnedDef || isReplicated || !needDecl[sp.Sym] {
				continue
			}
		}
		out = append(out, i)
	}
	return out, nil
}

// compactShardSrcFiles remaps Value.Loc / Block.termLoc FileIdx entries when
// sharding a CGU without finalized DebugInfo.
func compactShardSrcFiles(srcCGU, sc *CGU) {
	if len(srcCGU.SrcFiles) == 0 {
		return
	}
	fileMap := make(map[uint32]uint32)
	mapLoc := func(loc SrcLoc) SrcLoc {
		if loc.FileIdx == 0 {
			return loc
		}
		if nid, ok := fileMap[loc.FileIdx]; ok {
			loc.FileIdx = nid
			return loc
		}
		nid := sc.InternSrcFile(srcCGU.SrcFile(loc.FileIdx))
		fileMap[loc.FileIdx] = nid
		loc.FileIdx = nid
		return loc
	}
	for _, fn := range sc.Funcs {
		for vi := range fn.values {
			fn.values[vi].Loc = mapLoc(fn.values[vi].Loc)
		}
		for bi := range fn.blocks {
			fn.blocks[bi].termLoc = mapLoc(fn.blocks[bi].termLoc)
		}
	}
}
