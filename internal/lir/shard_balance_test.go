package lir_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func TestFuncWeightInvokeAndLoopComplexity(t *testing.T) {
	if lir.FuncWeight(nil) != 0 {
		t.Fatal("nil FuncWeight must be 0")
	}
	if lir.ShardWeight(nil) != 0 {
		t.Fatal("nil ShardWeight must be 0")
	}

	cgu := lir.NewCGU("example.com/weight", 8)
	voidT := cgu.AddType(lir.PhysVoid, 0, 1)
	i1 := cgu.AddType(lir.PhysI1, 1, 1)
	i64 := cgu.AddType(lir.PhysI64, 8, 8)
	ptrT := cgu.AddType(lir.PhysPtr, 8, 8)

	// Declaration has weight 0.
	decl := cgu.AddFunc(lir.FuncSpec{Sym: "ext.MayThrow"})
	if w := lir.FuncWeight(decl); w != 0 {
		t.Fatalf("decl FuncWeight = %d, want 0", w)
	}

	// Straight-line function with 2 values and 1 block.
	plain := cgu.AddFunc(lir.FuncSpec{
		Sym: "example.com/weight.Plain",
		Sig: lir.FuncSig{Params: []lir.ParamSpec{{TypeID: i64}}, Results: []lir.TypeID{i64}},
	})
	pb := plain.AddBlock()
	pp := plain.AddValue(pb, lir.OpParam, i64, 0, "")
	plain.SetBlock(pb, lir.BlockRet, []ssa.ValueID{pp}, nil)
	wPlain := lir.FuncWeight(plain)
	if want := plain.NumValues() + plain.NumBlocks(); wPlain != want {
		t.Fatalf("Plain FuncWeight = %d, want %d", wPlain, want)
	}

	// Loop function with a back-edge must score higher than raw values + blocks.
	loopFn := cgu.AddFunc(lir.FuncSpec{
		Sym: "example.com/weight.Loop",
		Sig: lir.FuncSig{Params: []lir.ParamSpec{{TypeID: i1}}, Results: []lir.TypeID{i64}},
	})
	lb0 := loopFn.AddBlock()
	lb1 := loopFn.AddBlock()
	lb2 := loopFn.AddBlock()
	cond := loopFn.AddValue(lb0, lir.OpParam, i1, 0, "")
	loopFn.SetBlock(lb0, lir.BlockPlain, nil, []ssa.BlockID{lb1})
	loopFn.SetBlock(lb1, lir.BlockIf, []ssa.ValueID{cond}, []ssa.BlockID{lb1, lb2})
	z := loopFn.AddValue(lb2, lir.OpConstInt, i64, 0, "")
	loopFn.SetBlock(lb2, lir.BlockRet, []ssa.ValueID{z}, nil)
	wLoop := lir.FuncWeight(loopFn)
	if want := loopFn.NumValues() + loopFn.NumBlocks() + 4; wLoop != want {
		t.Fatalf("Loop FuncWeight = %d, want %d", wLoop, want)
	}

	// Invoke-heavy function must carry BlockInvoke penalty (+4 per invoke).
	invFn := cgu.AddFunc(lir.FuncSpec{
		Sym: "example.com/weight.Invoke",
	})
	ib0 := invFn.AddBlock()
	ibNorm := invFn.AddBlock()
	ibUnw := invFn.AddBlock()
	call := invFn.AddValue(ib0, lir.OpCall, voidT, 0, "ext.MayThrow")
	invFn.SetBlock(ib0, lir.BlockInvoke, []ssa.ValueID{call}, []ssa.BlockID{ibNorm, ibUnw})
	invFn.SetBlock(ibNorm, lir.BlockRet, nil, nil)
	_ = invFn.AddValue(ibUnw, lir.OpLandingPad, ptrT, 0, "runtime.eh")
	invFn.SetBlock(ibUnw, lir.BlockUnreachable, nil, nil)
	wInv := lir.FuncWeight(invFn)
	if want := invFn.NumValues() + invFn.NumBlocks() + 4; wInv != want {
		t.Fatalf("Invoke FuncWeight = %d, want %d", wInv, want)
	}

	if err := cgu.Verify(); err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if sw := lir.ShardWeight(cgu); sw != wPlain+wLoop+wInv {
		t.Fatalf("ShardWeight = %d, want %d", sw, wPlain+wLoop+wInv)
	}
}

func TestShardBalanceDefaultThresholdsIsolateMediumPackagesAndSoloUnits(t *testing.T) {
	cgu := lir.NewCGU("example.com/mediumpkg", 8)
	i64 := cgu.AddType(lir.PhysI64, 8, 8)

	// One heavy unit exceeding DefaultSoloFuncWeight with values alone.
	heavy := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/mediumpkg.HeavyParser",
		Linkage: lir.LinkExternal,
		Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: i64}}, Results: []lir.TypeID{i64}},
	})
	hb := heavy.AddBlock()
	acc := heavy.AddValue(hb, lir.OpParam, i64, 0, "")
	one := heavy.AddValue(hb, lir.OpConstInt, i64, 1, "")
	for range lir.DefaultSoloFuncWeight + 64 {
		acc = heavy.AddValue(hb, lir.OpIAdd, i64, 0, "", acc, one)
	}
	heavy.SetBlock(hb, lir.BlockRet, []ssa.ValueID{acc}, nil)

	// 320 ordinary functions with moderate weight (~200 each -> total > DefaultTargetShardWeight).
	for i := range 320 {
		f := cgu.AddFunc(lir.FuncSpec{
			Sym:     fmt.Sprintf("example.com/mediumpkg.Fn%03d", i),
			Linkage: lir.LinkExternal,
			Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: i64}}, Results: []lir.TypeID{i64}},
		})
		b := f.AddBlock()
		v := f.AddValue(b, lir.OpParam, i64, 0, "")
		c := f.AddValue(b, lir.OpConstInt, i64, int64(i+1), "")
		for range 200 {
			v = f.AddValue(b, lir.OpIAdd, i64, 0, "", v, c)
		}
		f.SetBlock(b, lir.BlockRet, []ssa.ValueID{v}, nil)
	}

	shards, err := lir.ShardCGU(cgu, lir.ShardOptions{})
	if err != nil {
		t.Fatalf("ShardCGU(default opts): %v", err)
	}
	if err := verifyShardPartitionIndependently(cgu, shards, 64); err != nil {
		t.Fatalf("verifyShardPartitionIndependently: %v", err)
	}
	var sawSolo bool
	bucketCount := 0
	for _, sc := range shards {
		if sc.ID == "example.com/mediumpkg#solo.example.com/mediumpkg.HeavyParser" {
			sawSolo = true
		} else if strings.Contains(sc.ID, "#s") {
			bucketCount++
		}
	}
	if !sawSolo {
		t.Fatalf("expected HeavyParser to receive dedicated #solo shard under default options")
	}
	if bucketCount != 4 {
		t.Fatalf("expected 4 balanced buckets for 321 real units under default options, got %d", bucketCount)
	}

	// Parallel materialization determinism check.
	shards2, err := lir.ShardCGU(cgu, lir.ShardOptions{})
	if err != nil {
		t.Fatalf("ShardCGU(2): %v", err)
	}
	if len(shards2) != len(shards) {
		t.Fatalf("non-deterministic shard count: %d vs %d", len(shards2), len(shards))
	}
	for i := range shards {
		if shards[i].ID != shards2[i].ID || shards[i].Hash != shards2[i].Hash {
			t.Fatalf("non-deterministic shard[%d]: (%s,%x) vs (%s,%x)",
				i, shards[i].ID, shards[i].Hash, shards2[i].ID, shards2[i].Hash)
		}
	}
}

func TestShardBalanceGiantPackageMaxShards16(t *testing.T) {
	cgu := lir.NewCGU("example.com/giantpkg", 8)
	i64 := cgu.AddType(lir.PhysI64, 8, 8)
	for i := range 1300 {
		f := cgu.AddFunc(lir.FuncSpec{
			Sym:     fmt.Sprintf("example.com/giantpkg.Fn%04d", i),
			Linkage: lir.LinkExternal,
			Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: i64}}, Results: []lir.TypeID{i64}},
		})
		b := f.AddBlock()
		v := f.AddValue(b, lir.OpParam, i64, 0, "")
		c := f.AddValue(b, lir.OpConstInt, i64, int64(i+1), "")
		for range 40 {
			v = f.AddValue(b, lir.OpIAdd, i64, 0, "", v, c)
		}
		f.SetBlock(b, lir.BlockRet, []ssa.ValueID{v}, nil)
	}
	cgu.Freeze()

	// Default options still cap at DefaultMaxShards=4.
	planDefault, err := lir.PlanShards(cgu, lir.ShardOptions{})
	if err != nil {
		t.Fatalf("PlanShards(default): %v", err)
	}
	if got := planDefault.NumShards(); got != lir.DefaultMaxShards {
		t.Fatalf("default NumShards = %d, want %d", got, lir.DefaultMaxShards)
	}

	// Giant-package options with MaxShards=16 and FixedBuckets=0 yield 16 buckets.
	planGiant, err := lir.PlanShards(cgu, lir.ShardOptions{MaxShards: 16})
	if err != nil {
		t.Fatalf("PlanShards(MaxShards=16): %v", err)
	}
	if got := planGiant.NumShards(); got != 16 {
		t.Fatalf("giant MaxShards=16 NumShards = %d, want 16", got)
	}

	// Weight-bounded micro-sharding scales past 16 buckets cleanly up to MaxShards=96.
	planMicro, err := lir.PlanShards(cgu, lir.ShardOptions{
		MaxShards:      96,
		MaxShardWeight: 1024,
	})
	if err != nil {
		t.Fatalf("PlanShards(MaxShards=96, MaxShardWeight=1024): %v", err)
	}
	if got := planMicro.NumShards(); got != 64 {
		t.Fatalf("weight-sized micro-shards = %d, want 64", got)
	}
}

func TestShardPlanSuperlinearScheduleWeightAndHeavyMidSizePkg(t *testing.T) {
	t.Run("solo_ranks_above_heavier_linear_bucket", func(t *testing.T) {
		cgu := lir.NewCGU("example.com/soloprio", 8)
		i64 := cgu.AddType(lir.PhysI64, 8, 8)

		// One solo function just over DefaultSoloFuncWeight (~26k linear weight).
		solo := cgu.AddFunc(lir.FuncSpec{
			Sym:     "example.com/soloprio.GiantSolo",
			Linkage: lir.LinkExternal,
			Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: i64}}, Results: []lir.TypeID{i64}},
		})
		sb := solo.AddBlock()
		sv := solo.AddValue(sb, lir.OpParam, i64, 0, "")
		sc := solo.AddValue(sb, lir.OpConstInt, i64, 1, "")
		for range lir.DefaultSoloFuncWeight + 1024 {
			sv = solo.AddValue(sb, lir.OpIAdd, i64, 0, "", sv, sc)
		}
		solo.SetBlock(sb, lir.BlockRet, []ssa.ValueID{sv}, nil)

		// Many small functions totaling ~160k linear weight across 2 buckets
		// (~80k linear weight per bucket, >3x the solo linear weight).
		for i := range 260 {
			f := cgu.AddFunc(lir.FuncSpec{
				Sym:     fmt.Sprintf("example.com/soloprio.Small%03d", i),
				Linkage: lir.LinkExternal,
				Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: i64}}, Results: []lir.TypeID{i64}},
			})
			b := f.AddBlock()
			v := f.AddValue(b, lir.OpParam, i64, 0, "")
			c := f.AddValue(b, lir.OpConstInt, i64, int64(i+1), "")
			for range 600 {
				v = f.AddValue(b, lir.OpIAdd, i64, 0, "", v, c)
			}
			f.SetBlock(b, lir.BlockRet, []ssa.ValueID{v}, nil)
		}
		cgu.Freeze()

		plan, err := lir.PlanShards(cgu, lir.ShardOptions{})
		if err != nil {
			t.Fatalf("PlanShards: %v", err)
		}
		soloIdx, maxBucketIdx := -1, -1
		for i := range plan.NumShards() {
			e := plan.Entry(i)
			switch e.Kind {
			case lir.ShardSolo:
				soloIdx = i
			case lir.ShardBucket:
				if maxBucketIdx < 0 || plan.Weight(i) > plan.Weight(maxBucketIdx) {
					maxBucketIdx = i
				}
			}
		}
		if soloIdx < 0 || maxBucketIdx < 0 {
			t.Fatalf("expected both solo and bucket shards, got %d shards", plan.NumShards())
		}
		if plan.Weight(maxBucketIdx) <= plan.Weight(soloIdx) {
			t.Fatalf("test setup expected linear bucket weight (%d) > solo weight (%d)", plan.Weight(maxBucketIdx), plan.Weight(soloIdx))
		}
		if plan.ScheduleWeight(soloIdx) <= plan.ScheduleWeight(maxBucketIdx) {
			t.Fatalf("expected solo ScheduleWeight (%d) > bucket ScheduleWeight (%d)", plan.ScheduleWeight(soloIdx), plan.ScheduleWeight(maxBucketIdx))
		}
	})

	t.Run("heavy_midsize_package_shards_under_defaults", func(t *testing.T) {
		cgu := lir.NewCGU("example.com/midheavy", 8)
		i64 := cgu.AddType(lir.PhysI64, 8, 8)
		// 40 units (< DefaultMinFuncsToShard=220) with 6 heavy functions (~3000 values
		// each) and 34 small helpers -> ~26k total linear weight.
		for i := range 40 {
			f := cgu.AddFunc(lir.FuncSpec{
				Sym:     fmt.Sprintf("example.com/midheavy.Op%02d", i),
				Linkage: lir.LinkExternal,
				Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: i64}}, Results: []lir.TypeID{i64}},
			})
			b := f.AddBlock()
			v := f.AddValue(b, lir.OpParam, i64, 0, "")
			c := f.AddValue(b, lir.OpConstInt, i64, int64(i+1), "")
			ops := 250
			if i < 6 {
				ops = 3200
			}
			for range ops {
				v = f.AddValue(b, lir.OpIAdd, i64, 0, "", v, c)
			}
			f.SetBlock(b, lir.BlockRet, []ssa.ValueID{v}, nil)
		}
		cgu.Freeze()

		plan, err := lir.PlanShards(cgu, lir.ShardOptions{})
		if err != nil {
			t.Fatalf("PlanShards(midheavy): %v", err)
		}
		if plan.IsBypass() || plan.NumShards() < 2 {
			t.Fatalf("expected heavy mid-size package to shard under defaults, got bypass=%v numShards=%d", plan.IsBypass(), plan.NumShards())
		}
	})
}
