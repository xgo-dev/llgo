package lir_test

import (
	"fmt"
	"testing"

	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// TestRuntimeAffinityShardingCoLocatesHotSubsystems verifies that PlanShards
// deterministically co-locates tightly co-called hot runtime subsystems
// (channels/select/rtMutex, scheduler/runq/coro, GC/alloc, netpoll/timers,
// maps/slices/strings) into affinity buckets while balancing remaining runtime
// functions across the remaining buckets and preserving exact L3 ContentHash
// parity and determinism.
func TestRuntimeAffinityShardingCoLocatesHotSubsystems(t *testing.T) {
	cgu := lir.NewCGU("runtime", 8)
	i64 := cgu.AddType(lir.PhysI64, 8, 8)

	addFn := func(sym string, k int64) {
		fn := cgu.AddFunc(lir.FuncSpec{
			Sym:     sym,
			Linkage: lir.LinkExternal,
			Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: i64}}, Results: []lir.TypeID{i64}},
		})
		b := fn.AddBlock()
		p := fn.AddValue(b, lir.OpParam, i64, 0, "")
		c := fn.AddValue(b, lir.OpConstInt, i64, k, "")
		s := fn.AddValue(b, lir.OpIAdd, i64, 0, "", p, c)
		fn.SetBlock(b, lir.BlockRet, []ssa.ValueID{s}, nil)
	}

	clusters := [][]string{
		{
			"runtime.chansend",
			"runtime.chansendTryLocked",
			"runtime.chanrecvGo",
			"runtime.chanrecvTryLocked",
			"runtime.chanCopyElem",
			"runtime.selectgo",
			"(*runtime.rtMutex).lock",
			"(*runtime.rtMutex).unlock",
			"(*runtime.waitq).enqueue",
			"(*runtime.waitq).dequeue",
		},
		{
			"runtime.goready",
			"runtime.goreadyMode",
			"runtime.pRunqPut",
			"runtime.pRunqGet",
			"runtime.rtStepG",
			"runtime.rtFindRunnableLocal",
			"runtime.rtCallResume",
			"runtime.newproc",
		},
		{
			"runtime.gcAlloc",
			"runtime.gcAllocNoScan",
			"runtime.gcShade",
			"runtime.gcShadeRangeWords",
			"runtime.gcSpanFindFreeRun",
			"runtime.coroPoolAlloc",
		},
		{
			"runtime.rtTimerNew",
			"runtime.rtTimerStop",
			"runtime.rtTimersPoll",
			"runtime.netpollPoll",
			"runtime.rtPollWait",
			"runtime.rtSysmonTick",
		},
		{
			"runtime.makemap",
			"runtime.mapaccess1_fast64",
			"runtime.growslice",
			"runtime.concatstrings",
			"runtime.memequal",
			"runtime.memhash",
		},
	}

	seq := int64(1)
	for _, group := range clusters {
		for _, sym := range group {
			addFn(sym, seq)
			seq++
		}
	}
	// Add misc runtime functions that should spread across remaining buckets 5..7.
	for i := range 36 {
		addFn(fmt.Sprintf("runtime.miscHelper%02d", i), seq)
		seq++
	}

	if err := cgu.VerifyAndFreeze(); err != nil {
		t.Fatalf("VerifyAndFreeze: %v", err)
	}

	opts := lir.ShardOptions{
		TargetShardWeight: 10,
		SoloFuncWeight:    10000,
		MinFuncsToShard:   8,
		MaxShards:         8,
		FixedBuckets:      8,
	}

	prevVerify := lir.VerifyMaterializedShardHash.Swap(true)
	defer lir.VerifyMaterializedShardHash.Store(prevVerify)

	plan1, err := lir.PlanShards(cgu, opts)
	if err != nil {
		t.Fatalf("PlanShards(1): %v", err)
	}
	plan2, err := lir.PlanShards(cgu, opts)
	if err != nil {
		t.Fatalf("PlanShards(2): %v", err)
	}
	if plan1.NumShards() != 8 || plan2.NumShards() != 8 {
		t.Fatalf("expected 8 balanced code shards, got %d / %d", plan1.NumShards(), plan2.NumShards())
	}

	symToShard := make(map[string]int)
	for i := range plan1.NumShards() {
		e1 := plan1.Entry(i)
		e2 := plan2.Entry(i)
		if e1.ID != e2.ID || e1.ContentHash != e2.ContentHash {
			t.Fatalf("non-deterministic shard[%d]: (%s,%x) vs (%s,%x)", i, e1.ID, e1.ContentHash[:8], e2.ID, e2.ContentHash[:8])
		}
		sc, merr := lir.MaterializeShard(plan1, i)
		if merr != nil {
			t.Fatalf("MaterializeShard(%d): %v", i, merr)
		}
		if sc.ComputeHash() != e1.ContentHash {
			t.Fatalf("shard %s hash mismatch", e1.ID)
		}
		for _, fn := range sc.Funcs {
			if fn.NumBlocks() > 0 {
				symToShard[fn.Spec.Sym] = e1.Bucket
			}
		}
	}

	// Verify every subsystem cluster lands in its own single shared bucket.
	seenBuckets := make(map[int]bool)
	for gi, group := range clusters {
		wantBucket, ok := symToShard[group[0]]
		if !ok {
			t.Fatalf("cluster[%d] missing symbol %s", gi, group[0])
		}
		if seenBuckets[wantBucket] {
			t.Fatalf("cluster[%d] collided onto bucket %d", gi, wantBucket)
		}
		seenBuckets[wantBucket] = true
		for _, sym := range group[1:] {
			if got := symToShard[sym]; got != wantBucket {
				t.Fatalf("symbol %s landed in bucket %d, want %d (co-located with %s)", sym, got, wantBucket, group[0])
			}
		}
	}

	// Verify misc runtime symbols populate buckets 5..7 rather than overloading buckets 0..4.
	miscBuckets := make(map[int]int)
	for i := range 36 {
		b := symToShard[fmt.Sprintf("runtime.miscHelper%02d", i)]
		if b < 5 || b > 7 {
			t.Fatalf("miscHelper%02d landed in hot affinity bucket %d, want 5..7", i, b)
		}
		miscBuckets[b]++
	}
	for b := 5; b <= 7; b++ {
		if miscBuckets[b] == 0 {
			t.Fatalf("expected misc runtime functions in bucket %d, got 0", b)
		}
	}
}
