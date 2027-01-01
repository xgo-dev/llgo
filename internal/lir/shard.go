package lir

import (
	"fmt"
	"hash/fnv"
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/internal/ssa"
)

// Default thresholds for deterministic hybrid CGU sharding.
const (
	DefaultTargetShardWeight  = 49152 // Combined weighted codegen cost threshold per shard
	DefaultMaxBucketWeight    = 98304 // Target upper LIR weight per bucket for wide-sharded giant packages (~6-8 MiB .ll)
	DefaultSoloFuncWeight     = 24576 // Single-unit weighted cost threshold for dedicated solo shard
	DefaultMaxShards          = 4     // Maximum hash-bucket shards (excluding data & solo shards)
	DefaultMinFuncsToShard    = 220   // Small/medium-package bypass when no oversized solo unit exists
	DefaultMinDataShardWeight = 16384 // Minimum shared-global weight to emit a dedicated #data shard
)

// ShardOptions configures deterministic hybrid CGU sharding.
// Zero fields use their corresponding Default* constants.
type ShardOptions struct {
	TargetShardWeight  int
	SoloFuncWeight     int
	MaxShards          int
	MaxShardWeight     int // Optional target upper LIR weight per bucket (0 = DefaultMaxBucketWeight when MaxShards > DefaultMaxShards)
	MinFuncsToShard    int
	FixedBuckets       int // Optional explicit bucket count K (0 = stable tier by ordinary unit count and weight)
	MinDataShardWeight int // Minimum shared-global weight for a separate #data shard (0 = default)
}

func (o ShardOptions) normalize() ShardOptions {
	if o.TargetShardWeight <= 0 {
		o.TargetShardWeight = DefaultTargetShardWeight
	}
	if o.SoloFuncWeight <= 0 {
		o.SoloFuncWeight = DefaultSoloFuncWeight
	}
	if o.MaxShards <= 0 {
		o.MaxShards = DefaultMaxShards
	}
	if o.MinFuncsToShard <= 0 {
		o.MinFuncsToShard = DefaultMinFuncsToShard
	}
	if o.MinDataShardWeight <= 0 {
		o.MinDataShardWeight = DefaultMinDataShardWeight
	}
	return o
}

// ShardCGU deterministically partitions a verified package-level CGU into
// standalone, independently verified and frozen shard CGUs using hybrid sharding:
//  1. Coroutine pairs (F and F$resume) co-locate in one atomic unit.
//  2. Oversized units (weight >= SoloFuncWeight) isolate into <id>#solo.<sym>.
//  3. Ordinary units map via FNV-1a(baseSym) % K into <id>#s0..#s{K-1}, where K
//     depends only on coarse power-of-2 tiers of non-RTTI ordinary unit count.
//  4. Single-shard private/internal globals co-locate with their sole code
//     shard; shared/exported/reloc-referenced globals (including multi-shard
//     TLS globals, paired with ExternDecl globals in referencing shards) reside
//     in <id>#data.
//  5. Cross-shard LinkInternal/LinkPrivate definitions promote to LinkExternal
//     + VisHidden, and LinkOnceODR definitions promote to LinkWeakODR.
//  6. Optional DWARF DebugInfo is filtered and remapped per shard (nil on #data).
//
// Small packages below threshold return []*CGU{cgu} zero-copy.
// Callers that check per-shard caches before compiling should prefer PlanShards
// + selective MaterializeShard to avoid copying and verifying cache-hit shards.
func ShardCGU(cgu *CGU, opts ShardOptions) ([]*CGU, error) {
	if cgu == nil {
		return nil, fmt.Errorf("lir: ShardCGU nil CGU")
	}
	plan, err := PlanShards(cgu, opts)
	if err != nil {
		return nil, err
	}
	return materializeShards(plan.NumShards(), func(sIdx int) (*CGU, error) {
		return MaterializeShard(plan, sIdx)
	})
}

func isShardReplicatedFrozenGlobal(g FrozenGlobal) bool {
	return g.Valid() && !g.ExternDecl() && !g.IsTLS() && g.Section() == "" &&
		g.Linkage() == LinkOnceODR && g.Vis() == VisHidden && g.Const() && g.UnnamedAddr()
}

func isShardReplicatedFrozenHelper(f FrozenFunc) bool {
	if !f.Valid() || f.IsDecl() {
		return false
	}
	if f.Linkage() == LinkAvailableExternally {
		return true
	}
	return f.Linkage() == LinkInternal &&
		f.Attr()&AttrAlwaysInline != 0 &&
		strings.HasPrefix(f.Sym(), "__llgo.inline.")
}

func fnv64a(s string) uint64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(s))
	return h.Sum64()
}

func forEachFrozenFuncSymRef(f FrozenFunc, fn func(sym string)) {
	for bi := range f.NumBlocks() {
		b := f.BlockAt(bi)
		for vi := range b.NumValues() {
			v := f.Value(b.ValueID(vi))
			sym := v.AuxSym()
			if sym == "" {
				continue
			}
			switch v.Op() {
			case OpCall, OpSymAddr, OpLandingPad:
				fn(sym)
			}
		}
	}
}

type typeRemapper struct {
	src     []physTypeRecord
	dst     *[]physTypeRecord
	typeMap []uint32 // 1-based mapped TypeID+1 (0 = unmapped)
	used    []TypeID
	track   bool
}

func newTypeRemapper(src []physTypeRecord, dst *[]physTypeRecord, track bool) typeRemapper {
	return typeRemapper{
		src:     src,
		dst:     dst,
		typeMap: make([]uint32, len(src)),
		track:   track,
	}
}

func (tr *typeRemapper) reset() {
	for _, old := range tr.used {
		tr.typeMap[old] = 0
	}
	tr.used = tr.used[:0]
}

func (tr *typeRemapper) remap(oldID TypeID) TypeID {
	if enc := tr.typeMap[oldID]; enc != 0 {
		return TypeID(enc - 1)
	}
	r := &tr.src[oldID]
	var rec physTypeRecord
	switch r.kind {
	case PhysArray:
		elem := tr.remap(r.elemID)
		id := TypeID(len(*tr.dst))
		rec = makeArrayTypeRecord(id, elem, &(*tr.dst)[elem], r.arrayLen)
	case PhysVec:
		elem := tr.remap(r.elemID)
		id := TypeID(len(*tr.dst))
		rec = makeVecTypeRecord(id, elem, &(*tr.dst)[elem], r.arrayLen)
	case PhysStruct:
		fields := make([]TypeID, len(r.fields))
		for i, fid := range r.fields {
			fields[i] = tr.remap(fid)
		}
		id := TypeID(len(*tr.dst))
		rec = makeStructTypeRecord(id, r.size, r.align, r.packed, fields, r.padFields)
	default:
		id := TypeID(len(*tr.dst))
		rec = physTypeRecord{
			id:    id,
			kind:  r.kind,
			size:  r.size,
			align: r.align,
		}
	}
	newID := rec.id
	*tr.dst = append(*tr.dst, rec)
	tr.typeMap[oldID] = uint32(newID) + 1
	if tr.track {
		tr.used = append(tr.used, oldID)
	}
	return newID
}

func remapFuncSig(sig FuncSig, tr *typeRemapper) FuncSig {
	out := sig
	if len(sig.Params) > 0 {
		out.Params = make([]ParamSpec, len(sig.Params))
		for i, p := range sig.Params {
			p.TypeID = tr.remap(p.TypeID)
			if p.LogicalType != 0 {
				p.LogicalType = tr.remap(p.LogicalType)
			}
			out.Params[i] = p
		}
	}
	if len(sig.Results) > 0 {
		out.Results = make([]TypeID, len(sig.Results))
		for i, r := range sig.Results {
			out.Results[i] = tr.remap(r)
		}
	}
	if len(sig.ResultSpecs) > 0 {
		out.ResultSpecs = make([]ResultSpec, len(sig.ResultSpecs))
		for i, rs := range sig.ResultSpecs {
			rs.TypeID = tr.remap(rs.TypeID)
			if rs.LogicalType != 0 {
				rs.LogicalType = tr.remap(rs.LogicalType)
			}
			out.ResultSpecs[i] = rs
		}
	}
	return out
}

func remapFuncSpec(spec FuncSpec, tr *typeRemapper) FuncSpec {
	out := spec
	out.Sig = remapFuncSig(spec.Sig, tr)
	return out
}

func cloneFuncBody(dst *CGU, src *Func, spec FuncSpec, tr *typeRemapper) *Func {
	nf := dst.AddFunc(spec)
	nf.blocks = make([]Block, len(src.blocks))
	for i := range src.blocks {
		sb := &src.blocks[i]
		nf.blocks[i] = Block{
			id:       sb.id,
			fn:       nf,
			preds:    slices.Clone(sb.preds),
			succs:    slices.Clone(sb.succs),
			values:   slices.Clone(sb.values),
			kind:     sb.kind,
			controls: slices.Clone(sb.controls),
			swCases:  slices.Clone(sb.swCases),
			termLoc:  sb.termLoc,
			termInl:  sb.termInl,
		}
	}
	nf.args = slices.Clone(src.args)
	nf.values = make([]Value, len(src.values))
	for i := range src.values {
		sv := src.values[i]
		if sv.Op != OpInvalid {
			sv.TypeID = tr.remap(sv.TypeID)
		}
		sv.fn = nf
		nf.values[i] = sv
	}
	if len(src.callSigs) > 0 {
		ids := make([]ssa.ValueID, 0, len(src.callSigs))
		for vid := range src.callSigs {
			ids = append(ids, vid)
		}
		slices.Sort(ids)
		nf.callSigs = make(map[ssa.ValueID]FuncSig, len(ids))
		for _, vid := range ids {
			nf.callSigs[vid] = remapFuncSig(src.callSigs[vid], tr)
		}
	}
	if src.DebugMeta != nil {
		dm := src.DebugMeta.Clone()
		for i := range dm.Vars {
			dm.Vars[i].TypeID = tr.remap(dm.Vars[i].TypeID)
		}
		nf.DebugMeta = dm
	}
	return nf
}

func remapFuncSigInPlace(sig *FuncSig, tr *typeRemapper) {
	for i := range sig.Params {
		sig.Params[i].TypeID = tr.remap(sig.Params[i].TypeID)
		if sig.Params[i].LogicalType != 0 {
			sig.Params[i].LogicalType = tr.remap(sig.Params[i].LogicalType)
		}
	}
	for i := range sig.Results {
		sig.Results[i] = tr.remap(sig.Results[i])
	}
	for i := range sig.ResultSpecs {
		sig.ResultSpecs[i].TypeID = tr.remap(sig.ResultSpecs[i].TypeID)
		if sig.ResultSpecs[i].LogicalType != 0 {
			sig.ResultSpecs[i].LogicalType = tr.remap(sig.ResultSpecs[i].LogicalType)
		}
	}
}

func moveFuncBody(dst *CGU, src *Func, spec FuncSpec, tr *typeRemapper) *Func {
	dst.requireMutable()
	src.cgu = dst
	src.Spec = spec
	for i := range src.values {
		if src.values[i].Op != OpInvalid {
			src.values[i].TypeID = tr.remap(src.values[i].TypeID)
		}
	}
	if len(src.callSigs) > 0 {
		ids := make([]ssa.ValueID, 0, len(src.callSigs))
		for vid := range src.callSigs {
			ids = append(ids, vid)
		}
		slices.Sort(ids)
		for _, vid := range ids {
			cs := src.callSigs[vid]
			remapFuncSigInPlace(&cs, tr)
			src.callSigs[vid] = cs
		}
	}
	if src.DebugMeta != nil {
		for i := range src.DebugMeta.Vars {
			src.DebugMeta.Vars[i].TypeID = tr.remap(src.DebugMeta.Vars[i].TypeID)
		}
	}
	dst.Funcs = append(dst.Funcs, src)
	return src
}
