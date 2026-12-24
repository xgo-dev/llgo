package lir

import (
	"cmp"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"hash/fnv"
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/internal/ssa"
)

// Default thresholds for deterministic hybrid CGU sharding (Proposal 07 §4).
const (
	DefaultTargetShardWeight = 4096 // Combined NumValues + NumBlocks target per shard
	DefaultSoloFuncWeight    = 2048 // Single-unit weight threshold for dedicated solo shard
	DefaultMaxShards         = 16   // Maximum hash-bucket shards (excluding data & solo shards)
	DefaultMinFuncsToShard   = 8    // Small-package bypass when no oversized solo unit exists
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
//     cleanly to LinkExternal + VisHidden, with matching Func declarations
//     materialized in referencing shards.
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
	var defFuncs []*Func
	for _, f := range cgu.Funcs {
		if f.NumBlocks() == 0 {
			declFuncBySym[f.Spec.Sym] = f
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

	// 4. Assign globals: co-locate private/internal globals used by ONLY one code
	//    shard (and not referenced by another global's reloc); place all others in #data.
	globalIdxBySym := make(map[string]int, len(cgu.Globals))
	for gi := range cgu.Globals {
		globalIdxBySym[cgu.Globals[gi].Sym] = gi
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
	//    to LinkExternal + VisHidden and collect per-shard required Func decls.
	promotedSym := make(map[string]bool)
	shardNeedDecl := make([]map[string]bool, len(shards))
	for sIdx := range shards {
		shardNeedDecl[sIdx] = make(map[string]bool)
		recordRef := func(sym string) {
			if owner, ok := funcToShard[sym]; ok {
				if owner != sIdx {
					promotedSym[sym] = true
					shardNeedDecl[sIdx][sym] = true
				}
				return
			}
			if owner, ok := globalToShard[sym]; ok {
				if owner != sIdx {
					promotedSym[sym] = true
				}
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
			if promotedSym[g.Sym] && (g.Linkage == LinkInternal || g.Linkage == LinkPrivate) {
				g.Linkage = LinkExternal
				g.Vis = VisHidden
			}
			sc.Globals = append(sc.Globals, g)
		}

		// Copy defined functions owned by this shard.
		for _, srcF := range rs.funcs {
			spec := remapFuncSpec(srcF.Spec, tr)
			if promotedSym[spec.Sym] && (spec.Linkage == LinkInternal || spec.Linkage == LinkPrivate) {
				spec.Linkage = LinkExternal
				spec.Vis = VisHidden
			}
			cloneFuncBody(sc, srcF, spec, tr)
		}

		// Emit required external declarations in deterministic symbol order.
		if len(shardNeedDecl[sIdx]) > 0 {
			declSyms := make([]string, 0, len(shardNeedDecl[sIdx]))
			for sym := range shardNeedDecl[sIdx] {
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
				if spec.Linkage == LinkInternal || spec.Linkage == LinkPrivate {
					spec.Linkage = LinkExternal
					spec.Vis = VisHidden
				}
				sc.AddFunc(spec)
			}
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
		newID = TypeID(len(tr.dst.types))
		tr.dst.types = append(tr.dst.types, physTypeRecord{
			id:       newID,
			kind:     PhysVec,
			size:     r.size,
			align:    r.align,
			elemID:   elem,
			arrayLen: r.arrayLen,
		})
	case PhysStruct:
		fields := make([]TypeID, len(r.fields))
		for i, fid := range r.fields {
			fields[i] = tr.remap(fid)
		}
		newID = tr.dst.AddStructType(r.size, r.align, r.packed, fields...)
	default:
		newID = tr.dst.AddType(r.kind, r.size, r.align)
	}
	tr.m[oldID] = newID
	return newID
}

func remapFuncSpec(spec FuncSpec, tr *typeRemapper) FuncSpec {
	out := spec
	if len(spec.Sig.Params) > 0 {
		out.Sig.Params = make([]ParamSpec, len(spec.Sig.Params))
		for i, p := range spec.Sig.Params {
			p.TypeID = tr.remap(p.TypeID)
			out.Sig.Params[i] = p
		}
	}
	if len(spec.Sig.Results) > 0 {
		out.Sig.Results = make([]TypeID, len(spec.Sig.Results))
		for i, r := range spec.Sig.Results {
			out.Sig.Results[i] = tr.remap(r)
		}
	}
	return out
}

func cloneFuncBody(dst *CGU, src *Func, spec FuncSpec, tr *typeRemapper) *Func {
	nf := dst.AddFunc(spec)
	nf.blocks = make([]Block, len(src.blocks))
	for i := range src.blocks {
		sb := &src.blocks[i]
		nf.blocks[i] = Block{
			id:       sb.id,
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
	return nf
}

// ComputeHash computes the canonical SHA-256 content digest of c (covering ID,
// AddrSize, physical types, globals, relocs, and all function signatures/bodies).
func (c *CGU) ComputeHash() [32]byte {
	h := sha256.New()
	var buf [8]byte
	writeU64 := func(v uint64) {
		binary.LittleEndian.PutUint64(buf[:], v)
		h.Write(buf[:])
	}
	writeStr := func(s string) {
		writeU64(uint64(len(s)))
		h.Write([]byte(s))
	}

	h.Write([]byte("llgo-lir-cgu-v2\x00"))
	writeStr(c.ID)
	writeU64(uint64(c.AddrSize))
	writeU64(uint64(len(c.types)))
	for ti := range len(c.types) {
		r := &c.types[ti]
		writeU64(uint64(r.kind))
		writeU64(uint64(r.size))
		writeU64(uint64(r.align))
		writeU64(uint64(r.elemID))
		writeU64(uint64(r.arrayLen))
		if r.packed {
			writeU64(1)
		} else {
			writeU64(0)
		}
		writeU64(uint64(len(r.fields)))
		for _, fid := range r.fields {
			writeU64(uint64(fid))
		}
	}
	writeU64(uint64(len(c.Globals)))
	for i := range c.Globals {
		g := &c.Globals[i]
		writeStr(g.Sym)
		writeU64(uint64(g.TypeID))
		writeU64(uint64(g.Linkage))
		writeU64(uint64(g.Vis))
		writeU64(uint64(g.TLSModel))
		writeU64(uint64(g.Align))
		if g.Const {
			writeU64(1)
		} else {
			writeU64(0)
		}
		writeStr(g.Section)
		writeU64(uint64(len(g.Data)))
		h.Write(g.Data)
		writeU64(uint64(len(g.Relocs)))
		for _, rel := range g.Relocs {
			writeU64(uint64(rel.Offset))
			writeStr(rel.Sym)
			writeU64(uint64(rel.Addend))
			writeU64(uint64(rel.Kind))
		}
	}
	writeU64(uint64(len(c.Funcs)))
	for _, f := range c.Funcs {
		writeStr(f.Spec.Sym)
		writeU64(uint64(f.Spec.Linkage))
		writeU64(uint64(f.Spec.Vis))
		writeU64(uint64(f.Spec.Attr))
		writeU64(uint64(f.Spec.Section.Kind))
		writeU64(uint64(f.Spec.Section.Priority))
		writeStr(f.Spec.Section.Name)
		writeStr(f.Spec.Platform.WasmImportMod)
		writeStr(f.Spec.Platform.WasmImportName)
		writeStr(f.Spec.Platform.WasmExportName)
		writeStr(f.Spec.Platform.TargetFeatures)
		writeU64(uint64(f.Spec.Sig.CallConv))
		if f.Spec.Sig.Variadic {
			writeU64(1)
		} else {
			writeU64(0)
		}
		writeU64(uint64(len(f.Spec.Sig.Params)))
		for _, p := range f.Spec.Sig.Params {
			writeU64(uint64(p.TypeID))
			writeU64(uint64(p.Attr))
			writeU64(uint64(p.ByValSize))
		}
		writeU64(uint64(len(f.Spec.Sig.Results)))
		for _, r := range f.Spec.Sig.Results {
			writeU64(uint64(r))
		}
		writeU64(uint64(f.NumBlocks()))
		for bi := range f.NumBlocks() {
			b := f.Block(ssa.BlockID(bi))
			writeU64(uint64(b.Kind()))
			writeU64(uint64(b.NumValues()))
			for vi := range b.NumValues() {
				v := f.Value(b.ValueID(vi))
				writeU64(uint64(v.Op))
				writeU64(uint64(v.TypeID))
				writeU64(uint64(v.AuxInt))
				writeStr(v.AuxSym)
				writeU64(uint64(v.Flags))
				writeU64(uint64(v.NumArgs()))
				for ai := range v.NumArgs() {
					writeU64(uint64(v.ArgID(ai)))
				}
			}
			writeU64(uint64(b.NumControls()))
			for ci := range b.NumControls() {
				writeU64(uint64(b.Control(ci)))
			}
			writeU64(uint64(b.NumSuccs()))
			for si := range b.NumSuccs() {
				writeU64(uint64(b.Succ(si)))
			}
			writeU64(uint64(b.NumSwitchCases()))
			for ci := range b.NumSwitchCases() {
				writeU64(uint64(b.SwitchCase(ci)))
			}
		}
	}
	var out [32]byte
	h.Sum(out[:0])
	return out
}
