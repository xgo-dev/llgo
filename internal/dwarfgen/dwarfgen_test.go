package dwarfgen_test

import (
	"testing"

	"github.com/xgo-dev/llgo/internal/dwarfgen"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/target"
)

func TestDwarfgenEmitSubprogramsCoroFrameAndInlineSites(t *testing.T) {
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
	b0 := fn.AddBlock()
	_ = fn.AddValue(b0, lir.OpParam, ptrT, 0, "tls")
	frame := fn.AddValue(b0, lir.OpParam, ptrT, 1, "frame")
	_ = fn.AddValue(b0, lir.OpStackAlloc, ptrT, 16, "localBuf")
	slotPtr := fn.AddValue(b0, lir.OpFieldPtr, ptrT, 24, "savedX", frame)
	val := fn.AddValue(b0, lir.OpLoad, i64, 8, "", slotPtr)
	inl := fn.AddValue(b0, lir.OpCall, voidT, 0, "example.com/dbg.inlineHelper")
	fn.Value(inl).Flags |= lir.FlagInlined
	fn.SetBlock(b0, lir.BlockRet, []lir.ValueID{val}, nil)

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
	if err := dwarfgen.Emit(cgu, dwarfgen.Options{Target: spec, SplitDWARF: true}); err != nil {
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
	if len(cgu.Debug.Subprograms) != 2 {
		t.Fatalf("Subprograms len = %d, want 2", len(cgu.Debug.Subprograms))
	}

	sp := cgu.Debug.Subprograms[0]
	if !sp.IsCoroResume || !sp.IsDefined || sp.FrameSize != 16 {
		t.Fatalf("unexpected coroutine subprogram metadata: %+v", sp)
	}
	foundCoroVar := false
	foundStackVar := false
	for _, dv := range sp.Vars {
		if dv.LocKind == lir.DebugLocCoroFrame && dv.Name == "savedX" && dv.Offset == 24 {
			foundCoroVar = true
		}
		if dv.LocKind == lir.DebugLocStack && dv.Name == "localBuf" {
			foundStackVar = true
		}
	}
	if !foundCoroVar || !foundStackVar {
		t.Fatalf("expected coro frame var (offset 24) and stack var in %+v", sp.Vars)
	}
	if len(sp.InlSites) != 1 || sp.InlSites[0].CalleeSym != "example.com/dbg.inlineHelper" {
		t.Fatalf("unexpected InlSites: %+v", sp.InlSites)
	}

	// Verify CGU.Verify catches corrupted DebugInfo (invalid ValueID / negative coro offset).
	cgu.Debug.Subprograms[0].Vars[0].ValueID = lir.ValueID(9999)
	if err := cgu.Verify(); err == nil {
		t.Fatal("CGU.Verify must reject DebugVar referencing out-of-range ValueID")
	}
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
