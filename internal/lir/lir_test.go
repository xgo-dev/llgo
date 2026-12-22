package lir

import (
	"testing"

	"github.com/xgo-dev/llgo/internal/ssa"
)

func TestLIRFuncViewAndGlobalTLS(t *testing.T) {
	fn := &Func{
		Spec: FuncSpec{Sym: "demo.low", Linkage: LinkExternal, Vis: VisDefault},
		blocks: []Block{
			{id: 0, values: []ssa.ValueID{1}},
		},
		values: []Value{
			{ID: 0, Op: OpInvalid},
			{ID: 1, BlockID: 0, Op: OpConstInt, AuxInt: 42},
		},
	}
	var view ssa.FuncView = fn
	if got := view.ValueMem(1); got != ssa.NoValue {
		t.Fatalf("LIR ValueMem(1) = %d, want NoValue", got)
	}
	if !fn.Spec.IsExported() {
		t.Fatal("expected LinkExternal + VisDefault FuncSpec to be exported")
	}
	g := Global{Sym: "runtime.tlsG", TLSModel: TLSInitialExec}
	if !g.IsTLS() {
		t.Fatal("expected TLSInitialExec global to report IsTLS() == true")
	}

	// Verify ArgID bounds checking prevents reading into the next instruction's operands.
	fn2 := &Func{
		Spec: FuncSpec{Sym: "demo.bounds"},
		blocks: []Block{
			{id: 0, values: []ssa.ValueID{1, 2, 3}},
		},
		args: []ssa.ValueID{1, 2}, // val2 owns [0:1], val3 owns [1:2]
	}
	fn2.values = []Value{
		{ID: 0, Op: OpInvalid, fn: fn2},
		{ID: 1, BlockID: 0, Op: OpParam, fn: fn2},
		{ID: 2, BlockID: 0, Op: OpFNeg, argOff: 0, argLen: 1, fn: fn2},
		{ID: 3, BlockID: 0, Op: OpFNeg, argOff: 1, argLen: 1, fn: fn2},
	}
	if got := fn2.Value(2).ArgID(0); got != 1 {
		t.Fatalf("LIR val2.ArgID(0) = %d, want 1", got)
	}
	didPanic := false
	func() {
		defer func() {
			if recover() != nil {
				didPanic = true
			}
		}()
		_ = fn2.Value(2).ArgID(1)
	}()
	if !didPanic {
		t.Fatal("expected LIR val2.ArgID(1) to panic instead of reading val3's operand")
	}
}
