package lir

import (
	"fmt"
	"slices"
)

// debugTableRemapper compacts source-file and logical DebugType tables from a
// source CGU into destination slices using O(1) flat remap arrays, shared by
// filterShardDebugFromPlan (materialization) and hashPlannedShard (lazy hashing).
type debugTableRemapper struct {
	src          *CGU
	files        *[]string
	fileIndex    *map[string]uint32
	dbgTypes     *[]DebugType
	fileMap      []uint32 // 1-based mapped FileIdx+1 (0 = unmapped)
	usedFiles    []uint32
	dbgTypeMap   []DebugTypeID // 1-based mapped DebugTypeID (0 = unmapped)
	usedDbgTypes []DebugTypeID
	track        bool
}

func newDebugTableRemapper(
	src *CGU,
	files *[]string,
	fileIndex *map[string]uint32,
	dbgTypes *[]DebugType,
	track bool,
) debugTableRemapper {
	maxFiles := max(len(src.Debug.Files), len(src.SrcFiles))
	return debugTableRemapper{
		src:        src,
		files:      files,
		fileIndex:  fileIndex,
		dbgTypes:   dbgTypes,
		fileMap:    make([]uint32, maxFiles+1),
		dbgTypeMap: make([]DebugTypeID, len(src.Debug.Types)+1),
		track:      track,
	}
}

func (r *debugTableRemapper) reset() {
	for _, old := range r.usedFiles {
		r.fileMap[old] = 0
	}
	r.usedFiles = r.usedFiles[:0]
	for _, old := range r.usedDbgTypes {
		r.dbgTypeMap[old] = 0
	}
	r.usedDbgTypes = r.usedDbgTypes[:0]
}

func (r *debugTableRemapper) mapFile(old uint32) uint32 {
	if old == 0 {
		return 0
	}
	if int(old) < len(r.fileMap) {
		if enc := r.fileMap[old]; enc != 0 {
			return enc - 1
		}
	}
	var path string
	if int(old) <= len(r.src.Debug.Files) {
		path = r.src.Debug.Files[old-1]
	} else {
		path = r.src.SrcFile(old)
	}
	nid := internCleanSrcFile(r.files, r.fileIndex, path)
	if int(old) >= len(r.fileMap) {
		grown := make([]uint32, int(old)+1)
		copy(grown, r.fileMap)
		r.fileMap = grown
	}
	r.fileMap[old] = nid + 1
	if r.track {
		r.usedFiles = append(r.usedFiles, old)
	}
	return nid
}

func (r *debugTableRemapper) mapLoc(loc SrcLoc) SrcLoc {
	if loc.FileIdx != 0 {
		loc.FileIdx = r.mapFile(loc.FileIdx)
	}
	return loc
}

func (r *debugTableRemapper) mapDebugType(old DebugTypeID) DebugTypeID {
	if old == 0 || int(old) > len(r.src.Debug.Types) {
		return 0
	}
	if nid := r.dbgTypeMap[old]; nid != 0 {
		return nid
	}
	// Reserve slot first so recursive pointer/struct cycles terminate cleanly.
	orig := r.src.Debug.Types[old-1]
	placeholder := orig
	placeholder.Elem = 0
	placeholder.Fields = nil
	*r.dbgTypes = append(*r.dbgTypes, placeholder)
	nid := DebugTypeID(len(*r.dbgTypes))
	r.dbgTypeMap[old] = nid
	if r.track {
		r.usedDbgTypes = append(r.usedDbgTypes, old)
	}

	mapped := orig
	mapped.Elem = r.mapDebugType(orig.Elem)
	if len(orig.Fields) > 0 {
		mapped.Fields = make([]DebugField, len(orig.Fields))
		for fi, fld := range orig.Fields {
			fld.Type = r.mapDebugType(fld.Type)
			mapped.Fields[fi] = fld
		}
	}
	(*r.dbgTypes)[nid-1] = mapped
	return nid
}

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
	globalIdxs []int,
	tr *typeRemapper,
) *DebugInfo {
	return filterShardDebugFromPlanWithMove(srcCGU, sc, subprogIdxs, globalIdxs, tr, false, nil)
}

func filterShardDebugFromPlanWithMove(
	srcCGU *CGU,
	sc *CGU,
	subprogIdxs []int,
	globalIdxs []int,
	tr *typeRemapper,
	move bool,
	replicatedSym map[string]bool,
) *DebugInfo {
	src := srcCGU.Debug
	if len(subprogIdxs) == 0 && len(globalIdxs) == 0 {
		// Clear any locations on decl-only funcs in data shards.
		sc.SrcFiles = nil
		sc.srcFileIndex = nil
		sc.DebugTypes = nil
		return nil
	}

	out := *src
	out.UnitName = sc.ID
	out.Files = nil
	out.Types = nil
	if len(globalIdxs) > 0 {
		out.Globals = make([]DebugGlobal, 0, len(globalIdxs))
	} else {
		out.Globals = nil
	}
	out.Subprograms = make([]DebugSubprogram, 0, len(subprogIdxs))
	dr := newDebugTableRemapper(srcCGU, &sc.SrcFiles, &sc.srcFileIndex, &sc.DebugTypes, false)

	for _, gIdx := range globalIdxs {
		dg := src.Globals[gIdx]
		dg.TypeID = tr.remap(dg.TypeID)
		dg.DebugType = dr.mapDebugType(dg.DebugType)
		dg.Loc = dr.mapLoc(dg.Loc)
		out.Globals = append(out.Globals, dg)
	}

	for _, spIdx := range subprogIdxs {
		sp := &src.Subprograms[spIdx]
		ownedMove := move && sp.IsDefined && !replicatedSym[sp.Sym]
		cp := *sp
		cp.Loc = dr.mapLoc(sp.Loc)
		cp.RetDebugType = dr.mapDebugType(sp.RetDebugType)
		if len(sp.Vars) > 0 {
			if ownedMove {
				for vi := range cp.Vars {
					cp.Vars[vi].TypeID = tr.remap(cp.Vars[vi].TypeID)
					cp.Vars[vi].DebugType = dr.mapDebugType(cp.Vars[vi].DebugType)
					cp.Vars[vi].Loc = dr.mapLoc(cp.Vars[vi].Loc)
					for ui := range cp.Vars[vi].Updates {
						cp.Vars[vi].Updates[ui].Loc = dr.mapLoc(cp.Vars[vi].Updates[ui].Loc)
					}
				}
			} else {
				cp.Vars = make([]DebugVar, len(sp.Vars))
				for vi, dv := range sp.Vars {
					dv.TypeID = tr.remap(dv.TypeID)
					dv.DebugType = dr.mapDebugType(dv.DebugType)
					dv.Loc = dr.mapLoc(dv.Loc)
					if len(dv.Updates) > 0 {
						ups := make([]DebugVarUpdate, len(dv.Updates))
						for ui, u := range dv.Updates {
							u.Loc = dr.mapLoc(u.Loc)
							ups[ui] = u
						}
						dv.Updates = ups
					}
					cp.Vars[vi] = dv
				}
			}
		}
		if len(sp.InlSites) > 0 {
			if ownedMove {
				for ii := range cp.InlSites {
					cp.InlSites[ii].CalleeLoc = dr.mapLoc(cp.InlSites[ii].CalleeLoc)
					cp.InlSites[ii].CallLoc = dr.mapLoc(cp.InlSites[ii].CallLoc)
				}
			} else {
				cp.InlSites = make([]DebugInlSite, len(sp.InlSites))
				for ii, inl := range sp.InlSites {
					inl.CalleeLoc = dr.mapLoc(inl.CalleeLoc)
					inl.CallLoc = dr.mapLoc(inl.CallLoc)
					cp.InlSites[ii] = inl
				}
			}
		}
		if len(sp.Scopes) > 0 {
			if ownedMove {
				for si := range cp.Scopes {
					cp.Scopes[si].Loc = dr.mapLoc(cp.Scopes[si].Loc)
				}
			} else {
				cp.Scopes = make([]DebugLexicalScope, len(sp.Scopes))
				for si, sc := range sp.Scopes {
					sc.Loc = dr.mapLoc(sc.Loc)
					cp.Scopes[si] = sc
				}
			}
		}
		if ownedMove {
			*sp = DebugSubprogram{}
		}
		out.Subprograms = append(out.Subprograms, cp)
	}

	// Remap all Value.Loc, Block.termLoc, and Func.DebugMeta file/type indices
	// on functions retained in this shard so every FileIdx matches out.Files.
	for _, fn := range sc.Funcs {
		for vi := range fn.values {
			fn.values[vi].loc = dr.mapLoc(fn.values[vi].loc)
		}
		for bi := range fn.blocks {
			fn.blocks[bi].termLoc = dr.mapLoc(fn.blocks[bi].termLoc)
		}
		if fn.DebugMeta != nil {
			fn.DebugMeta.Loc = dr.mapLoc(fn.DebugMeta.Loc)
			fn.DebugMeta.RetDebugType = dr.mapDebugType(fn.DebugMeta.RetDebugType)
			for vi := range fn.DebugMeta.Vars {
				fn.DebugMeta.Vars[vi].Loc = dr.mapLoc(fn.DebugMeta.Vars[vi].Loc)
				fn.DebugMeta.Vars[vi].DebugType = dr.mapDebugType(fn.DebugMeta.Vars[vi].DebugType)
				for ui := range fn.DebugMeta.Vars[vi].Updates {
					fn.DebugMeta.Vars[vi].Updates[ui].Loc = dr.mapLoc(fn.DebugMeta.Vars[vi].Updates[ui].Loc)
				}
			}
			for ii := range fn.DebugMeta.InlSites {
				fn.DebugMeta.InlSites[ii].CalleeLoc = dr.mapLoc(fn.DebugMeta.InlSites[ii].CalleeLoc)
				fn.DebugMeta.InlSites[ii].CallLoc = dr.mapLoc(fn.DebugMeta.InlSites[ii].CallLoc)
			}
			for si := range fn.DebugMeta.Scopes {
				fn.DebugMeta.Scopes[si].Loc = dr.mapLoc(fn.DebugMeta.Scopes[si].Loc)
			}
		}
	}

	out.Files = slices.Clone(sc.SrcFiles)
	out.Types = slices.Clone(sc.DebugTypes)
	return &out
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

func buildDebugGlobalIndex(srcCGU *CGU) map[string]int {
	if srcCGU.Debug == nil || len(srcCGU.Debug.Globals) == 0 {
		return nil
	}
	idxBySym := make(map[string]int, len(srcCGU.Debug.Globals))
	for i := range srcCGU.Debug.Globals {
		idxBySym[srcCGU.Debug.Globals[i].Sym] = i
	}
	return idxBySym
}

func planShardDebugGlobals(srcCGU *CGU, debugGlobalIdxBySym map[string]int, ownedGlobalIndices []int) []int {
	if len(debugGlobalIdxBySym) == 0 || len(ownedGlobalIndices) == 0 {
		return nil
	}
	var out []int
	for _, gi := range ownedGlobalIndices {
		if dgIdx, ok := debugGlobalIdxBySym[srcCGU.Globals[gi].Sym]; ok {
			out = append(out, dgIdx)
		}
	}
	if len(out) > 1 {
		slices.Sort(out)
	}
	return out
}

// compactShardSrcFiles remaps Value.Loc / Block.termLoc FileIdx entries when
// sharding a CGU without finalized DebugInfo.
func compactShardSrcFiles(srcCGU, sc *CGU) {
	if len(srcCGU.SrcFiles) == 0 {
		return
	}
	fileMap := make([]uint32, len(srcCGU.SrcFiles)+1)
	mapLoc := func(loc SrcLoc) SrcLoc {
		if loc.FileIdx == 0 {
			return loc
		}
		if int(loc.FileIdx) < len(fileMap) {
			if enc := fileMap[loc.FileIdx]; enc != 0 {
				loc.FileIdx = enc - 1
				return loc
			}
		}
		nid := sc.InternSrcFile(srcCGU.SrcFile(loc.FileIdx))
		if int(loc.FileIdx) < len(fileMap) {
			fileMap[loc.FileIdx] = nid + 1
		}
		loc.FileIdx = nid
		return loc
	}
	for _, fn := range sc.Funcs {
		for vi := range fn.values {
			fn.values[vi].loc = mapLoc(fn.values[vi].loc)
		}
		for bi := range fn.blocks {
			fn.blocks[bi].termLoc = mapLoc(fn.blocks[bi].termLoc)
		}
	}
}
