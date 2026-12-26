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
	selectCount := 0
	for bi := 0; bi < fn.NumBlocks(); bi++ {
		blk := fn.Block(fn.EntryBlock() + lir.BlockID(bi))
		for vi := 0; vi < blk.NumValues(); vi++ {
			if blk.Value(vi).Op == lir.OpSelectN {
				selectCount++
			}
		}
	}
	if selectCount != 2 {
		t.Fatalf("expected 2-step OpSelectN unwrapping {ptr, i32} -> ptr, got %d", selectCount)
	}

	ir, err := llvm.EmitIR(cgu, backend.Options{Target: spec, EmitIR: true})
	if err != nil {
		t.Fatalf("llvm.EmitIR: %v", err)
	}
	if !strings.Contains(ir, "extractvalue { ptr, i32 }") {
		t.Fatalf("expected unwrap extractvalue { ptr, i32 } in Wasm32 IR:\n%s", ir)
	}
}
