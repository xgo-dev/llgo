package lir_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func TestShardCGU_FuncValStaysLocalLinkOnceODRUnnamedAddr(t *testing.T) {
	cgu := lir.NewCGU("example.com/fvalshard", 8)
	ptrT := cgu.AddType(lir.PhysPtr, 8, 8)
	i64T := cgu.AddType(lir.PhysI64, 8, 8)

	// Two LinkOnceODR + VisHidden + Const + UnnamedAddr $fval globals:
	// - targetA$fval referenced across MULTIPLE code shards (must localize into each
	//   referencing shard as LinkOnceODR + VisHidden + Const + UnnamedAddr, NEVER in #data
	//   and NEVER promoted to LinkWeakODR).
	// - targetB$fval referenced by BOTH a code shard AND a #data table (must localize
	//   into both the code shard and #data, keeping LinkOnceODR + UnnamedAddr).
	// - deadC$fval unreferenced anywhere (dropped cleanly from all shards).
	cgu.Globals = append(cgu.Globals,
		lir.Global{
			Sym:         "example.com/fvalshard.targetA$fval",
			TypeID:      ptrT,
			Linkage:     lir.LinkOnceODR,
			Vis:         lir.VisHidden,
			Const:       true,
			UnnamedAddr: true,
			Align:       8,
			Data:        make([]byte, 8),
			Relocs:      []lir.Reloc{{Offset: 0, Sym: "example.com/fvalshard.targetA", Kind: lir.RelocAbsPtr}},
		},
		lir.Global{
			Sym:         "example.com/fvalshard.targetB$fval",
			TypeID:      ptrT,
			Linkage:     lir.LinkOnceODR,
			Vis:         lir.VisHidden,
			Const:       true,
			UnnamedAddr: true,
			Align:       8,
			Data:        make([]byte, 8),
			Relocs:      []lir.Reloc{{Offset: 0, Sym: "example.com/fvalshard.targetB", Kind: lir.RelocAbsPtr}},
		},
		lir.Global{
			Sym:         "example.com/fvalshard.deadC$fval",
			TypeID:      ptrT,
			Linkage:     lir.LinkOnceODR,
			Vis:         lir.VisHidden,
			Const:       true,
			UnnamedAddr: true,
			Align:       8,
			Data:        make([]byte, 8),
			Relocs:      []lir.Reloc{{Offset: 0, Sym: "example.com/fvalshard.targetA", Kind: lir.RelocAbsPtr}},
		},
		lir.Global{
			Sym:     "example.com/fvalshard.LiveTable",
			TypeID:  ptrT,
			Linkage: lir.LinkExternal,
			Vis:     lir.VisHidden,
			Align:   8,
			Data:    make([]byte, 8),
			Relocs:  []lir.Reloc{{Offset: 0, Sym: "example.com/fvalshard.targetB$fval", Kind: lir.RelocAbsPtr}},
		},
	)

	// targetA is LinkInternal (must promote to LinkExternal + VisHidden when
	// targetA$fval is replicated into another code shard).
	for _, sym := range []string{"example.com/fvalshard.targetA", "example.com/fvalshard.targetB"} {
		fn := cgu.AddFunc(lir.FuncSpec{
			Sym:     sym,
			Linkage: lir.LinkInternal,
			Vis:     lir.VisHidden,
			Sig:     lir.FuncSig{Results: []lir.TypeID{i64T}},
		})
		b := fn.AddBlock()
		c := fn.AddValue(b, lir.OpConstInt, i64T, 7, "")
		fn.SetBlock(b, lir.BlockRet, []ssa.ValueID{c}, nil)
	}

	// 12 ordinary functions spread across 2 buckets all referencing targetA$fval (and Fn00 references targetB$fval).
	for i := range 12 {
		fn := cgu.AddFunc(lir.FuncSpec{
			Sym:     fmt.Sprintf("example.com/fvalshard.Fn%02d", i),
			Linkage: lir.LinkExternal,
			Sig:     lir.FuncSig{Results: []lir.TypeID{ptrT}},
		})
		b := fn.AddBlock()
		p := fn.AddValue(b, lir.OpSymAddr, ptrT, 0, "example.com/fvalshard.targetA$fval")
		if i == 0 {
			_ = fn.AddValue(b, lir.OpSymAddr, ptrT, 0, "example.com/fvalshard.targetB$fval")
		}
		fn.SetBlock(b, lir.BlockRet, []ssa.ValueID{p}, nil)
	}

	// Verify UnnamedAddr participates in ComputeHash().
	hWith := cgu.ComputeHash()
	cgu.Globals[0].UnnamedAddr = false
	hWithout := cgu.ComputeHash()
	cgu.Globals[0].UnnamedAddr = true
	if hWith == hWithout {
		t.Fatal("CGU.ComputeHash() must distinguish Global.UnnamedAddr")
	}

	opts := lir.ShardOptions{
		TargetShardWeight:  1,
		SoloFuncWeight:     1000,
		MinFuncsToShard:    2,
		FixedBuckets:       2,
		MinDataShardWeight: 1,
	}
	shards, err := lir.ShardCGU(cgu, opts)
	if err != nil {
		t.Fatalf("ShardCGU: %v", err)
	}
	if err := verifyShardPartitionIndependently(cgu, shards, 64); err != nil {
		t.Fatalf("verifyShardPartitionIndependently: %v", err)
	}

	var targetACopies, targetBCopies, dataTargetACopies, deadCCopies int
	for _, sc := range shards {
		isData := strings.HasSuffix(sc.ID, "#data")
		for _, g := range sc.Globals {
			switch g.Sym {
			case "example.com/fvalshard.targetA$fval":
				if isData {
					dataTargetACopies++
				}
				targetACopies++
				if g.Linkage != lir.LinkOnceODR || g.Vis != lir.VisHidden || !g.Const || !g.UnnamedAddr {
					t.Fatalf("shard %q targetA$fval must keep LinkOnceODR+VisHidden+Const+UnnamedAddr, got %+v", sc.ID, g)
				}
			case "example.com/fvalshard.targetB$fval":
				targetBCopies++
				if g.Linkage != lir.LinkOnceODR || g.Vis != lir.VisHidden || !g.Const || !g.UnnamedAddr {
					t.Fatalf("shard %q targetB$fval must keep LinkOnceODR+VisHidden+Const+UnnamedAddr, got %+v", sc.ID, g)
				}
			case "example.com/fvalshard.deadC$fval":
				deadCCopies++
			}
		}
	}
	if dataTargetACopies != 0 {
		t.Fatalf("targetA$fval must NOT be placed in #data when #data does not reference it, got %d copies", dataTargetACopies)
	}
	if targetACopies < 2 {
		t.Fatalf("expected targetA$fval localized in >= 2 referencing code shards, got %d", targetACopies)
	}
	if targetBCopies != 2 {
		t.Fatalf("expected targetB$fval localized in 1 code shard + #data = 2 copies, got %d", targetBCopies)
	}
	if deadCCopies != 0 {
		t.Fatalf("unreferenced deadC$fval must be omitted from all shards, got %d copies", deadCCopies)
	}

	// Negative mutants for replicated LinkOnceODR+Const+UnnamedAddr globals.
	t.Run("Mutant_PromotedReplicatedFValRejected", func(t *testing.T) {
		mut, err := lir.ShardCGU(cgu, opts)
		if err != nil {
			t.Fatal(err)
		}
		for _, sc := range mut {
			for i := range sc.Globals {
				if sc.Globals[i].Sym == "example.com/fvalshard.targetA$fval" {
					sc.Globals[i].Linkage = lir.LinkWeakODR
					sc.Hash = sc.ComputeHash()
				}
			}
		}
		if err := verifyShardPartitionIndependently(cgu, mut, 64); err == nil {
			t.Fatal("verifier failed to reject replicated $fval promoted to LinkWeakODR")
		}
	})

	t.Run("Mutant_MissingLocalReplicatedFValRejected", func(t *testing.T) {
		mut, err := lir.ShardCGU(cgu, opts)
		if err != nil {
			t.Fatal(err)
		}
		removed := false
		for _, sc := range mut {
			for i := range sc.Globals {
				if sc.Globals[i].Sym == "example.com/fvalshard.targetA$fval" {
					sc.Globals = append(sc.Globals[:i], sc.Globals[i+1:]...)
					sc.Hash = sc.ComputeHash()
					removed = true
					break
				}
			}
			if removed {
				break
			}
		}
		if err := verifyShardPartitionIndependently(cgu, mut, 64); err == nil {
			t.Fatal("verifier failed to reject shard referencing replicated $fval without local copy")
		}
	})

	t.Run("Mutant_MutatedReplicatedFValRelocRejected", func(t *testing.T) {
		mut, err := lir.ShardCGU(cgu, opts)
		if err != nil {
			t.Fatal(err)
		}
		for _, sc := range mut {
			for i := range sc.Globals {
				if sc.Globals[i].Sym == "example.com/fvalshard.targetA$fval" {
					sc.Globals[i].Relocs[0].Sym = "example.com/fvalshard.targetB"
					sc.Hash = sc.ComputeHash()
					break
				}
			}
		}
		if err := verifyShardPartitionIndependently(cgu, mut, 64); err == nil {
			t.Fatal("verifier failed to reject mutated replicated $fval reloc")
		}
	})
}
