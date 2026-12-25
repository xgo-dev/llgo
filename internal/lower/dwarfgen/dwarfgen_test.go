package dwarfgen_test

import (
	"go/token"
	"testing"

	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower/dwarfgen"
	"github.com/xgo-dev/llgo/target"
)

func TestDwarfgenEmitSubprogramsCoroFrameAndInlineSites(t *testing.T) {
	fset := token.NewFileSet()
	// Add a preceding 200-byte file so byte offsets (token.Pos) are completely distinct from line numbers.
	_ = fset.AddFile("other.go", -1, 200)
	tf := fset.AddFile("worker.go", -1, 500)
	tf.SetLines([]int{0, 40, 80, 120, 160, 200, 240, 280, 320, 360})
	posLine3 := tf.Pos(85)  // Line 3, raw token.Pos > 280
	posLine7 := tf.Pos(245) // Line 7, raw token.Pos > 440

	cgu := lir.NewCGU("example.com/dbg", 8)
	ptrT := cgu.AddType(lir.PhysPtr, 8, 8)
	i64 := cgu.AddType(lir.PhysI64, 8, 8)
	voidT := cgu.AddType(lir.PhysVoid, 0, 1)

	// Coroutine function accessing a frame slot at offset 24 (DW_OP_plus_uconst 24)
	// and an inlined helper call site.
	fn := cgu.AddFunc(lir.FuncSpec{
		Sym: "example.com/dbg.Worker$coro",
		Sig: lir.FuncSig{
			Params:  []lir.ParamSpec{{TypeID: ptrT}, {TypeID: ptrT}},
			Results: []lir.TypeID{i64},
		},
	})
	b0 := fn.NewBlock()
	pTLS := b0.AddValue(lir.OpParam, ptrT, 0, "tls")
	pTLS.SetPos(posLine3)
	frame := b0.AddValue(lir.OpParam, ptrT, 1, "frame")
	_ = b0.AddValue(lir.OpStackAlloc, ptrT, 16, "localBuf")
	slotPtr := b0.AddValue(lir.OpFieldPtr, ptrT, 24, "savedX", frame.ID)
	val := b0.AddValue(lir.OpLoad, i64, 8, "", slotPtr.ID)
	inl := b0.AddValue(lir.OpCall, voidT, 0, "example.com/dbg.inlineHelper")
	inl.AddFlags(lir.FlagInlined)
	inl.SetPos(posLine7)
	b0.Set(lir.BlockRet, []lir.ValueID{val.ID}, nil)

	// Loop-split coroutine body ($rescoro) must also emit DW_OP_plus_uconst frame vars.
	fnRes := cgu.AddFunc(lir.FuncSpec{
		Sym: "example.com/dbg.Loop$rescoro",
		Sig: lir.FuncSig{
			Params:  []lir.ParamSpec{{TypeID: ptrT}, {TypeID: ptrT}},
			Results: []lir.TypeID{i64},
		},
	})
	rb0 := fnRes.NewBlock()
	_ = rb0.AddValue(lir.OpParam, ptrT, 0, "tls")
	rFrame := rb0.AddValue(lir.OpParam, ptrT, 1, "frame")
	rSlot := rb0.AddValue(lir.OpFieldPtr, ptrT, 32, "loopVar", rFrame.ID)
	rVal := rb0.AddValue(lir.OpLoad, i64, 8, "", rSlot.ID)
	rb0.Set(lir.BlockRet, []lir.ValueID{rVal.ID}, nil)

	// External declaration (0 blocks).
	_ = cgu.AddFunc(lir.FuncSpec{
		Sym: "example.com/dbg.inlineHelper",
		Sig: lir.FuncSig{},
	})

	spec := &target.Spec{
		GOOS:   "linux",
		GOARCH: "amd64",
		Triple: "x86_64-unknown-linux-gnu",
	}
	if err := dwarfgen.Emit(cgu, dwarfgen.Options{Target: spec, FSet: fset, SplitDWARF: true}); err != nil {
		t.Fatalf("dwarfgen.Emit failed: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify after dwarfgen.Emit failed: %v", err)
	}
	if cgu.Debug == nil {
		t.Fatal("cgu.Debug is nil after Emit")
	}
	if cgu.Debug.DWARFVersion != 5 || !cgu.Debug.SplitDWARF || !cgu.Debug.UseDWARFEH {
		t.Fatalf("unexpected DebugInfo header: %+v", cgu.Debug)
	}
	if len(cgu.Debug.Subprograms) != 3 {
		t.Fatalf("Subprograms len = %d, want 3", len(cgu.Debug.Subprograms))
	}

	sp := cgu.Debug.Subprograms[0]
	if !sp.UsesCoroFrame || !sp.IsDefined || sp.FrameSize != 16 || sp.Line != 3 {
		t.Fatalf("unexpected coroutine subprogram metadata: %+v (want UsesCoroFrame=true, Line=3)", sp)
	}
	foundCoroVar := false
	foundStackVar := false
	for _, dv := range sp.Vars {
		if dv.LocKind == lir.DebugLocCoroFrame && dv.Name == "savedX" && dv.Offset == 24 {
			foundCoroVar = true
		}
		if dv.LocKind == lir.DebugLocStack && dv.Name == "localBuf" && dv.Offset == 0 {
			foundStackVar = true
		}
	}
	if !foundCoroVar || !foundStackVar {
		t.Fatalf("expected coro frame var (offset 24) and stack var in %+v", sp.Vars)
	}
	if len(sp.InlSites) != 1 || sp.InlSites[0].CalleeSym != "example.com/dbg.inlineHelper" || sp.InlSites[0].Line != 7 {
		t.Fatalf("unexpected InlSites: %+v (want Line=7)", sp.InlSites)
	}

	// Verify $rescoro subprogram emits UsesCoroFrame=true and its coroutine-frame variable.
	spRes := cgu.Debug.Subprograms[1]
	if !spRes.UsesCoroFrame {
		t.Fatalf("$rescoro subprogram must set UsesCoroFrame=true: %+v", spRes)
	}
	foundResVar := false
	for _, dv := range spRes.Vars {
		if dv.LocKind == lir.DebugLocCoroFrame && dv.Name == "loopVar" && dv.Offset == 32 {
			foundResVar = true
		}
	}
	if !foundResVar {
		t.Fatalf("$rescoro missing DebugLocCoroFrame var loopVar at offset 32: %+v", spRes.Vars)
	}

	// Verify FSet == nil never leaks raw token.Pos byte offsets into Line fields.
	if err := dwarfgen.Emit(cgu, dwarfgen.Options{Target: spec}); err != nil {
		t.Fatalf("dwarfgen.Emit(nil FSet): %v", err)
	}
	if cgu.Debug.Subprograms[0].Line != 0 || cgu.Debug.Subprograms[0].InlSites[0].Line != 0 {
		t.Fatalf("expected Line==0 when FSet==nil, got sp.Line=%d inl.Line=%d",
			cgu.Debug.Subprograms[0].Line, cgu.Debug.Subprograms[0].InlSites[0].Line)
	}

	// Verify CGU.Verify catches corrupted DebugInfo across all location kinds.
	t.Run("invalid_value_id", func(t *testing.T) {
		orig := cgu.Debug.Subprograms[0].Vars[0].ValueID
		cgu.Debug.Subprograms[0].Vars[0].ValueID = lir.ValueID(9999)
		defer func() { cgu.Debug.Subprograms[0].Vars[0].ValueID = orig }()
		if err := cgu.Verify(); err == nil {
			t.Fatal("CGU.Verify must reject DebugVar referencing out-of-range ValueID")
		}
	})
	t.Run("negative_coro_offset", func(t *testing.T) {
		idx := -1
		for i, dv := range cgu.Debug.Subprograms[0].Vars {
			if dv.LocKind == lir.DebugLocCoroFrame {
				idx = i
				break
			}
		}
		orig := cgu.Debug.Subprograms[0].Vars[idx].Offset
		cgu.Debug.Subprograms[0].Vars[idx].Offset = -8
		defer func() { cgu.Debug.Subprograms[0].Vars[idx].Offset = orig }()
		if err := cgu.Verify(); err == nil {
			t.Fatal("CGU.Verify must reject negative DebugLocCoroFrame offset")
		}
	})
	t.Run("negative_and_oob_stack_offset", func(t *testing.T) {
		idx := -1
		for i, dv := range cgu.Debug.Subprograms[0].Vars {
			if dv.LocKind == lir.DebugLocStack {
				idx = i
				break
			}
		}
		orig := cgu.Debug.Subprograms[0].Vars[idx].Offset
		defer func() { cgu.Debug.Subprograms[0].Vars[idx].Offset = orig }()
		cgu.Debug.Subprograms[0].Vars[idx].Offset = -4
		if err := cgu.Verify(); err == nil {
			t.Fatal("CGU.Verify must reject negative DebugLocStack offset")
		}
		cgu.Debug.Subprograms[0].Vars[idx].Offset = cgu.Debug.Subprograms[0].FrameSize
		if err := cgu.Verify(); err == nil {
			t.Fatal("CGU.Verify must reject DebugLocStack offset >= FrameSize")
		}
	})
	t.Run("value_loc_on_declaration", func(t *testing.T) {
		declSP := &cgu.Debug.Subprograms[2]
		declSP.Vars = []lir.DebugVar{{Name: "bad", TypeID: i64, LocKind: lir.DebugLocValue, ValueID: 1}}
		defer func() { declSP.Vars = nil }()
		if err := cgu.Verify(); err == nil {
			t.Fatal("CGU.Verify must reject DebugLocValue on a declaration (0 blocks)")
		}
	})
}

func TestDwarfgen32BitAndWasmTargets(t *testing.T) {
	for _, tc := range []struct {
		name     string
		addrSize int64
		spec     *target.Spec
		wantEH   bool
	}{
		{"ILP32_linux_386", 4, &target.Spec{GOOS: "linux", GOARCH: "386", Triple: "i386-unknown-linux-gnu"}, true},
		{"Wasm32_wasip1", 4, &target.Spec{GOOS: "wasip1", GOARCH: "wasm", Triple: "wasm32-unknown-wasi"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cgu := lir.NewCGU("example.com/"+tc.name, tc.addrSize)
			i32 := cgu.AddType(lir.PhysI32, 4, 4)
			fn := cgu.AddFunc(lir.FuncSpec{
				Sym: "example.com/fn",
				Sig: lir.FuncSig{Params: []lir.ParamSpec{{TypeID: i32}}, Results: []lir.TypeID{i32}},
			})
			b0 := fn.AddBlock()
			p0 := fn.AddValue(b0, lir.OpParam, i32, 0, "x")
			fn.SetBlock(b0, lir.BlockRet, []lir.ValueID{p0}, nil)

			if err := dwarfgen.Emit(cgu, dwarfgen.Options{Target: tc.spec}); err != nil {
				t.Fatalf("Emit(%s): %v", tc.name, err)
			}
			if cgu.Debug.AddrSize != tc.addrSize || cgu.Debug.UseDWARFEH != tc.wantEH {
				t.Fatalf("unexpected DebugInfo for %s: %+v", tc.name, cgu.Debug)
			}
		})
	}
}

func TestDwarfgenSkipsHiddenSRetAndUsesLogicalParamIndex(t *testing.T) {
	cgu := lir.NewCGU("example.com/sretdbg", 8)
	ptrT := cgu.AddType(lir.PhysPtr, 8, 8)
	i32T := cgu.AddType(lir.PhysI32, 4, 4)
	i64T := cgu.AddType(lir.PhysI64, 8, 8)
	f32T := cgu.AddType(lir.PhysF32, 4, 4)
	arr9T := cgu.AddArrayType(i64T, 9)
	vec3T := cgu.AddStructType(12, 4, false, f32T, f32T, f32T)
	s72T := cgu.AddStructType(72, 8, false, arr9T)

	fn := cgu.AddFunc(lir.FuncSpec{
		Sym: "example.com/sretdbg.WithSRet",
		Sig: lir.FuncSig{
			CallConv: lir.CCC,
			Params: []lir.ParamSpec{
				{TypeID: ptrT, LogicalType: s72T, Attr: lir.ParamSRet, ByValSize: 72},
				{TypeID: vec3T},
				{TypeID: i32T, Sign: lir.SignSigned},
				{TypeID: ptrT, LogicalType: s72T, Attr: lir.ParamByVal, ByValSize: 72},
			},
		},
	})
	b0 := fn.AddBlock()
	_ = fn.AddValue(b0, lir.OpParam, ptrT, 0, "sret")
	_ = fn.AddValue(b0, lir.OpParam, vec3T, 1, "v")
	_ = fn.AddValue(b0, lir.OpParam, i32T, 2, "n")
	_ = fn.AddValue(b0, lir.OpParam, ptrT, 3, "big")
	fn.SetBlock(b0, lir.BlockRet, nil, nil)

	spec := &target.Spec{GOOS: "linux", GOARCH: "amd64", Triple: "x86_64-unknown-linux-gnu"}
	if err := dwarfgen.Emit(cgu, dwarfgen.Options{Target: spec}); err != nil {
		t.Fatalf("dwarfgen.Emit: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}
	vars := cgu.Debug.Subprograms[0].Vars
	if len(vars) != 3 {
		t.Fatalf("expected 3 user param DebugVars (hidden sret excluded), got %+v", vars)
	}
	if vars[0].Name != "v" || vars[0].ArgIdx != 1 || vars[0].TypeID != vec3T {
		t.Fatalf("vars[0] = %+v, want Name=v ArgIdx=1 TypeID=%d", vars[0], vec3T)
	}
	if vars[1].Name != "n" || vars[1].ArgIdx != 2 || vars[1].TypeID != i32T {
		t.Fatalf("vars[1] = %+v, want Name=n ArgIdx=2 TypeID=%d", vars[1], i32T)
	}
	if vars[2].Name != "big" || vars[2].ArgIdx != 3 || vars[2].TypeID != s72T {
		t.Fatalf("vars[2] = %+v, want Name=big ArgIdx=3 LogicalType=%d", vars[2], s72T)
	}
}
