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
	origExtGlobals := make(map[string]bool)
	for i := range orig.Globals {
		if orig.Globals[i].ExternDecl {
			origExtGlobals[orig.Globals[i].Sym] = true
		} else {
			origGlobals[orig.Globals[i].Sym] = true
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
				if !origExtGlobals[g.Sym] {
					return fmt.Errorf("shard %q declares unknown extern global %q", sc.ID, g.Sym)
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

	// Coroutine pair co-location invariant.
	for sym, owner := range funcOwner {
		if strings.HasSuffix(sym, "$resume") {
			base := strings.TrimSuffix(sym, "$resume")
			if parentOwner, hasParent := funcOwner[base]; hasParent && parentOwner != owner {
				return fmt.Errorf("coroutine pair (%q in shard %d, %q in shard %d) split across shards",
					base, parentOwner, sym, owner)
			}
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
		checkRef := func(sym string) error {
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

	// Coroutine pair (F + F$resume): F references F$resume via OpSymAddr; F$resume is LinkInternal.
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
		TargetShardWeight: 100,
		SoloFuncWeight:    100,
		MaxShards:         8,
		MinFuncsToShard:   8,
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
	// Verify F$resume stayed LinkInternal (co-located with CoroWork).
	foundResume := false
	for _, sc := range shardsA {
		if rf := sc.Func("example.com/bigpkg.CoroWork$resume"); rf != nil && rf.NumBlocks() > 0 {
			foundResume = true
			if rf.Spec.Linkage != lir.LinkInternal {
				t.Fatalf("co-located CoroWork$resume lost LinkInternal: got %d", rf.Spec.Linkage)
			}
			if sc.Func("example.com/bigpkg.CoroWork") == nil {
				t.Fatalf("CoroWork$resume not co-located with CoroWork in shard %q", sc.ID)
			}
		}
	}
	if !foundResume {
		t.Fatal("CoroWork$resume missing from shards")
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
		// Construct two valid shards splitting F and F$resume across shard 0 and shard 1.
		orig := lir.NewCGU("example.com/splitcoro", 8)
		pT := orig.AddType(lir.PhysPtr, 8, 8)
		f1 := orig.AddFunc(lir.FuncSpec{Sym: "p.F", Sig: lir.FuncSig{Results: []lir.TypeID{pT}}})
		b1 := f1.AddBlock()
		a1 := f1.AddValue(b1, lir.OpSymAddr, pT, 0, "p.F$resume")
		f1.SetBlock(b1, lir.BlockRet, []ssa.ValueID{a1}, nil)
		f2 := orig.AddFunc(lir.FuncSpec{Sym: "p.F$resume", Linkage: lir.LinkExternal, Sig: lir.FuncSig{Results: []lir.TypeID{pT}}})
		b2 := f2.AddBlock()
		a2 := f2.AddValue(b2, lir.OpConstNull, pT, 0, "")
		f2.SetBlock(b2, lir.BlockRet, []ssa.ValueID{a2}, nil)

		s0 := lir.NewCGU("example.com/splitcoro#s0", 8)
		p0 := s0.AddType(lir.PhysPtr, 8, 8)
		sf1 := s0.AddFunc(lir.FuncSpec{Sym: "p.F", Sig: lir.FuncSig{Results: []lir.TypeID{p0}}})
		sb1 := sf1.AddBlock()
		sa1 := sf1.AddValue(sb1, lir.OpSymAddr, p0, 0, "p.F$resume")
		sf1.SetBlock(sb1, lir.BlockRet, []ssa.ValueID{sa1}, nil)
		s0.AddFunc(lir.FuncSpec{Sym: "p.F$resume", Linkage: lir.LinkExternal, Sig: lir.FuncSig{Results: []lir.TypeID{p0}}})
		s0.Hash = s0.ComputeHash()

		s1 := lir.NewCGU("example.com/splitcoro#s1", 8)
		p1 := s1.AddType(lir.PhysPtr, 8, 8)
		sf2 := s1.AddFunc(lir.FuncSpec{Sym: "p.F$resume", Linkage: lir.LinkExternal, Sig: lir.FuncSig{Results: []lir.TypeID{p1}}})
		sb2 := sf2.AddBlock()
		sa2 := sf2.AddValue(sb2, lir.OpConstNull, p1, 0, "")
		sf2.SetBlock(sb2, lir.BlockRet, []ssa.ValueID{sa2}, nil)
		s1.Hash = s1.ComputeHash()

		if err := verifyShardPartitionIndependently(orig, []*lir.CGU{s0, s1}, 64); err == nil {
			t.Fatal("verifier failed to reject split (F, F$resume) coroutine pair")
		}
	})
}

func TestShardCGU_BlockBackpointerDebugInfoAndPhysVec(t *testing.T) {
	cgu := lir.NewCGU("example.com/debugvec", 8)
	// Deliberately register i32 (TypeID 0) before i64 (TypeID 1) and vec4 (TypeID 2)
	// so shard type remapping changes TypeIDs (each shard visits fn param i64 first).
	i32 := cgu.AddType(lir.PhysI32, 4, 4)
	i64 := cgu.AddType(lir.PhysI64, 8, 8)
	vec4 := cgu.AddVecType(i32, 4)

	// Exported global ensures a data-only #data shard is created.
	cgu.Globals = append(cgu.Globals, lir.Global{
		Sym:     "example.com/debugvec.ExportedTable",
		TypeID:  i64,
		Linkage: lir.LinkExternal,
		Align:   8,
		Data:    make([]byte, 8),
	})

	// External declaration called by all functions to verify declaration subprogram
	// propagation into every referencing code shard.
	const extSym = "example.com/ext.Log"
	cgu.AddFunc(lir.FuncSpec{
		Sym:     extSym,
		Linkage: lir.LinkExternal,
		Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: i64}}},
	})

	subprograms := []lir.DebugSubprogram{
		{
			Sym:         extSym,
			LinkageName: extSym,
			IsDefined:   false,
			Line:        1,
		},
	}
	wantLine := make(map[string]uint32, 8)
	for i := range 8 {
		sym := fmt.Sprintf("example.com/debugvec.Fn%d", i)
		f := cgu.AddFunc(lir.FuncSpec{
			Sym:     sym,
			Linkage: lir.LinkExternal,
			Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: i64}}, Results: []lir.TypeID{i64}},
		})
		b := f.AddBlock()
		p := f.AddValue(b, lir.OpParam, i64, 0, "")
		_ = f.AddValue(b, lir.OpConstZero, vec4, 0, "")
		c := f.AddValue(b, lir.OpConstInt, i64, int64(i+1), "")
		s := f.AddValue(b, lir.OpIAdd, i64, 0, "", p, c)
		_ = f.AddValue(b, lir.OpCall, i64, 0, extSym, s)
		f.SetBlock(b, lir.BlockRet, []ssa.ValueID{s}, nil)

		line := uint32(10 + i)
		wantLine[sym] = line
		subprograms = append(subprograms, lir.DebugSubprogram{
			Sym:         sym,
			LinkageName: sym,
			IsDefined:   true,
			FrameSize:   16,
			Line:        line,
			Vars: []lir.DebugVar{
				{Name: "p", TypeID: i64, ArgIdx: 1, LocKind: lir.DebugLocValue, ValueID: p},
				{Name: "vec", TypeID: vec4, LocKind: lir.DebugLocStack, Offset: 0},
			},
			InlSites: []lir.DebugInlSite{
				{CalleeSym: "example.com/debugvec.inlineHelper", CallVal: s, Line: line + 2},
			},
		})
	}

	cgu.Debug = &lir.DebugInfo{
		Producer:     "llgo-newgen",
		UnitName:     cgu.ID,
		Triple:       "arm64-apple-macosx14.0.0",
		GOOS:         "darwin",
		GOARCH:       "arm64",
		AddrSize:     8,
		DWARFVersion: 5,
		Subprograms:  subprograms,
	}

	opts := lir.ShardOptions{
		TargetShardWeight: 1,
		SoloFuncWeight:    1000,
		MinFuncsToShard:   2,
		FixedBuckets:      2,
	}
	shards, err := lir.ShardCGU(cgu, opts)
	if err != nil {
		t.Fatalf("ShardCGU with DebugInfo+PhysVec failed: %v", err)
	}
	if len(shards) < 3 {
		t.Fatalf("expected >= 3 shards (2 code buckets + #data), got %d", len(shards))
	}
	if err := verifyShardPartitionIndependently(cgu, shards, 64); err != nil {
		t.Fatalf("verifyShardPartitionIndependently failed: %v", err)
	}

	seenDefined := make(map[string]bool)
	extDeclShards := 0
	sawDataShard := false
	for _, sc := range shards {
		if strings.HasSuffix(sc.ID, "#data") {
			sawDataShard = true
			if sc.Debug != nil {
				t.Fatalf("data-only shard %q should have nil DebugInfo, got %+v", sc.ID, sc.Debug)
			}
			continue
		}
		if sc.Debug == nil {
			t.Fatalf("code shard %q lost DebugInfo", sc.ID)
		}
		if sc.Debug.UnitName != sc.ID {
			t.Fatalf("shard %q Debug.UnitName = %q, want %q", sc.ID, sc.Debug.UnitName, sc.ID)
		}
		for _, sp := range sc.Debug.Subprograms {
			if !sp.IsDefined {
				if sp.Sym != extSym || sp.Line != 1 {
					t.Fatalf("unexpected decl subprogram in shard %q: %+v", sc.ID, sp)
				}
				if fn := sc.Func(sp.Sym); fn == nil || fn.NumBlocks() != 0 {
					t.Fatalf("shard %q decl subprogram %q missing matching declaration func", sc.ID, sp.Sym)
				}
				extDeclShards++
				continue
			}
			if seenDefined[sp.Sym] {
				t.Fatalf("duplicate defined debug subprogram %q across shards", sp.Sym)
			}
			seenDefined[sp.Sym] = true
			fn := sc.Func(sp.Sym)
			if fn == nil || fn.NumBlocks() == 0 {
				t.Fatalf("shard %q debug subprogram %q does not match owned defined func", sc.ID, sp.Sym)
			}
			if sp.FrameSize != 16 || sp.Line != wantLine[sp.Sym] {
				t.Fatalf("shard %q subprogram %q FrameSize=%d Line=%d, want 16/%d",
					sc.ID, sp.Sym, sp.FrameSize, sp.Line, wantLine[sp.Sym])
			}
			if len(sp.Vars) != 2 {
				t.Fatalf("shard %q subprogram %q Vars len=%d, want 2", sc.ID, sp.Sym, len(sp.Vars))
			}
			// Explicitly pin TypeID remapping & metadata preservation (i64 moved from TypeID 1 -> 0).
			vParam, vVec := sp.Vars[0], sp.Vars[1]
			if vParam.Name != "p" || vParam.ArgIdx != 1 || vParam.LocKind != lir.DebugLocValue {
				t.Fatalf("shard %q subprogram %q param DebugVar corrupted: %+v", sc.ID, sp.Sym, vParam)
			}
			if vParam.TypeID != fn.Spec.Sig.Params[0].TypeID || sc.Type(vParam.TypeID).Kind() != lir.PhysI64 {
				t.Fatalf("shard %q subprogram %q param TypeID=%d (%v) != param sig TypeID=%d (PhysI64)",
					sc.ID, sp.Sym, vParam.TypeID, sc.Type(vParam.TypeID).Kind(), fn.Spec.Sig.Params[0].TypeID)
			}
			if fn.Value(vParam.ValueID).Op != lir.OpParam {
				t.Fatalf("shard %q subprogram %q param ValueID=%v has op %v, want OpParam",
					sc.ID, sp.Sym, vParam.ValueID, fn.Value(vParam.ValueID).Op)
			}
			vecT := sc.Type(vVec.TypeID)
			if vVec.Name != "vec" || vVec.LocKind != lir.DebugLocStack || vVec.Offset != 0 ||
				vecT.Kind() != lir.PhysVec || vecT.Size() != 16 || vecT.ArrayLen() != 4 ||
				vecT.Elem().Kind() != lir.PhysI32 {
				t.Fatalf("shard %q subprogram %q vec DebugVar/TypeID remap mismatch: var=%+v kind=%v size=%d lanes=%d",
					sc.ID, sp.Sym, vVec, vecT.Kind(), vecT.Size(), vecT.ArrayLen())
			}
			if len(sp.InlSites) != 1 ||
				sp.InlSites[0].CalleeSym != "example.com/debugvec.inlineHelper" ||
				sp.InlSites[0].Line != wantLine[sp.Sym]+2 ||
				fn.Value(sp.InlSites[0].CallVal).Op != lir.OpIAdd {
				t.Fatalf("shard %q subprogram %q InlSites mismatch: %+v", sc.ID, sp.Sym, sp.InlSites)
			}
		}
		// Exercise Block.Value(i), which dereferences Block.fn (must be wired to cloned *Func).
		for _, f := range sc.Funcs {
			for bi := range f.NumBlocks() {
				blk := f.Block(ssa.BlockID(bi))
				for vi := range blk.NumValues() {
					val := blk.Value(vi)
					if val == nil || val.ID != blk.ValueID(vi) {
						t.Fatalf("shard %q func %q block %d Value(%d) invalid", sc.ID, f.Spec.Sym, bi, vi)
					}
				}
			}
		}
	}
	if !sawDataShard {
		t.Fatal("expected a #data shard in sharded output")
	}
	if len(seenDefined) != 8 {
		t.Fatalf("expected 8 defined debug subprograms partitioned across shards, got %d", len(seenDefined))
	}
	if extDeclShards != 2 {
		t.Fatalf("expected extern declaration subprogram %q in both code shards, got %d", extSym, extDeclShards)
	}

	// Verify that Verify() rejects a malformed DebugSubprogram claiming IsDefined=true
	// for a declaration-only function.
	cgu.Debug.Subprograms[0].IsDefined = true
	if err := cgu.Verify(); err == nil {
		t.Fatal("expected CGU.Verify to reject IsDefined=true on declaration-only function")
	}

	// Dropping DebugInfo must change code shard hashes so -g toggles invalidate cache keys.
	cgu.Debug = nil
	noDbgShards, err := lir.ShardCGU(cgu, opts)
	if err != nil {
		t.Fatalf("ShardCGU without DebugInfo failed: %v", err)
	}
	if len(noDbgShards) != len(shards) {
		t.Fatalf("shard count changed without DebugInfo: %d vs %d", len(noDbgShards), len(shards))
	}
	for i := range shards {
		if strings.HasSuffix(shards[i].ID, "#data") {
			if shards[i].Hash != noDbgShards[i].Hash {
				t.Fatalf("data-only shard %q hash changed when DebugInfo toggled", shards[i].ID)
			}
			continue
		}
		if shards[i].Hash == noDbgShards[i].Hash {
			t.Fatalf("code shard %q hash unchanged when DebugInfo toggled", shards[i].ID)
		}
	}
}
