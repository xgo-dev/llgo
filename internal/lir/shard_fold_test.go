package lir_test

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func TestShardPlan_FoldSmallDataIntoFirstBucket(t *testing.T) {
	cgu := buildRichDebugMultiShardCGU(100, 1, false, 0)
	if err := cgu.VerifyAndFreeze(); err != nil {
		t.Fatalf("VerifyAndFreeze: %v", err)
	}
	opts := lir.ShardOptions{
		TargetShardWeight:  40,
		SoloFuncWeight:     100,
		MaxShards:          4,
		MinFuncsToShard:    4,
		FixedBuckets:       3,
		MinDataShardWeight: lir.DefaultMinDataShardWeight,
	}
	plan := verifyLazyPlanMatchesEager(t, cgu, opts)
	// Expected: 1 solo + 3 buckets (no separate #data shard).
	if plan.NumShards() != 4 {
		t.Fatalf("folded shard count = %d, want 4 (1 solo + 3 buckets)", plan.NumShards())
	}
	for i := range plan.NumShards() {
		if strings.HasSuffix(plan.ShardID(i), "#data") {
			t.Fatalf("unexpected dedicated #data shard %q when dataWeight < MinDataShardWeight", plan.ShardID(i))
		}
	}
	// Shared globals must reside in the first ShardBucket (#s0), not #solo.
	var bucket0Globals int
	for i := range plan.NumShards() {
		e := plan.Entry(i)
		if e.Kind == lir.ShardSolo && e.NumGlobals() != 0 {
			t.Fatalf("solo shard %q unexpectedly absorbed folded shared globals (%d)", e.ID, e.NumGlobals())
		}
		if e.Kind == lir.ShardBucket && e.Bucket == 0 {
			bucket0Globals = e.NumGlobals()
		}
	}
	if bucket0Globals < 2 {
		t.Fatalf("expected folded shared globals in bucket 0, got %d", bucket0Globals)
	}
}

func TestShardPlan_SingleSoloWithSmallDataBypasses(t *testing.T) {
	cgu := lir.NewCGU("example.com/solodata", 8)
	i64 := cgu.AddType(lir.PhysI64, 8, 8)
	cgu.Globals = append(cgu.Globals, lir.Global{
		Sym:     "example.com/solodata.GlobalVar",
		TypeID:  i64,
		Linkage: lir.LinkExternal,
		Align:   8,
		Data:    make([]byte, 8),
	})
	sf := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/solodata.Big",
		Linkage: lir.LinkExternal,
		Sig:     lir.FuncSig{Results: []lir.TypeID{i64}},
	})
	sb := sf.AddBlock()
	sv := sf.AddValue(sb, lir.OpConstInt, i64, 42, "")
	sf.SetBlock(sb, lir.BlockRet, []ssa.ValueID{sv}, nil)
	if err := cgu.VerifyAndFreeze(); err != nil {
		t.Fatalf("VerifyAndFreeze: %v", err)
	}

	plan, err := lir.PlanShards(cgu, lir.ShardOptions{
		SoloFuncWeight:     1,
		MinFuncsToShard:    1,
		FixedBuckets:       2,
		MinDataShardWeight: lir.DefaultMinDataShardWeight,
	})
	if err != nil {
		t.Fatalf("PlanShards: %v", err)
	}
	if !plan.IsBypass() || plan.NumShards() != 1 {
		t.Fatalf("expected single solo + small globals to bypass zero-copy, got bypass=%v n=%d", plan.IsBypass(), plan.NumShards())
	}
	sc, err := lir.MaterializeShard(plan, 0)
	if err != nil || sc != cgu {
		t.Fatalf("MaterializeShard bypass mismatch: sc==cgu=%v err=%v", sc == cgu, err)
	}
}

func TestLIRVerifyModeGating(t *testing.T) {
	if !lir.VerifyEnabled() {
		t.Fatal("VerifyEnabled() must default to true during go test")
	}

	// Simulate production default (verifier gated off).
	lir.SetVerifyModeForTest(-1)
	defer lir.SetVerifyModeForTest(0)

	if lir.VerifyEnabled() {
		t.Fatal("VerifyEnabled() should be false when overridden off")
	}

	cgu := buildSampleValidCGU("example.com/fastfreeze")
	before := lir.SnapshotVerifyStats()
	if err := cgu.VerifyAndFreeze(); err != nil {
		t.Fatalf("VerifyAndFreeze(fast): %v", err)
	}
	after := lir.SnapshotVerifyStats()
	if after.CGUsVerified-before.CGUsVerified != 0 {
		t.Fatalf("fast VerifyAndFreeze ran Verify (delta=%d, want 0)", after.CGUsVerified-before.CGUsVerified)
	}
	if !cgu.IsFrozen() || cgu.Hash == ([32]byte{}) || cgu.Hash != cgu.ComputeHash() {
		t.Fatal("fast VerifyAndFreeze must still compute canonical Hash and freeze CGU")
	}

	// Structural tamper on frozen CGU is still rejected in O(1) even in fast mode.
	cgu.Globals = append(cgu.Globals, lir.Global{Sym: "bad.tamper", TypeID: lir.TypeID(999)})
	if _, err := cgu.VerifyForRead(); err == nil {
		t.Fatal("VerifyForRead must reject tampered frozen CGU even when verifier is gated off")
	}

	// PushVerify overrides fast mode and re-enables full verification.
	lir.PushVerify()
	defer lir.PopVerify()
	if !lir.VerifyEnabled() {
		t.Fatal("PushVerify must force VerifyEnabled() == true")
	}
	bad := lir.NewCGU("example.com/badpush", 8)
	bad.Globals = append(bad.Globals, lir.Global{Sym: "bad.g", TypeID: lir.TypeID(99)})
	if err := bad.VerifyAndFreeze(); err == nil {
		t.Fatal("VerifyAndFreeze with PushVerify must reject invalid CGU")
	}
}
