package ssa_test

import (
	"go/token"
	"go/types"
	"strings"
	"testing"

	llabi "github.com/xgo-dev/llgo/internal/abi"
	"github.com/xgo-dev/llgo/runtime/abi"
	"github.com/xgo-dev/llgo/ssa"
	"github.com/xgo-dev/llgo/ssa/ssatest"
)

func TestSelectOrderStackBudget(t *testing.T) {
	prog := ssatest.NewProgram(t, nil)
	pkg := prog.NewPackage("budget", "budget")
	const cases = abi.SelectInlineCases + 1
	const budget = llabi.MaxEscapeStackBytes
	for _, tc := range []struct {
		name      string
		n         int
		elemBytes int64
		remaining uint64
		stack     uint64
		want      string
	}{
		{"inline", abi.SelectInlineCases, 1, budget, 0, "TrySelect"},
		{"caller", cases, 1, budget, 0, "SelectWithBuffer"},
		{"onlyOrderFits", cases, 1, 2 * cases * prog.SizeOf(prog.Int()), 0, "TrySelect"},
		{"largeValues", cases, int64(budget / abi.SelectInlineCases), budget, 0, "TrySelect"},
		{"smallStack", cases, 2048, budget, 20 << 10, "TrySelect"},
		{"smallStackFits", cases, 8, budget, 20 << 10, "SelectWithBuffer"},
	} {
		prog.SetPthreadStackSize(tc.stack)
		fn := pkg.NewFunc(tc.name, ssa.NoArgsNoRet, ssa.GoDecl)
		fn.SetEscapeStackBytes(budget - tc.remaining)
		b := fn.MakeBody(1)
		element := types.NewArray(types.Typ[types.Byte], tc.elemBytes)
		ch := prog.Nil(prog.Type(types.NewChan(types.RecvOnly, element), ssa.GoDecl))
		states := make([]*ssa.SelectState, tc.n)
		for i := range states {
			states[i] = &ssa.SelectState{Chan: ch}
		}
		b.Select(states, false)
		if tc.name == "largeValues" && !fn.ReserveStringConcatTable(3) {
			t.Error("failed select reservation consumed the remaining stack budget")
		}
		b.Return()
		b.EndBuild()
		ir := pkg.Module().NamedFunction(tc.name).String()
		if !strings.Contains(ir, "runtime."+tc.want+"\"(") {
			t.Errorf("%s: missing call to %s", tc.name, tc.want)
		}
	}
}

func TestDeferBudgetKeepsRegistrationOwnership(t *testing.T) {
	prog := ssatest.NewProgram(t, nil)
	pkg := prog.NewPackage("budget", "budget")
	params := types.NewTuple(types.NewParam(token.NoPos, nil, "x", types.Typ[types.Int]))
	callee := pkg.NewFunc("callee", types.NewSignatureType(nil, nil, nil, params, nil, false), ssa.GoDecl)
	cb := callee.MakeBody(1)
	cb.Return()
	cb.EndBuild()
	fn := pkg.NewFunc("main", ssa.NoArgsNoRet, ssa.GoDecl)
	slot := prog.Struct(prog.Int())
	fn.SetEscapeStackBytes(llabi.MaxEscapeStackBytes - prog.SizeOf(prog.Defer()) - 3*prog.SizeOf(slot))
	b := fn.MakeBody(1)
	fn.SetRecover(fn.MakeBlock())
	for i := 0; i < 5; i++ {
		b.Defer(ssa.DeferAlways, callee.Expr, ssa.Builder.Call, prog.Val(i))
	}
	b.RunDefers()
	b.Return()
	b.EndBuild()
	ir := pkg.Module().String()
	// Leave room for the frame and three records. Only the two rejected
	// records may be freed, regardless of when their pop paths are generated.
	if got := strings.Count(ir, "call void @\"github.com/xgo-dev/llgo/runtime/internal/runtime.FreeDeferNode\""); got != 2 {
		t.Fatalf("heap cleanup count=%d, want 2:\n%s", got, ir)
	}
}

func TestArrayIndexStorageConfiguredStack(t *testing.T) {
	prog := ssatest.NewProgram(t, nil)
	pkg := prog.NewPackage("budget", "budget")
	snapshot := prog.Type(types.NewArray(types.Typ[types.Byte], 24<<10), ssa.GoDecl)
	for _, tc := range []struct {
		name  string
		stack uint64
		fits  bool
	}{
		{"platformDefault", 0, true},
		{"smallStack", 20 << 10, false},
		{"largeStack", 256 << 10, true},
	} {
		prog.SetPthreadStackSize(tc.stack)
		fn := pkg.NewFunc(tc.name, ssa.NoArgsNoRet, ssa.GoDecl)
		if got := fn.ReserveArrayIndexStorage(snapshot); got != tc.fits {
			t.Errorf("%s: stack reservation = %t, want %t", tc.name, got, tc.fits)
		}
	}
}
