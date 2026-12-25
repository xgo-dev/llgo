package lir

import "github.com/xgo-dev/llgo/internal/ssa"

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
		b := f.Block(ssa.BlockID(bi))
		if b.kind == BlockInvoke {
			invokes++
		}
		for _, succ := range b.succs {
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

// chooseBucketCount picks a bucket count K that depends strictly on coarse
// power-of-2 tiers of non-RTTI unit count (never on instruction counts) so
// editing function bodies never changes K or reshuffles hash buckets.
func chooseBucketCount(nRealUnits int, opts ShardOptions) int {
	if opts.FixedBuckets > 0 {
		return min(opts.FixedBuckets, opts.MaxShards)
	}
	var k int
	switch {
	case nRealUnits < 128:
		k = 2
	case nRealUnits < 320:
		k = 4
	default:
		k = 8
	}
	if k > opts.MaxShards {
		k = opts.MaxShards
	}
	if k < 1 {
		k = 1
	}
	return k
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
