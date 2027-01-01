package lir

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
)

// DefaultMinSpecShardWeight is the minimum combined weight of compiler-synthesized
// specializer helpers (.__llgo_spec_*) required to isolate them into a dedicated
// <id>#spec shard so incremental edits to user code reuse the cached helper object.
const DefaultMinSpecShardWeight = 1024

// FuncWeight returns the deterministic compilation-cost weight of f combining
// SSA values, basic blocks, exception-handling invokes, and loop back-edges
// (at least 1 for defined functions, 0 for declarations).
func FuncWeight(f *Func) int {
	if f == nil || f.NumBlocks() == 0 {
		return 0
	}
	nBlocks := f.NumBlocks()
	w := f.NumValues() + nBlocks
	invokes := 0
	backEdges := 0
	for bi := range nBlocks {
		b := &f.blocks[bi]
		if b.kind == BlockInvoke {
			invokes++
		}
		for _, succ := range f.blockSuccsSlice(b) {
			if int(succ) <= bi {
				backEdges++
			}
		}
	}
	w += invokes*4 + backEdges*4
	if w < 1 {
		return 1
	}
	return w
}

// ShardWeight returns the combined deterministic codegen weight of all defined
// functions and static global payloads in cgu (used by dag.Scheduler to assign
// critical-path EstBytes so solo huge-function shards start earliest).
func ShardWeight(cgu *CGU) int {
	if cgu == nil {
		return 0
	}
	total := 0
	for _, f := range cgu.Funcs {
		total += FuncWeight(f)
	}
	for i := range cgu.Globals {
		total += 1 + len(cgu.Globals[i].Data)/64
	}
	return total
}

// funcSuperlinearCost models superlinear single-function optimization cost in
// native codegen (O(V^2) for large functions) while staying linear for small
// functions (w <= 1024). Clamped before squaring to prevent int64 overflow.
func funcSuperlinearCost(w int) int64 {
	if w <= 1024 {
		return int64(max(w, 0))
	}
	v := min(int64(w), 1<<24)
	return v + (v*v)/1024
}

func bypassScheduleWeight(cgu *CGU) int64 {
	if cgu == nil {
		return 0
	}
	var total int64
	for _, f := range cgu.Funcs {
		total += funcSuperlinearCost(FuncWeight(f))
	}
	for i := range cgu.Globals {
		total += int64(1 + len(cgu.Globals[i].Data)/64)
	}
	return total
}

func computePlannedShardScheduleWeight(fc FrozenCGU, entry *ShardPlanEntry, funcWeight func(int) int) int64 {
	var total int64
	for _, fi := range entry.funcIndices {
		total += funcSuperlinearCost(funcWeight(fi))
	}
	for _, fi := range entry.helperIndices {
		total += funcSuperlinearCost(funcWeight(fi))
	}
	for _, gi := range entry.globalIndices {
		total += int64(1 + fc.Global(gi).DataLen()/64)
	}
	for _, gi := range entry.repGlobalIndices {
		total += int64(1 + fc.Global(gi).DataLen()/64)
	}
	total += int64(len(entry.extGlobalIndices))
	if entry.Kind == ShardSolo {
		// Dedicated solo shards are irreducible single-core tails; boost them
		// ahead of multi-function bucket shards with similar summed cost.
		total *= 2
	}
	return total
}

func roundUpBucketTier(need int) int {
	switch {
	case need <= 2:
		return 2
	case need <= 4:
		return 4
	case need <= 8:
		return 8
	case need <= 16:
		return 16
	case need <= 32:
		return 32
	case need <= 48:
		return 48
	case need <= 64:
		return 64
	case need <= 96:
		return 96
	default:
		k := 128
		for k < need && k < (1<<20) {
			k <<= 1
		}
		return k
	}
}

// chooseBucketCount picks a bucket count K from coarse power-of-2 tiers of
// non-RTTI unit count, and for wide-sharded giant packages also scales K across
// coarse weight tiers so individual shard `.ll` size and clang peak RSS remain
// bounded without reshuffling buckets on small body edits.
func chooseBucketCount(nRealUnits, ordinaryWeight int, opts ShardOptions) int {
	if opts.FixedBuckets > 0 {
		return min(opts.FixedBuckets, opts.MaxShards)
	}
	var k int
	switch {
	case nRealUnits < 320:
		k = 2
	case nRealUnits < 640:
		k = 4
	case nRealUnits < 1280:
		k = 8
	case nRealUnits < 2560:
		k = 16
	case nRealUnits < 5120:
		k = 32
	default:
		k = 64
	}
	maxW := opts.MaxShardWeight
	if maxW <= 0 && opts.MaxShards > DefaultMaxShards {
		maxW = DefaultMaxBucketWeight
	}
	if maxW > 0 && ordinaryWeight > maxW && nRealUnits > 1 {
		need := (ordinaryWeight + maxW - 1) / maxW
		if wtK := roundUpBucketTier(need); wtK > k {
			k = wtK
		}
		if k > nRealUnits {
			k = nRealUnits
		}
	}
	if k > opts.MaxShards {
		k = opts.MaxShards
	}
	if k < 1 {
		k = 1
	}
	return k
}

// assignSharedDataGlobals places shared/exported globals either into a
// dedicated <id>#data shard (when their combined weight reaches
// opts.MinDataShardWeight) or folded into the first bucket code shard (falling
// back to shard 0) so small global tables do not spawn an extra clang process.
func assignSharedDataGlobals(
	fc FrozenCGU,
	shards *[]plannedRawShard,
	dataGlobals []int,
	globalToShard map[string]int,
	opts ShardOptions,
) {
	if len(dataGlobals) == 0 {
		return
	}
	dataWeight := 0
	for _, gi := range dataGlobals {
		dataWeight += 1 + fc.Global(gi).DataLen()/64
	}
	if dataWeight < opts.MinDataShardWeight && len(*shards) > 0 {
		targetIdx := 0
		for si := range *shards {
			if (*shards)[si].kind == ShardBucket {
				targetIdx = si
				break
			}
		}
		for _, gi := range dataGlobals {
			globalToShard[fc.Global(gi).Sym()] = targetIdx
		}
		(*shards)[targetIdx].globIdxs = append((*shards)[targetIdx].globIdxs, dataGlobals...)
		slices.Sort((*shards)[targetIdx].globIdxs)
		return
	}
	dataIdx := len(*shards)
	for _, gi := range dataGlobals {
		globalToShard[fc.Global(gi).Sym()] = dataIdx
	}
	*shards = append(*shards, plannedRawShard{
		id:       fc.ID() + "#data",
		kind:     ShardData,
		globIdxs: dataGlobals,
	})
}

func isSpecializeUnitSym(sym string) bool {
	return strings.Contains(sym, ".__llgo_spec_")
}

func partitionSpecializeUnits(ordinaryUnits []plannedUnit, minSpecWeight int) (userUnits, specUnits []plannedUnit) {
	specWeight := 0
	nSpec := 0
	for _, u := range ordinaryUnits {
		if isSpecializeUnitSym(u.baseSym) {
			specWeight += u.weight
			nSpec++
		}
	}
	if nSpec == 0 || nSpec == len(ordinaryUnits) || specWeight < minSpecWeight {
		return ordinaryUnits, nil
	}
	userUnits = make([]plannedUnit, 0, len(ordinaryUnits)-nSpec)
	specUnits = make([]plannedUnit, 0, nSpec)
	for _, u := range ordinaryUnits {
		if isSpecializeUnitSym(u.baseSym) {
			specUnits = append(specUnits, u)
		} else {
			userUnits = append(userUnits, u)
		}
	}
	return userUnits, specUnits
}

func assignRawShards(
	fc FrozenCGU,
	opts ShardOptions,
	nRealUnits int,
	heavyDefaultPkg bool,
	soloUnits []plannedUnit,
	ordinaryUnits []plannedUnit,
	specUnits []plannedUnit,
	shards *[]plannedRawShard,
	funcToShard map[string]int,
) {
	slices.SortFunc(soloUnits, func(a, b plannedUnit) int {
		if c := cmp.Compare(b.weight, a.weight); c != 0 {
			return c
		}
		return cmp.Compare(a.baseSym, b.baseSym)
	})
	for _, u := range soloUnits {
		sIdx := len(*shards)
		*shards = append(*shards, plannedRawShard{
			id:       fc.ID() + "#solo." + u.baseSym,
			kind:     ShardSolo,
			funcIdxs: slices.Clone(u.funcIdxs),
		})
		for _, fi := range u.funcIdxs {
			funcToShard[fc.FuncAt(fi).Sym()] = sIdx
		}
	}

	if len(ordinaryUnits) > 0 {
		ordinaryWeight := 0
		for _, u := range ordinaryUnits {
			ordinaryWeight += u.weight
		}
		k := chooseBucketCount(nRealUnits, ordinaryWeight, opts)
		if len(specUnits) > 0 && opts.FixedBuckets <= 0 && nRealUnits < opts.MinFuncsToShard && !heavyDefaultPkg {
			k = 1
		}
		bucketIdxs := make([][]int, k)
		for _, u := range ordinaryUnits {
			b := shardBucketForUnit(fc.ID(), u.baseSym, k)
			bucketIdxs[b] = append(bucketIdxs[b], u.funcIdxs...)
		}
		for b := range k {
			if len(bucketIdxs[b]) == 0 {
				continue
			}
			sIdx := len(*shards)
			*shards = append(*shards, plannedRawShard{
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

	if len(specUnits) > 0 {
		specIdxs := make([]int, 0, len(specUnits)*2)
		for _, u := range specUnits {
			specIdxs = append(specIdxs, u.funcIdxs...)
		}
		sIdx := len(*shards)
		*shards = append(*shards, plannedRawShard{
			id:       fc.ID() + "#spec",
			kind:     ShardSpec,
			funcIdxs: specIdxs,
		})
		for _, fi := range specIdxs {
			funcToShard[fc.FuncAt(fi).Sym()] = sIdx
		}
	}
}

// materializeShards builds, verifies, and hashes each shard CGU in deterministic
// index order without spawning nested goroutines that contend with the outer
// build scheduler.
func materializeShards(n int, buildOne func(sIdx int) (*CGU, error)) ([]*CGU, error) {
	out := make([]*CGU, n)
	for sIdx := range n {
		sc, err := buildOne(sIdx)
		if err != nil {
			return nil, err
		}
		out[sIdx] = sc
	}
	return out, nil
}
