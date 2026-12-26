package lir_test

import (
	"fmt"
	"runtime"
	"testing"

	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// buildHotEditBenchmarkCGU constructs a multi-shard frozen package CGU modeling
// a real medium Go package (1 giant solo function + 160 ordinary functions +
// globals + DWARF debug info) with 1 edited constant in Fn000.
func buildHotEditBenchmarkCGU(editConst int64) *lir.CGU {
	cgu := lir.NewCGU("example.com/hotedit", 8)
	i64 := cgu.AddType(lir.PhysI64, 8, 8)
	ptr := cgu.AddType(lir.PhysPtr, 8, 8)
	i8 := cgu.AddType(lir.PhysI8, 1, 1)
	blobT := cgu.AddArrayType(i8, 4096)
	fIdx := cgu.InternSrcFile("/src/hotedit/app.go")
	dtI64 := cgu.AddDebugType(lir.DebugType{
		Kind:       lir.DebugTypeBasic,
		Name:       "int64",
		SizeBytes:  8,
		AlignBytes: 8,
		Encoding:   lir.DWATESigned,
	})

	for g := range 16 {
		data := make([]byte, 4096)
		data[0] = byte(g + 1)
		cgu.Globals = append(cgu.Globals, lir.Global{
			Sym:     fmt.Sprintf("example.com/hotedit.Table%02d", g),
			TypeID:  blobT,
			Linkage: lir.LinkExternal,
			Const:   true,
			Align:   8,
			Data:    data,
		})
	}

	// Oversized solo unit (~2200 instructions).
	solo := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/hotedit.GiantEngine",
		Linkage: lir.LinkExternal,
		Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: i64}}, Results: []lir.TypeID{i64}},
	})
	sb := solo.AddBlock()
	sacc := solo.AddValue(sb, lir.OpParam, i64, 0, "")
	sone := solo.AddValue(sb, lir.OpConstInt, i64, 1, "")
	for range 2200 {
		sacc = solo.AddValue(sb, lir.OpIAdd, i64, 0, "", sacc, sone)
	}
	solo.SetBlock(sb, lir.BlockRet, []ssa.ValueID{sacc}, nil)

	subs := []lir.DebugSubprogram{
		{
			Sym:          "example.com/hotedit.GiantEngine",
			LinkageName:  "example.com/hotedit.GiantEngine",
			IsDefined:    true,
			Loc:          lir.SrcLoc{FileIdx: fIdx, Line: 10},
			Line:         10,
			RetDebugType: dtI64,
		},
	}

	// 160 ordinary functions (~120 instructions each).
	for i := range 160 {
		sym := fmt.Sprintf("example.com/hotedit.Fn%03d", i)
		fn := cgu.AddFunc(lir.FuncSpec{
			Sym:     sym,
			Linkage: lir.LinkExternal,
			Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: i64}}, Results: []lir.TypeID{i64}},
		})
		b := fn.AddBlock()
		acc := fn.AddValue(b, lir.OpParam, i64, 0, "")
		k := int64(i + 1)
		if i == 0 {
			k = editConst
		}
		step := fn.AddValue(b, lir.OpConstInt, i64, k, "")
		_ = fn.AddValue(b, lir.OpSymAddr, ptr, 0, fmt.Sprintf("example.com/hotedit.Table%02d", i%16))
		for range 120 {
			acc = fn.AddValue(b, lir.OpIAdd, i64, 0, "", acc, step)
		}
		fn.Value(acc).SetLoc(lir.SrcLoc{FileIdx: fIdx, Line: uint32(100 + i), Col: 2})
		fn.SetBlock(b, lir.BlockRet, []ssa.ValueID{acc}, nil)
		subs = append(subs, lir.DebugSubprogram{
			Sym:          sym,
			LinkageName:  sym,
			IsDefined:    true,
			Loc:          lir.SrcLoc{FileIdx: fIdx, Line: uint32(100 + i)},
			Line:         uint32(100 + i),
			RetDebugType: dtI64,
		})
	}
	cgu.Debug = &lir.DebugInfo{
		Producer:     "llgo-bench",
		UnitName:     cgu.ID,
		Triple:       "x86_64-unknown-linux-gnu",
		GOOS:         "linux",
		GOARCH:       "amd64",
		AddrSize:     8,
		DWARFVersion: 5,
		Files:        append([]string(nil), cgu.SrcFiles...),
		Types:        append([]lir.DebugType(nil), cgu.DebugTypes...),
		Subprograms:  subs,
	}
	cgu.Freeze()
	return cgu
}

// TestLazyShardPlanHotEditEmpiricalMetrics measures the exact reduction in:
//  1. LIR bytes allocated/copied,
//  2. functions materialized & verified, and
//  3. shards materialized/recompiled
//
// on a hot 1-line edit where 1 bucket misses L3 cache and all sibling shards hit.
func TestLazyShardPlanHotEditEmpiricalMetrics(t *testing.T) {
	opts := lir.ShardOptions{
		TargetShardWeight: 4096,
		SoloFuncWeight:    2000,
		MaxShards:         8,
		MinFuncsToShard:   16,
		FixedBuckets:      4,
	}
	cguBase := buildHotEditBenchmarkCGU(1)
	cguEdit := buildHotEditBenchmarkCGU(2)

	basePlan, err := lir.PlanShards(cguBase, opts)
	if err != nil {
		t.Fatalf("PlanShards(base): %v", err)
	}
	cachedHashes := make(map[[32]byte]bool, basePlan.NumShards())
	for i := range basePlan.NumShards() {
		cachedHashes[basePlan.ContentHash(i)] = true
	}

	// Measure EAGER path (ShardCGU materializes + verifies all shards before cache check).
	runtime.GC()
	var mBeforeEager, mAfterEager runtime.MemStats
	sBeforeEager := lir.SnapshotVerifyStats()
	runtime.ReadMemStats(&mBeforeEager)
	eagerShards, err := lir.ShardCGU(cguEdit, opts)
	if err != nil {
		t.Fatalf("ShardCGU: %v", err)
	}
	eagerMisses := 0
	for _, sc := range eagerShards {
		if !cachedHashes[sc.Hash] {
			eagerMisses++
		}
	}
	runtime.ReadMemStats(&mAfterEager)
	sAfterEager := lir.SnapshotVerifyStats()

	eagerBytes := mAfterEager.TotalAlloc - mBeforeEager.TotalAlloc
	eagerFuncsMat := sAfterEager.FuncsMaterialized - sBeforeEager.FuncsMaterialized
	eagerFuncsVer := sAfterEager.DefFuncsVerified - sBeforeEager.DefFuncsVerified
	eagerShardsMat := sAfterEager.ShardsMaterialized - sBeforeEager.ShardsMaterialized

	// Measure LAZY path (PlanShards -> L3 cache check -> MaterializeShard only on miss).
	runtime.GC()
	var mBeforeLazy, mAfterLazy runtime.MemStats
	sBeforeLazy := lir.SnapshotVerifyStats()
	runtime.ReadMemStats(&mBeforeLazy)
	lazyPlan, err := lir.PlanShards(cguEdit, opts)
	if err != nil {
		t.Fatalf("PlanShards(edit): %v", err)
	}
	lazyMisses := 0
	for i := range lazyPlan.NumShards() {
		if !cachedHashes[lazyPlan.ContentHash(i)] {
			if _, err := lir.MaterializeShard(lazyPlan, i); err != nil {
				t.Fatalf("MaterializeShard(%d): %v", i, err)
			}
			lazyMisses++
		}
	}
	runtime.ReadMemStats(&mAfterLazy)
	sAfterLazy := lir.SnapshotVerifyStats()

	lazyBytes := mAfterLazy.TotalAlloc - mBeforeLazy.TotalAlloc
	lazyFuncsMat := sAfterLazy.FuncsMaterialized - sBeforeLazy.FuncsMaterialized
	lazyFuncsVer := sAfterLazy.DefFuncsVerified - sBeforeLazy.DefFuncsVerified
	lazyShardsMat := sAfterLazy.ShardsMaterialized - sBeforeLazy.ShardsMaterialized

	if eagerMisses != 1 || lazyMisses != 1 {
		t.Fatalf("expected exactly 1 cache-miss shard on 1-line edit, got eager=%d lazy=%d", eagerMisses, lazyMisses)
	}
	if lazyShardsMat != 1 {
		t.Fatalf("lazy path materialized %d shards, want 1 (out of %d)", lazyShardsMat, lazyPlan.NumShards())
	}
	if lazyFuncsMat >= eagerFuncsMat/2 {
		t.Fatalf("expected >= 2x reduction in materialized funcs: eager=%d lazy=%d", eagerFuncsMat, lazyFuncsMat)
	}
	if lazyFuncsVer >= eagerFuncsVer/2 {
		t.Fatalf("expected >= 2x reduction in verified funcs: eager=%d lazy=%d", eagerFuncsVer, lazyFuncsVer)
	}
	if lazyBytes >= eagerBytes/2 {
		t.Fatalf("expected >= 2x reduction in allocated LIR bytes: eager=%d lazy=%d", eagerBytes, lazyBytes)
	}

	t.Logf("Hot 1-line edit (%d shards, 1 miss / %d hits): "+
		"bytes=%d->%d (%.1f%% saved), funcs_materialized=%d->%d (%.1f%% saved), "+
		"def_funcs_verified=%d->%d (%.1f%% saved), shards_materialized=%d->%d",
		lazyPlan.NumShards(), lazyPlan.NumShards()-1,
		eagerBytes, lazyBytes, 100.0*float64(eagerBytes-lazyBytes)/float64(eagerBytes),
		eagerFuncsMat, lazyFuncsMat, 100.0*float64(eagerFuncsMat-lazyFuncsMat)/float64(eagerFuncsMat),
		eagerFuncsVer, lazyFuncsVer, 100.0*float64(eagerFuncsVer-lazyFuncsVer)/float64(eagerFuncsVer),
		eagerShardsMat, lazyShardsMat)
}

func BenchmarkShardCGUEagerVsLazyHotEdit(b *testing.B) {
	opts := lir.ShardOptions{
		TargetShardWeight: 4096,
		SoloFuncWeight:    2000,
		MaxShards:         8,
		MinFuncsToShard:   16,
		FixedBuckets:      4,
	}
	cguBase := buildHotEditBenchmarkCGU(1)
	cguEdit := buildHotEditBenchmarkCGU(2)
	basePlan, err := lir.PlanShards(cguBase, opts)
	if err != nil {
		b.Fatal(err)
	}
	cached := make(map[[32]byte]bool, basePlan.NumShards())
	for i := range basePlan.NumShards() {
		cached[basePlan.ContentHash(i)] = true
	}

	b.Run("Eager_ShardCGU", func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			shards, err := lir.ShardCGU(cguEdit, opts)
			if err != nil {
				b.Fatal(err)
			}
			for _, sc := range shards {
				if !cached[sc.Hash] {
					_ = sc
				}
			}
		}
	})

	b.Run("Lazy_PlanShards_SelectiveMaterialize", func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			plan, err := lir.PlanShards(cguEdit, opts)
			if err != nil {
				b.Fatal(err)
			}
			for i := range plan.NumShards() {
				if !cached[plan.ContentHash(i)] {
					if _, err := lir.MaterializeShard(plan, i); err != nil {
						b.Fatal(err)
					}
				}
			}
		}
	})
}
