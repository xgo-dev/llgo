package dwarfgen_test

import (
	"testing"

	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower/dwarfgen"
	"github.com/xgo-dev/llgo/target"
)

func TestEmitCoroFrameAndAddrDebugInfoWithoutFileSet(t *testing.T) {
	cgu := lir.NewCGU("example.com/coro", 8)
	fIdx := cgu.InternSrcFile("worker.go")
	ptrT := cgu.AddType(lir.PhysPtr, 8, 8)
	i64T := cgu.AddType(lir.PhysI64, 8, 8)
	voidT := cgu.AddType(lir.PhysVoid, 0, 1)

	fn := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/coro.Worker$resume",
		Linkage: lir.LinkInternal,
		Sig: lir.FuncSig{
			Params: []lir.ParamSpec{
				{TypeID: ptrT}, // tls
				{TypeID: ptrT}, // coro frame
			},
			Results: []lir.TypeID{i64T},
		},
	})
	b0 := fn.NewBlock()
	pTLS := b0.AddValue(lir.OpParam, ptrT, 0, "tls")
	pTLS.SetLoc(lir.SrcLoc{FileIdx: fIdx, Line: 3, Col: 1})
	pFrame := b0.AddValue(lir.OpParam, ptrT, 1, "frame")
	slot := b0.AddValue(lir.OpStackAlloc, ptrT, 16, "localBuf")
	fp1 := b0.AddValue(lir.OpFieldPtr, ptrT, 24, "x", pFrame.ID)
	fp2 := b0.AddValue(lir.OpFieldPtr, ptrT, 32, "y", pFrame.ID)
	v := b0.AddValue(lir.OpLoad, i64T, 8, "", fp1.ID)
	_ = fp2
	inl := b0.AddValue(lir.OpCall, voidT, 0, "example.com/coro.inlinedHelper", slot.ID)
	inl.AddFlags(lir.FlagInlined)
	inl.SetLoc(lir.SrcLoc{FileIdx: fIdx, Line: 7, Col: 5})
	b0.Set(lir.BlockRet, []lir.ValueID{v.ID}, nil)

	// Declaration-only external helper (IsDefined == false).
	_ = cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/coro.inlinedHelper",
		Linkage: lir.LinkExternal,
		Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: ptrT}}},
	})

	spec := &target.Spec{
		GOOS:   "linux",
		GOARCH: "amd64",
		Triple: "x86_64-unknown-linux-gnu",
	}
	if err := dwarfgen.Emit(cgu, dwarfgen.Options{
		Target:     spec,
		SplitDWARF: true,
	}); err != nil {
		t.Fatalf("dwarfgen.Emit failed: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("CGU.Verify after dwarfgen.Emit failed: %v", err)
	}

	d := cgu.Debug
	if d == nil {
		t.Fatal("expected non-nil CGU.Debug")
	}
	if d.Triple != "x86_64-unknown-linux-gnu" || d.DWARFVersion != 5 || !d.SplitDWARF || !d.UseDWARFEH {
		t.Fatalf("unexpected DebugInfo header: %+v", d)
	}
	if len(d.Files) != 1 || d.Files[0] != "worker.go" {
		t.Fatalf("unexpected DebugInfo.Files: %+v", d.Files)
	}
	if len(d.Subprograms) != 2 {
		t.Fatalf("expected 2 subprograms, got %d", len(d.Subprograms))
	}

	sp := d.Subprograms[0]
	if !sp.UsesCoroFrame || !sp.IsDefined || sp.Line != 3 || sp.Loc.FileIdx != fIdx {
		t.Fatalf("unexpected coro subprogram header: %+v", sp)
	}
	var sawParam, sawAddr, sawCoroX, sawCoroY bool
	for _, dv := range sp.Vars {
		if dv.LocKind == lir.DebugLocValue && dv.Name == "tls" && dv.ArgIdx == 1 {
			sawParam = true
		}
		if dv.LocKind == lir.DebugLocAddr && dv.Name == "localBuf" && dv.ValueID == slot.ID {
			sawAddr = true
		}
		if dv.LocKind == lir.DebugLocCoroFrame && dv.Name == "x" && dv.Offset == 24 {
			sawCoroX = true
		}
		if dv.LocKind == lir.DebugLocCoroFrame && dv.Name == "y" && dv.Offset == 32 {
			sawCoroY = true
		}
	}
	if !sawParam || !sawAddr || !sawCoroX || !sawCoroY {
		t.Fatalf("missing expected DWARF vars: param=%v addr=%v coroX=%v coroY=%v vars=%+v",
			sawParam, sawAddr, sawCoroX, sawCoroY, sp.Vars)
	}
	if len(sp.InlSites) != 1 || sp.InlSites[0].CalleeSym != "example.com/coro.inlinedHelper" || sp.InlSites[0].Line != 7 {
		t.Fatalf("unexpected InlSites: %+v", sp.InlSites)
	}
	if d.Subprograms[1].IsDefined {
		t.Fatal("declaration subprogram must have IsDefined == false")
	}

	// Verify DebugInfo affects CGU.ComputeHash.
	hWithDbg := cgu.ComputeHash()
	cgu.Debug = nil
	hNoDbg := cgu.ComputeHash()
	if hWithDbg == hNoDbg {
		t.Fatal("CGU.ComputeHash must change when DebugInfo is attached")
	}
}

func TestEmitConsumesFuncDebugMetaAndExcludesHiddenSRet(t *testing.T) {
	cgu := lir.NewCGU("example.com/cabi", 8)
	fIdx := cgu.InternSrcFile("/src/cabi.go")
	ptrT := cgu.AddType(lir.PhysPtr, 8, 8)
	i64T := cgu.AddType(lir.PhysI64, 8, 8)
	pairT := cgu.AddStructType(16, 8, false, i64T, i64T)
	tripleT := cgu.AddStructType(24, 8, false, i64T, i64T, i64T)

	dtI64 := cgu.AddDebugType(lir.DebugType{
		Kind:       lir.DebugTypeBasic,
		Name:       "int64",
		SizeBytes:  8,
		AlignBytes: 8,
		Encoding:   lir.DWATESigned,
	})
	dtPair := cgu.AddDebugType(lir.DebugType{
		Kind:       lir.DebugTypeStruct,
		Name:       "Pair",
		SizeBytes:  16,
		AlignBytes: 8,
		Fields: []lir.DebugField{
			{Name: "A", Type: dtI64, OffsetBytes: 0},
			{Name: "B", Type: dtI64, OffsetBytes: 8},
		},
	})

	fn := cgu.AddFunc(lir.FuncSpec{
		Sym:     "cabi_fn",
		Linkage: lir.LinkExternal,
		Sig: lir.FuncSig{
			CallConv: lir.CCC,
			Params: []lir.ParamSpec{
				{TypeID: ptrT, LogicalType: tripleT, Attr: lir.ParamSRet, ByValSize: 24},
				{TypeID: pairT, LogicalType: pairT},
				{TypeID: i64T},
			},
		},
	})
	b0 := fn.NewBlock()
	_ = b0.AddValue(lir.OpParam, ptrT, 0, "sret")
	pPair := b0.AddValue(lir.OpParam, pairT, 1, "p")
	pK := b0.AddValue(lir.OpParam, i64T, 2, "k")
	locSlot := b0.AddValue(lir.OpStackAlloc, ptrT, 8, "acc")
	b0.Set(lir.BlockRet, nil, nil)

	fn.DebugMeta = &lir.FuncDebugMeta{
		Name: "cabi_fn",
		Loc:  lir.SrcLoc{FileIdx: fIdx, Line: 14, Col: 1},
		Vars: []lir.FuncVarMeta{
			{
				Name:      "p",
				TypeID:    pairT,
				DebugType: dtPair,
				ArgIdx:    1,
				Loc:       lir.SrcLoc{FileIdx: fIdx, Line: 14, Col: 14},
				LocKind:   lir.DebugLocValue,
				ValueID:   pPair.ID,
			},
			{
				Name:      "k",
				TypeID:    i64T,
				DebugType: dtI64,
				ArgIdx:    2,
				Loc:       lir.SrcLoc{FileIdx: fIdx, Line: 14, Col: 22},
				LocKind:   lir.DebugLocValue,
				ValueID:   pK.ID,
			},
			{
				Name:      "acc",
				TypeID:    i64T,
				DebugType: dtI64,
				ArgIdx:    0,
				Loc:       lir.SrcLoc{FileIdx: fIdx, Line: 15, Col: 2},
				LocKind:   lir.DebugLocAddr,
				ValueID:   locSlot.ID,
			},
		},
	}

	if err := dwarfgen.Emit(cgu, dwarfgen.Options{}); err != nil {
		t.Fatalf("dwarfgen.Emit failed: %v", err)
	}
	if fn.DebugMeta != nil {
		t.Fatal("expected dwarfgen.Emit to clear fn.DebugMeta after copying into CGU.Debug.Subprograms")
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("CGU.Verify failed: %v", err)
	}

	sp := cgu.Debug.Subprograms[0]
	if sp.Line != 14 || sp.Loc.FileIdx != fIdx || len(sp.Vars) != 3 {
		t.Fatalf("unexpected sp: %+v", sp)
	}
	if sp.Vars[0].Name != "p" || sp.Vars[0].ArgIdx != 1 || sp.Vars[0].DebugType != dtPair {
		t.Fatalf("param 1 mismatch (sret leaked?): %+v", sp.Vars[0])
	}
	if sp.Vars[1].Name != "k" || sp.Vars[1].ArgIdx != 2 || sp.Vars[1].DebugType != dtI64 {
		t.Fatalf("param 2 mismatch: %+v", sp.Vars[1])
	}
	if sp.Vars[2].Name != "acc" || sp.Vars[2].LocKind != lir.DebugLocAddr || sp.Vars[2].ValueID != locSlot.ID {
		t.Fatalf("local acc mismatch: %+v", sp.Vars[2])
	}

	// Verify CGU.Verify rejects DebugLocAddr pointing to non-PhysPtr ValueID.
	cgu.Debug.Subprograms[0].Vars[2].ValueID = pK.ID
	if err := cgu.Verify(); err == nil {
		t.Fatal("CGU.Verify must reject DebugLocAddr pointing to non-PhysPtr ValueID")
	}
	cgu.Debug.Subprograms[0].Vars[2].ValueID = locSlot.ID

	// Verify CGU.Verify rejects out-of-range FileIdx.
	cgu.Debug.Subprograms[0].Loc.FileIdx = 99
	if err := cgu.Verify(); err == nil {
		t.Fatal("CGU.Verify must reject out-of-range FileIdx")
	}
}

func TestEmitEdgeCasesAndCoroFrameMeta(t *testing.T) {
	// Error guards in Emit.
	if err := dwarfgen.Emit(nil, dwarfgen.Options{}); err == nil {
		t.Fatal("expected error for nil CGU")
	}
	badTarget, err := target.Resolve("linux", "386", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}
	cgu8 := lir.NewCGU("example.com/mismatch", 8)
	if err := dwarfgen.Emit(cgu8, dwarfgen.Options{Target: badTarget}); err == nil {
		t.Fatal("expected error for mismatched Target.PtrSize vs CGU.AddrSize")
	}

	cgu := lir.NewCGU("example.com/edge", 8)
	fIdx := cgu.InternSrcFile("/src/edge.go")
	ptrT := cgu.AddType(lir.PhysPtr, 8, 8)
	i64T := cgu.AddType(lir.PhysI64, 8, 8)
	bigT := cgu.AddStructType(24, 8, false, i64T, i64T, i64T)

	// Declaration with DebugMeta.
	declFn := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/edge.ExtDecl",
		Linkage: lir.LinkExternal,
		Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: i64T}}},
	})
	declFn.DebugMeta = &lir.FuncDebugMeta{
		Name:   "ExtDecl",
		Loc:    lir.SrcLoc{FileIdx: fIdx, Line: 5, Col: 1},
		IsGlue: true,
	}

	// $resume func WITH DebugMeta and OpFieldPtr coro slots (exercises appendCoroFrameVars).
	resFn := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/edge.Run$resume",
		Linkage: lir.LinkInternal,
		Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: ptrT}, {TypeID: ptrT}}, Results: []lir.TypeID{i64T}},
	})
	rb0 := resFn.NewBlock()
	_ = rb0.AddValue(lir.OpParam, ptrT, 0, "tls")
	rFrame := rb0.AddValue(lir.OpParam, ptrT, 1, "frame")
	fpNamed := rb0.AddValue(lir.OpFieldPtr, ptrT, 24, "spilledA", rFrame.ID)
	_ = rb0.AddValue(lir.OpFieldPtr, ptrT, 24, "spilledA_dup", rFrame.ID)
	_ = rb0.AddValue(lir.OpFieldPtr, ptrT, 32, "", rFrame.ID)
	val := rb0.AddValue(lir.OpLoad, i64T, 8, "", fpNamed.ID)
	rb0.Set(lir.BlockRet, []lir.ValueID{val.ID}, nil)
	resFn.DebugMeta = &lir.FuncDebugMeta{
		Name: "Run$resume",
		Loc:  lir.SrcLoc{FileIdx: fIdx, Line: 10, Col: 1},
		Vars: []lir.FuncVarMeta{
			// Existing coro var + filtered invalid vars (defensive branches).
			{Name: "preCoro", TypeID: i64T, LocKind: lir.DebugLocCoroFrame, Offset: 16},
			{Name: "badLocal", TypeID: i64T, ArgIdx: 0, LocKind: lir.DebugLocValue, ValueID: lir.NoValue},
			{Name: "badAddr", TypeID: i64T, ArgIdx: 0, LocKind: lir.DebugLocAddr, ValueID: val.ID},
			{Name: "badCoro", TypeID: i64T, ArgIdx: 0, LocKind: lir.DebugLocCoroFrame, Offset: -8},
			{Name: "badKind", TypeID: i64T, ArgIdx: 0, LocKind: lir.DebugLocKind(99)},
		},
		InlSites: []lir.DebugInlSite{
			{CalleeSym: "example.com/edge.helper", CallLoc: lir.SrcLoc{FileIdx: fIdx, Line: 12, Col: 2}, Parent: -1},
		},
	}

	// Fallback func (DebugMeta == nil) with hidden ParamSRet excluded from ArgIdx.
	fbFn := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/edge.FallbackSRet",
		Linkage: lir.LinkExternal,
		Sig: lir.FuncSig{
			Params: []lir.ParamSpec{
				{TypeID: ptrT, LogicalType: bigT, Attr: lir.ParamSRet, ByValSize: 24},
				{TypeID: i64T, LogicalType: i64T},
			},
		},
	})
	fb0 := fbFn.NewBlock()
	_ = fb0.AddValue(lir.OpParam, ptrT, 0, "sret")
	p1 := fb0.AddValue(lir.OpParam, i64T, 1, "")
	p1.SetLoc(lir.SrcLoc{FileIdx: fIdx, Line: 25, Col: 1})
	c1 := fb0.AddValue(lir.OpConstInt, i64T, 1, "")
	c1.SetLoc(lir.SrcLoc{FileIdx: fIdx, Line: 22, Col: 1})
	fb0.Set(lir.BlockRet, nil, nil)

	if err := dwarfgen.Emit(cgu, dwarfgen.Options{}); err != nil {
		t.Fatalf("dwarfgen.Emit: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}
	if !cgu.Debug.Subprograms[0].IsArtificial || cgu.Debug.Subprograms[0].Name != "ExtDecl" {
		t.Fatalf("unexpected decl subprogram: %+v", cgu.Debug.Subprograms[0])
	}
	spRes := cgu.Debug.Subprograms[1]
	if len(spRes.Vars) != 3 || spRes.InlSites[0].Line != 12 {
		t.Fatalf("expected 3 coro vars (preCoro, spilledA, coro_slot_32) and InlSite line 12, got vars=%+v inl=%+v", spRes.Vars, spRes.InlSites)
	}
	spFB := cgu.Debug.Subprograms[2]
	if spFB.Line != 22 || len(spFB.Vars) != 1 || spFB.Vars[0].Name != "arg0" || spFB.Vars[0].ArgIdx != 1 {
		t.Fatalf("unexpected fallback sret subprogram: %+v", spFB)
	}
}
