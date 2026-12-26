package lir_test

import (
	"fmt"
	"testing"

	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func buildPlatformAttrShardCGU(defPlatform, declPlatform lir.PlatformAttr) *lir.CGU {
	cgu := lir.NewCGU("example.com/platattr", 8)
	i64 := cgu.AddType(lir.PhysI64, 8, 8)

	// External declaration carrying Wasm import metadata and target features.
	cgu.AddFunc(lir.FuncSpec{
		Sym:      "ext.HostSink",
		Linkage:  lir.LinkExternal,
		Sig:      lir.FuncSig{Params: []lir.ParamSpec{{TypeID: i64}}, Results: []lir.TypeID{i64}},
		Platform: declPlatform,
	})

	// Multiple ordinary defined functions so PlanShards splits across shards.
	for i := range 8 {
		sym := fmt.Sprintf("example.com/platattr.Work%02d", i)
		spec := lir.FuncSpec{
			Sym:     sym,
			Linkage: lir.LinkExternal,
			Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: i64}}, Results: []lir.TypeID{i64}},
		}
		if i == 0 {
			spec.Platform = defPlatform
		}
		fn := cgu.AddFunc(spec)
		b := fn.AddBlock()
		arg := fn.AddValue(b, lir.OpParam, i64, 0, "")
		k := fn.AddValue(b, lir.OpConstInt, i64, int64(i+1), "")
		sum := fn.AddValue(b, lir.OpIAdd, i64, 0, "", arg, k)
		res := sum
		if i == 0 {
			res = fn.AddValue(b, lir.OpCall, i64, 0, "ext.HostSink", sum)
			fn.SetCallSig(res, lir.FuncSig{
				Params:  []lir.ParamSpec{{TypeID: i64}},
				Results: []lir.TypeID{i64},
			})
		}
		fn.SetBlock(b, lir.BlockRet, []ssa.ValueID{res}, nil)
	}
	return cgu
}

// TestFormalShardPlanPlatformAttrHashParity verifies that PlatformAttr fields
// (WasmImportMod, WasmImportName, WasmExportName, TargetFeatures) round-trip
// through FrozenFunc and MaterializeShard, that ShardPlanEntry.ContentHash
// matches MaterializeShard(...).ComputeHash() bit-for-bit, and that flipping
// TargetFeatures (or any Wasm PlatformAttr field) updates both digests in lockstep.
func TestFormalShardPlanPlatformAttrHashParity(t *testing.T) {
	baseDef := lir.PlatformAttr{
		WasmImportMod:  "def_mod",
		WasmImportName: "def_imp",
		WasmExportName: "work_export",
		TargetFeatures: "+avx2",
	}
	baseDecl := lir.PlatformAttr{
		WasmImportMod:  "env",
		WasmImportName: "host_sink",
		WasmExportName: "sink_export",
		TargetFeatures: "+simd128",
	}

	opts := lir.ShardOptions{
		TargetShardWeight: 10,
		SoloFuncWeight:    1000,
		MaxShards:         4,
		MinFuncsToShard:   4,
		FixedBuckets:      3,
	}

	baseCGU := buildPlatformAttrShardCGU(baseDef, baseDecl)
	if err := baseCGU.VerifyAndFreeze(); err != nil {
		t.Fatalf("VerifyAndFreeze(base): %v", err)
	}

	// Verify FrozenFunc round-trip of all 4 PlatformAttr fields on source CGU.
	fc, err := baseCGU.FrozenView()
	if err != nil {
		t.Fatalf("FrozenView(base): %v", err)
	}
	ff, ok := fc.Func("example.com/platattr.Work00")
	if !ok || !ff.Valid() {
		t.Fatalf("FrozenView missing example.com/platattr.Work00 (ok=%v valid=%v)", ok, ff.Valid())
	}
	if ff.Platform() != baseDef {
		t.Fatalf("FrozenFunc(Work00).Platform() = %+v, want %+v", ff.Platform(), baseDef)
	}
	df, ok := fc.Func("ext.HostSink")
	if !ok || !df.Valid() {
		t.Fatalf("FrozenView missing ext.HostSink (ok=%v valid=%v)", ok, df.Valid())
	}
	if df.Platform() != baseDecl {
		t.Fatalf("FrozenFunc(ext.HostSink).Platform() = %+v, want %+v", df.Platform(), baseDecl)
	}

	basePlan, err := lir.PlanShards(baseCGU, opts)
	if err != nil {
		t.Fatalf("PlanShards(base): %v", err)
	}
	if basePlan.IsBypass() || basePlan.NumShards() < 2 {
		t.Fatalf("expected multi-shard plan, got bypass=%v numShards=%d", basePlan.IsBypass(), basePlan.NumShards())
	}

	work00Shard := -1
	for i := range basePlan.NumShards() {
		entry := basePlan.Entry(i)
		mat, merr := lir.MaterializeShard(basePlan, i)
		if merr != nil {
			t.Fatalf("MaterializeShard(base, %d): %v", i, merr)
		}
		matHash := mat.ComputeHash()
		if entry.ContentHash != matHash {
			t.Fatalf("base shard[%d] (%s): Plan ContentHash %x != MaterializeShard.ComputeHash %x",
				i, entry.ID, entry.ContentHash[:8], matHash[:8])
		}
		if fn := mat.Func("example.com/platattr.Work00"); fn != nil {
			work00Shard = i
			if fn.Spec.Platform != baseDef {
				t.Fatalf("materialized Work00 Platform = %+v, want %+v", fn.Spec.Platform, baseDef)
			}
			extFn := mat.Func("ext.HostSink")
			if extFn == nil || extFn.Spec.Platform != baseDecl {
				t.Fatalf("materialized ext.HostSink Platform mismatch: %+v", extFn)
			}
		}
	}
	if work00Shard < 0 {
		t.Fatal("Work00 not found in any materialized shard")
	}

	// Flipping each PlatformAttr field must change CGU.ComputeHash,
	// ShardPlanEntry.ContentHash, and MaterializeShard.ComputeHash identically.
	mutations := []struct {
		name     string
		defPlat  lir.PlatformAttr
		declPlat lir.PlatformAttr
	}{
		{
			name: "FlipDefTargetFeatures",
			defPlat: lir.PlatformAttr{
				WasmImportMod:  baseDef.WasmImportMod,
				WasmImportName: baseDef.WasmImportName,
				WasmExportName: baseDef.WasmExportName,
				TargetFeatures: "+avx512f",
			},
			declPlat: baseDecl,
		},
		{
			name: "FlipDefWasmExportName",
			defPlat: lir.PlatformAttr{
				WasmImportMod:  baseDef.WasmImportMod,
				WasmImportName: baseDef.WasmImportName,
				WasmExportName: "work_export_v2",
				TargetFeatures: baseDef.TargetFeatures,
			},
			declPlat: baseDecl,
		},
		{
			name:    "FlipDeclWasmImportMod",
			defPlat: baseDef,
			declPlat: lir.PlatformAttr{
				WasmImportMod:  "env2",
				WasmImportName: baseDecl.WasmImportName,
				WasmExportName: baseDecl.WasmExportName,
				TargetFeatures: baseDecl.TargetFeatures,
			},
		},
		{
			name:    "FlipDeclWasmImportName",
			defPlat: baseDef,
			declPlat: lir.PlatformAttr{
				WasmImportMod:  baseDecl.WasmImportMod,
				WasmImportName: "host_sink_v2",
				WasmExportName: baseDecl.WasmExportName,
				TargetFeatures: baseDecl.TargetFeatures,
			},
		},
		{
			name:    "FlipDeclTargetFeatures",
			defPlat: baseDef,
			declPlat: lir.PlatformAttr{
				WasmImportMod:  baseDecl.WasmImportMod,
				WasmImportName: baseDecl.WasmImportName,
				WasmExportName: baseDecl.WasmExportName,
				TargetFeatures: "+bulk-memory",
			},
		},
	}

	for _, tc := range mutations {
		t.Run(tc.name, func(t *testing.T) {
			modCGU := buildPlatformAttrShardCGU(tc.defPlat, tc.declPlat)
			if err := modCGU.VerifyAndFreeze(); err != nil {
				t.Fatalf("VerifyAndFreeze(%s): %v", tc.name, err)
			}
			if modCGU.Hash == baseCGU.Hash {
				t.Fatalf("%s did not change CGU.ComputeHash()", tc.name)
			}
			modPlan, err := lir.PlanShards(modCGU, opts)
			if err != nil {
				t.Fatalf("PlanShards(%s): %v", tc.name, err)
			}
			if modPlan.NumShards() != basePlan.NumShards() {
				t.Fatalf("%s shard count drifted: %d != %d", tc.name, modPlan.NumShards(), basePlan.NumShards())
			}
			for i := range modPlan.NumShards() {
				mat, merr := lir.MaterializeShard(modPlan, i)
				if merr != nil {
					t.Fatalf("MaterializeShard(%s, %d): %v", tc.name, i, merr)
				}
				planHash := modPlan.Entry(i).ContentHash
				matHash := mat.ComputeHash()
				if planHash != matHash {
					t.Fatalf("%s shard[%d]: Plan ContentHash %x != MaterializeShard.ComputeHash %x",
						tc.name, i, planHash[:8], matHash[:8])
				}
				changed := planHash != basePlan.Entry(i).ContentHash
				wantChanged := i == work00Shard
				if changed != wantChanged {
					t.Fatalf("%s shard[%d]: changed=%v, want %v", tc.name, i, changed, wantChanged)
				}
			}
		})
	}
}
