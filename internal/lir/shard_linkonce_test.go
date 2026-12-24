package lir_test

import (
	"fmt"
	"testing"

	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// TestShardCGU_CrossShardLinkOnceODRPromotesToWeakODR verifies that:
//  1. Cross-shard LinkOnceODR globals (such as RTTI descriptors in #data) and
//     LinkOnceODR functions (such as synthesized rtti.eq.* / rtti.hash.* helpers)
//     promote to LinkWeakODR on definitions so LLVM -O2 GlobalDCE cannot discard
//     them while retaining ODR semantics and preserving source visibility
//     (both VisDefault and VisHidden).
//  2. Cross-shard declarations in every referencing shard (including #data for
//     global relocs) use LinkExternal (never extern_weak) with preserved visibility.
//  3. Unreferenced and intra-shard-only LinkOnceODR globals and functions stay
//     LinkOnceODR.
//  4. verifyShardPartitionIndependently rejects unpromoted LinkOnceODR targets.
func TestShardCGU_CrossShardLinkOnceODRPromotesToWeakODR(t *testing.T) {
	cgu := lir.NewCGU("example.com/linkonce", 8)
	ptrT := cgu.AddType(lir.PhysPtr, 8, 8)
	i64T := cgu.AddType(lir.PhysI64, 8, 8)
	pairPtrT := cgu.AddArrayType(ptrT, 2)

	// Globals in #data:
	// - rtti.type.chan.test (VisDefault): referenced by code shards; relocs point
	//   to cross-shard rtti.eq.chan.test and intra-shard rtti.type.chan.elem.
	// - rtti.type.hidden.test (VisHidden): referenced by code shards.
	// - rtti.type.chan.elem (VisHidden): referenced ONLY within #data by
	//   rtti.type.chan.test, so it must remain LinkOnceODR.
	// - rtti.type.unused.local (VisDefault): unreferenced, must remain LinkOnceODR.
	cgu.Globals = append(cgu.Globals,
		lir.Global{
			Sym:     "rtti.type.chan.test",
			TypeID:  pairPtrT,
			Linkage: lir.LinkOnceODR,
			Vis:     lir.VisDefault,
			Const:   true,
			Align:   8,
			Data:    make([]byte, 16),
			Relocs: []lir.Reloc{
				{Offset: 0, Sym: "rtti.eq.chan.test", Kind: lir.RelocAbsPtr},
				{Offset: 8, Sym: "rtti.type.chan.elem", Kind: lir.RelocAbsPtr},
			},
		},
		lir.Global{
			Sym:     "rtti.type.hidden.test",
			TypeID:  i64T,
			Linkage: lir.LinkOnceODR,
			Vis:     lir.VisHidden,
			Const:   true,
			Align:   8,
			Data:    make([]byte, 8),
		},
		lir.Global{
			Sym:     "rtti.type.chan.elem",
			TypeID:  i64T,
			Linkage: lir.LinkOnceODR,
			Vis:     lir.VisHidden,
			Const:   true,
			Align:   8,
			Data:    make([]byte, 8),
		},
		lir.Global{
			Sym:     "rtti.type.unused.local",
			TypeID:  i64T,
			Linkage: lir.LinkOnceODR,
			Vis:     lir.VisDefault,
			Const:   true,
			Align:   8,
			Data:    make([]byte, 8),
		},
	)

	// Cross-shard LinkOnceODR helper with VisHidden, referenced via #data reloc
	// and across code buckets.
	eqFn := cgu.AddFunc(lir.FuncSpec{
		Sym:     "rtti.eq.chan.test",
		Linkage: lir.LinkOnceODR,
		Vis:     lir.VisHidden,
		Sig:     lir.FuncSig{Results: []lir.TypeID{i64T}},
	})
	eb := eqFn.AddBlock()
	c1 := eqFn.AddValue(eb, lir.OpConstInt, i64T, 1, "")
	eqFn.SetBlock(eb, lir.BlockRet, []ssa.ValueID{c1}, nil)

	// Cross-shard LinkOnceODR helper with VisDefault, referenced across code buckets.
	hashFn := cgu.AddFunc(lir.FuncSpec{
		Sym:     "rtti.hash.default.test",
		Linkage: lir.LinkOnceODR,
		Vis:     lir.VisDefault,
		Sig:     lir.FuncSig{Results: []lir.TypeID{i64T}},
	})
	hb := hashFn.AddBlock()
	c2 := hashFn.AddValue(hb, lir.OpConstInt, i64T, 2, "")
	hashFn.SetBlock(hb, lir.BlockRet, []ssa.ValueID{c2}, nil)

	// Intra-shard-only LinkOnceODR function referencing itself (never cross-shard).
	selfFn := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/linkonce.LocalSelf",
		Linkage: lir.LinkOnceODR,
		Vis:     lir.VisHidden,
		Sig:     lir.FuncSig{Results: []lir.TypeID{ptrT}},
	})
	sb := selfFn.AddBlock()
	selfAddr := selfFn.AddValue(sb, lir.OpSymAddr, ptrT, 0, "example.com/linkonce.LocalSelf")
	selfFn.SetBlock(sb, lir.BlockRet, []ssa.ValueID{selfAddr}, nil)

	// Co-located atomic pair (LocalPair, LocalPair$resume): LocalPair calls
	// LocalPair$resume strictly within the same shard, so LocalPair$resume stays LinkOnceODR.
	pairParent := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/linkonce.LocalPair",
		Linkage: lir.LinkExternal,
		Sig:     lir.FuncSig{Results: []lir.TypeID{i64T}},
	})
	pb := pairParent.AddBlock()
	pres := pairParent.AddValue(pb, lir.OpCall, i64T, 0, "example.com/linkonce.LocalPair$resume")
	pairParent.SetBlock(pb, lir.BlockRet, []ssa.ValueID{pres}, nil)

	pairResume := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/linkonce.LocalPair$resume",
		Linkage: lir.LinkOnceODR,
		Vis:     lir.VisHidden,
		Sig:     lir.FuncSig{Results: []lir.TypeID{i64T}},
	})
	rb := pairResume.AddBlock()
	c3 := pairResume.AddValue(rb, lir.OpConstInt, i64T, 3, "")
	pairResume.SetBlock(rb, lir.BlockRet, []ssa.ValueID{c3}, nil)

	for i := range 8 {
		f := cgu.AddFunc(lir.FuncSpec{
			Sym:     fmt.Sprintf("example.com/linkonce.Fn%d", i),
			Linkage: lir.LinkExternal,
			Sig:     lir.FuncSig{Results: []lir.TypeID{ptrT}},
		})
		b := f.AddBlock()
		p := f.AddValue(b, lir.OpSymAddr, ptrT, 0, "rtti.type.chan.test")
		_ = f.AddValue(b, lir.OpSymAddr, ptrT, 0, "rtti.type.hidden.test")
		_ = f.AddValue(b, lir.OpCall, i64T, 0, "rtti.eq.chan.test")
		_ = f.AddValue(b, lir.OpCall, i64T, 0, "rtti.hash.default.test")
		f.SetBlock(b, lir.BlockRet, []ssa.ValueID{p}, nil)
	}

	opts := lir.ShardOptions{
		TargetShardWeight: 1,
		SoloFuncWeight:    1000,
		MinFuncsToShard:   2,
		FixedBuckets:      2,
	}
	shards, err := lir.ShardCGU(cgu, opts)
	if err != nil {
		t.Fatalf("ShardCGU: %v", err)
	}
	if err := verifyShardPartitionIndependently(cgu, shards, 64); err != nil {
		t.Fatalf("verifyShardPartitionIndependently: %v", err)
	}

	var (
		sawPromotedDefaultGlobal bool
		sawPromotedHiddenGlobal  bool
		sawIntraShardGlobal      bool
		sawUnrefGlobal           bool
		sawPromotedHiddenFunc    bool
		sawPromotedDefaultFunc   bool
		sawEqDeclInData          bool
		sawEqDeclInCode          bool
		sawHashDecl              bool
		sawLocalSelf             bool
		sawLocalPairResume       bool
	)
	for _, sc := range shards {
		isDataShard := false
		for _, g := range sc.Globals {
			switch g.Sym {
			case "rtti.type.chan.test":
				isDataShard = true
				sawPromotedDefaultGlobal = true
				if g.Linkage != lir.LinkWeakODR {
					t.Fatalf("cross-shard LinkOnceODR global %q linkage = %v, want LinkWeakODR", g.Sym, g.Linkage)
				}
				// Contract: promoting LinkOnceODR to LinkWeakODR must preserve source visibility.
				if g.Vis != lir.VisDefault {
					t.Fatalf("cross-shard LinkOnceODR global %q vis = %v, want preserved VisDefault", g.Sym, g.Vis)
				}
			case "rtti.type.hidden.test":
				sawPromotedHiddenGlobal = true
				if g.Linkage != lir.LinkWeakODR {
					t.Fatalf("cross-shard LinkOnceODR global %q linkage = %v, want LinkWeakODR", g.Sym, g.Linkage)
				}
				if g.Vis != lir.VisHidden {
					t.Fatalf("cross-shard LinkOnceODR global %q vis = %v, want preserved VisHidden", g.Sym, g.Vis)
				}
			case "rtti.type.chan.elem":
				sawIntraShardGlobal = true
				if g.Linkage != lir.LinkOnceODR {
					t.Fatalf("intra-shard-only LinkOnceODR global %q linkage = %v, want LinkOnceODR", g.Sym, g.Linkage)
				}
			case "rtti.type.unused.local":
				sawUnrefGlobal = true
				if g.Linkage != lir.LinkOnceODR {
					t.Fatalf("unreferenced LinkOnceODR global %q linkage = %v, want LinkOnceODR", g.Sym, g.Linkage)
				}
			}
		}
		for _, f := range sc.Funcs {
			switch f.Spec.Sym {
			case "rtti.eq.chan.test":
				if f.NumBlocks() > 0 {
					sawPromotedHiddenFunc = true
					if f.Spec.Linkage != lir.LinkWeakODR {
						t.Fatalf("cross-shard LinkOnceODR func def %q linkage = %v, want LinkWeakODR", f.Spec.Sym, f.Spec.Linkage)
					}
					// Contract: promoting LinkOnceODR to LinkWeakODR preserves source VisHidden.
					if f.Spec.Vis != lir.VisHidden {
						t.Fatalf("cross-shard LinkOnceODR func def %q vis = %v, want preserved VisHidden", f.Spec.Sym, f.Spec.Vis)
					}
				} else {
					if isDataShard {
						sawEqDeclInData = true
					} else {
						sawEqDeclInCode = true
					}
					if f.Spec.Linkage != lir.LinkExternal {
						t.Fatalf("cross-shard LinkOnceODR func decl %q in %q linkage = %v, want LinkExternal (not extern_weak)", f.Spec.Sym, sc.ID, f.Spec.Linkage)
					}
					if f.Spec.Vis != lir.VisHidden {
						t.Fatalf("cross-shard LinkOnceODR func decl %q in %q vis = %v, want preserved VisHidden", f.Spec.Sym, sc.ID, f.Spec.Vis)
					}
				}
			case "rtti.hash.default.test":
				if f.NumBlocks() > 0 {
					sawPromotedDefaultFunc = true
					if f.Spec.Linkage != lir.LinkWeakODR {
						t.Fatalf("cross-shard LinkOnceODR func def %q linkage = %v, want LinkWeakODR", f.Spec.Sym, f.Spec.Linkage)
					}
					// Contract: promoting LinkOnceODR to LinkWeakODR preserves source VisDefault.
					if f.Spec.Vis != lir.VisDefault {
						t.Fatalf("cross-shard LinkOnceODR func def %q vis = %v, want preserved VisDefault", f.Spec.Sym, f.Spec.Vis)
					}
				} else {
					sawHashDecl = true
					if f.Spec.Linkage != lir.LinkExternal {
						t.Fatalf("cross-shard LinkOnceODR func decl %q in %q linkage = %v, want LinkExternal (not extern_weak)", f.Spec.Sym, sc.ID, f.Spec.Linkage)
					}
					if f.Spec.Vis != lir.VisDefault {
						t.Fatalf("cross-shard LinkOnceODR func decl %q in %q vis = %v, want preserved VisDefault", f.Spec.Sym, sc.ID, f.Spec.Vis)
					}
				}
			case "example.com/linkonce.LocalSelf":
				if f.NumBlocks() == 0 {
					t.Fatalf("intra-shard-only func %q unexpectedly declared in %q", f.Spec.Sym, sc.ID)
				}
				sawLocalSelf = true
				if f.Spec.Linkage != lir.LinkOnceODR {
					t.Fatalf("intra-shard-only LinkOnceODR func %q linkage = %v, want LinkOnceODR", f.Spec.Sym, f.Spec.Linkage)
				}
			case "example.com/linkonce.LocalPair$resume":
				if f.NumBlocks() == 0 {
					t.Fatalf("intra-shard-only func %q unexpectedly declared in %q", f.Spec.Sym, sc.ID)
				}
				sawLocalPairResume = true
				if f.Spec.Linkage != lir.LinkOnceODR {
					t.Fatalf("intra-shard-only LinkOnceODR func %q linkage = %v, want LinkOnceODR", f.Spec.Sym, f.Spec.Linkage)
				}
			}
		}
	}
	if !sawPromotedDefaultGlobal || !sawPromotedHiddenGlobal || !sawIntraShardGlobal || !sawUnrefGlobal ||
		!sawPromotedHiddenFunc || !sawPromotedDefaultFunc || !sawEqDeclInData || !sawEqDeclInCode ||
		!sawHashDecl || !sawLocalSelf || !sawLocalPairResume {
		t.Fatalf("missing checks: defaultGlobal=%v hiddenGlobal=%v intraGlobal=%v unrefGlobal=%v hiddenFunc=%v defaultFunc=%v eqDeclData=%v eqDeclCode=%v hashDecl=%v localSelf=%v localPairResume=%v",
			sawPromotedDefaultGlobal, sawPromotedHiddenGlobal, sawIntraShardGlobal, sawUnrefGlobal,
			sawPromotedHiddenFunc, sawPromotedDefaultFunc, sawEqDeclInData, sawEqDeclInCode,
			sawHashDecl, sawLocalSelf, sawLocalPairResume)
	}

	t.Run("Mutant_UnpromotedLinkOnceODRFuncRejected", func(t *testing.T) {
		mutShards, err := lir.ShardCGU(cgu, opts)
		if err != nil {
			t.Fatalf("ShardCGU: %v", err)
		}
		for _, sc := range mutShards {
			if f := sc.Func("rtti.eq.chan.test"); f != nil && f.NumBlocks() > 0 {
				f.Spec.Linkage = lir.LinkOnceODR
				sc.Hash = sc.ComputeHash()
			}
		}
		if err := verifyShardPartitionIndependently(cgu, mutShards, 64); err == nil {
			t.Fatal("verifier failed to reject unpromoted LinkOnceODR cross-shard callee")
		}
	})

	t.Run("Mutant_UnpromotedLinkOnceODRGlobalRejected", func(t *testing.T) {
		mutShards, err := lir.ShardCGU(cgu, opts)
		if err != nil {
			t.Fatalf("ShardCGU: %v", err)
		}
		for _, sc := range mutShards {
			for i := range sc.Globals {
				if sc.Globals[i].Sym == "rtti.type.chan.test" {
					sc.Globals[i].Linkage = lir.LinkOnceODR
					sc.Hash = sc.ComputeHash()
				}
			}
		}
		if err := verifyShardPartitionIndependently(cgu, mutShards, 64); err == nil {
			t.Fatal("verifier failed to reject unpromoted LinkOnceODR cross-shard global")
		}
	})
}
