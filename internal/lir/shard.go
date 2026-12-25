package lir

import (
	"cmp"
	"fmt"
	"hash/fnv"
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/internal/ssa"
)

// Default thresholds for deterministic hybrid CGU sharding (Proposal 07 section 4).
const (
	DefaultTargetShardWeight = 24576 // Combined NumValues + NumBlocks target per shard
	DefaultSoloFuncWeight    = 24576 // Single-unit weight threshold for dedicated solo shard
	DefaultMaxShards         = 16    // Maximum hash-bucket shards (excluding data & solo shards)
	DefaultMinFuncsToShard   = 32    // Small-package bypass when no oversized solo unit exists
)

// ShardOptions configures deterministic hybrid Stage 7 CGU sharding.
// Zero fields use their corresponding Default* constants.
type ShardOptions struct {
	TargetShardWeight int
	SoloFuncWeight    int
	MaxShards         int
	MinFuncsToShard   int
	FixedBuckets      int // Optional explicit bucket count K (0 = stable tier by ordinary unit count)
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
	return o
}

// FuncWeight returns the deterministic compilation-cost weight of f measured in
// SSA values plus basic blocks (at least 1 for defined functions, 0 for decls).
func FuncWeight(f *Func) int {
	if f == nil || f.NumBlocks() == 0 {
		return 0
	}
	w := f.NumValues() + f.NumBlocks()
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

type shardUnit struct {
	baseSym string
	funcs   []*Func
	weight  int
}

type rawShard struct {
	id      string
	kind    int // 0=solo, 1=bucket, 2=data
	bucket  int
	weight  int
	funcs   []*Func
	globals []int // indices into orig cgu.Globals
}

// ShardCGU deterministically partitions a verified package-level CGU into
// standalone, independently verified shard CGUs using hybrid sharding:
//  1. Coroutine pairs (pkg.F and pkg.F$resume) are co-located in one atomic
//     unit so F$resume keeps LinkInternal + VisHidden with zero cross-shard overhead.
//  2. Oversized units (weight >= SoloFuncWeight) are isolated into dedicated
//     solo shards (<id>#solo.<baseSym>) so giant functions never block or
//     invalidate neighboring small functions and schedule at top priority.
//  3. Ordinary units map deterministically via FNV-1a(baseSym) % K into stable
//     hash-bucket shards (<id>#s0..#s{K-1}), where K depends only on coarse
//     power-of-2 tiers of ordinary unit count so body edits never reshuffle buckets.
//  4. Single-shard private/internal globals (such as string literals or a
//     single-owner TLS global) co-locate with their sole referencing code shard;
//     shared/exported/reloc-referenced globals reside in <id>#data.
//  5. Cross-shard references to LinkInternal/LinkPrivate definitions promote
//     cleanly to LinkExternal + VisHidden, and cross-shard references to
//     LinkOnceODR definitions promote to LinkWeakODR (preserving ODR
//     deduplication and source visibility while preventing LLVM GlobalDCE
//     from discarding unreferenced-in-shard definitions), with matching
//     LinkExternal Func declarations materialized in referencing shards.
//  6. Optional DWARF DebugInfo is filtered per shard: defined subprograms move
//     exclusively to their owning shard, replicated inline helpers retain their
//     defined subprogram in every shard that includes them, external declaration
//     subprograms are retained in each referencing shard that declares them,
//     DebugVar TypeIDs are remapped, UnitName is rewritten to the shard ID, and
//     shards with no retained subprograms (such as #data) receive nil DebugInfo.
//
// Small packages below threshold return []*CGU{cgu} zero-copy.
func ShardCGU(cgu *CGU, opts ShardOptions) ([]*CGU, error) {
	if cgu == nil {
		return nil, fmt.Errorf("lir: ShardCGU nil CGU")
	}
	if err := cgu.Verify(); err != nil {
		return nil, fmt.Errorf("lir: ShardCGU input invalid: %w", err)
	}
	opts = opts.normalize()
	if opts.MaxShards <= 1 && opts.FixedBuckets <= 1 {
		return []*CGU{cgu}, nil
	}

	defFuncBySym := make(map[string]*Func, len(cgu.Funcs))
	declFuncBySym := make(map[string]*Func)
	replicatedFuncBySym := make(map[string]*Func)
	var defFuncs []*Func
	for _, f := range cgu.Funcs {
		if f.NumBlocks() == 0 {
			declFuncBySym[f.Spec.Sym] = f
		} else if isShardReplicatedHelper(f) {
			replicatedFuncBySym[f.Spec.Sym] = f
		} else {
			defFuncBySym[f.Spec.Sym] = f
			defFuncs = append(defFuncs, f)
		}
	}
	if len(defFuncs) == 0 {
		return []*CGU{cgu}, nil
	}

	// 1. Group F + F$resume pairs into atomic units sorted by canonical baseSym.
	pairedResume := make(map[string]bool)
	var units []shardUnit
	for _, f := range defFuncs {
		sym := f.Spec.Sym
		if strings.HasSuffix(sym, "$resume") {
			base := strings.TrimSuffix(sym, "$resume")
			if _, hasParent := defFuncBySym[base]; hasParent {
				pairedResume[sym] = true
				continue
			}
		}
		u := shardUnit{
			baseSym: sym,
			funcs:   []*Func{f},
			weight:  FuncWeight(f),
		}
		if resFn, hasRes := defFuncBySym[sym+"$resume"]; hasRes {
			u.funcs = append(u.funcs, resFn)
			u.weight += FuncWeight(resFn)
			pairedResume[resFn.Spec.Sym] = true
		}
		units = append(units, u)
	}
	slices.SortFunc(units, func(a, b shardUnit) int {
		return cmp.Compare(a.baseSym, b.baseSym)
	})

	// 2. Separate oversized solo units from ordinary units.
	var soloUnits, ordinaryUnits []shardUnit
	totalCodeWeight := 0
	for _, u := range units {
		totalCodeWeight += u.weight
		if u.weight >= opts.SoloFuncWeight {
			soloUnits = append(soloUnits, u)
		} else {
			ordinaryUnits = append(ordinaryUnits, u)
		}
	}

	// Small-package bypass: keep small packages as one CGU.
	if len(soloUnits) == 0 && (len(defFuncs) < opts.MinFuncsToShard || totalCodeWeight <= opts.TargetShardWeight) {
		return []*CGU{cgu}, nil
	}
	// Single solo unit with no other code and no globals needs no split.
	if len(soloUnits) == 1 && len(ordinaryUnits) == 0 && len(cgu.Globals) == 0 {
		return []*CGU{cgu}, nil
	}

	// 3. Assign units to raw shards (solo shards + stable hash-bucket shards).
	var shards []rawShard
	funcToShard := make(map[string]int, len(defFuncs))

	// Sort solo units heaviest-first (tie-break by baseSym) for critical-path scheduling.
	slices.SortFunc(soloUnits, func(a, b shardUnit) int {
		if c := cmp.Compare(b.weight, a.weight); c != 0 {
			return c
		}
		return cmp.Compare(a.baseSym, b.baseSym)
	})
	for _, u := range soloUnits {
		sIdx := len(shards)
		shards = append(shards, rawShard{
			id:     cgu.ID + "#solo." + u.baseSym,
			kind:   0,
			weight: u.weight,
			funcs:  slices.Clone(u.funcs),
		})
		for _, f := range u.funcs {
			funcToShard[f.Spec.Sym] = sIdx
		}
	}

	if len(ordinaryUnits) > 0 {
		k := chooseBucketCount(len(ordinaryUnits), opts)
		bucketFuncs := make([][]*Func, k)
		bucketWeights := make([]int, k)
		for _, u := range ordinaryUnits {
			b := int(fnv64a(u.baseSym) % uint64(k))
			bucketFuncs[b] = append(bucketFuncs[b], u.funcs...)
			bucketWeights[b] += u.weight
		}
		for b := range k {
			if len(bucketFuncs[b]) == 0 {
				continue
			}
			sIdx := len(shards)
			shards = append(shards, rawShard{
				id:     fmt.Sprintf("%s#s%d", cgu.ID, b),
				kind:   1,
				bucket: b,
				weight: bucketWeights[b],
				funcs:  bucketFuncs[b],
			})
			for _, f := range bucketFuncs[b] {
				funcToShard[f.Spec.Sym] = sIdx
			}
		}
	}

	// 4. Assign globals: external global declarations replicate on demand into
	//    every referencing shard; co-locate private/internal globals used by ONLY
	//    one code shard (and not referenced by another global's reloc); place all
	//    others in #data.
	globalIdxBySym := make(map[string]int, len(cgu.Globals))
	extDeclGlobalBySym := make(map[string]int)
	for gi := range cgu.Globals {
		g := &cgu.Globals[gi]
		if g.ExternDecl {
			extDeclGlobalBySym[g.Sym] = gi
		} else {
			globalIdxBySym[g.Sym] = gi
		}
	}

	globalRefShards := make([]map[int]bool, len(cgu.Globals))
	for sIdx := range shards {
		for _, f := range shards[sIdx].funcs {
			forEachFuncSymRef(f, func(sym string) {
				if gi, ok := globalIdxBySym[sym]; ok {
					if globalRefShards[gi] == nil {
						globalRefShards[gi] = make(map[int]bool, 2)
					}
					globalRefShards[gi][sIdx] = true
				}
			})
		}
	}
	referencedByGlobal := make([]bool, len(cgu.Globals))
	for gi := range cgu.Globals {
		if cgu.Globals[gi].ExternDecl {
			continue
		}
		for _, rel := range cgu.Globals[gi].Relocs {
			if targetGI, ok := globalIdxBySym[rel.Sym]; ok {
				referencedByGlobal[targetGI] = true
			}
		}
	}

	var dataGlobals []int
	globalToShard := make(map[string]int, len(cgu.Globals))
	for gi := range cgu.Globals {
		g := &cgu.Globals[gi]
		if g.ExternDecl {
			continue
		}
		localLink := g.Linkage == LinkPrivate || g.Linkage == LinkInternal
		refs := globalRefShards[gi]

		// Safety guard: cross-shard TLS globals require external thread_local decls;
		// if a TLS global is referenced across multiple shards, fall back cleanly to single CGU.
		if g.IsTLS() {
			if len(refs) == 1 && !referencedByGlobal[gi] {
				for soleShard := range refs {
					shards[soleShard].globals = append(shards[soleShard].globals, gi)
					globalToShard[g.Sym] = soleShard
				}
				continue
			}
			if len(refs) > 1 || (len(refs) == 1 && referencedByGlobal[gi]) {
				return []*CGU{cgu}, nil
			}
		}

		if localLink && !referencedByGlobal[gi] && len(refs) == 1 {
			for soleShard := range refs {
				shards[soleShard].globals = append(shards[soleShard].globals, gi)
				globalToShard[g.Sym] = soleShard
			}
			continue
		}
		dataGlobals = append(dataGlobals, gi)
	}

	if len(dataGlobals) > 0 {
		dataIdx := len(shards)
		dataWeight := 0
		for _, gi := range dataGlobals {
			dataWeight += 1 + len(cgu.Globals[gi].Data)/64
			globalToShard[cgu.Globals[gi].Sym] = dataIdx
		}
		shards = append(shards, rawShard{
			id:      cgu.ID + "#data",
			kind:    2,
			weight:  dataWeight,
			globals: dataGlobals,
		})
	}

	if len(shards) <= 1 {
		return []*CGU{cgu}, nil
	}

	// 5. Discover cross-shard references to promote internal/private definitions
	//    to LinkExternal + VisHidden and LinkOnceODR definitions to LinkWeakODR,
	//    and collect per-shard required Func decls, replicated inline helpers,
	//    and ExternDecl globals.
	promotedSym := make(map[string]bool)
	shardNeedDecl := make([]map[string]bool, len(shards))
	shardNeedHelper := make([]map[string]bool, len(shards))
	shardNeedExtGlobal := make([]map[string]bool, len(shards))
	for sIdx := range shards {
		shardNeedDecl[sIdx] = make(map[string]bool)
		shardNeedHelper[sIdx] = make(map[string]bool)
		shardNeedExtGlobal[sIdx] = make(map[string]bool)
		var helperQueue []*Func
		recordRef := func(sym string) {
			if owner, ok := funcToShard[sym]; ok {
				if owner != sIdx {
					promotedSym[sym] = true
					shardNeedDecl[sIdx][sym] = true
				}
				return
			}
			if hf, ok := replicatedFuncBySym[sym]; ok {
				if !shardNeedHelper[sIdx][sym] {
					shardNeedHelper[sIdx][sym] = true
					helperQueue = append(helperQueue, hf)
				}
				return
			}
			if owner, ok := globalToShard[sym]; ok {
				if owner != sIdx {
					promotedSym[sym] = true
				}
				return
			}
			if _, ok := extDeclGlobalBySym[sym]; ok {
				shardNeedExtGlobal[sIdx][sym] = true
				return
			}
			if _, isExtDecl := declFuncBySym[sym]; isExtDecl {
				shardNeedDecl[sIdx][sym] = true
			}
		}
		for _, f := range shards[sIdx].funcs {
			forEachFuncSymRef(f, recordRef)
		}
		for _, gi := range shards[sIdx].globals {
			for _, rel := range cgu.Globals[gi].Relocs {
				recordRef(rel.Sym)
			}
		}
		for head := 0; head < len(helperQueue); head++ {
			forEachFuncSymRef(helperQueue[head], recordRef)
		}
	}

	// 6. Materialize, verify, and hash each standalone shard CGU.
	out := make([]*CGU, len(shards))
	for sIdx := range shards {
		rs := &shards[sIdx]
		sc := NewCGU(rs.id, cgu.AddrSize)
		tr := &typeRemapper{
			src: cgu,
			dst: sc,
			m:   make(map[TypeID]TypeID, min(len(cgu.types), 64)),
		}

		// Copy globals owned by this shard.
		for _, gi := range rs.globals {
			g := cgu.Globals[gi]
			g.TypeID = tr.remap(g.TypeID)
			g.Data = slices.Clone(g.Data)
			g.Relocs = slices.Clone(g.Relocs)
			if promotedSym[g.Sym] {
				switch g.Linkage {
				case LinkInternal, LinkPrivate:
					g.Linkage = LinkExternal
					g.Vis = VisHidden
				case LinkOnceODR:
					g.Linkage = LinkWeakODR
				}
			}
			sc.Globals = append(sc.Globals, g)
		}

		// Copy referenced external global declarations in deterministic order.
		if len(shardNeedExtGlobal[sIdx]) > 0 {
			extSyms := make([]string, 0, len(shardNeedExtGlobal[sIdx]))
			for sym := range shardNeedExtGlobal[sIdx] {
				extSyms = append(extSyms, sym)
			}
			slices.Sort(extSyms)
			for _, sym := range extSyms {
				g := cgu.Globals[extDeclGlobalBySym[sym]]
				g.TypeID = tr.remap(g.TypeID)
				sc.Globals = append(sc.Globals, g)
			}
		}

		// Copy defined functions owned by this shard.
		for _, srcF := range rs.funcs {
			spec := remapFuncSpec(srcF.Spec, tr)
			if promotedSym[spec.Sym] {
				switch spec.Linkage {
				case LinkInternal, LinkPrivate:
					spec.Linkage = LinkExternal
					spec.Vis = VisHidden
				case LinkOnceODR:
					spec.Linkage = LinkWeakODR
				}
			}
			cloneFuncBody(sc, srcF, spec, tr)
		}

		// Replicate referenced alwaysinline runtime helpers into this shard.
		if len(shardNeedHelper[sIdx]) > 0 {
			hSyms := make([]string, 0, len(shardNeedHelper[sIdx]))
			for sym := range shardNeedHelper[sIdx] {
				hSyms = append(hSyms, sym)
			}
			slices.Sort(hSyms)
			for _, sym := range hSyms {
				hf := replicatedFuncBySym[sym]
				spec := remapFuncSpec(hf.Spec, tr)
				cloneFuncBody(sc, hf, spec, tr)
			}
		}

		// Emit required external declarations in deterministic symbol order.
		if len(shardNeedDecl[sIdx]) > 0 {
			declSyms := make([]string, 0, len(shardNeedDecl[sIdx]))
			for sym := range shardNeedDecl[sIdx] {
				if shardNeedHelper[sIdx][sym] {
					continue
				}
				declSyms = append(declSyms, sym)
			}
			slices.Sort(declSyms)
			for _, sym := range declSyms {
				var srcF *Func
				if df, ok := defFuncBySym[sym]; ok {
					srcF = df
				} else {
					srcF = declFuncBySym[sym]
				}
				if srcF == nil {
					continue
				}
				spec := remapFuncSpec(srcF.Spec, tr)
				switch spec.Linkage {
				case LinkInternal, LinkPrivate:
					spec.Linkage = LinkExternal
					spec.Vis = VisHidden
				case LinkOnceODR, LinkWeakODR:
					spec.Linkage = LinkExternal
				}
				sc.AddFunc(spec)
			}
		}

		// Filter and remap optional DWARF DebugInfo to functions present in this shard.
		if cgu.Debug != nil {
			dbg, err := filterShardDebug(cgu.Debug, sc, sIdx, funcToShard, replicatedFuncBySym, shardNeedHelper[sIdx], tr)
			if err != nil {
				return nil, fmt.Errorf("lir: shard %q debug filter failed: %w", sc.ID, err)
			}
			sc.Debug = dbg
		}

		if err := sc.Verify(); err != nil {
			return nil, fmt.Errorf("lir: shard %q failed Verify: %w", sc.ID, err)
		}
		sc.Hash = sc.ComputeHash()
		out[sIdx] = sc
	}

	return out, nil
}

// chooseBucketCount picks a bucket count K that depends strictly on coarse
// power-of-2 tiers of ordinary unit count (never on instruction counts) so
// editing function bodies never changes K or reshuffles hash buckets.
func chooseBucketCount(nOrdinary int, opts ShardOptions) int {
	if opts.FixedBuckets > 0 {
		return min(opts.FixedBuckets, opts.MaxShards)
	}
	var k int
	switch {
	case nOrdinary < 32:
		k = 2
	case nOrdinary < 128:
		k = 4
	case nOrdinary < 512:
		k = 8
	default:
		k = 16
	}
	if k > opts.MaxShards {
		k = opts.MaxShards
	}
	if k < 1 {
		k = 1
	}
	return k
}

func isShardReplicatedHelper(f *Func) bool {
	if f == nil || f.NumBlocks() == 0 {
		return false
	}
	if f.Spec.Linkage == LinkAvailableExternally {
		return true
	}
	return f.Spec.Linkage == LinkInternal &&
		f.Spec.Attr&AttrAlwaysInline != 0 &&
		strings.HasPrefix(f.Spec.Sym, "__llgo.inline.")
}

func fnv64a(s string) uint64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(s))
	return h.Sum64()
}

func forEachFuncSymRef(f *Func, fn func(sym string)) {
	for bi := range f.NumBlocks() {
		b := f.Block(ssa.BlockID(bi))
		for vi := range b.NumValues() {
			v := f.Value(b.ValueID(vi))
			if v.AuxSym == "" {
				continue
			}
			switch v.Op {
			case OpCall, OpSymAddr, OpLandingPad:
				fn(v.AuxSym)
			}
		}
	}
}

type typeRemapper struct {
	src *CGU
	dst *CGU
	m   map[TypeID]TypeID
}

func (tr *typeRemapper) remap(oldID TypeID) TypeID {
	if newID, ok := tr.m[oldID]; ok {
		return newID
	}
	r := &tr.src.types[oldID]
	var newID TypeID
	switch r.kind {
	case PhysArray:
		elem := tr.remap(r.elemID)
		newID = tr.dst.AddArrayType(elem, r.arrayLen)
	case PhysVec:
		elem := tr.remap(r.elemID)
		newID = tr.dst.AddVecType(elem, r.arrayLen)
	case PhysStruct:
		fields := make([]TypeID, len(r.fields))
		for i, fid := range r.fields {
			fields[i] = tr.remap(fid)
		}
		newID = tr.dst.AddStructTypeWithPadding(r.size, r.align, r.packed, fields, r.padFields)
	default:
		newID = tr.dst.AddType(r.kind, r.size, r.align)
	}
	tr.m[oldID] = newID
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
		nf.callSigs = make(map[ssa.ValueID]FuncSig, len(src.callSigs))
		for vid, sig := range src.callSigs {
			nf.callSigs[vid] = remapFuncSig(sig, tr)
		}
	}
	return nf
}

// filterShardDebug copies the source DebugInfo header (rewriting UnitName to
// sc.ID) and retains only the subprograms belonging to shard sIdx:
//   - defined subprograms (IsDefined == true) for ordinary/solo functions are
//     keyed off funcToShard and emitted exclusively in their owning shard;
//   - defined subprograms for shard-replicated inline helpers are emitted in
//     each shard that replicates that helper (needHelper[sym]) and omitted
//     otherwise;
//   - defined subprograms matching neither funcToShard nor replicatedFuncBySym
//     return an error;
//   - external declaration subprograms (IsDefined == false) are emitted in each
//     shard whose Funcs contains that declaration.
//
// Returns nil when no subprograms are retained (e.g. data-only #data shards) so
// downstream backends do not emit an empty DWARF compile unit.
func filterShardDebug(
	src *DebugInfo,
	sc *CGU,
	sIdx int,
	funcToShard map[string]int,
	replicatedFuncBySym map[string]*Func,
	needHelper map[string]bool,
	tr *typeRemapper,
) (*DebugInfo, error) {
	hasFunc := make(map[string]bool, len(sc.Funcs))
	for _, f := range sc.Funcs {
		hasFunc[f.Spec.Sym] = true
	}
	out := *src
	out.UnitName = sc.ID
	out.Subprograms = nil

	for i := range src.Subprograms {
		sp := &src.Subprograms[i]
		owner, isOwnedDef := funcToShard[sp.Sym]
		_, isReplicated := replicatedFuncBySym[sp.Sym]
		if sp.IsDefined {
			if isReplicated {
				if !needHelper[sp.Sym] {
					continue
				}
			} else if !isOwnedDef {
				return nil, fmt.Errorf("defined debug subprogram %q has no owning shard", sp.Sym)
			} else if owner != sIdx {
				continue
			}
		} else {
			if isOwnedDef || isReplicated || !hasFunc[sp.Sym] {
				continue
			}
		}
		cp := *sp
		if len(sp.Vars) > 0 {
			cp.Vars = make([]DebugVar, len(sp.Vars))
			for vi, dv := range sp.Vars {
				dv.TypeID = tr.remap(dv.TypeID)
				cp.Vars[vi] = dv
			}
		}
		cp.InlSites = slices.Clone(sp.InlSites)
		out.Subprograms = append(out.Subprograms, cp)
	}
	if len(out.Subprograms) == 0 {
		return nil, nil
	}
	return &out, nil
}
