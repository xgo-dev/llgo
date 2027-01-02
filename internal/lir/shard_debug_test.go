package lir_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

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

	// Register recursive DebugTypes to verify cycle-safe shard type compaction.
	dtI64 := cgu.AddDebugType(lir.DebugType{
		Kind: lir.DebugTypeBasic, Name: "int64", SizeBytes: 8, AlignBytes: 8, Encoding: lir.DWATESigned,
	})
	dtNode := cgu.AddDebugType(lir.DebugType{Kind: lir.DebugTypeStruct, Name: "Node", SizeBytes: 16, AlignBytes: 8})
	dtNodePtr := cgu.AddDebugType(lir.DebugType{Kind: lir.DebugTypePointer, SizeBytes: 8, AlignBytes: 8, Elem: dtNode})
	cgu.SetDebugType(dtNode, lir.DebugType{
		Kind: lir.DebugTypeStruct, Name: "Node", SizeBytes: 16, AlignBytes: 8,
		Fields: []lir.DebugField{
			{Name: "Val", Type: dtI64, OffsetBytes: 0},
			{Name: "Next", Type: dtNodePtr, OffsetBytes: 8},
		},
	})
	_ = cgu.AddDebugType(lir.DebugType{Kind: lir.DebugTypeBasic, Name: "unused_type", SizeBytes: 4, AlignBytes: 4, Encoding: lir.DWATESigned})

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
		ptrT := cgu.AddType(lir.PhysPtr, 8, 8)
		vecSlot := f.AddValue(b, lir.OpStackAlloc, ptrT, 16, "vec")
		_ = f.AddValue(b, lir.OpConstZero, vec4, 0, "")
		c := f.AddValue(b, lir.OpConstInt, i64, int64(i+1), "")
		s := f.AddValue(b, lir.OpIAdd, i64, 0, "", p, c)
		_ = f.AddValue(b, lir.OpCall, i64, 0, extSym, s)
		f.SetBlock(b, lir.BlockRet, []ssa.ValueID{s}, nil)

		line := uint32(10 + i)
		wantLine[sym] = line
		fIdx := cgu.InternSrcFile(fmt.Sprintf("/src/debugvec/fn_%d.go", i%2))
		f.Value(s).SetLoc(lir.SrcLoc{FileIdx: fIdx, Line: line, Col: 5})
		f.Block(b).SetTermLoc(lir.SrcLoc{FileIdx: fIdx, Line: line + 1, Col: 2})
		subprograms = append(subprograms, lir.DebugSubprogram{
			Sym:          sym,
			Name:         sym,
			LinkageName:  sym,
			IsDefined:    true,
			Loc:          lir.SrcLoc{FileIdx: fIdx, Line: line, Col: 1},
			Line:         line,
			RetDebugType: dtI64,
			Vars: []lir.DebugVar{
				{Name: "p", TypeID: i64, DebugType: dtI64, ArgIdx: 1, Loc: lir.SrcLoc{FileIdx: fIdx, Line: line}, LocKind: lir.DebugLocValue, ValueID: p},
				{Name: "vec", TypeID: vec4, DebugType: dtNodePtr, Loc: lir.SrcLoc{FileIdx: fIdx, Line: line}, LocKind: lir.DebugLocAddr, ValueID: vecSlot},
			},
			InlSites: []lir.DebugInlSite{
				{
					CalleeSym: "example.com/debugvec.inlineHelper",
					CalleeLoc: lir.SrcLoc{FileIdx: fIdx, Line: 1, Col: 1},
					CallLoc:   lir.SrcLoc{FileIdx: fIdx, Line: line + 2, Col: 3},
					Parent:    -1,
					CallVal:   s,
					Line:      line + 2,
				},
			},
		})
	}

	cgu.Debug = &lir.DebugInfo{
		Producer:     "llgo",
		UnitName:     cgu.ID,
		Triple:       "arm64-apple-macosx14.0.0",
		GOOS:         "darwin",
		GOARCH:       "arm64",
		AddrSize:     8,
		DWARFVersion: 5,
		Files:        append([]string(nil), cgu.SrcFiles...),
		Types:        append([]lir.DebugType(nil), cgu.DebugTypes...),
		Subprograms:  subprograms,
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
		// Unused debug type must have been compacted out of every shard!
		for _, dt := range sc.Debug.Types {
			if dt.Name == "unused_type" {
				t.Fatalf("shard %q retained unreachable DebugType unused_type", sc.ID)
			}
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
			if sp.Line != wantLine[sp.Sym] || sp.Loc.Line != wantLine[sp.Sym] {
				t.Fatalf("shard %q subprogram %q Line=%d Loc=%+v, want %d",
					sc.ID, sp.Sym, sp.Line, sp.Loc, wantLine[sp.Sym])
			}
			if len(sp.Vars) != 2 {
				t.Fatalf("shard %q subprogram %q Vars len=%d, want 2", sc.ID, sp.Sym, len(sp.Vars))
			}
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
			if vVec.Name != "vec" || vVec.LocKind != lir.DebugLocAddr ||
				fn.Value(vVec.ValueID).Op != lir.OpStackAlloc ||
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

func TestVerifyDebugValidationEdgesAndClone(t *testing.T) {
	if (lir.SrcLoc{}).IsValid() {
		t.Fatal("zero SrcLoc must not be valid")
	}
	if !(lir.SrcLoc{FileIdx: 1, Line: 1}).IsValid() {
		t.Fatal("non-zero SrcLoc must be valid")
	}
	var nilMeta *lir.FuncDebugMeta
	if nilMeta.Clone() != nil {
		t.Fatal("nil FuncDebugMeta.Clone must return nil")
	}
	origMeta := &lir.FuncDebugMeta{
		Name: "fn",
		Loc:  lir.SrcLoc{FileIdx: 1, Line: 10},
		Vars: []lir.FuncVarMeta{{Name: "a", ArgIdx: 1}},
	}
	cpMeta := origMeta.Clone()
	cpMeta.Vars[0].Name = "b"
	if origMeta.Vars[0].Name != "a" {
		t.Fatal("FuncDebugMeta.Clone must deep-copy Vars")
	}

	makeBase := func() (*lir.CGU, *lir.Func, ssa.ValueID, ssa.ValueID, lir.TypeID) {
		c := lir.NewCGU("example.com/val", 8)
		fIdx := c.InternSrcFile("/src/val.go")
		i64 := c.AddType(lir.PhysI64, 8, 8)
		ptr := c.AddType(lir.PhysPtr, 8, 8)
		dt := c.AddDebugType(lir.DebugType{Kind: lir.DebugTypeBasic, Name: "int64", SizeBytes: 8, AlignBytes: 8, Encoding: lir.DWATESigned})
		fn := c.AddFunc(lir.FuncSpec{
			Sym: "example.com/val.F", Linkage: lir.LinkExternal,
			Sig: lir.FuncSig{Params: []lir.ParamSpec{{TypeID: i64}}, Results: []lir.TypeID{i64}},
		})
		b := fn.AddBlock()
		p := fn.AddValue(b, lir.OpParam, i64, 0, "p")
		slot := fn.AddValue(b, lir.OpStackAlloc, ptr, 8, "loc")
		fn.SetBlock(b, lir.BlockRet, []ssa.ValueID{p}, nil)
		c.Debug = &lir.DebugInfo{
			AddrSize: 8, DWARFVersion: 5,
			Files: []string{c.SrcFile(fIdx)},
			Types: append([]lir.DebugType(nil), c.DebugTypes...),
			Subprograms: []lir.DebugSubprogram{{
				Sym: "example.com/val.F", IsDefined: true,
				Loc: lir.SrcLoc{FileIdx: 1, Line: 1}, RetDebugType: dt,
				Vars: []lir.DebugVar{
					{Name: "p", TypeID: i64, DebugType: dt, ArgIdx: 1, LocKind: lir.DebugLocValue, ValueID: p},
					{Name: "loc", TypeID: i64, DebugType: dt, ArgIdx: 0, LocKind: lir.DebugLocAddr, ValueID: slot},
				},
				InlSites: []lir.DebugInlSite{{CalleeSym: "c", CallLoc: lir.SrcLoc{FileIdx: 1, Line: 2}, Parent: -1}},
			}},
		}
		return c, fn, p, slot, i64
	}

	cases := []struct {
		name   string
		mutate func(c *lir.CGU, fn *lir.Func, p, slot ssa.ValueID)
	}{
		{"bad_type_kind", func(c *lir.CGU, _ *lir.Func, _, _ ssa.ValueID) { c.Debug.Types[0].Kind = lir.DebugTypeInvalid }},
		{"neg_type_size", func(c *lir.CGU, _ *lir.Func, _, _ ssa.ValueID) { c.Debug.Types[0].SizeBytes = -1 }},
		{"bad_type_elem", func(c *lir.CGU, _ *lir.Func, _, _ ssa.ValueID) { c.Debug.Types[0].Elem = 99 }},
		{"bad_field_type", func(c *lir.CGU, _ *lir.Func, _, _ ssa.ValueID) {
			c.Debug.Types[0].Fields = []lir.DebugField{{Name: "f", Type: 99}}
		}},
		{"neg_field_off", func(c *lir.CGU, _ *lir.Func, _, _ ssa.ValueID) {
			c.Debug.Types[0].Fields = []lir.DebugField{{Name: "f", Type: 1, OffsetBytes: -4}}
		}},
		{"bad_sp_ret_type", func(c *lir.CGU, _ *lir.Func, _, _ ssa.ValueID) { c.Debug.Subprograms[0].RetDebugType = 99 }},
		{"bad_var_type", func(c *lir.CGU, _ *lir.Func, _, _ ssa.ValueID) { c.Debug.Subprograms[0].Vars[0].DebugType = 99 }},
		{"bad_var_file", func(c *lir.CGU, _ *lir.Func, _, _ ssa.ValueID) { c.Debug.Subprograms[0].Vars[0].Loc.FileIdx = 99 }},
		{"neg_var_arg", func(c *lir.CGU, _ *lir.Func, _, _ ssa.ValueID) { c.Debug.Subprograms[0].Vars[0].ArgIdx = -1 }},
		{"local_novalue", func(c *lir.CGU, _ *lir.Func, _, _ ssa.ValueID) {
			c.Debug.Subprograms[0].Vars[1].LocKind = lir.DebugLocValue
			c.Debug.Subprograms[0].Vars[1].ValueID = ssa.NoValue
		}},
		{"bad_inl_callee_file", func(c *lir.CGU, _ *lir.Func, _, _ ssa.ValueID) {
			c.Debug.Subprograms[0].InlSites[0].CalleeLoc.FileIdx = 9
		}},
		{"bad_inl_call_file", func(c *lir.CGU, _ *lir.Func, _, _ ssa.ValueID) {
			c.Debug.Subprograms[0].InlSites[0].CallLoc.FileIdx = 9
		}},
		{"self_inl_parent", func(c *lir.CGU, _ *lir.Func, _, _ ssa.ValueID) { c.Debug.Subprograms[0].InlSites[0].Parent = 0 }},
		{"bad_val_file", func(c *lir.CGU, fn *lir.Func, p, _ ssa.ValueID) { fn.Value(p).SetLoc(lir.SrcLoc{FileIdx: 9, Line: 1}) }},
		{"bad_val_inl", func(c *lir.CGU, fn *lir.Func, p, _ ssa.ValueID) { fn.Value(p).SetInlSite(5) }},
		{"bad_blk_file", func(c *lir.CGU, fn *lir.Func, _, _ ssa.ValueID) {
			fn.Block(0).SetTermLoc(lir.SrcLoc{FileIdx: 9, Line: 1})
		}},
		{"bad_blk_inl", func(c *lir.CGU, fn *lir.Func, _, _ ssa.ValueID) { fn.Block(0).SetTermInlSite(5) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, fn, p, slot, _ := makeBase()
			if err := c.Verify(); err != nil {
				t.Fatalf("baseline Verify failed: %v", err)
			}
			tc.mutate(c, fn, p, slot)
			if err := c.Verify(); err == nil {
				t.Fatalf("expected Verify error for %s", tc.name)
			}
		})
	}
}

func TestLexicalScopeAndVarUpdateCodecShardVerify(t *testing.T) {
	c := lir.NewCGU("example.com/scoped", 8)
	f1 := c.InternSrcFile("/src/scoped/main.go")
	i64 := c.AddType(lir.PhysI64, 8, 8)
	dtI64 := c.AddDebugType(lir.DebugType{
		Kind: lir.DebugTypeBasic, Name: "int64", SizeBytes: 8, AlignBytes: 8, Encoding: lir.DWATESigned,
	})

	fn := c.AddFunc(lir.FuncSpec{
		Sym:     "example.com/scoped.Run",
		Linkage: lir.LinkExternal,
		Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: i64}}, Results: []lir.TypeID{i64}},
	})
	b0 := fn.AddBlock()
	p0 := fn.AddValue(b0, lir.OpParam, i64, 0, "x")
	c9 := fn.AddValue(b0, lir.OpConstInt, i64, 9, "")
	sum := fn.AddValue(b0, lir.OpIAdd, i64, 0, "", p0, c9)
	fn.Value(sum).SetLoc(lir.SrcLoc{FileIdx: f1, Line: 12, Col: 2})
	fn.Value(sum).SetScope(1)
	fn.SetBlock(b0, lir.BlockRet, []ssa.ValueID{sum}, nil)
	fn.Block(b0).SetTermLoc(lir.SrcLoc{FileIdx: f1, Line: 13, Col: 2})
	fn.Block(b0).SetTermScope(1)

	c.Debug = &lir.DebugInfo{
		Producer:     "LLGo",
		UnitName:     c.ID,
		AddrSize:     8,
		DWARFVersion: 5,
		Files:        []string{"/src/scoped/main.go"},
		Types:        append([]lir.DebugType(nil), c.DebugTypes...),
		Subprograms: []lir.DebugSubprogram{{
			Sym: fn.Spec.Sym, Name: fn.Spec.Sym, LinkageName: fn.Spec.Sym,
			IsDefined: true, Loc: lir.SrcLoc{FileIdx: f1, Line: 10, Col: 1}, Line: 10,
			Scopes: []lir.DebugLexicalScope{
				{Parent: 0, Loc: lir.SrcLoc{FileIdx: f1, Line: 11, Col: 2}},
			},
			Vars: []lir.DebugVar{
				{
					Name: "x", TypeID: i64, DebugType: dtI64, ArgIdx: 1,
					Loc: lir.SrcLoc{FileIdx: f1, Line: 10, Col: 10}, LocKind: lir.DebugLocValue, ValueID: p0,
					Updates: []lir.DebugVarUpdate{
						{ValueID: c9, AnchorID: sum, Before: false, Loc: lir.SrcLoc{FileIdx: f1, Line: 12, Col: 2}, Scope: 1},
					},
				},
			},
		}},
	}
	if err := c.Verify(); err != nil {
		t.Fatalf("Verify: %v", err)
	}
	// Codec round-trip preserves Scopes, Updates, Value.Scope, and Block.TermScope.
	raw, err := lir.EncodeCGU(c)
	if err != nil {
		t.Fatalf("EncodeCGU: %v", err)
	}
	dec, err := lir.DecodeCGU(raw)
	if err != nil {
		t.Fatalf("DecodeCGU: %v", err)
	}
	sp := dec.Debug.Subprograms[0]
	if len(sp.Scopes) != 1 || len(sp.Vars[0].Updates) != 1 || sp.Vars[0].Updates[0].Scope != 1 {
		t.Fatalf("decoded debug scopes/updates mismatch: %+v", sp)
	}
	if dec.Funcs[0].ValScope(sum) != 1 || dec.Funcs[0].BlockTermScope(b0) != 1 {
		t.Fatalf("decoded value/block scope lost")
	}

	// Planned shard hash must match materialized shard ComputeHash bit-for-bit.
	plan, err := lir.PlanShards(dec, lir.ShardOptions{
		TargetShardWeight: 1,
		SoloFuncWeight:    1000,
		MinFuncsToShard:   1,
		FixedBuckets:      1,
	})
	if err != nil {
		t.Fatalf("PlanShards: %v", err)
	}
	for i := range plan.NumShards() {
		sc, err := lir.MaterializeShard(plan, i)
		if err != nil {
			t.Fatalf("MaterializeShard(%d): %v", i, err)
		}
		if got, want := sc.ComputeHash(), plan.ContentHash(i); got != want {
			t.Fatalf("shard %d hash mismatch: materialized=%x planned=%x", i, got, want)
		}
	}

	// CloneMutable deep-clones Scopes and Updates; out-of-range scope fails Verify.
	mut := dec.CloneMutable()
	mut.Debug.Subprograms[0].Vars[0].Scope = 9
	if err := mut.Verify(); err == nil {
		t.Fatal("expected Verify error for out-of-range DebugVar.Scope")
	}
}

func TestEliminateValuesAndBlockEndInlCallScopeCodec(t *testing.T) {
	c := lir.NewCGU("example.com/elimdbg", 8)
	f1 := c.InternSrcFile("elimdbg.go")
	ptrT := c.AddType(lir.PhysPtr, 8, 8)
	i64 := c.AddType(lir.PhysI64, 8, 8)
	dtPtr := c.AddDebugType(lir.DebugType{Kind: lir.DebugTypePointer, Name: "*int64", SizeBytes: 8, AlignBytes: 8})

	fn := c.AddFunc(lir.FuncSpec{
		Sym:     "example.com/elimdbg.Coalesce",
		Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: ptrT}}, Results: []lir.TypeID{ptrT}},
		Linkage: lir.LinkExternal,
	})
	b0 := fn.AddBlock()
	b1 := fn.AddBlock()
	p0 := fn.AddValue(b0, lir.OpParam, ptrT, 0, "p")
	packed := fn.AddValue(b0, lir.OpStackAlloc, ptrT, 16, "gc_packed")
	slotA := fn.AddValue(b0, lir.OpStackAlloc, ptrT, 8, "a")
	slotB := fn.AddValue(b0, lir.OpStackAlloc, ptrT, 8, "b")
	fpB := fn.AddValue(b0, lir.OpFieldPtr, ptrT, 8, "", packed)
	fn.SetBlock(b0, lir.BlockPlain, nil, []ssa.BlockID{b1})
	fn.SetBlock(b1, lir.BlockRet, []ssa.ValueID{fpB}, nil)
	_ = i64

	fn.DebugMeta = &lir.FuncDebugMeta{
		Name: "example.com/elimdbg.Coalesce",
		Loc:  lir.SrcLoc{FileIdx: f1, Line: 10, Col: 1},
		Scopes: []lir.DebugLexicalScope{
			{Parent: 0, Loc: lir.SrcLoc{FileIdx: f1, Line: 11, Col: 2}},
		},
		InlSites: []lir.DebugInlSite{
			{CalleeSym: "example.com/elimdbg.Inl", CallLoc: lir.SrcLoc{FileIdx: f1, Line: 12, Col: 3}, Parent: -1, Line: 12, CallScope: 1},
		},
		Vars: []lir.FuncVarMeta{{
			Name: "p", TypeID: ptrT, DebugType: dtPtr, ArgIdx: 1,
			Loc: lir.SrcLoc{FileIdx: f1, Line: 10, Col: 14}, LocKind: lir.DebugLocValue, ValueID: p0,
			Updates: []lir.DebugVarUpdate{
				{ValueID: slotA, AnchorID: slotA, AnchorBlk: ssa.NoBlock, Loc: lir.SrcLoc{FileIdx: f1, Line: 12, Col: 2}, Scope: 1},
				{ValueID: slotB, AnchorID: ssa.NoValue, AnchorBlk: b1, AtBlockEnd: true, Loc: lir.SrcLoc{FileIdx: f1, Line: 13, Col: 2}, Scope: 1},
			},
		}},
	}

	// Simulate GC stack-range coalescing removing slotA and slotB via EliminateValues.
	fn.EliminateValues(map[ssa.ValueID]ssa.ValueID{
		slotA: packed,
		slotB: fpB,
	})
	ups := fn.DebugMeta.Vars[0].Updates
	if len(ups) != 2 {
		t.Fatalf("expected 2 updates after EliminateValues, got %+v", ups)
	}
	if ups[0].ValueID != packed || ups[0].AnchorID != packed || ups[0].AtBlockEnd {
		t.Fatalf("update[0] not remapped to packed slot: %+v", ups[0])
	}
	if ups[1].ValueID != fpB || !ups[1].AtBlockEnd || ups[1].AnchorID != ssa.NoValue || ups[1].AnchorBlk != b1 {
		t.Fatalf("update[1] block-end update corrupted: %+v", ups[1])
	}

	// Attach finalized DebugInfo and verify codec + shard plan hash round-trip.
	c.Debug = &lir.DebugInfo{
		Producer: "LLGo", UnitName: c.ID, AddrSize: 8, DWARFVersion: 5,
		Files: append([]string(nil), c.SrcFiles...),
		Types: append([]lir.DebugType(nil), c.DebugTypes...),
		Subprograms: []lir.DebugSubprogram{{
			Sym: fn.Spec.Sym, Name: fn.Spec.Sym, LinkageName: fn.Spec.Sym,
			IsDefined: true, Loc: fn.DebugMeta.Loc, Line: 10,
			Scopes:   fn.DebugMeta.Scopes,
			InlSites: fn.DebugMeta.InlSites,
			Vars: []lir.DebugVar{{
				Name: "p", TypeID: ptrT, DebugType: dtPtr, ArgIdx: 1,
				Loc: fn.DebugMeta.Vars[0].Loc, LocKind: lir.DebugLocValue, ValueID: p0,
				Updates: ups,
			}},
		}},
	}
	if err := c.Verify(); err != nil {
		t.Fatalf("Verify after EliminateValues: %v", err)
	}
	raw, err := lir.EncodeCGU(c)
	if err != nil {
		t.Fatalf("EncodeCGU: %v", err)
	}
	dec, err := lir.DecodeCGU(raw)
	if err != nil {
		t.Fatalf("DecodeCGU: %v", err)
	}
	sp := dec.Debug.Subprograms[0]
	if len(sp.InlSites) != 1 || sp.InlSites[0].CallScope != 1 {
		t.Fatalf("decoded InlSites CallScope lost: %+v", sp.InlSites)
	}
	if len(sp.Vars[0].Updates) != 2 || !sp.Vars[0].Updates[1].AtBlockEnd || sp.Vars[0].Updates[1].AnchorBlk != b1 {
		t.Fatalf("decoded AtBlockEnd update lost: %+v", sp.Vars[0].Updates)
	}
	plan, err := lir.PlanShards(dec, lir.ShardOptions{
		TargetShardWeight: 1, SoloFuncWeight: 1000, MinFuncsToShard: 1, FixedBuckets: 1,
	})
	if err != nil {
		t.Fatalf("PlanShards: %v", err)
	}
	sc, err := lir.MaterializeShard(plan, 0)
	if err != nil {
		t.Fatalf("MaterializeShard: %v", err)
	}
	if got, want := sc.ComputeHash(), plan.ContentHash(0); got != want {
		t.Fatalf("shard hash mismatch: materialized=%x planned=%x", got, want)
	}
}
