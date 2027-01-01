package lir

import (
	"fmt"
	"slices"
)

// MaterializeShard clones, remaps, verifies, and freezes ONLY shardIdx from plan
// without mutating plan.src. Safe for concurrent calls across distinct (or
// identical) shard indices when the caller retains plan.src.
// On a bypass plan (single unsharded CGU), returns plan.src zero-copy.
func MaterializeShard(plan *ShardPlan, shardIdx int) (*CGU, error) {
	return materializeShard(plan, shardIdx, false)
}

// MaterializeShardMove transfers ownership of shardIdx's defined functions,
// owned global payloads, and owned debug subprograms out of plan.src without
// deep-cloning function bodies, nilling claimed slots in plan.src so memory is
// reclaimed progressively as shards compile. Each shardIdx may be claimed at
// most once (across MaterializeShardMove and DiscardShard). Safe for concurrent
// calls across distinct shard indices; callers must not read plan.src directly
// or call non-destructive MaterializeShard after move/discard begins.
func MaterializeShardMove(plan *ShardPlan, shardIdx int) (*CGU, error) {
	return materializeShard(plan, shardIdx, true)
}

// DiscardShard releases plan.src's uniquely owned functions, global payloads,
// and debug subprograms for shardIdx without materializing it (used when
// shardIdx hits L3 cache or is cancelled). Safe for concurrent calls across
// distinct shard indices and idempotent on already-claimed shards.
func (p *ShardPlan) DiscardShard(shardIdx int) {
	if p == nil || shardIdx < 0 || shardIdx >= len(p.entries) {
		return
	}
	if p.claimed[shardIdx].Swap(true) {
		return
	}
	p.moved.Store(true)
	if p.bypass {
		p.src = nil
		return
	}
	cgu := p.src
	if cgu == nil {
		return
	}
	entry := &p.entries[shardIdx]
	for _, gi := range entry.globalIndices {
		cgu.Globals[gi].Data = nil
		cgu.Globals[gi].Relocs = nil
	}
	for _, fi := range entry.funcIndices {
		cgu.Funcs[fi] = nil
	}
	if cgu.Debug != nil {
		for _, spIdx := range entry.debugSubprogIdxs {
			sp := &cgu.Debug.Subprograms[spIdx]
			if sp.IsDefined && !p.replicatedSym[sp.Sym] {
				*sp = DebugSubprogram{}
			}
		}
	}
}

func materializeShard(plan *ShardPlan, shardIdx int, move bool) (*CGU, error) {
	if plan == nil || plan.src == nil {
		return nil, fmt.Errorf("lir: MaterializeShard nil plan")
	}
	if shardIdx < 0 || shardIdx >= len(plan.entries) {
		return nil, fmt.Errorf("lir: MaterializeShard index %d out of range [0,%d)", shardIdx, len(plan.entries))
	}
	if move {
		if plan.claimed[shardIdx].Swap(true) {
			return nil, fmt.Errorf("lir: MaterializeShardMove shard %d already claimed", shardIdx)
		}
		plan.moved.Store(true)
	} else if plan.moved.Load() {
		return nil, fmt.Errorf("lir: MaterializeShard called after move/discard consumed source CGU")
	}

	if plan.bypass {
		entry := &plan.entries[0]
		src := plan.src
		if !src.IsFrozen() {
			return nil, fmt.Errorf("lir: bypass shard %q source CGU is no longer frozen", entry.ID)
		}
		if src.Hash != entry.ContentHash {
			return nil, fmt.Errorf("lir: bypass shard %q hash %x != planned hash %x",
				entry.ID, src.Hash[:8], entry.ContentHash[:8])
		}
		if move {
			plan.src = nil
		}
		return src, nil
	}

	cgu := plan.src
	entry := &plan.entries[shardIdx]
	sc := NewCGU(entry.ID, cgu.AddrSize)
	sc.LLVMI64Align = cgu.LLVMI64Align
	trVal := newTypeRemapper(cgu.types, &sc.types, false)
	tr := &trVal

	// Copy or transfer globals owned by this shard.
	for _, gi := range entry.globalIndices {
		g := cgu.Globals[gi]
		g.TypeID = tr.remap(g.TypeID)
		if move {
			cgu.Globals[gi].Data = nil
			cgu.Globals[gi].Relocs = nil
		} else {
			g.Data = slices.Clone(g.Data)
			g.Relocs = slices.Clone(g.Relocs)
		}
		g.Linkage, g.Vis = promotedDefLinkVis(g.Linkage, g.Vis, plan.promotedSym[g.Sym])
		sc.Globals = append(sc.Globals, g)
	}

	// Copy referenced replicated LinkOnceODR+Const+UnnamedAddr globals locally.
	for _, gi := range entry.repGlobalIndices {
		g := cgu.Globals[gi]
		g.TypeID = tr.remap(g.TypeID)
		g.Data = slices.Clone(g.Data)
		g.Relocs = slices.Clone(g.Relocs)
		sc.Globals = append(sc.Globals, g)
	}

	// Copy referenced external global declarations (including cross-shard TLS).
	// Read only immutable header fields via pointer so concurrent move of a TLS
	// global's Data/Relocs in its owning shard never races.
	for k, gi := range entry.extGlobalIndices {
		srcG := &cgu.Globals[gi]
		if !entry.extGlobalIsTLSRef[k] {
			g := *srcG
			g.TypeID = tr.remap(g.TypeID)
			g.Data = nil
			g.Relocs = nil
			sc.Globals = append(sc.Globals, g)
			continue
		}
		vis := srcG.Vis
		if srcG.Linkage == LinkInternal || srcG.Linkage == LinkPrivate {
			vis = VisHidden
		}
		sc.Globals = append(sc.Globals, Global{
			Sym: srcG.Sym, TypeID: tr.remap(srcG.TypeID), Linkage: LinkExternal,
			Vis: vis, TLSModel: srcG.TLSModel, ExternDecl: true,
			Const: srcG.Const, Align: srcG.Align, Section: srcG.Section,
		})
	}

	// Copy or move defined functions owned by this shard.
	for _, fi := range entry.funcIndices {
		srcF := cgu.Funcs[fi]
		if move {
			cgu.Funcs[fi] = nil
		}
		spec := remapFuncSpec(srcF.Spec, tr)
		spec.Linkage, spec.Vis = promotedDefLinkVis(spec.Linkage, spec.Vis, plan.promotedSym[spec.Sym])
		if move {
			moveFuncBody(sc, srcF, spec, tr)
		} else {
			cloneFuncBody(sc, srcF, spec, tr)
		}
	}

	// Replicate referenced alwaysinline runtime helpers into this shard.
	for _, fi := range entry.helperIndices {
		hf := cgu.Funcs[fi]
		spec := remapFuncSpec(hf.Spec, tr)
		cloneFuncBody(sc, hf, spec, tr)
	}

	// Emit required external declarations in deterministic symbol order.
	// Read promoted defined-function specs from the immutable snapshot so
	// concurrent MaterializeShardMove in the owning shard never races.
	for _, fi := range entry.declIndices {
		var rawSpec FuncSpec
		if snap, ok := plan.promotedFuncSpecs[fi]; ok {
			rawSpec = snap
		} else {
			rawSpec = cgu.Funcs[fi].Spec
		}
		spec := remapFuncSpec(rawSpec, tr)
		spec.Linkage, spec.Vis = declLinkVis(spec.Linkage, spec.Vis)
		sc.AddFunc(spec)
	}

	// Filter and compact optional DWARF DebugInfo.
	if cgu.Debug != nil {
		sc.Debug = filterShardDebugFromPlanWithMove(cgu, sc, entry.debugSubprogIdxs, entry.debugGlobalIdxs, tr, move, plan.replicatedSym)
	} else {
		compactShardSrcFiles(cgu, sc)
	}

	if VerifyEnabled() {
		if err := sc.Verify(); err != nil {
			return nil, fmt.Errorf("lir: shard %q failed Verify: %w", sc.ID, err)
		}
	}
	if VerifyMaterializedShardHash.Load() || ExplicitVerifyEnabled() {
		got := sc.ComputeHash()
		if got != entry.ContentHash {
			return nil, fmt.Errorf("lir: shard %q materialized hash %x != planned hash %x",
				sc.ID, got[:8], entry.ContentHash[:8])
		}
	}
	sc.freezeVerified(entry.ContentHash)
	shardsMaterializedCount.Add(1)
	funcsMaterializedCount.Add(int64(len(entry.funcIndices) + len(entry.helperIndices)))
	return sc, nil
}
