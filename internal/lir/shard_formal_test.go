// Formal Verification (Group 2 / Stage 7 - Deterministic Hybrid CGU Sharding):
// Independent verifier checking all five CGUSharding.lean invariants directly on
// real `lir.ShardCGU` outputs (with zero shared code with `shard.go`):
//  1. Exact disjoint partition: every defined Func and Global of orig appears in
//     EXACTLY ONE shard (zero dropped definitions, zero duplicates).
//  2. Cross-shard reference visibility: every symbol referenced across shards
//     (OpCall, OpSymAddr, OpLandingPad, Global.Relocs) is externally linkable
//     and non-discardable (never LinkInternal/LinkPrivate/LinkOnceODR), and
//     every cross-shard Func reference has a matching declaration in the
//     referencing shard.
//  3. Coroutine pair co-location: every (F, F$resume) pair resides in the SAME
//     shard and F$resume keeps LinkInternal (when only referenced by F).
//  4. Standalone validity & aggregate gate: every shard independently passes
//     Verify() and VerifyAggregateLimit(64) with a deterministic ComputeHash().
//  5. Warm-edit isolation & unbalanced huge-function solo isolation: editing 1
//     ordinary function changes at most 1 shard Hash while #solo huge-function
//     shards, #data, and all other bucket shards retain identical Hashes.
package lir_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func verifyShardPartitionIndependently(orig *lir.CGU, shards []*lir.CGU, aggLimit int64) error {
	if len(shards) == 0 {
		return fmt.Errorf("empty shard slice")
	}

	isReplicatedHelper := func(f *lir.Func) bool {
		if f.Spec.Linkage == lir.LinkAvailableExternally {
			return true
		}
		return f.Spec.Linkage == lir.LinkInternal &&
			f.Spec.Attr&lir.AttrAlwaysInline != 0 &&
			strings.HasPrefix(f.Spec.Sym, "__llgo.inline.")
	}

	isReplicatedGlobal := func(g *lir.Global) bool {
		return !g.ExternDecl && !g.IsTLS() && g.Section == "" &&
			g.Linkage == lir.LinkOnceODR && g.Vis == lir.VisHidden && g.Const && g.UnnamedAddr
	}

	origDefFuncs := make(map[string]bool)
	origHelperFuncs := make(map[string]bool)
	for _, f := range orig.Funcs {
		if f.NumBlocks() == 0 {
			continue
		}
		if isReplicatedHelper(f) {
			origHelperFuncs[f.Spec.Sym] = true
		} else {
			origDefFuncs[f.Spec.Sym] = true
		}
	}
	origGlobals := make(map[string]bool, len(orig.Globals))
	origReplicatedGlobals := make(map[string]lir.Global)
	origExtGlobals := make(map[string]bool)
	origTLSGlobals := make(map[string]lir.TLSModel)
	for i := range orig.Globals {
		g := &orig.Globals[i]
		if g.ExternDecl {
			origExtGlobals[g.Sym] = true
		} else if isReplicatedGlobal(g) {
			origReplicatedGlobals[g.Sym] = *g
		} else {
			origGlobals[g.Sym] = true
			if g.IsTLS() {
				origTLSGlobals[g.Sym] = g.TLSModel
			}
		}
	}

	funcOwner := make(map[string]int, len(origDefFuncs))
	funcLinkage := make(map[string]lir.Linkage, len(origDefFuncs))
	globalOwner := make(map[string]int, len(origGlobals))
	globalLinkage := make(map[string]lir.Linkage, len(origGlobals))
	seenShardID := make(map[string]bool, len(shards))

	for sIdx, sc := range shards {
		if sc == nil {
			return fmt.Errorf("shard[%d] is nil", sIdx)
		}
		if seenShardID[sc.ID] {
			return fmt.Errorf("duplicate shard ID %q", sc.ID)
		}
		seenShardID[sc.ID] = true
		if err := sc.Verify(); err != nil {
			return fmt.Errorf("shard %q Verify failed: %w", sc.ID, err)
		}
		if aggLimit > 0 {
			if err := sc.VerifyAggregateLimit(aggLimit); err != nil {
				return fmt.Errorf("shard %q VerifyAggregateLimit failed: %w", sc.ID, err)
			}
		}
		if sc.Hash == ([32]byte{}) {
			return fmt.Errorf("shard %q has zero Hash", sc.ID)
		}
		if sc.Hash != sc.ComputeHash() {
			return fmt.Errorf("shard %q Hash mismatches ComputeHash()", sc.ID)
		}

		for _, f := range sc.Funcs {
			if f.NumBlocks() == 0 {
				continue
			}
			if isReplicatedHelper(f) {
				if !origHelperFuncs[f.Spec.Sym] {
					return fmt.Errorf("shard %q defines unknown helper func %q", sc.ID, f.Spec.Sym)
				}
				continue
			}
			if !origDefFuncs[f.Spec.Sym] {
				return fmt.Errorf("shard %q defines unknown func %q", sc.ID, f.Spec.Sym)
			}
			if prev, dup := funcOwner[f.Spec.Sym]; dup {
				return fmt.Errorf("duplicate defined func %q in shards %d and %d", f.Spec.Sym, prev, sIdx)
			}
			funcOwner[f.Spec.Sym] = sIdx
			funcLinkage[f.Spec.Sym] = f.Spec.Linkage
		}
		for i := range sc.Globals {
			g := &sc.Globals[i]
			if g.ExternDecl {
				if !origExtGlobals[g.Sym] && (origTLSGlobals[g.Sym] == lir.TLSNone || origTLSGlobals[g.Sym] != g.TLSModel) {
					return fmt.Errorf("shard %q declares unknown extern global %q", sc.ID, g.Sym)
				}
				continue
			}
			if origG, ok := origReplicatedGlobals[g.Sym]; ok {
				if !isReplicatedGlobal(g) {
					return fmt.Errorf("shard %q altered replicated global %q linkage/attrs: got %+v", sc.ID, g.Sym, *g)
				}
				if string(g.Data) != string(origG.Data) || len(g.Relocs) != len(origG.Relocs) {
					return fmt.Errorf("shard %q mutated replicated global %q payload/relocs", sc.ID, g.Sym)
				}
				for ri := range g.Relocs {
					if g.Relocs[ri] != origG.Relocs[ri] {
						return fmt.Errorf("shard %q mutated replicated global %q reloc[%d]", sc.ID, g.Sym, ri)
					}
				}
				continue
			}
			if !origGlobals[g.Sym] {
				return fmt.Errorf("shard %q defines unknown global %q", sc.ID, g.Sym)
			}
			if prev, dup := globalOwner[g.Sym]; dup {
				return fmt.Errorf("duplicate global %q in shards %d and %d", g.Sym, prev, sIdx)
			}
			globalOwner[g.Sym] = sIdx
			globalLinkage[g.Sym] = g.Linkage
		}
	}

	for sym := range origDefFuncs {
		if _, ok := funcOwner[sym]; !ok {
			return fmt.Errorf("dropped defined func %q", sym)
		}
	}
	for sym := range origGlobals {
		if _, ok := globalOwner[sym]; !ok {
			return fmt.Errorf("dropped global %q", sym)
		}
	}

	// Coroutine pair co-location invariant (dual-body $resume and single-body
	// $sb$resume, stripping at most one longest-match suffix).
	for sym, owner := range funcOwner {
		var base string
		if b, ok := strings.CutSuffix(sym, "$sb$resume"); ok {
			base = b
		} else if b, ok := strings.CutSuffix(sym, "$resume"); ok {
			base = b
		} else {
			continue
		}
		if parentOwner, hasParent := funcOwner[base]; hasParent && parentOwner != owner {
			return fmt.Errorf("coroutine pair (%q in shard %d, %q in shard %d) split across shards",
				base, parentOwner, sym, owner)
		}
	}

	// Cross-shard reference linkability and Func declaration presence.
	// LinkOnceODR definitions are discardable by LLVM GlobalDCE when unreferenced
	// within their owning shard (such as #data), so cross-shard targets must also
	// be promoted off LinkOnceODR (to LinkWeakODR).
	isLinkable := func(l lir.Linkage) bool {
		return l != lir.LinkInternal && l != lir.LinkPrivate && l != lir.LinkOnceODR
	}
	for sIdx, sc := range shards {
		shardFuncs := make(map[string]bool, len(sc.Funcs))
		for _, f := range sc.Funcs {
			shardFuncs[f.Spec.Sym] = true
		}
		shardLocalGlobals := make(map[string]bool, len(sc.Globals))
		for i := range sc.Globals {
			if !sc.Globals[i].ExternDecl {
				shardLocalGlobals[sc.Globals[i].Sym] = true
			}
		}
		checkRef := func(sym string) error {
			if _, isRep := origReplicatedGlobals[sym]; isRep {
				if !shardLocalGlobals[sym] {
					return fmt.Errorf("shard %q references replicated global %q without local definition", sc.ID, sym)
				}
				return nil
			}
			if owner, ok := funcOwner[sym]; ok && owner != sIdx {
				if !isLinkable(funcLinkage[sym]) {
					return fmt.Errorf("shard %q references non-linkable func %q (linkage=%d) in shard %d",
						sc.ID, sym, funcLinkage[sym], owner)
				}
				if !shardFuncs[sym] {
					return fmt.Errorf("shard %q missing Func decl for cross-shard callee %q", sc.ID, sym)
				}
			}
			if owner, ok := globalOwner[sym]; ok && owner != sIdx {
				if !isLinkable(globalLinkage[sym]) {
					return fmt.Errorf("shard %q references non-linkable global %q (linkage=%d) in shard %d",
						sc.ID, sym, globalLinkage[sym], owner)
				}
			}
			return nil
		}
		for _, f := range sc.Funcs {
			for bi := range f.NumBlocks() {
				b := f.Block(ssa.BlockID(bi))
				for vi := range b.NumValues() {
					v := f.Value(b.ValueID(vi))
					if v.AuxSym == "" {
						continue
					}
					if v.Op == lir.OpCall || v.Op == lir.OpSymAddr || v.Op == lir.OpLandingPad {
						if err := checkRef(v.AuxSym); err != nil {
							return err
						}
					}
				}
			}
		}
		for i := range sc.Globals {
			for _, rel := range sc.Globals[i].Relocs {
				if err := checkRef(rel.Sym); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func buildUnbalancedLargeCGU(editConst int64) *lir.CGU {
	cgu := lir.NewCGU("example.com/bigpkg", 8)
	ptrT := cgu.AddType(lir.PhysPtr, 8, 8)
	i8T := cgu.AddType(lir.PhysI8, 1, 1)
	i64T := cgu.AddType(lir.PhysI64, 8, 8)
	strT := cgu.AddArrayType(i8T, 4)

	// Shared exported global + reloc table pointing to internal helper + single-owner private string.
	cgu.Globals = append(cgu.Globals,
		lir.Global{
			Sym:     "example.com/bigpkg.SharedVar",
			TypeID:  i64T,
			Linkage: lir.LinkExternal,
			Align:   8,
		},
		lir.Global{
			Sym:     "example.com/bigpkg.RttiTable",
			TypeID:  ptrT,
			Linkage: lir.LinkExternal,
			Const:   true,
			Align:   8,
			Data:    make([]byte, 8),
			Relocs:  []lir.Reloc{{Offset: 0, Sym: "example.com/bigpkg.internalHelper", Kind: 1}},
		},
		lir.Global{
			Sym:     "example.com/bigpkg.$str.only0",
			TypeID:  strT,
			Linkage: lir.LinkPrivate,
			Vis:     lir.VisHidden,
			Const:   true,
			Align:   1,
			Data:    []byte("abcd"),
		},
		lir.Global{
			Sym:     "example.com/bigpkg.$str.shared",
			TypeID:  strT,
			Linkage: lir.LinkPrivate,
			Vis:     lir.VisHidden,
			Const:   true,
			Align:   1,
			Data:    []byte("wxyz"),
		},
	)

	// External runtime declaration.
	cgu.AddFunc(lir.FuncSpec{
		Sym:     "runtime.extSink",
		Linkage: lir.LinkExternal,
		Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: i64T}}, Results: []lir.TypeID{i64T}},
	})

	// Internal helper called from many functions + referenced by RttiTable reloc.
	hFn := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/bigpkg.internalHelper",
		Linkage: lir.LinkInternal,
		Vis:     lir.VisHidden,
		Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: i64T}}, Results: []lir.TypeID{i64T}},
	})
	hb0 := hFn.AddBlock()
	hp := hFn.AddValue(hb0, lir.OpParam, i64T, 0, "")
	hc := hFn.AddValue(hb0, lir.OpConstInt, i64T, 7, "")
	hs := hFn.AddValue(hb0, lir.OpIAdd, i64T, 0, "", hp, hc)
	hFn.SetBlock(hb0, lir.BlockRet, []ssa.ValueID{hs}, nil)

	// Coroutine pair (F + F$resume) and single-body pair (SB + SB$sb$resume).
	coroFn := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/bigpkg.CoroWork",
		Linkage: lir.LinkExternal,
		Sig:     lir.FuncSig{Results: []lir.TypeID{ptrT}},
	})
	cb0 := coroFn.AddBlock()
	resAddr := coroFn.AddValue(cb0, lir.OpSymAddr, ptrT, 0, "example.com/bigpkg.CoroWork$resume")
	coroFn.SetBlock(cb0, lir.BlockRet, []ssa.ValueID{resAddr}, nil)

	resFn := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/bigpkg.CoroWork$resume",
		Linkage: lir.LinkInternal,
		Vis:     lir.VisHidden,
		Sig:     lir.FuncSig{Results: []lir.TypeID{i64T}},
	})
	rb0 := resFn.AddBlock()
	rc := resFn.AddValue(rb0, lir.OpConstInt, i64T, 0, "")
	resFn.SetBlock(rb0, lir.BlockRet, []ssa.ValueID{rc}, nil)

	sbFn := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/bigpkg.CoroSingle",
		Linkage: lir.LinkExternal,
		Sig:     lir.FuncSig{Results: []lir.TypeID{ptrT}},
	})
	sb0 := sbFn.AddBlock()
	sbAddr := sbFn.AddValue(sb0, lir.OpSymAddr, ptrT, 0, "example.com/bigpkg.CoroSingle$sb$resume")
	sbFn.SetBlock(sb0, lir.BlockRet, []ssa.ValueID{sbAddr}, nil)

	sbResFn := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/bigpkg.CoroSingle$sb$resume",
		Linkage: lir.LinkInternal,
		Vis:     lir.VisHidden,
		Attr:    lir.AttrWrapper,
		Sig:     lir.FuncSig{Results: []lir.TypeID{i64T}},
	})
	srb0 := sbResFn.AddBlock()
	src := sbResFn.AddValue(srb0, lir.OpConstInt, i64T, 0, "")
	sbResFn.SetBlock(srb0, lir.BlockRet, []ssa.ValueID{src}, nil)

	// Multi-level companion family (e.g. //go:linkname naming F$resume whose
	// single-body lowering emits F$resume$sb$resume): all 3 must co-locate.
	mlFn := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/bigpkg.CoroMulti",
		Linkage: lir.LinkExternal,
		Sig:     lir.FuncSig{Results: []lir.TypeID{ptrT}},
	})
	mlb0 := mlFn.AddBlock()
	mlAddr := mlFn.AddValue(mlb0, lir.OpSymAddr, ptrT, 0, "example.com/bigpkg.CoroMulti$resume")
	mlFn.SetBlock(mlb0, lir.BlockRet, []ssa.ValueID{mlAddr}, nil)

	mlResFn := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/bigpkg.CoroMulti$resume",
		Linkage: lir.LinkInternal,
		Vis:     lir.VisHidden,
		Sig:     lir.FuncSig{Results: []lir.TypeID{ptrT}},
	})
	mlrb0 := mlResFn.AddBlock()
	mlSBAddr := mlResFn.AddValue(mlrb0, lir.OpSymAddr, ptrT, 0, "example.com/bigpkg.CoroMulti$resume$sb$resume")
	mlResFn.SetBlock(mlrb0, lir.BlockRet, []ssa.ValueID{mlSBAddr}, nil)

	mlSBResFn := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/bigpkg.CoroMulti$resume$sb$resume",
		Linkage: lir.LinkInternal,
		Vis:     lir.VisHidden,
		Attr:    lir.AttrWrapper,
		Sig:     lir.FuncSig{Results: []lir.TypeID{i64T}},
	})
	mlsb0 := mlSBResFn.AddBlock()
	mlsc := mlSBResFn.AddValue(mlsb0, lir.OpConstInt, i64T, 0, "")
	mlSBResFn.SetBlock(mlsb0, lir.BlockRet, []ssa.ValueID{mlsc}, nil)

	// Two giant functions (> SoloFuncWeight) to trigger solo shards.
	for _, bigName := range []string{"example.com/bigpkg.GiantFSM", "example.com/bigpkg.GiantProto"} {
		bf := cgu.AddFunc(lir.FuncSpec{
			Sym:     bigName,
			Linkage: lir.LinkExternal,
			Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: i64T}}, Results: []lir.TypeID{i64T}},
		})
		bb := bf.AddBlock()
		acc := bf.AddValue(bb, lir.OpParam, i64T, 0, "")
		one := bf.AddValue(bb, lir.OpConstInt, i64T, 1, "")
		for range 120 {
			acc = bf.AddValue(bb, lir.OpIAdd, i64T, 0, "", acc, one)
		}
		acc = bf.AddValue(bb, lir.OpCall, i64T, 0, "example.com/bigpkg.internalHelper", acc)
		bf.SetBlock(bb, lir.BlockRet, []ssa.ValueID{acc}, nil)
	}

	// 40 ordinary small functions.
	for i := range 40 {
		sym := fmt.Sprintf("example.com/bigpkg.Small%02d", i)
		sf := cgu.AddFunc(lir.FuncSpec{
			Sym:     sym,
			Linkage: lir.LinkExternal,
			Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: i64T}}, Results: []lir.TypeID{i64T}},
		})
		sb := sf.AddBlock()
		p := sf.AddValue(sb, lir.OpParam, i64T, 0, "")
		kVal := int64(i + 1)
		if i == 0 {
			kVal = editConst
			_ = sf.AddValue(sb, lir.OpSymAddr, ptrT, 0, "example.com/bigpkg.$str.only0")
		}
		if i == 1 || i == 2 {
			_ = sf.AddValue(sb, lir.OpSymAddr, ptrT, 0, "example.com/bigpkg.$str.shared")
		}
		c := sf.AddValue(sb, lir.OpConstInt, i64T, kVal, "")
		sum := sf.AddValue(sb, lir.OpIAdd, i64T, 0, "", p, c)
		res := sf.AddValue(sb, lir.OpCall, i64T, 0, "example.com/bigpkg.internalHelper", sum)
		res = sf.AddValue(sb, lir.OpCall, i64T, 0, "runtime.extSink", res)
		sf.SetBlock(sb, lir.BlockRet, []ssa.ValueID{res}, nil)
	}

	cgu.Hash = cgu.ComputeHash()
	return cgu
}

func TestFormalGroup2_DeterministicHybridCGUSharding(t *testing.T) {
	opts := lir.ShardOptions{
		TargetShardWeight:  100,
		SoloFuncWeight:     100,
		MaxShards:          8,
		MinFuncsToShard:    8,
		MinDataShardWeight: 1,
	}

	cguA := buildUnbalancedLargeCGU(100)
	shardsA, err := lir.ShardCGU(cguA, opts)
	if err != nil {
		t.Fatalf("ShardCGU(A) failed: %v", err)
	}
	if len(shardsA) < 5 {
		t.Fatalf("expected >= 5 shards (2 solo + buckets + data), got %d", len(shardsA))
	}
	if err := verifyShardPartitionIndependently(cguA, shardsA, 64); err != nil {
		t.Fatalf("independent shard verification failed: %v", err)
	}

	// Verify both giant functions received dedicated #solo shards scheduled first.
	soloCount := 0
	for _, sc := range shardsA {
		if strings.Contains(sc.ID, "#solo.") {
			soloCount++
		}
	}
	if soloCount != 2 {
		t.Fatalf("expected 2 solo shards for giant functions, got %d", soloCount)
	}
	// Verify F$resume, SB$sb$resume, and 3-level CoroMulti$resume$sb$resume
	// stayed LinkInternal (co-located with their root parent).
	for _, pair := range [][2]string{
		{"example.com/bigpkg.CoroWork", "example.com/bigpkg.CoroWork$resume"},
		{"example.com/bigpkg.CoroSingle", "example.com/bigpkg.CoroSingle$sb$resume"},
		{"example.com/bigpkg.CoroMulti", "example.com/bigpkg.CoroMulti$resume"},
		{"example.com/bigpkg.CoroMulti", "example.com/bigpkg.CoroMulti$resume$sb$resume"},
	} {
		foundResume := false
		for _, sc := range shardsA {
			if rf := sc.Func(pair[1]); rf != nil && rf.NumBlocks() > 0 {
				foundResume = true
				if rf.Spec.Linkage != lir.LinkInternal {
					t.Fatalf("co-located %s lost LinkInternal: got %d", pair[1], rf.Spec.Linkage)
				}
				if sc.Func(pair[0]) == nil {
					t.Fatalf("%s not co-located with %s in shard %q", pair[1], pair[0], sc.ID)
				}
			}
		}
		if !foundResume {
			t.Fatalf("%s missing from shards", pair[1])
		}
	}

	// Verify single-owner private string literal co-located with Small00 (stayed LinkPrivate),
	// while multi-shard $str.shared moved to #data and promoted to LinkExternal+VisHidden.
	for _, sc := range shardsA {
		for i := range sc.Globals {
			g := &sc.Globals[i]
			if g.Sym == "example.com/bigpkg.$str.only0" {
				if g.Linkage != lir.LinkPrivate || sc.Func("example.com/bigpkg.Small00") == nil {
					t.Fatalf("single-owner $str.only0 should co-locate as LinkPrivate with Small00 (shard=%q linkage=%d)",
						sc.ID, g.Linkage)
				}
			}
			if g.Sym == "example.com/bigpkg.$str.shared" {
				if !strings.HasSuffix(sc.ID, "#data") || g.Linkage != lir.LinkExternal || g.Vis != lir.VisHidden {
					t.Fatalf("shared $str.shared expected in #data with LinkExternal+VisHidden, got shard=%q link=%d vis=%d",
						sc.ID, g.Linkage, g.Vis)
				}
			}
		}
	}

	// Determinism: identical input yields byte-for-byte identical shard IDs and Hashes.
	shardsA2, err := lir.ShardCGU(cguA, opts)
	if err != nil {
		t.Fatalf("ShardCGU(A2) failed: %v", err)
	}
	if len(shardsA2) != len(shardsA) {
		t.Fatalf("non-deterministic shard count: %d vs %d", len(shardsA2), len(shardsA))
	}
	for i := range shardsA {
		if shardsA[i].ID != shardsA2[i].ID || shardsA[i].Hash != shardsA2[i].Hash {
			t.Fatalf("non-deterministic shard[%d]: (%s,%x) vs (%s,%x)",
				i, shardsA[i].ID, shardsA[i].Hash, shardsA2[i].ID, shardsA2[i].Hash)
		}
	}

	// Warm-edit isolation: editing Small00 changes EXACTLY ONE shard Hash!
	cguB := buildUnbalancedLargeCGU(999)
	shardsB, err := lir.ShardCGU(cguB, opts)
	if err != nil {
		t.Fatalf("ShardCGU(B) failed: %v", err)
	}
	if err := verifyShardPartitionIndependently(cguB, shardsB, 64); err != nil {
		t.Fatalf("independent shard verification(B) failed: %v", err)
	}
	changed := 0
	for i := range shardsA {
		if shardsA[i].ID != shardsB[i].ID {
			t.Fatalf("shard ID order drifted on body edit: %q vs %q", shardsA[i].ID, shardsB[i].ID)
		}
		if shardsA[i].Hash != shardsB[i].Hash {
			changed++
			if strings.Contains(shardsA[i].ID, "#solo.") || strings.HasSuffix(shardsA[i].ID, "#data") {
				t.Fatalf("editing Small00 unexpectedly invalidated %q", shardsA[i].ID)
			}
		}
	}
	if changed != 1 {
		t.Fatalf("editing 1 ordinary function changed %d shards, want exactly 1", changed)
	}

	// Small-package bypass: small CGU returns original slice zero-copy.
	small := lir.NewCGU("example.com/tiny", 8)
	i64 := small.AddType(lir.PhysI64, 8, 8)
	sf := small.AddFunc(lir.FuncSpec{Sym: "example.com/tiny.F", Sig: lir.FuncSig{Results: []lir.TypeID{i64}}})
	b0 := sf.AddBlock()
	c0 := sf.AddValue(b0, lir.OpConstInt, i64, 1, "")
	sf.SetBlock(b0, lir.BlockRet, []ssa.ValueID{c0}, nil)
	smallShards, err := lir.ShardCGU(small, lir.ShardOptions{})
	if err != nil || len(smallShards) != 1 || smallShards[0] != small {
		t.Fatalf("small package should bypass sharding zero-copy; got len=%d err=%v", len(smallShards), err)
	}

	// Negative mutants: independent verifier MUST reject all four defect classes.
	t.Run("Mutant1_DroppedFuncRejected", func(t *testing.T) {
		bad := make([]*lir.CGU, len(shardsA))
		copy(bad, shardsA)
		// Drop the first solo shard (containing GiantFSM).
		if err := verifyShardPartitionIndependently(cguA, bad[1:], 64); err == nil {
			t.Fatal("verifier failed to reject dropped solo function shard")
		}
	})

	t.Run("Mutant2_DuplicateFuncRejected", func(t *testing.T) {
		bad := append(append([]*lir.CGU(nil), shardsA...), shardsA[0])
		if err := verifyShardPartitionIndependently(cguA, bad, 64); err == nil {
			t.Fatal("verifier failed to reject duplicate shard/func")
		}
	})

	t.Run("Mutant3_UnpromotedInternalCrossShardRefRejected", func(t *testing.T) {
		// Re-run ShardCGU to get isolated mutable shards, then revert internalHelper to LinkInternal.
		mutShards, err := lir.ShardCGU(cguA, opts)
		if err != nil {
			t.Fatalf("ShardCGU: %v", err)
		}
		for _, sc := range mutShards {
			if f := sc.Func("example.com/bigpkg.internalHelper"); f != nil && f.NumBlocks() > 0 {
				f.Spec.Linkage = lir.LinkInternal
				sc.Hash = sc.ComputeHash()
			}
		}
		if err := verifyShardPartitionIndependently(cguA, mutShards, 64); err == nil {
			t.Fatal("verifier failed to reject unpromoted LinkInternal cross-shard callee")
		}
	})

	t.Run("Mutant4_SplitCoroPairRejected", func(t *testing.T) {
		// Splitting dual-body (p.F, p.F$resume), single-body (p.F, p.F$sb$resume),
		// or nested-suffix (p.F$resume, p.F$resume$sb$resume) across shard 0 and
		// shard 1 must be rejected by the independent verifier.
		for _, pair := range [][2]string{
			{"p.F", "p.F$resume"},
			{"p.F", "p.F$sb$resume"},
			{"p.F$resume", "p.F$resume$sb$resume"},
		} {
			parentSym, resSym := pair[0], pair[1]
			orig := lir.NewCGU("example.com/splitcoro", 8)
			pT := orig.AddType(lir.PhysPtr, 8, 8)
			f1 := orig.AddFunc(lir.FuncSpec{Sym: parentSym, Sig: lir.FuncSig{Results: []lir.TypeID{pT}}})
			b1 := f1.AddBlock()
			a1 := f1.AddValue(b1, lir.OpSymAddr, pT, 0, resSym)
			f1.SetBlock(b1, lir.BlockRet, []ssa.ValueID{a1}, nil)
			f2 := orig.AddFunc(lir.FuncSpec{Sym: resSym, Linkage: lir.LinkExternal, Sig: lir.FuncSig{Results: []lir.TypeID{pT}}})
			b2 := f2.AddBlock()
			a2 := f2.AddValue(b2, lir.OpConstNull, pT, 0, "")
			f2.SetBlock(b2, lir.BlockRet, []ssa.ValueID{a2}, nil)

			s0 := lir.NewCGU("example.com/splitcoro#s0", 8)
			p0 := s0.AddType(lir.PhysPtr, 8, 8)
			sf1 := s0.AddFunc(lir.FuncSpec{Sym: parentSym, Sig: lir.FuncSig{Results: []lir.TypeID{p0}}})
			sb1 := sf1.AddBlock()
			sa1 := sf1.AddValue(sb1, lir.OpSymAddr, p0, 0, resSym)
			sf1.SetBlock(sb1, lir.BlockRet, []ssa.ValueID{sa1}, nil)
			s0.AddFunc(lir.FuncSpec{Sym: resSym, Linkage: lir.LinkExternal, Sig: lir.FuncSig{Results: []lir.TypeID{p0}}})
			s0.Hash = s0.ComputeHash()

			s1 := lir.NewCGU("example.com/splitcoro#s1", 8)
			p1 := s1.AddType(lir.PhysPtr, 8, 8)
			sf2 := s1.AddFunc(lir.FuncSpec{Sym: resSym, Linkage: lir.LinkExternal, Sig: lir.FuncSig{Results: []lir.TypeID{p1}}})
			sb2 := sf2.AddBlock()
			sa2 := sf2.AddValue(sb2, lir.OpConstNull, p1, 0, "")
			sf2.SetBlock(sb2, lir.BlockRet, []ssa.ValueID{sa2}, nil)
			s1.Hash = s1.ComputeHash()

			if err := verifyShardPartitionIndependently(orig, []*lir.CGU{s0, s1}, 64); err == nil {
				t.Fatalf("verifier failed to reject split (%s, %s) coroutine pair", parentSym, resSym)
			}
		}
	})
}

// TestShardMultiLevelAndMissingRootCompanionClosure verifies two companion
// closure guarantees in production PlanShards:
//  1. When a CGU defines (p.F$deferUnwind, p.F$deferUnwind$resume) without p.F,
//     PlanShards tries shorter suffixes after missing p.F so the pair stays in
//     1 shard even with SoloFuncWeight: 1.
//  2. Arbitrarily deep transitive companion chains (9+ levels of $resume)
//     resolve to a single root unit without a fixed depth cutoff and land in 1
//     shard even with SoloFuncWeight: 1.
func TestShardMultiLevelAndMissingRootCompanionClosure(t *testing.T) {
	t.Parallel()

	addLeaf := func(cgu *lir.CGU, pT lir.TypeID, sym, refSym string) {
		f := cgu.AddFunc(lir.FuncSpec{
			Sym:     sym,
			Linkage: lir.LinkExternal,
			Sig:     lir.FuncSig{Results: []lir.TypeID{pT}},
		})
		b := f.AddBlock()
		var v ssa.ValueID
		if refSym != "" {
			v = f.AddValue(b, lir.OpSymAddr, pT, 0, refSym)
		} else {
			v = f.AddValue(b, lir.OpConstNull, pT, 0, "")
		}
		f.SetBlock(b, lir.BlockRet, []ssa.ValueID{v}, nil)
	}

	opts := lir.ShardOptions{
		TargetShardWeight: 1,
		SoloFuncWeight:    1,
		MinFuncsToShard:   1,
		MaxShards:         4,
	}

	t.Run("MissingRootDeferUnwindPair", func(t *testing.T) {
		cgu := lir.NewCGU("example.com/missingroot", 8)
		pT := cgu.AddType(lir.PhysPtr, 8, 8)
		addLeaf(cgu, pT, "p.F$deferUnwind", "p.F$deferUnwind$resume")
		addLeaf(cgu, pT, "p.F$deferUnwind$resume", "")
		shards, err := lir.ShardCGU(cgu, opts)
		if err != nil {
			t.Fatalf("ShardCGU: %v", err)
		}
		if len(shards) != 1 {
			t.Fatalf("got %d shards, want 1 co-located shard for (p.F$deferUnwind, p.F$deferUnwind$resume)", len(shards))
		}
		if err := verifyShardPartitionIndependently(cgu, shards, 64); err != nil {
			t.Fatalf("verifyShardPartitionIndependently: %v", err)
		}
	})

	t.Run("NineLevelResumeChain", func(t *testing.T) {
		cgu := lir.NewCGU("example.com/deepchain", 8)
		pT := cgu.AddType(lir.PhysPtr, 8, 8)
		syms := make([]string, 10)
		syms[0] = "p.F"
		for i := 1; i < len(syms); i++ {
			syms[i] = syms[i-1] + "$resume"
		}
		for i := range syms {
			ref := ""
			if i+1 < len(syms) {
				ref = syms[i+1]
			}
			addLeaf(cgu, pT, syms[i], ref)
		}
		shards, err := lir.ShardCGU(cgu, opts)
		if err != nil {
			t.Fatalf("ShardCGU: %v", err)
		}
		if len(shards) != 1 {
			t.Fatalf("got %d shards, want 1 co-located shard for 9-level $resume chain", len(shards))
		}
		if err := verifyShardPartitionIndependently(cgu, shards, 64); err != nil {
			t.Fatalf("verifyShardPartitionIndependently: %v", err)
		}
	})
}
