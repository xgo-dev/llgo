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
}
