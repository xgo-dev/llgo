package lir_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// TestShardCGU_CrossShardLinkOnceODRPromotesToWeak verifies that LinkOnceODR
// globals (such as RTTI descriptors placed in #data) and LinkOnceODR functions
// (such as synthesized rtti.eq.* helpers) referenced from another shard are
// promoted to LinkWeak on definitions so LLVM -O2 GlobalDCE cannot discard them,
// while cross-shard declarations use LinkExternal (never extern_weak).
func TestShardCGU_CrossShardLinkOnceODRPromotesToWeak(t *testing.T) {
	cgu := lir.NewCGU("example.com/linkonce", 8)
	ptrT := cgu.AddType(lir.PhysPtr, 8, 8)
	i64T := cgu.AddType(lir.PhysI64, 8, 8)

	// RTTI descriptor in #data referencing a LinkOnceODR eq helper defined in a code shard.
	cgu.Globals = append(cgu.Globals,
		lir.Global{
			Sym:     "rtti.type.chan.test",
			TypeID:  ptrT,
			Linkage: lir.LinkOnceODR,
			Vis:     lir.VisDefault,
			Const:   true,
			Align:   8,
			Data:    make([]byte, 8),
			Relocs:  []lir.Reloc{{Offset: 0, Sym: "rtti.eq.chan.test", Kind: lir.RelocAbsPtr}},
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

	// LinkOnceODR helper referenced via #data reloc (and also across buckets).
	eqFn := cgu.AddFunc(lir.FuncSpec{
		Sym:     "rtti.eq.chan.test",
		Linkage: lir.LinkOnceODR,
		Vis:     lir.VisHidden,
		Sig:     lir.FuncSig{Results: []lir.TypeID{i64T}},
	})
	eb := eqFn.AddBlock()
	c1 := eqFn.AddValue(eb, lir.OpConstInt, i64T, 1, "")
	eqFn.SetBlock(eb, lir.BlockRet, []ssa.ValueID{c1}, nil)

	for i := range 8 {
		f := cgu.AddFunc(lir.FuncSpec{
			Sym:     fmt.Sprintf("example.com/linkonce.Fn%d", i),
			Linkage: lir.LinkExternal,
			Sig:     lir.FuncSig{Results: []lir.TypeID{ptrT}},
		})
		b := f.AddBlock()
		p := f.AddValue(b, lir.OpSymAddr, ptrT, 0, "rtti.type.chan.test")
		_ = f.AddValue(b, lir.OpCall, i64T, 0, "rtti.eq.chan.test")
		f.SetBlock(b, lir.BlockRet, []ssa.ValueID{p}, nil)
	}

	shards, err := lir.ShardCGU(cgu, lir.ShardOptions{
		TargetShardWeight: 1,
		SoloFuncWeight:    1000,
		MinFuncsToShard:   2,
		FixedBuckets:      2,
	})
	if err != nil {
		t.Fatalf("ShardCGU: %v", err)
	}
	if err := verifyShardPartitionIndependently(cgu, shards, 64); err != nil {
		t.Fatalf("verifyShardPartitionIndependently: %v", err)
	}

	var sawPromotedGlobal, sawUnrefGlobal, sawPromotedFunc, sawExternalDecl bool
	for _, sc := range shards {
		for _, g := range sc.Globals {
			switch g.Sym {
			case "rtti.type.chan.test":
				sawPromotedGlobal = true
				if g.Linkage != lir.LinkWeak {
					t.Fatalf("cross-shard LinkOnceODR global %q linkage = %v, want LinkWeak", g.Sym, g.Linkage)
				}
			case "rtti.type.unused.local":
				sawUnrefGlobal = true
				if g.Linkage != lir.LinkOnceODR {
					t.Fatalf("unreferenced LinkOnceODR global %q linkage = %v, want LinkOnceODR", g.Sym, g.Linkage)
				}
			}
		}
		for _, f := range sc.Funcs {
			if f.Spec.Sym != "rtti.eq.chan.test" {
				continue
			}
			if f.NumBlocks() > 0 {
				sawPromotedFunc = true
				if f.Spec.Linkage != lir.LinkWeak {
					t.Fatalf("cross-shard LinkOnceODR func def %q linkage = %v, want LinkWeak", f.Spec.Sym, f.Spec.Linkage)
				}
				if f.Spec.Vis != lir.VisHidden {
					t.Fatalf("cross-shard LinkOnceODR func def %q vis = %v, want VisHidden", f.Spec.Sym, f.Spec.Vis)
				}
			} else if !strings.HasSuffix(sc.ID, "#data") {
				sawExternalDecl = true
				if f.Spec.Linkage != lir.LinkExternal {
					t.Fatalf("cross-shard LinkOnceODR func decl %q in %q linkage = %v, want LinkExternal (not extern_weak)", f.Spec.Sym, sc.ID, f.Spec.Linkage)
				}
			}
		}
	}
	if !sawPromotedGlobal || !sawUnrefGlobal || !sawPromotedFunc || !sawExternalDecl {
		t.Fatalf("missing checks: promotedGlobal=%v unrefGlobal=%v promotedFunc=%v extDecl=%v",
			sawPromotedGlobal, sawUnrefGlobal, sawPromotedFunc, sawExternalDecl)
	}
}
