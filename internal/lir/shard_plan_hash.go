package lir

// shardHashScratch holds reusable tables across shards inside a single
// PlanShards call so computing canonical per-shard ContentHashes allocates
// near-zero heap memory and clones zero function bodies or global payloads.
type shardHashScratch struct {
	src *CGU

	vtypes   []physTypeRecord
	types    typeRemapper
	files    []string
	fileIdx  map[string]uint32
	dbgTypes []DebugType
	dbg      debugTableRemapper

	seenSig []bool
	hasher  cguHasher
}

func newShardHashScratch(src *CGU) *shardHashScratch {
	s := &shardHashScratch{
		src:    src,
		hasher: newCGUHasher(),
	}
	s.types = newTypeRemapper(src.types, &s.vtypes, true)
	if src.Debug != nil {
		s.dbg = newDebugTableRemapper(src, &s.files, &s.fileIdx, &s.dbgTypes, true)
	}
	return s
}

func (s *shardHashScratch) reset() {
	s.types.reset()
	s.vtypes = s.vtypes[:0]
	s.dbg.reset()
	s.files = s.files[:0]
	clear(s.fileIdx)
	s.dbgTypes = s.dbgTypes[:0]
	s.hasher.bh.reset()
}

func (s *shardHashScratch) remapFuncSigTypes(sig FuncSig) {
	for _, p := range sig.Params {
		s.types.remap(p.TypeID)
		if p.LogicalType != 0 {
			s.types.remap(p.LogicalType)
		}
	}
	for _, r := range sig.Results {
		s.types.remap(r)
	}
	for _, rs := range sig.ResultSpecs {
		s.types.remap(rs.TypeID)
		if rs.LogicalType != 0 {
			s.types.remap(rs.LogicalType)
		}
	}
}

func (s *shardHashScratch) remapFuncBodyTypes(f *Func) {
	s.remapFuncSigTypes(f.Spec.Sig)
	for i := range f.values {
		if f.values[i].op != OpInvalid {
			s.types.remap(f.values[i].typeID)
		}
	}
	if len(f.callSigRefs) > 0 {
		nPool := len(f.callSigPool)
		if cap(s.seenSig) < nPool {
			s.seenSig = make([]bool, nPool)
		} else {
			s.seenSig = s.seenSig[:nPool]
			clear(s.seenSig)
		}
		for _, ref := range f.callSigRefs {
			if !s.seenSig[ref.sigID] {
				s.seenSig[ref.sigID] = true
				s.remapFuncSigTypes(f.callSigPool[ref.sigID])
			}
		}
	}
	if f.DebugMeta != nil {
		for i := range f.DebugMeta.Vars {
			s.types.remap(f.DebugMeta.Vars[i].TypeID)
		}
	}
}

func (s *shardHashScratch) remapFuncDebugLocs(f *Func) {
	for vi := range f.values {
		s.dbg.mapFile(f.values[vi].loc.FileIdx)
	}
	for bi := range f.blocks {
		s.dbg.mapFile(f.blocks[bi].termLoc.FileIdx)
	}
	if f.DebugMeta != nil {
		s.dbg.mapFile(f.DebugMeta.Loc.FileIdx)
		s.dbg.mapDebugType(f.DebugMeta.RetDebugType)
		for vi := range f.DebugMeta.Vars {
			s.dbg.mapFile(f.DebugMeta.Vars[vi].Loc.FileIdx)
			s.dbg.mapDebugType(f.DebugMeta.Vars[vi].DebugType)
			for ui := range f.DebugMeta.Vars[vi].Updates {
				s.dbg.mapFile(f.DebugMeta.Vars[vi].Updates[ui].Loc.FileIdx)
			}
		}
		for ii := range f.DebugMeta.InlSites {
			s.dbg.mapFile(f.DebugMeta.InlSites[ii].CalleeLoc.FileIdx)
			s.dbg.mapFile(f.DebugMeta.InlSites[ii].CallLoc.FileIdx)
		}
		for si := range f.DebugMeta.Scopes {
			s.dbg.mapFile(f.DebugMeta.Scopes[si].Loc.FileIdx)
		}
	}
}

// hashPlannedShard computes the exact canonical SHA-256 digest matching
// MaterializeShard(plan, idx).ComputeHash() directly over the read-only source
// CGU without cloning blocks, values, operand arenas, global payloads, or debug
// info, streaming through the shared cguHasher wire encoder in hash.go.
func hashPlannedShard(src *CGU, entry *ShardPlanEntry, promotedSym map[string]bool, s *shardHashScratch) [32]byte {
	s.reset()

	// Pass 1: Simulate deterministic type & debug-table remapping in exact
	// MaterializeShard order.
	for _, gi := range entry.globalIndices {
		s.types.remap(src.Globals[gi].TypeID)
	}
	for _, gi := range entry.repGlobalIndices {
		s.types.remap(src.Globals[gi].TypeID)
	}
	for _, gi := range entry.extGlobalIndices {
		s.types.remap(src.Globals[gi].TypeID)
	}
	for _, fi := range entry.funcIndices {
		s.remapFuncBodyTypes(src.Funcs[fi])
	}
	for _, fi := range entry.helperIndices {
		s.remapFuncBodyTypes(src.Funcs[fi])
	}
	for _, fi := range entry.declIndices {
		s.remapFuncSigTypes(src.Funcs[fi].Spec.Sig)
	}

	hasShardDebug := src.Debug != nil && (len(entry.debugSubprogIdxs) > 0 || len(entry.debugGlobalIdxs) > 0)
	if hasShardDebug {
		for _, gIdx := range entry.debugGlobalIdxs {
			dg := &src.Debug.Globals[gIdx]
			s.types.remap(dg.TypeID)
			s.dbg.mapDebugType(dg.DebugType)
			s.dbg.mapFile(dg.Loc.FileIdx)
		}
		for _, spIdx := range entry.debugSubprogIdxs {
			sp := &src.Debug.Subprograms[spIdx]
			s.dbg.mapFile(sp.Loc.FileIdx)
			s.dbg.mapDebugType(sp.RetDebugType)
			for i := range sp.Vars {
				dv := &sp.Vars[i]
				s.types.remap(dv.TypeID)
				s.dbg.mapDebugType(dv.DebugType)
				s.dbg.mapFile(dv.Loc.FileIdx)
				for ui := range dv.Updates {
					s.dbg.mapFile(dv.Updates[ui].Loc.FileIdx)
				}
			}
			for i := range sp.InlSites {
				inl := &sp.InlSites[i]
				s.dbg.mapFile(inl.CalleeLoc.FileIdx)
				s.dbg.mapFile(inl.CallLoc.FileIdx)
			}
			for i := range sp.Scopes {
				s.dbg.mapFile(sp.Scopes[i].Loc.FileIdx)
			}
		}
		for _, fi := range entry.funcIndices {
			s.remapFuncDebugLocs(src.Funcs[fi])
		}
		for _, fi := range entry.helperIndices {
			s.remapFuncDebugLocs(src.Funcs[fi])
		}
	}

	// Pass 2: Stream exact canonical CGU.ComputeHash() byte representation via
	// the unified cguHasher bound to Pass 1's remap tables.
	h := &s.hasher
	h.typeMap = s.types.typeMap
	h.fileMap = s.dbg.fileMap
	h.dbgTypeMap = s.dbg.dbgTypeMap

	h.writeHeader(entry.ID, src.AddrSize, src.LLVMI64Align, s.vtypes)

	totalGlobals := len(entry.globalIndices) + len(entry.repGlobalIndices) + len(entry.extGlobalIndices)
	h.bh.writeU64(uint64(totalGlobals))
	for _, gi := range entry.globalIndices {
		g := &src.Globals[gi]
		link, vis := promotedDefLinkVis(g.Linkage, g.Vis, promotedSym[g.Sym])
		h.writeGlobal(g, link, vis, g.ExternDecl, g.UnnamedAddr, g.Data, g.Relocs)
	}
	for _, gi := range entry.repGlobalIndices {
		g := &src.Globals[gi]
		h.writeGlobal(g, g.Linkage, g.Vis, g.ExternDecl, g.UnnamedAddr, g.Data, g.Relocs)
	}
	for k, gi := range entry.extGlobalIndices {
		g := &src.Globals[gi]
		if !entry.extGlobalIsTLSRef[k] {
			h.writeGlobal(g, g.Linkage, g.Vis, g.ExternDecl, g.UnnamedAddr, nil, nil)
			continue
		}
		vis := g.Vis
		if g.Linkage == LinkInternal || g.Linkage == LinkPrivate {
			vis = VisHidden
		}
		h.writeGlobal(g, LinkExternal, vis, true, false, nil, nil)
	}

	totalFuncs := len(entry.funcIndices) + len(entry.helperIndices) + len(entry.declIndices)
	h.bh.writeU64(uint64(totalFuncs))
	for _, fi := range entry.funcIndices {
		f := src.Funcs[fi]
		link, vis := promotedDefLinkVis(f.Spec.Linkage, f.Spec.Vis, promotedSym[f.Spec.Sym])
		h.writeFunc(f, link, vis, true, hasShardDebug)
	}
	for _, fi := range entry.helperIndices {
		f := src.Funcs[fi]
		h.writeFunc(f, f.Spec.Linkage, f.Spec.Vis, true, hasShardDebug)
	}
	for _, fi := range entry.declIndices {
		f := src.Funcs[fi]
		link, vis := declLinkVis(f.Spec.Linkage, f.Spec.Vis)
		h.writeFunc(f, link, vis, false, hasShardDebug)
	}

	if !hasShardDebug {
		h.writeDebug(nil, "", nil, nil, nil, nil)
	} else {
		h.writeDebug(src.Debug, entry.ID, s.files, s.dbgTypes, entry.debugSubprogIdxs, entry.debugGlobalIdxs)
	}
	return h.sum()
}
