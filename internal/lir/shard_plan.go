package lir

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
)

// VerifyMaterializedShardHash controls whether MaterializeShard recomputes
// sc.ComputeHash() and cross-checks it against ShardPlanEntry.ContentHash.
// Disabled by default so cold builds hash each shard only once (during
// PlanShards) rather than twice; tests and verification modes can enable it.
var VerifyMaterializedShardHash atomic.Bool

// ShardKind classifies a planned shard inside a ShardPlan.
type ShardKind uint8

const (
	ShardBypass ShardKind = iota // Unsharded package CGU returned zero-copy
	ShardSolo                    // Dedicated shard for an oversized function/coroutine unit
	ShardBucket                  // Hash-bucketed shard for ordinary functions
	ShardData                    // Shared/exported/reloc-referenced globals shard (#data)
)

// ShardPlanEntry is a lightweight, read-only summary of one shard in a ShardPlan.
// It records member indices, cross-shard reference metadata, codegen weight, and
// the exact canonical ContentHash matching MaterializeShard(plan, idx).Hash
// without cloning or verifying the shard CGU.
type ShardPlanEntry struct {
	Index          int
	ID             string
	Kind           ShardKind
	Bucket         int
	Weight         int
	ScheduleWeight int64
	ContentHash    [32]byte

	funcIndices       []int    // Owned defined func indices in source CGU.Funcs
	helperIndices     []int    // Replicated helper func indices, sorted by symbol
	declIndices       []int    // Required declaration func indices, sorted by symbol
	globalIndices     []int    // Owned global indices in source CGU.Globals
	repGlobalIndices  []int    // Replicated global indices, sorted by symbol
	extGlobalIndices  []int    // Extern global / cross-shard TLS indices, sorted by symbol
	extGlobalIsTLSRef []bool   // Parallel to extGlobalIndices: true when synthesized from TLS def
	debugSubprogIdxs  []int    // Retained DebugInfo.Subprograms indices
	debugGlobalIdxs   []int    // Retained DebugInfo.Globals indices
	crossShardRefs    []string // Sorted unique cross-shard symbols referenced by this shard
}

func (e ShardPlanEntry) NumFuncs() int             { return len(e.funcIndices) }
func (e ShardPlanEntry) NumHelpers() int           { return len(e.helperIndices) }
func (e ShardPlanEntry) NumDecls() int             { return len(e.declIndices) }
func (e ShardPlanEntry) NumGlobals() int           { return len(e.globalIndices) }
func (e ShardPlanEntry) NumReplicatedGlobals() int { return len(e.repGlobalIndices) }
func (e ShardPlanEntry) NumExternGlobals() int     { return len(e.extGlobalIndices) }
func (e ShardPlanEntry) NumDebugSubprograms() int  { return len(e.debugSubprogIdxs) }

func (e ShardPlanEntry) FuncIndices() []int            { return slices.Clone(e.funcIndices) }
func (e ShardPlanEntry) HelperIndices() []int          { return slices.Clone(e.helperIndices) }
func (e ShardPlanEntry) DeclIndices() []int            { return slices.Clone(e.declIndices) }
func (e ShardPlanEntry) GlobalIndices() []int          { return slices.Clone(e.globalIndices) }
func (e ShardPlanEntry) DebugSubprogramIndices() []int { return slices.Clone(e.debugSubprogIdxs) }
func (e ShardPlanEntry) CrossShardRefs() []string      { return slices.Clone(e.crossShardRefs) }

// ShardPlan is an immutable, read-only sharding plan over a verified source CGU.
// Callers inspect per-shard ContentHash values to query L3 object caches first
// and invoke MaterializeShard only for cache-miss shards.
type ShardPlan struct {
	src         *CGU
	bypass      bool
	entries     []ShardPlanEntry
	promotedSym map[string]bool
}

func (p *ShardPlan) NumShards() int    { return len(p.entries) }
func (p *ShardPlan) IsBypass() bool    { return p != nil && p.bypass }
func (p *ShardPlan) Source() FrozenCGU { return FrozenCGU{cgu: p.src} }
func (p *ShardPlan) Entry(idx int) ShardPlanEntry {
	return p.entries[idx]
}
func (p *ShardPlan) ShardID(idx int) string       { return p.entries[idx].ID }
func (p *ShardPlan) ContentHash(idx int) [32]byte { return p.entries[idx].ContentHash }
func (p *ShardPlan) Weight(idx int) int           { return p.entries[idx].Weight }
func (p *ShardPlan) ScheduleWeight(idx int) int64 { return p.entries[idx].ScheduleWeight }

// Materialize clones, remaps, verifies, and freezes shard idx on demand.
func (p *ShardPlan) Materialize(idx int) (*CGU, error) {
	return MaterializeShard(p, idx)
}

type plannedUnit struct {
	baseSym  string
	funcIdxs []int
	weight   int
}

type plannedRawShard struct {
	id       string
	kind     ShardKind
	bucket   int
	funcIdxs []int
	globIdxs []int
}

func makeBypassPlan(cgu *CGU, fc FrozenCGU) (*ShardPlan, error) {
	var funcIdxs, declIdxs []int
	for fi, ff := range fc.Funcs() {
		if ff.IsDecl() {
			declIdxs = append(declIdxs, fi)
		} else {
			funcIdxs = append(funcIdxs, fi)
		}
	}
	var globIdxs, extGlobIdxs []int
	for gi, fg := range fc.Globals() {
		if fg.ExternDecl() || fg.Linkage() == LinkExternWeak {
			extGlobIdxs = append(extGlobIdxs, gi)
		} else {
			globIdxs = append(globIdxs, gi)
		}
	}
	var dbgIdxs []int
	if cgu.Debug != nil {
		dbgIdxs = make([]int, len(cgu.Debug.Subprograms))
		for i := range dbgIdxs {
			dbgIdxs[i] = i
		}
	}
	var hash [32]byte
	if cgu.IsFrozen() {
		hash = cgu.Hash
	} else if cgu.frozen.Load() {
		return nil, fmt.Errorf("lir: PlanShards frozen CGU %q was mutated after freeze", cgu.ID)
	} else {
		// cgu already passed cgu.VerifyForRead() in PlanShards; freeze it so the
		// zero-copy bypass result is genuinely frozen with Hash == ContentHash.
		hash = cgu.ComputeHash()
		cgu.freezeVerified(hash)
	}
	return &ShardPlan{
		src:    cgu,
		bypass: true,
		entries: []ShardPlanEntry{{
			Index:            0,
			ID:               cgu.ID,
			Kind:             ShardBypass,
			Weight:           ShardWeight(cgu),
			ScheduleWeight:   bypassScheduleWeight(cgu),
			ContentHash:      hash,
			funcIndices:      funcIdxs,
			declIndices:      declIdxs,
			globalIndices:    globIdxs,
			extGlobalIndices: extGlobIdxs,
			debugSubprogIdxs: dbgIdxs,
		}},
	}, nil
}

// PlanShards deterministically partitions a verified (ideally frozen) package
// CGU into a lightweight, read-only ShardPlan without copying function bodies,
// global payloads, or debug info. Each ShardPlanEntry.ContentHash is bit-for-bit
// identical to MaterializeShard(plan, idx).Hash so callers can probe L3 caches
// before materializing cache-miss shards.
func PlanShards(cgu *CGU, opts ShardOptions) (*ShardPlan, error) {
	if cgu == nil {
		return nil, fmt.Errorf("lir: PlanShards nil CGU")
	}
	fc, err := cgu.VerifyForRead()
	if err != nil {
		return nil, fmt.Errorf("lir: PlanShards input invalid: %w", err)
	}
	opts = opts.normalize()
	if opts.MaxShards <= 1 && opts.FixedBuckets <= 1 {
		return makeBypassPlan(cgu, fc)
	}

	defFuncIdxBySym := make(map[string]int, fc.NumFuncs())
	declFuncIdxBySym := make(map[string]int)
	repFuncIdxBySym := make(map[string]int)
	var defFuncIdxs []int
	for fi, ff := range fc.Funcs() {
		if ff.IsDecl() {
			declFuncIdxBySym[ff.Sym()] = fi
		} else if isShardReplicatedFrozenHelper(ff) {
			repFuncIdxBySym[ff.Sym()] = fi
		} else {
			defFuncIdxBySym[ff.Sym()] = fi
			defFuncIdxs = append(defFuncIdxs, fi)
		}
	}
	if len(defFuncIdxs) == 0 {
		return makeBypassPlan(cgu, fc)
	}

	// 1. Group F + F$resume pairs into atomic units sorted by canonical baseSym.
	// Cache FuncWeight per function index so unit building and final shard
	// weight summation each walk function blocks at most once.
	funcWeights := make([]int, fc.NumFuncs())
	for i := range funcWeights {
		funcWeights[i] = -1
	}
	cachedFuncWeight := func(fi int) int {
		if w := funcWeights[fi]; w >= 0 {
			return w
		}
		w := fc.FuncAt(fi).Weight()
		funcWeights[fi] = w
		return w
	}
	// Longest suffixes first; skip unmatched parents to try shorter suffixes.
	companionSuffixes := [6]string{
		"$deferUnwind$resumeUnwind", "$deferUnwind$resume", "$sb$resume",
		"$deferUnwind", "$resumeUnwind", "$resume",
	}
	directParentIdx := func(fi int) (int, bool) {
		ff := fc.FuncAt(fi)
		if owner := ff.OwnerSym(); owner != "" {
			if pIdx, hasParent := defFuncIdxBySym[owner]; hasParent && pIdx != fi {
				return pIdx, true
			}
		}
		sym := ff.Sym()
		for _, sfx := range companionSuffixes {
			if base, ok := strings.CutSuffix(sym, sfx); ok {
				if pIdx, hasParent := defFuncIdxBySym[base]; hasParent && pIdx != fi {
					return pIdx, true
				}
			}
		}
		return -1, false
	}
	rootOf := make(map[int]int, len(defFuncIdxs))
	var chainPath []int
	resolveRoot := func(fi int) int {
		if r, ok := rootOf[fi]; ok {
			return r
		}
		chainPath = chainPath[:0]
		cur := fi
		for {
			if r, ok := rootOf[cur]; ok {
				cur = r
				break
			}
			chainPath = append(chainPath, cur)
			pIdx, ok := directParentIdx(cur)
			if !ok {
				break
			}
			cur = pIdx
		}
		for _, idx := range chainPath {
			rootOf[idx] = cur
		}
		return cur
	}
	unitByRoot := make(map[int]int, len(defFuncIdxs))
	var units []plannedUnit
	for _, fi := range defFuncIdxs {
		rootIdx := resolveRoot(fi)
		uIdx, ok := unitByRoot[rootIdx]
		if !ok {
			uIdx = len(units)
			unitByRoot[rootIdx] = uIdx
			units = append(units, plannedUnit{
				baseSym: fc.FuncAt(rootIdx).Sym(),
			})
		}
		units[uIdx].funcIdxs = append(units[uIdx].funcIdxs, fi)
		units[uIdx].weight += cachedFuncWeight(fi)
	}
	slices.SortFunc(units, func(a, b plannedUnit) int {
		return cmp.Compare(a.baseSym, b.baseSym)
	})

	// 2. Separate oversized solo units from ordinary units.
	var soloUnits, ordinaryUnits []plannedUnit
	totalCodeWeight, nRealUnits, heavyUnits, veryHeavyUnits := 0, 0, 0, 0
	for _, u := range units {
		totalCodeWeight += u.weight
		if !strings.HasPrefix(u.baseSym, "rtti.") {
			nRealUnits++
		}
		if u.weight >= 1536 {
			heavyUnits++
			if u.weight >= 3072 {
				veryHeavyUnits++
			}
		}
		if u.weight >= opts.SoloFuncWeight {
			soloUnits = append(soloUnits, u)
		} else {
			ordinaryUnits = append(ordinaryUnits, u)
		}
	}
	if nRealUnits == 0 {
		nRealUnits = len(units)
	}

	// Bypass small/medium packages while sharding heavy mid-size packages
	// whose total weight or multiple heavy functions create long compile tails.
	heavyDefaultPkg := opts.MinFuncsToShard == DefaultMinFuncsToShard &&
		nRealUnits >= 16 &&
		(totalCodeWeight >= opts.TargetShardWeight*2 || (veryHeavyUnits >= 2 && heavyUnits >= 4 && totalCodeWeight >= opts.TargetShardWeight/2))
	if len(soloUnits) == 0 && !heavyDefaultPkg && (totalCodeWeight <= opts.TargetShardWeight || nRealUnits < opts.MinFuncsToShard) {
		return makeBypassPlan(cgu, fc)
	}
	if len(soloUnits) == 1 && len(ordinaryUnits) == 0 && fc.NumGlobals() == 0 {
		return makeBypassPlan(cgu, fc)
	}

	// 3. Assign units to raw shards (solo shards + stable hash-bucket shards).
	var shards []plannedRawShard
	funcToShard := make(map[string]int, len(defFuncIdxs))

	slices.SortFunc(soloUnits, func(a, b plannedUnit) int {
		if c := cmp.Compare(b.weight, a.weight); c != 0 {
			return c
		}
		return cmp.Compare(a.baseSym, b.baseSym)
	})
	for _, u := range soloUnits {
		sIdx := len(shards)
		shards = append(shards, plannedRawShard{
			id:       fc.ID() + "#solo." + u.baseSym,
			kind:     ShardSolo,
			funcIdxs: slices.Clone(u.funcIdxs),
		})
		for _, fi := range u.funcIdxs {
			funcToShard[fc.FuncAt(fi).Sym()] = sIdx
		}
	}

	if len(ordinaryUnits) > 0 {
		k := chooseBucketCount(nRealUnits, opts)
		bucketIdxs := make([][]int, k)
		for _, u := range ordinaryUnits {
			b := shardBucketForUnit(fc.ID(), u.baseSym, k)
			bucketIdxs[b] = append(bucketIdxs[b], u.funcIdxs...)
		}
		for b := range k {
			if len(bucketIdxs[b]) == 0 {
				continue
			}
			sIdx := len(shards)
			shards = append(shards, plannedRawShard{
				id:       fmt.Sprintf("%s#s%d", fc.ID(), b),
				kind:     ShardBucket,
				bucket:   b,
				funcIdxs: bucketIdxs[b],
			})
			for _, fi := range bucketIdxs[b] {
				funcToShard[fc.FuncAt(fi).Sym()] = sIdx
			}
		}
	}

	// 4. Classify and assign globals.
	globalIdxBySym := make(map[string]int, fc.NumGlobals())
	extDeclGlobalBySym := make(map[string]int)
	replicatedGlobalBySym := make(map[string]int)
	for gi, fg := range fc.Globals() {
		if fg.ExternDecl() || fg.Linkage() == LinkExternWeak {
			extDeclGlobalBySym[fg.Sym()] = gi
		} else if isShardReplicatedFrozenGlobal(fg) {
			replicatedGlobalBySym[fg.Sym()] = gi
		} else {
			globalIdxBySym[fg.Sym()] = gi
		}
	}

	globalRefShards := make([]map[int]bool, fc.NumGlobals())
	for sIdx := range shards {
		for _, fi := range shards[sIdx].funcIdxs {
			forEachFrozenFuncSymRef(fc.FuncAt(fi), func(sym string) {
				if gi, ok := globalIdxBySym[sym]; ok {
					if globalRefShards[gi] == nil {
						globalRefShards[gi] = make(map[int]bool, 2)
					}
					globalRefShards[gi][sIdx] = true
				}
			})
		}
	}
	referencedByGlobal := make([]bool, fc.NumGlobals())
	for _, fg := range fc.Globals() {
		if fg.ExternDecl() || fg.Linkage() == LinkExternWeak {
			continue
		}
		for _, rel := range fg.Relocs() {
			if targetGI, ok := globalIdxBySym[rel.Sym]; ok {
				referencedByGlobal[targetGI] = true
			}
		}
	}

	var dataGlobals []int
	globalToShard := make(map[string]int, fc.NumGlobals())
	for gi, fg := range fc.Globals() {
		if fg.ExternDecl() || fg.Linkage() == LinkExternWeak || isShardReplicatedFrozenGlobal(fg) {
			continue
		}
		localLink := fg.Linkage() == LinkPrivate || fg.Linkage() == LinkInternal
		refs := globalRefShards[gi]
		if localLink && !referencedByGlobal[gi] && len(refs) == 1 {
			for soleShard := range refs {
				shards[soleShard].globIdxs = append(shards[soleShard].globIdxs, gi)
				globalToShard[fg.Sym()] = soleShard
			}
			continue
		}
		dataGlobals = append(dataGlobals, gi)
	}

	assignSharedDataGlobals(fc, &shards, dataGlobals, globalToShard, opts)

	if len(shards) <= 1 {
		return makeBypassPlan(cgu, fc)
	}

	// 5. Discover cross-shard references, promotions, helpers, and required decls.
	promotedSym := make(map[string]bool)
	shardNeedDecl := make([]map[string]bool, len(shards))
	shardNeedHelper := make([]map[string]bool, len(shards))
	shardNeedExtGlobal := make([]map[string]bool, len(shards))
	shardNeedRepGlobal := make([]map[string]bool, len(shards))
	shardCrossRefs := make([]map[string]bool, len(shards))

	for sIdx := range shards {
		shardNeedDecl[sIdx] = make(map[string]bool)
		shardNeedHelper[sIdx] = make(map[string]bool)
		shardNeedExtGlobal[sIdx] = make(map[string]bool)
		shardNeedRepGlobal[sIdx] = make(map[string]bool)
		shardCrossRefs[sIdx] = make(map[string]bool)
		var helperQueue []int
		var repGlobalQueue []int
		recordRef := func(sym string) {
			if owner, ok := funcToShard[sym]; ok {
				if owner != sIdx {
					promotedSym[sym] = true
					shardNeedDecl[sIdx][sym] = true
					shardCrossRefs[sIdx][sym] = true
				}
				return
			}
			if hfi, ok := repFuncIdxBySym[sym]; ok {
				if !shardNeedHelper[sIdx][sym] {
					shardNeedHelper[sIdx][sym] = true
					helperQueue = append(helperQueue, hfi)
				}
				return
			}
			if gi, ok := replicatedGlobalBySym[sym]; ok {
				if !shardNeedRepGlobal[sIdx][sym] {
					shardNeedRepGlobal[sIdx][sym] = true
					repGlobalQueue = append(repGlobalQueue, gi)
				}
				return
			}
			if owner, ok := globalToShard[sym]; ok {
				if owner != sIdx {
					promotedSym[sym] = true
					shardCrossRefs[sIdx][sym] = true
					if gi, ok := globalIdxBySym[sym]; ok && fc.Global(gi).IsTLS() {
						shardNeedExtGlobal[sIdx][sym] = true
					}
				}
				return
			}
			if _, ok := extDeclGlobalBySym[sym]; ok {
				shardNeedExtGlobal[sIdx][sym] = true
				return
			}
			if _, isExtDecl := declFuncIdxBySym[sym]; isExtDecl {
				shardNeedDecl[sIdx][sym] = true
			}
		}
		for _, fi := range shards[sIdx].funcIdxs {
			forEachFrozenFuncSymRef(fc.FuncAt(fi), recordRef)
		}
		for _, gi := range shards[sIdx].globIdxs {
			for _, rel := range fc.Global(gi).Relocs() {
				recordRef(rel.Sym)
			}
		}
		for hHead, gHead := 0, 0; hHead < len(helperQueue) || gHead < len(repGlobalQueue); {
			for ; hHead < len(helperQueue); hHead++ {
				forEachFrozenFuncSymRef(fc.FuncAt(helperQueue[hHead]), recordRef)
			}
			for ; gHead < len(repGlobalQueue); gHead++ {
				for _, rel := range fc.Global(repGlobalQueue[gHead]).Relocs() {
					recordRef(rel.Sym)
				}
			}
		}
	}

	// 6. Assemble read-only entries and compute exact canonical ContentHashes.
	entries := make([]ShardPlanEntry, len(shards))
	scratch := newShardHashScratch(cgu)
	debugGlobalIdxBySym := buildDebugGlobalIndex(cgu)
	for sIdx := range shards {
		rs := &shards[sIdx]
		e := ShardPlanEntry{
			Index:         sIdx,
			ID:            rs.id,
			Kind:          rs.kind,
			Bucket:        rs.bucket,
			funcIndices:   rs.funcIdxs,
			globalIndices: rs.globIdxs,
		}
		if len(shardNeedRepGlobal[sIdx]) > 0 {
			repSyms := sortedMapKeys(shardNeedRepGlobal[sIdx])
			e.repGlobalIndices = make([]int, len(repSyms))
			for i, sym := range repSyms {
				e.repGlobalIndices[i] = replicatedGlobalBySym[sym]
			}
		}
		if len(shardNeedExtGlobal[sIdx]) > 0 {
			extSyms := sortedMapKeys(shardNeedExtGlobal[sIdx])
			e.extGlobalIndices = make([]int, len(extSyms))
			e.extGlobalIsTLSRef = make([]bool, len(extSyms))
			for i, sym := range extSyms {
				if gi, ok := extDeclGlobalBySym[sym]; ok {
					e.extGlobalIndices[i] = gi
				} else {
					e.extGlobalIndices[i] = globalIdxBySym[sym]
					e.extGlobalIsTLSRef[i] = true
				}
			}
		}
		if len(shardNeedHelper[sIdx]) > 0 {
			hSyms := sortedMapKeys(shardNeedHelper[sIdx])
			e.helperIndices = make([]int, len(hSyms))
			for i, sym := range hSyms {
				e.helperIndices[i] = repFuncIdxBySym[sym]
			}
		}
		if len(shardNeedDecl[sIdx]) > 0 {
			declSyms := make([]string, 0, len(shardNeedDecl[sIdx]))
			for sym := range shardNeedDecl[sIdx] {
				if !shardNeedHelper[sIdx][sym] {
					declSyms = append(declSyms, sym)
				}
			}
			slices.Sort(declSyms)
			e.declIndices = make([]int, 0, len(declSyms))
			for _, sym := range declSyms {
				if dfi, ok := defFuncIdxBySym[sym]; ok {
					e.declIndices = append(e.declIndices, dfi)
				} else if xfi, ok := declFuncIdxBySym[sym]; ok {
					e.declIndices = append(e.declIndices, xfi)
				}
			}
		}
		if len(shardCrossRefs[sIdx]) > 0 {
			e.crossShardRefs = sortedMapKeys(shardCrossRefs[sIdx])
		}
		subprogs, derr := planShardDebugSubprograms(
			cgu, rs.id, sIdx, funcToShard, repFuncIdxBySym, shardNeedHelper[sIdx], shardNeedDecl[sIdx],
		)
		if derr != nil {
			return nil, derr
		}
		e.debugSubprogIdxs = subprogs
		e.debugGlobalIdxs = planShardDebugGlobals(cgu, debugGlobalIdxBySym, e.globalIndices)
		e.Weight = computePlannedShardWeight(fc, &e, cachedFuncWeight)
		e.ScheduleWeight = computePlannedShardScheduleWeight(fc, &e, cachedFuncWeight)
		e.ContentHash = hashPlannedShard(cgu, &e, promotedSym, scratch)
		entries[sIdx] = e
	}

	return &ShardPlan{
		src:         cgu,
		entries:     entries,
		promotedSym: promotedSym,
	}, nil
}

// MaterializeShard clones, remaps, verifies, and freezes ONLY shardIdx from plan.
// Safe for concurrent calls across distinct (or identical) shard indices.
// On a bypass plan (single unsharded CGU), returns plan.src zero-copy.
func MaterializeShard(plan *ShardPlan, shardIdx int) (*CGU, error) {
	if plan == nil || plan.src == nil {
		return nil, fmt.Errorf("lir: MaterializeShard nil plan")
	}
	if shardIdx < 0 || shardIdx >= len(plan.entries) {
		return nil, fmt.Errorf("lir: MaterializeShard index %d out of range [0,%d)", shardIdx, len(plan.entries))
	}
	if plan.bypass {
		entry := &plan.entries[0]
		if !plan.src.IsFrozen() {
			return nil, fmt.Errorf("lir: bypass shard %q source CGU is no longer frozen", entry.ID)
		}
		if plan.src.Hash != entry.ContentHash {
			return nil, fmt.Errorf("lir: bypass shard %q hash %x != planned hash %x",
				entry.ID, plan.src.Hash[:8], entry.ContentHash[:8])
		}
		return plan.src, nil
	}

	cgu := plan.src
	entry := &plan.entries[shardIdx]
	sc := NewCGU(entry.ID, cgu.AddrSize)
	sc.LLVMI64Align = cgu.LLVMI64Align
	trVal := newTypeRemapper(cgu.types, &sc.types, false)
	tr := &trVal

	// Copy globals owned by this shard.
	for _, gi := range entry.globalIndices {
		g := cgu.Globals[gi]
		g.TypeID = tr.remap(g.TypeID)
		g.Data = slices.Clone(g.Data)
		g.Relocs = slices.Clone(g.Relocs)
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
	for k, gi := range entry.extGlobalIndices {
		srcG := cgu.Globals[gi]
		if !entry.extGlobalIsTLSRef[k] {
			srcG.TypeID = tr.remap(srcG.TypeID)
			srcG.Data = nil
			srcG.Relocs = nil
			sc.Globals = append(sc.Globals, srcG)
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

	// Copy defined functions owned by this shard.
	for _, fi := range entry.funcIndices {
		srcF := cgu.Funcs[fi]
		spec := remapFuncSpec(srcF.Spec, tr)
		spec.Linkage, spec.Vis = promotedDefLinkVis(spec.Linkage, spec.Vis, plan.promotedSym[spec.Sym])
		cloneFuncBody(sc, srcF, spec, tr)
	}

	// Replicate referenced alwaysinline runtime helpers into this shard.
	for _, fi := range entry.helperIndices {
		hf := cgu.Funcs[fi]
		spec := remapFuncSpec(hf.Spec, tr)
		cloneFuncBody(sc, hf, spec, tr)
	}

	// Emit required external declarations in deterministic symbol order.
	for _, fi := range entry.declIndices {
		srcF := cgu.Funcs[fi]
		spec := remapFuncSpec(srcF.Spec, tr)
		spec.Linkage, spec.Vis = declLinkVis(spec.Linkage, spec.Vis)
		sc.AddFunc(spec)
	}

	// Filter and compact optional DWARF DebugInfo.
	if cgu.Debug != nil {
		sc.Debug = filterShardDebugFromPlan(cgu, sc, entry.debugSubprogIdxs, entry.debugGlobalIdxs, tr)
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

func promotedDefLinkVis(link Linkage, vis Visibility, promoted bool) (Linkage, Visibility) {
	if !promoted {
		return link, vis
	}
	switch link {
	case LinkInternal, LinkPrivate:
		return LinkExternal, VisHidden
	case LinkOnceODR:
		return LinkWeakODR, vis
	default:
		return link, vis
	}
}

func declLinkVis(link Linkage, vis Visibility) (Linkage, Visibility) {
	switch link {
	case LinkInternal, LinkPrivate:
		return LinkExternal, VisHidden
	case LinkOnceODR, LinkWeakODR:
		return LinkExternal, vis
	default:
		return link, vis
	}
}

func computePlannedShardWeight(fc FrozenCGU, entry *ShardPlanEntry, funcWeight func(int) int) int {
	total := 0
	for _, fi := range entry.funcIndices {
		total += funcWeight(fi)
	}
	for _, fi := range entry.helperIndices {
		total += funcWeight(fi)
	}
	for _, gi := range entry.globalIndices {
		total += 1 + fc.Global(gi).DataLen()/64
	}
	for _, gi := range entry.repGlobalIndices {
		total += 1 + fc.Global(gi).DataLen()/64
	}
	// External global declarations carry DataLen == 0, contributing 1 each.
	total += len(entry.extGlobalIndices)
	return total
}

func sortedMapKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}
