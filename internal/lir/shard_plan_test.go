package lir_test

import (
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// buildRichDebugMultiShardCGU constructs a realistic multi-shard CGU exercising
// solo shards, hash-bucketed ordinary functions, coroutine pairs, cross-shard
// internal/private/LinkOnceODR promotions, replicated inline helpers, replicated
// $fval globals, TLS globals, callSigs, Func.DebugMeta, and recursive DWARF DebugInfo.
func buildRichDebugMultiShardCGU(editFunc0Const int64, editGlobalByte byte, editSigExtraParam bool, editDebugLine uint32) *lir.CGU {
	cgu := lir.NewCGU("example.com/richpkg", 8)
	voidT := cgu.AddType(lir.PhysVoid, 0, 1)
	i8T := cgu.AddType(lir.PhysI8, 1, 1)
	i32T := cgu.AddType(lir.PhysI32, 4, 4)
	i64T := cgu.AddType(lir.PhysI64, 8, 8)
	ptrT := cgu.AddType(lir.PhysPtr, 8, 8)
	vec4T := cgu.AddVecType(i32T, 4)
	arr4T := cgu.AddArrayType(i8T, 4)
	structT := cgu.AddStructTypeWithPadding(16, 8, false, []lir.TypeID{i32T, arr4T, i64T}, []bool{false, true, false})

	f0 := cgu.InternSrcFile("/src/richpkg/a.go")
	f1 := cgu.InternSrcFile("/src/richpkg/b.go")

	dtI64 := cgu.AddDebugType(lir.DebugType{Kind: lir.DebugTypeBasic, Name: "int64", SizeBytes: 8, AlignBytes: 8, Encoding: lir.DWATESigned})
	dtNode := cgu.AddDebugType(lir.DebugType{Kind: lir.DebugTypeStruct, Name: "Node", SizeBytes: 16, AlignBytes: 8})
	dtNodePtr := cgu.AddDebugType(lir.DebugType{Kind: lir.DebugTypePointer, SizeBytes: 8, AlignBytes: 8, Elem: dtNode})
	cgu.SetDebugType(dtNode, lir.DebugType{
		Kind: lir.DebugTypeStruct, Name: "Node", SizeBytes: 16, AlignBytes: 8,
		Fields: []lir.DebugField{
			{Name: "Val", Type: dtI64, OffsetBytes: 0},
			{Name: "Next", Type: dtNodePtr, OffsetBytes: 8},
		},
	})
	_ = cgu.AddDebugType(lir.DebugType{Kind: lir.DebugTypeBasic, Name: "unused_dbg", SizeBytes: 4, AlignBytes: 4, Encoding: lir.DWATESigned})

	cgu.Globals = append(cgu.Globals,
		lir.Global{
			Sym:      "runtime.gTLS",
			TypeID:   ptrT,
			Linkage:  lir.LinkExternal,
			TLSModel: lir.TLSInitialExec,
			Align:    8,
		},
		lir.Global{
			Sym:        "runtime.extState",
			TypeID:     i32T,
			Linkage:    lir.LinkExternal,
			ExternDecl: true,
			Align:      4,
		},
		lir.Global{
			Sym:     "example.com/richpkg.SharedTable",
			TypeID:  ptrT,
			Linkage: lir.LinkOnceODR,
			Vis:     lir.VisDefault,
			Const:   true,
			Align:   8,
			Data:    []byte{editGlobalByte, 2, 3, 4, 5, 6, 7, 8},
			Relocs:  []lir.Reloc{{Offset: 0, Sym: "example.com/richpkg.internalHelper", Kind: lir.RelocAbsPtr}},
		},
		lir.Global{
			Sym:     "example.com/richpkg.$str.only0",
			TypeID:  arr4T,
			Linkage: lir.LinkPrivate,
			Vis:     lir.VisHidden,
			Const:   true,
			Align:   1,
			Data:    []byte{'a', 'b', 'c', editGlobalByte},
		},
		lir.Global{
			Sym:         "example.com/richpkg.internalHelper$fval",
			TypeID:      ptrT,
			Linkage:     lir.LinkOnceODR,
			Vis:         lir.VisHidden,
			Const:       true,
			UnnamedAddr: true,
			Align:       8,
			Data:        make([]byte, 8),
			Relocs:      []lir.Reloc{{Offset: 0, Sym: "example.com/richpkg.internalHelper", Kind: lir.RelocAbsPtr}},
		},
	)

	// External declaration.
	cgu.AddFunc(lir.FuncSpec{
		Sym:     "runtime.extSink",
		Linkage: lir.LinkExternal,
		Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: i64T}}, Results: []lir.TypeID{i64T}},
	})

	// Replicated inline helper (LinkAvailableExternally + __llgo.inline.*).
	helper1 := cgu.AddFunc(lir.FuncSpec{
		Sym:     "runtime.gcPop",
		Linkage: lir.LinkAvailableExternally,
		Attr:    lir.AttrAlwaysInline | lir.AttrNoUnwind,
		Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: ptrT}}},
	})
	h1b := helper1.AddBlock()
	h1p := helper1.AddValue(h1b, lir.OpParam, ptrT, 0, "")
	_ = helper1.AddValue(h1b, lir.OpSymAddr, ptrT, 0, "runtime.extState")
	helper1.SetBlock(h1b, lir.BlockRet, nil, nil)

	helper2 := cgu.AddFunc(lir.FuncSpec{
		Sym:     "__llgo.inline.barrier",
		Linkage: lir.LinkInternal,
		Vis:     lir.VisHidden,
		Attr:    lir.AttrAlwaysInline | lir.AttrNoUnwind,
		Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: ptrT}}},
	})
	h2b := helper2.AddBlock()
	_ = helper2.AddValue(h2b, lir.OpParam, ptrT, 0, "")
	_ = helper2.AddValue(h2b, lir.OpSymAddr, ptrT, 0, "runtime.gTLS")
	helper2.SetBlock(h2b, lir.BlockRet, nil, nil)

	// Cross-shard internal helper.
	intHelper := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/richpkg.internalHelper",
		Linkage: lir.LinkInternal,
		Vis:     lir.VisHidden,
		Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: i64T}}, Results: []lir.TypeID{i64T}},
	})
	ihb := intHelper.AddBlock()
	ihp := intHelper.AddValue(ihb, lir.OpParam, i64T, 0, "")
	ihc := intHelper.AddValue(ihb, lir.OpConstInt, i64T, 7, "")
	ihs := intHelper.AddValue(ihb, lir.OpIAdd, i64T, 0, "", ihp, ihc)
	intHelper.SetBlock(ihb, lir.BlockRet, []ssa.ValueID{ihs}, nil)

	// Coroutine pair (F + F$resume).
	coroFn := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/richpkg.Coro",
		Linkage: lir.LinkExternal,
		Sig:     lir.FuncSig{Results: []lir.TypeID{ptrT}},
	})
	cb := coroFn.AddBlock()
	caddr := coroFn.AddValue(cb, lir.OpSymAddr, ptrT, 0, "example.com/richpkg.Coro$resume")
	coroFn.SetBlock(cb, lir.BlockRet, []ssa.ValueID{caddr}, nil)

	resFn := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/richpkg.Coro$resume",
		Linkage: lir.LinkInternal,
		Vis:     lir.VisHidden,
		Sig:     lir.FuncSig{Results: []lir.TypeID{i64T}},
	})
	rb := resFn.AddBlock()
	rc := resFn.AddValue(rb, lir.OpConstInt, i64T, 0, "")
	resFn.SetBlock(rb, lir.BlockRet, []ssa.ValueID{rc}, nil)

	// Oversized solo function.
	giant := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/richpkg.GiantSolo",
		Linkage: lir.LinkExternal,
		Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: i64T}}, Results: []lir.TypeID{i64T}},
	})
	gb := giant.AddBlock()
	gacc := giant.AddValue(gb, lir.OpParam, i64T, 0, "")
	gone := giant.AddValue(gb, lir.OpConstInt, i64T, 1, "")
	for range 120 {
		gacc = giant.AddValue(gb, lir.OpIAdd, i64T, 0, "", gacc, gone)
	}
	gacc = giant.AddValue(gb, lir.OpCall, i64T, 0, "example.com/richpkg.internalHelper", gacc)
	giant.SetBlock(gb, lir.BlockRet, []ssa.ValueID{gacc}, nil)

	subprograms := []lir.DebugSubprogram{
		{Sym: "runtime.extSink", LinkageName: "runtime.extSink", IsDefined: false, Line: 1},
		{
			Sym: "runtime.gcPop", LinkageName: "runtime.gcPop", IsDefined: true,
			Vars: []lir.DebugVar{{Name: "p", TypeID: ptrT, DebugType: dtNodePtr, ArgIdx: 1, LocKind: lir.DebugLocValue, ValueID: h1p}},
		},
		{Sym: "example.com/richpkg.internalHelper", LinkageName: "example.com/richpkg.internalHelper", IsDefined: true, Loc: lir.SrcLoc{FileIdx: f0, Line: 5}, Line: 5},
		{Sym: "example.com/richpkg.GiantSolo", LinkageName: "example.com/richpkg.GiantSolo", IsDefined: true, Loc: lir.SrcLoc{FileIdx: f1, Line: 20}, Line: 20},
	}

	// 20 ordinary functions spread across buckets.
	for i := range 20 {
		sym := fmt.Sprintf("example.com/richpkg.Fn%02d", i)
		params := []lir.ParamSpec{{TypeID: i64T, LogicalType: i64T, Sign: lir.SignSigned}}
		if i == 0 && editSigExtraParam {
			params = append(params, lir.ParamSpec{TypeID: i32T})
		}
		sf := cgu.AddFunc(lir.FuncSpec{
			Sym:     sym,
			Linkage: lir.LinkExternal,
			Sig: lir.FuncSig{
				Params:      params,
				Results:     []lir.TypeID{i64T},
				ResultSpecs: []lir.ResultSpec{{TypeID: i64T, LogicalType: i64T, Sign: lir.SignSigned}},
			},
		})
		sb := sf.AddBlock()
		p := sf.AddValue(sb, lir.OpParam, i64T, 0, "")
		slot := sf.AddValue(sb, lir.OpStackAlloc, ptrT, 16, "box")
		_ = sf.AddValue(sb, lir.OpConstZero, vec4T, 0, "")
		_ = sf.AddValue(sb, lir.OpConstZero, structT, 0, "")
		kVal := int64(i + 10)
		if i == 0 {
			kVal = editFunc0Const
			_ = sf.AddValue(sb, lir.OpSymAddr, ptrT, 0, "example.com/richpkg.$str.only0")
		}
		_ = sf.AddValue(sb, lir.OpSymAddr, ptrT, 0, "example.com/richpkg.SharedTable")
		_ = sf.AddValue(sb, lir.OpSymAddr, ptrT, 0, "example.com/richpkg.internalHelper$fval")
		_ = sf.AddValue(sb, lir.OpCall, voidT, 0, "runtime.gcPop", slot)
		_ = sf.AddValue(sb, lir.OpCall, voidT, 0, "__llgo.inline.barrier", slot)
		c := sf.AddValue(sb, lir.OpConstInt, i64T, kVal, "")
		sum := sf.AddValue(sb, lir.OpIAdd, i64T, 0, "", p, c)
		c1 := sf.AddValue(sb, lir.OpCall, i64T, 0, "example.com/richpkg.internalHelper", sum)
		c2 := sf.AddValue(sb, lir.OpCall, i64T, 0, "runtime.extSink", c1)
		// Attach multiple callSigs to exercise deterministic key sorting.
		sf.SetCallSig(c1, lir.FuncSig{
			Params:      []lir.ParamSpec{{TypeID: i64T, LogicalType: i64T}},
			Results:     []lir.TypeID{i64T},
			ResultSpecs: []lir.ResultSpec{{TypeID: i64T, LogicalType: i64T}},
		})
		sf.SetCallSig(c2, lir.FuncSig{
			Params:  []lir.ParamSpec{{TypeID: i64T}},
			Results: []lir.TypeID{i64T},
		})
		if i == 1 {
			bDef := sf.AddBlock()
			bCase := sf.AddBlock()
			sf.SetBlock(sb, lir.BlockSwitch, []ssa.ValueID{c2}, []ssa.BlockID{bDef, bCase}, 1)
			sf.SetBlock(bDef, lir.BlockRet, []ssa.ValueID{c2}, nil)
			sf.SetBlock(bCase, lir.BlockRet, []ssa.ValueID{c1}, nil)
		} else {
			sf.SetBlock(sb, lir.BlockRet, []ssa.ValueID{c2}, nil)
		}

		fileIdx := f0
		if i%2 == 1 {
			fileIdx = f1
		}
		line := uint32(100 + i)
		if i == 0 && editDebugLine != 0 {
			line = editDebugLine
		}
		sf.Value(sum).SetLoc(lir.SrcLoc{FileIdx: fileIdx, Line: line, Col: 4})
		sf.Block(sb).SetTermLoc(lir.SrcLoc{FileIdx: fileIdx, Line: line + 1, Col: 1})
		sf.DebugMeta = &lir.FuncDebugMeta{
			Name:         sym,
			Loc:          lir.SrcLoc{FileIdx: fileIdx, Line: line},
			RetDebugType: dtI64,
			Vars: []lir.FuncVarMeta{
				{Name: "x", TypeID: i64T, DebugType: dtI64, ArgIdx: 1, Loc: lir.SrcLoc{FileIdx: fileIdx, Line: line}, LocKind: lir.DebugLocValue, ValueID: p},
			},
		}
		subprograms = append(subprograms, lir.DebugSubprogram{
			Sym:          sym,
			Name:         sym,
			LinkageName:  sym,
			IsDefined:    true,
			Loc:          lir.SrcLoc{FileIdx: fileIdx, Line: line, Col: 1},
			Line:         line,
			RetDebugType: dtI64,
			Vars: []lir.DebugVar{
				{Name: "x", TypeID: i64T, DebugType: dtI64, ArgIdx: 1, Loc: lir.SrcLoc{FileIdx: fileIdx, Line: line}, LocKind: lir.DebugLocValue, ValueID: p},
				{Name: "box", TypeID: vec4T, DebugType: dtNodePtr, Loc: lir.SrcLoc{FileIdx: fileIdx, Line: line}, LocKind: lir.DebugLocAddr, ValueID: slot},
			},
			InlSites: []lir.DebugInlSite{
				{CalleeSym: "inline.f", CalleeLoc: lir.SrcLoc{FileIdx: fileIdx, Line: 1}, CallLoc: lir.SrcLoc{FileIdx: fileIdx, Line: line + 1}, Parent: -1, CallVal: sum, Line: line + 1},
			},
		})
	}

	cgu.Debug = &lir.DebugInfo{
		Producer:     "llgo-test",
		UnitName:     cgu.ID,
		Triple:       "x86_64-unknown-linux-gnu",
		GOOS:         "linux",
		GOARCH:       "amd64",
		AddrSize:     8,
		DWARFVersion: 5,
		Files:        append([]string(nil), cgu.SrcFiles...),
		Types:        append([]lir.DebugType(nil), cgu.DebugTypes...),
		Subprograms:  subprograms,
	}
	return cgu
}

// verifyLazyPlanMatchesEager checks complete semantic and hash-for-hash
// equivalence between lazy PlanShards+MaterializeShard and eager ShardCGU.
func verifyLazyPlanMatchesEager(t *testing.T, cgu *lir.CGU, opts lir.ShardOptions) *lir.ShardPlan {
	t.Helper()
	plan, err := lir.PlanShards(cgu, opts)
	if err != nil {
		t.Fatalf("PlanShards(%s): %v", cgu.ID, err)
	}
	eager, err := lir.ShardCGU(cgu, opts)
	if err != nil {
		t.Fatalf("ShardCGU(%s): %v", cgu.ID, err)
	}
	if plan.NumShards() != len(eager) {
		t.Fatalf("%s: plan.NumShards()=%d != len(eager)=%d", cgu.ID, plan.NumShards(), len(eager))
	}

	lazy := make([]*lir.CGU, plan.NumShards())
	for i := range plan.NumShards() {
		entry := plan.Entry(i)
		sc, err := lir.MaterializeShard(plan, i)
		if err != nil {
			t.Fatalf("%s: MaterializeShard(%d): %v", cgu.ID, i, err)
		}
		lazy[i] = sc
		if entry.ID != eager[i].ID || sc.ID != eager[i].ID || plan.ShardID(i) != eager[i].ID {
			t.Fatalf("%s shard[%d]: ID mismatch plan=%q lazy=%q eager=%q", cgu.ID, i, entry.ID, sc.ID, eager[i].ID)
		}
		if entry.Weight != lir.ShardWeight(eager[i]) || plan.Weight(i) != lir.ShardWeight(eager[i]) {
			t.Fatalf("%s shard[%d] (%s): Weight mismatch plan=%d eager=%d", cgu.ID, i, entry.ID, entry.Weight, lir.ShardWeight(eager[i]))
		}
		wantHash := eager[i].ComputeHash()
		if entry.ContentHash != wantHash || plan.ContentHash(i) != wantHash {
			t.Fatalf("%s shard[%d] (%s): ContentHash %x != eager ComputeHash %x", cgu.ID, i, entry.ID, entry.ContentHash[:8], wantHash[:8])
		}
		if !sc.IsFrozen() {
			t.Fatalf("%s shard[%d] (%s): materialized shard must be frozen", cgu.ID, i, entry.ID)
		}
		if sc.Hash != entry.ContentHash || sc.Hash != wantHash {
			t.Fatalf("%s shard[%d] (%s): materialized Hash mismatch", cgu.ID, i, entry.ID)
		}
		if plan.IsBypass() && sc != cgu {
			t.Fatalf("%s bypass shard must return original CGU zero-copy", cgu.ID)
		}
	}
	if !plan.IsBypass() {
		if err := verifyShardPartitionIndependently(cgu, lazy, 64); err != nil {
			t.Fatalf("%s: independent verification of lazy shards failed: %v", cgu.ID, err)
		}
	}
	return plan
}

// TestFormalLazyShardPlanEquivalence verifies formal soundness of lazy read-only
// ShardPlan + on-demand MaterializeShard against eager ShardCGU across diverse
// CGU topologies, digest sensitivity to every semantic edit class, and negative
// mutants breaking digest sensitivity.
func TestFormalLazyShardPlanEquivalence(t *testing.T) {
	opts := lir.ShardOptions{
		TargetShardWeight:  40,
		SoloFuncWeight:     100,
		MaxShards:          8,
		MinFuncsToShard:    4,
		FixedBuckets:       3,
		MinDataShardWeight: 1,
	}

	// 1. Small bypass CGUs (single-shard zero-copy, MaxShards=1, decl-only, solo-only).
	t.Run("BypassSingleShard", func(t *testing.T) {
		small := buildSampleValidCGU("example.com/tiny")
		small.Globals = append(small.Globals, lir.Global{
			Sym: "ext.G", TypeID: 1, Linkage: lir.LinkExternal, ExternDecl: true, Align: 8,
		})
		if err := small.VerifyAndFreeze(); err != nil {
			t.Fatalf("VerifyAndFreeze: %v", err)
		}
		plan := verifyLazyPlanMatchesEager(t, small, lir.ShardOptions{})
		if !plan.IsBypass() || plan.NumShards() != 1 || plan.Entry(0).Kind != lir.ShardBypass {
			t.Fatalf("expected bypass plan, got bypass=%v n=%d kind=%v", plan.IsBypass(), plan.NumShards(), plan.Entry(0).Kind)
		}
		// MaxShards=1 bypass.
		planMaxOne := verifyLazyPlanMatchesEager(t, small, lir.ShardOptions{MaxShards: 1})
		if !planMaxOne.IsBypass() {
			t.Fatal("MaxShards=1 must bypass")
		}
		// Decl-only CGU bypass.
		declOnly := lir.NewCGU("example.com/declonly", 8)
		declOnly.AddFunc(lir.FuncSpec{Sym: "ext.F", Linkage: lir.LinkExternal})
		pDecl := verifyLazyPlanMatchesEager(t, declOnly, lir.ShardOptions{TargetShardWeight: 1, MinFuncsToShard: 1, FixedBuckets: 2})
		if !pDecl.IsBypass() {
			t.Fatal("decl-only CGU must bypass")
		}
		// Single solo unit with no globals bypass.
		soloOnly := lir.NewCGU("example.com/soloonly", 8)
		i64 := soloOnly.AddType(lir.PhysI64, 8, 8)
		sf := soloOnly.AddFunc(lir.FuncSpec{Sym: "example.com/soloonly.Big", Linkage: lir.LinkExternal, Sig: lir.FuncSig{Results: []lir.TypeID{i64}}})
		sb := sf.AddBlock()
		sv := sf.AddValue(sb, lir.OpConstInt, i64, 1, "")
		sf.SetBlock(sb, lir.BlockRet, []ssa.ValueID{sv}, nil)
		pSolo := verifyLazyPlanMatchesEager(t, soloOnly, lir.ShardOptions{SoloFuncWeight: 1, MinFuncsToShard: 1, FixedBuckets: 2})
		if !pSolo.IsBypass() {
			t.Fatal("single solo unit with 0 globals must bypass")
		}
	})

	// 2. Unbalanced multi-shard CGU (solo + buckets + coro pair + data).
	t.Run("UnbalancedMultiShard", func(t *testing.T) {
		cgu := buildUnbalancedLargeCGU(100)
		if err := cgu.VerifyAndFreeze(); err != nil {
			t.Fatalf("VerifyAndFreeze: %v", err)
		}
		verifyLazyPlanMatchesEager(t, cgu, lir.ShardOptions{
			TargetShardWeight: 100,
			SoloFuncWeight:    100,
			MaxShards:         8,
			MinFuncsToShard:   8,
		})
	})

	// 3. Rich CGU with DWARF DebugInfo, replicated helpers, $fval globals, TLS, callSigs.
	baseCGU := buildRichDebugMultiShardCGU(100, 1, false, 0)
	if err := baseCGU.VerifyAndFreeze(); err != nil {
		t.Fatalf("VerifyAndFreeze(base): %v", err)
	}
	basePlan := verifyLazyPlanMatchesEager(t, baseCGU, opts)
	if basePlan.NumShards() < 5 {
		t.Fatalf("expected >= 5 shards (solo + 3 buckets + data), got %d", basePlan.NumShards())
	}

	// Verify ShardPlan also works with Debug == nil (compactShardSrcFiles path).
	t.Run("WithoutDebugInfo", func(t *testing.T) {
		noDbg := buildRichDebugMultiShardCGU(100, 1, false, 0)
		noDbg.Debug = nil
		if err := noDbg.VerifyAndFreeze(); err != nil {
			t.Fatalf("VerifyAndFreeze(noDbg): %v", err)
		}
		verifyLazyPlanMatchesEager(t, noDbg, opts)
	})

	// 4. Digest sensitivity across body, signature, global payload, and DWARF debug edits.
	findShardContaining := func(p *lir.ShardPlan, wantSym string) int {
		src := p.Source()
		for i := range p.NumShards() {
			e := p.Entry(i)
			for _, fi := range e.FuncIndices() {
				if src.FuncAt(fi).Sym() == wantSym {
					return i
				}
			}
		}
		return -1
	}
	fn0Shard := findShardContaining(basePlan, "example.com/richpkg.Fn00")
	if fn0Shard < 0 {
		t.Fatal("Fn00 not found in basePlan")
	}

	checkDigestSensitivity := func(name string, edited *lir.CGU, expectChanged func(id string, idx int) bool, hashFn func(*lir.ShardPlan, int) [32]byte) error {
		if err := edited.VerifyAndFreeze(); err != nil {
			return fmt.Errorf("%s: VerifyAndFreeze: %w", name, err)
		}
		editedPlan, err := lir.PlanShards(edited, opts)
		if err != nil {
			return fmt.Errorf("%s: PlanShards: %w", name, err)
		}
		if editedPlan.NumShards() != basePlan.NumShards() {
			return fmt.Errorf("%s: shard count drifted %d -> %d", name, basePlan.NumShards(), editedPlan.NumShards())
		}
		changedCount := 0
		for i := range editedPlan.NumShards() {
			h1 := hashFn(basePlan, i)
			h2 := hashFn(editedPlan, i)
			changed := h1 != h2
			want := expectChanged(editedPlan.ShardID(i), i)
			if changed != want {
				return fmt.Errorf("%s: shard[%d] (%s) changed=%v, want %v", name, i, editedPlan.ShardID(i), changed, want)
			}
			if changed {
				changedCount++
			}
		}
		if changedCount == 0 {
			return fmt.Errorf("%s: semantic edit produced 0 digest changes", name)
		}
		return nil
	}

	realHash := func(p *lir.ShardPlan, i int) [32]byte { return p.ContentHash(i) }

	t.Run("Sensitivity_BodyEdit", func(t *testing.T) {
		edited := buildRichDebugMultiShardCGU(999, 1, false, 0)
		if err := checkDigestSensitivity("body_edit", edited, func(_ string, idx int) bool { return idx == fn0Shard }, realHash); err != nil {
			t.Fatal(err)
		}
		verifyLazyPlanMatchesEager(t, edited, opts)
	})

	t.Run("Sensitivity_SignatureEdit", func(t *testing.T) {
		edited := buildRichDebugMultiShardCGU(100, 1, true, 0)
		if err := checkDigestSensitivity("sig_edit", edited, func(_ string, idx int) bool { return idx == fn0Shard }, realHash); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("Sensitivity_GlobalDataEdit", func(t *testing.T) {
		// Changing editGlobalByte mutates both SharedTable (#data) and $str.only0 (Fn00's shard).
		edited := buildRichDebugMultiShardCGU(100, 0x7F, false, 0)
		if err := checkDigestSensitivity("global_edit", edited, func(id string, idx int) bool {
			return idx == fn0Shard || strings.HasSuffix(id, "#data")
		}, realHash); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("Sensitivity_DebugLineEdit", func(t *testing.T) {
		edited := buildRichDebugMultiShardCGU(100, 1, false, 777)
		if err := checkDigestSensitivity("debug_line_edit", edited, func(_ string, idx int) bool { return idx == fn0Shard }, realHash); err != nil {
			t.Fatal(err)
		}
	})

	// 5. Negative mutant: a broken hash that depends only on shard ID/membership
	// (ignoring body/sig/global/debug changes) MUST be caught by the sensitivity checker.
	t.Run("NegativeMutant_InsensitiveDigestRejected", func(t *testing.T) {
		brokenHash := func(p *lir.ShardPlan, i int) [32]byte {
			var h [32]byte
			copy(h[:], p.ShardID(i))
			return h
		}
		edited := buildRichDebugMultiShardCGU(999, 1, false, 0)
		if err := checkDigestSensitivity("mutant_body", edited, func(_ string, idx int) bool { return idx == fn0Shard }, brokenHash); err == nil {
			t.Fatal("sensitivity checker failed to reject broken body-insensitive digest")
		}
	})
}

func TestShardPlanErrorsAccessorsAndConcurrentMaterialize(t *testing.T) {
	if _, err := lir.PlanShards(nil, lir.ShardOptions{}); err == nil {
		t.Fatal("PlanShards(nil) must fail")
	}
	if _, err := lir.MaterializeShard(nil, 0); err == nil {
		t.Fatal("MaterializeShard(nil, 0) must fail")
	}

	cgu := buildRichDebugMultiShardCGU(100, 1, false, 0)
	if err := cgu.VerifyAndFreeze(); err != nil {
		t.Fatalf("VerifyAndFreeze: %v", err)
	}
	plan, err := lir.PlanShards(cgu, lir.ShardOptions{
		TargetShardWeight: 40,
		SoloFuncWeight:    100,
		MinFuncsToShard:   4,
		FixedBuckets:      3,
	})
	if err != nil {
		t.Fatalf("PlanShards: %v", err)
	}
	if _, err := lir.MaterializeShard(plan, -1); err == nil {
		t.Fatal("MaterializeShard(-1) must fail")
	}
	if _, err := lir.MaterializeShard(plan, plan.NumShards()); err == nil {
		t.Fatal("MaterializeShard(out-of-range) must fail")
	}

	// Verify entry read-only accessors return isolated copies.
	for i := range plan.NumShards() {
		e := plan.Entry(i)
		fi := e.FuncIndices()
		if len(fi) != e.NumFuncs() {
			t.Fatalf("shard %d FuncIndices len mismatch", i)
		}
		if len(fi) > 0 {
			fi[0] = -1
			if plan.Entry(i).FuncIndices()[0] == -1 {
				t.Fatal("FuncIndices aliased internal slice")
			}
		}
		_ = e.HelperIndices()
		_ = e.DeclIndices()
		_ = e.GlobalIndices()
		_ = e.DebugSubprogramIndices()
		_ = e.CrossShardRefs()
		_ = e.NumHelpers()
		_ = e.NumDecls()
		_ = e.NumGlobals()
		_ = e.NumReplicatedGlobals()
		_ = e.NumExternGlobals()
		_ = e.NumDebugSubprograms()
	}

	// Concurrent MaterializeShard calls across all shards must be 100% race-free.
	var wg sync.WaitGroup
	errs := make(chan error, plan.NumShards()*2)
	for round := range 2 {
		for sIdx := range plan.NumShards() {
			wg.Add(1)
			go func(r, si int) {
				defer wg.Done()
				sc, err := plan.Materialize(si)
				if err != nil {
					errs <- fmt.Errorf("round %d shard %d: %w", r, si, err)
					return
				}
				if sc.Hash != plan.ContentHash(si) || !sc.IsFrozen() {
					errs <- fmt.Errorf("round %d shard %d hash/freeze mismatch", r, si)
				}
			}(round, sIdx)
		}
	}
	wg.Wait()
	close(errs)
	// Verify VerifyMaterializedShardHash cross-check toggle succeeds on all shards
	// and bypass plans reject post-plan tampering of plan.src.
	prevVerifyHash := lir.VerifyMaterializedShardHash.Swap(true)
	defer lir.VerifyMaterializedShardHash.Store(prevVerifyHash)
	for sIdx := range plan.NumShards() {
		sc, err := lir.MaterializeShard(plan, sIdx)
		if err != nil {
			t.Fatalf("MaterializeShard(%d) with VerifyMaterializedShardHash: %v", sIdx, err)
		}
		if sc.Hash != plan.ContentHash(sIdx) {
			t.Fatalf("shard %d hash mismatch", sIdx)
		}
	}

	unfrozenBypass := buildSampleValidCGU("example.com/unfrozenbypass")
	bp, err := lir.PlanShards(unfrozenBypass, lir.ShardOptions{})
	if err != nil {
		t.Fatalf("PlanShards(unfrozenBypass): %v", err)
	}
	if !bp.IsBypass() || !unfrozenBypass.IsFrozen() || unfrozenBypass.Hash != bp.ContentHash(0) {
		t.Fatal("PlanShards bypass must freeze verified source with Hash == ContentHash")
	}
	unfrozenBypass.Hash[0] ^= 0xff
	if _, err := lir.MaterializeShard(bp, 0); err == nil {
		t.Fatal("MaterializeShard(bypass) must reject source tampered after PlanShards")
	}
}

func TestMaterializeShardMoveEquivalenceConcurrencyAndDiscard(t *testing.T) {
	opts := lir.ShardOptions{
		TargetShardWeight:  40,
		SoloFuncWeight:     100,
		MaxShards:          8,
		MinFuncsToShard:    4,
		FixedBuckets:       3,
		MinDataShardWeight: 1,
	}

	refCGU := buildRichDebugMultiShardCGU(100, 1, false, 0)
	if err := refCGU.VerifyAndFreeze(); err != nil {
		t.Fatalf("VerifyAndFreeze(ref): %v", err)
	}
	refPlan, err := lir.PlanShards(refCGU, opts)
	if err != nil {
		t.Fatalf("PlanShards(ref): %v", err)
	}

	// Concurrent MaterializeShardMove across all shards must match ContentHash,
	// ComputeHash, and EncodeCGU/DecodeCGU round-trip while nilling moved slots.
	moveCGU := buildRichDebugMultiShardCGU(100, 1, false, 0)
	if err := moveCGU.VerifyAndFreeze(); err != nil {
		t.Fatalf("VerifyAndFreeze(move): %v", err)
	}
	movePlan, err := lir.PlanShards(moveCGU, opts)
	if err != nil {
		t.Fatalf("PlanShards(move): %v", err)
	}
	n := movePlan.NumShards()
	if n != refPlan.NumShards() || n < 5 {
		t.Fatalf("unexpected shard count %d vs ref %d", n, refPlan.NumShards())
	}

	moved := make([]*lir.CGU, n)
	errs := make(chan error, n)
	var wg sync.WaitGroup
	for sIdx := range n {
		wg.Add(1)
		go func(si int) {
			defer wg.Done()
			sc, merr := movePlan.MaterializeMove(si)
			if merr != nil {
				errs <- fmt.Errorf("shard %d: %w", si, merr)
				return
			}
			moved[si] = sc
		}(sIdx)
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Fatal(e)
	}

	for si, sc := range moved {
		wantHash := refPlan.ContentHash(si)
		if !sc.IsFrozen() || sc.Hash != wantHash || sc.ComputeHash() != wantHash {
			t.Fatalf("moved shard %d (%s) hash mismatch", si, sc.ID)
		}
		wire, encErr := lir.EncodeCGU(sc)
		if encErr != nil {
			t.Fatalf("EncodeCGU(moved shard %d): %v", si, encErr)
		}
		dec, decErr := lir.DecodeCGU(wire)
		if decErr != nil || dec.Hash != wantHash {
			t.Fatalf("DecodeCGU(moved shard %d): err=%v hash match=%v", si, decErr, dec != nil && dec.Hash == wantHash)
		}
		for _, fi := range movePlan.Entry(si).FuncIndices() {
			if moveCGU.Funcs[fi] != nil {
				t.Fatalf("source Funcs[%d] was not cleared after MaterializeShardMove", fi)
			}
		}
	}
	if _, err := lir.MaterializeShardMove(movePlan, 0); err == nil {
		t.Fatal("second MaterializeShardMove on claimed shard must fail")
	}
	if _, err := lir.MaterializeShard(movePlan, 0); err == nil {
		t.Fatal("non-destructive MaterializeShard after move must fail")
	}

	// DiscardShard clears owned functions without materializing.
	discCGU := buildRichDebugMultiShardCGU(100, 1, false, 0)
	if err := discCGU.VerifyAndFreeze(); err != nil {
		t.Fatalf("VerifyAndFreeze(disc): %v", err)
	}
	discPlan, err := lir.PlanShards(discCGU, opts)
	if err != nil {
		t.Fatalf("PlanShards(disc): %v", err)
	}
	discPlan.DiscardShard(0)
	for _, fi := range discPlan.Entry(0).FuncIndices() {
		if discCGU.Funcs[fi] != nil {
			t.Fatalf("source Funcs[%d] was not cleared after DiscardShard", fi)
		}
	}
	if sc, err := lir.MaterializeShardMove(discPlan, 1); err != nil || sc.Hash != discPlan.ContentHash(1) {
		t.Fatalf("MaterializeShardMove(1) after DiscardShard(0) failed: err=%v", err)
	}
}
