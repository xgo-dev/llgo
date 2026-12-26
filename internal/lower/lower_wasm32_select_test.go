package lower_test

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

// TestLowerWasm32SelectNUnwrapsPaddedPtr verifies that extracting a pointer
// field from a small struct SSA value on Wasm32 (WordSize=8, PtrSize=4, where
// memory pointer slots use {ptr, i32}) emits a two-step extractvalue yielding
// physical ptr rather than leaving a {ptr, i32} value typed as ptr.
func TestLowerWasm32SelectNUnwrapsPaddedPtr(t *testing.T) {
	spec, err := target.Resolve("wasip1", "wasm", "")
	if err != nil {
		t.Fatalf("target.Resolve(wasip1/wasm): %v", err)
	}

	pkg := goir.NewPackage("example.com/w32sel", spec.WordSize(), spec.PtrSize())
	tByte := pkg.AddBasicType(goir.TypeUint8)
	tPtrByte := pkg.AddPointerType(tByte)
	tInt := pkg.AddBasicType(goir.TypeInt)
	tStruct := pkg.AddStructType("pair", []goir.FieldDesc{
		{Name: "p", TypeID: tPtrByte, Offset: 0},
		{Name: "n", TypeID: tInt, Offset: 8},
	})

	sigS := pkg.AddFuncType([]goir.TypeID{tStruct}, []goir.TypeID{tPtrByte}, directive.CallConvGo, false)
	fbS := pkg.NewFuncBuilder("example.com/w32sel.getStructPtr", sigS)
	bs0 := fbS.NewBlock()
	sp := bs0.AddOp(goir.OpSelectN, tPtrByte, ssa.NoValue, 0, 0, 0, fbS.Param(0))
	bs0.Set(goir.Ret(sp.ID()))
	pkg.AddFunc(fbS)

	sigI := pkg.AddFuncType([]goir.TypeID{tStruct}, []goir.TypeID{tInt}, directive.CallConvGo, false)
	fbI := pkg.NewFuncBuilder("example.com/w32sel.getStructInt", sigI)
	bi0 := fbI.NewBlock()
	si := bi0.AddOp(goir.OpSelectN, tInt, ssa.NoValue, 1, 0, 0, fbI.Param(0))
	bi0.Set(goir.Ret(si.ID()))
	pkg.AddFunc(fbI)

	pkg.Freeze()
	facts := ipa.Analyze([]*goir.RawSummary{pkg.Summary()}, ipa.PlanOptions{EntryID: "example.com/w32sel"})
	cgu, err := lower.Run(pkg, facts, lower.Options{
		Target: spec,
		GCCaps: gc.ProfileLinear.Caps(),
	})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}

	fn := cgu.Func("example.com/w32sel.getStructPtr")
	if fn == nil {
		t.Fatal("missing LIR func example.com/w32sel.getStructPtr")
	}
	var selects []*lir.Value
	for bi := 0; bi < fn.NumBlocks(); bi++ {
		blk := fn.Block(fn.EntryBlock() + lir.BlockID(bi))
		for vi := 0; vi < blk.NumValues(); vi++ {
			if val := blk.Value(vi); val.Op == lir.OpSelectN {
				selects = append(selects, val)
			}
		}
	}
	if len(selects) != 2 {
		t.Fatalf("expected 2-step OpSelectN unwrapping {ptr, i32} -> ptr, got %d", len(selects))
	}
	if selects[0].Type().Kind() != lir.PhysStruct || selects[0].Type().NumFields() != 2 || selects[1].Type().Kind() != lir.PhysPtr {
		t.Fatalf("unexpected OpSelectN types: step0=%s step1=%s", selects[0].Type(), selects[1].Type())
	}

	fnI := cgu.Func("example.com/w32sel.getStructInt")
	if fnI == nil {
		t.Fatal("missing LIR func example.com/w32sel.getStructInt")
	}
	intSelects := 0
	for bi := 0; bi < fnI.NumBlocks(); bi++ {
		blk := fnI.Block(fnI.EntryBlock() + lir.BlockID(bi))
		for vi := 0; vi < blk.NumValues(); vi++ {
			if blk.Value(vi).Op == lir.OpSelectN {
				intSelects++
			}
		}
	}
	if intSelects != 1 {
		t.Fatalf("expected 1 OpSelectN for non-pointer field, got %d", intSelects)
	}

	ir, err := llvm.EmitIR(cgu, backend.Options{Target: spec, EmitIR: true})
	if err != nil {
		t.Fatalf("llvm.EmitIR: %v", err)
	}
	if !strings.Contains(ir, "extractvalue { ptr, i32 }") {
		t.Fatalf("expected unwrap extractvalue { ptr, i32 } in Wasm32 IR:\n%s", ir)
	}
}
