package ssa

import (
	"fmt"
	"go/token"
	"go/types"
	"strings"
	"testing"

	llabi "github.com/xgo-dev/llgo/internal/abi"
)

func TestAllocLargeLocalOnHeap(t *testing.T) {
	prog := NewProgram(nil)
	defer prog.Dispose()
	runtimePkg := types.NewPackage(PkgRuntime, "runtime")
	params := types.NewTuple(types.NewVar(token.NoPos, runtimePkg, "size", types.Typ[types.Uintptr]))
	results := types.NewTuple(types.NewVar(token.NoPos, runtimePkg, "", types.Typ[types.UnsafePointer]))
	allocAtomicU := types.NewFunc(token.NoPos, runtimePkg, "AllocAtomicU", types.NewSignatureType(nil, nil, nil, params, results, false))
	runtimePkg.Scope().Insert(allocAtomicU)
	prog.SetRuntime(runtimePkg)

	pkg := prog.NewPackage("main", "main")
	b := pkg.NewFunc("main", NoArgsNoRet, GoDecl).MakeBody(1)
	small := prog.Type(types.NewArray(types.Typ[types.Byte], int64(llabi.MaxStackVarSize)), GoDecl)
	large := prog.Type(types.NewArray(types.Typ[types.Byte], int64(llabi.MaxStackVarSize+1)), GoDecl)
	b.Alloc(small, false)
	b.Alloc(large, false)
	b.Return()
	b.EndBuild()

	ir := pkg.String()
	if !strings.Contains(ir, "alloca [131072 x i8]") {
		t.Fatalf("local at the explicit stack limit was not kept on the stack:\n%s", ir)
	}
	if strings.Contains(ir, "alloca [131073 x i8]") {
		t.Fatalf("local above the explicit stack limit remained on the stack:\n%s", ir)
	}
	if !strings.Contains(ir, `call ptr @"github.com/xgo-dev/llgo/runtime/internal/runtime.AllocAtomicU"(i64 131073)`) {
		t.Fatalf("large local was not allocated with runtime.AllocAtomicU:\n%s", ir)
	}
	if !pkg.NeedRuntime {
		t.Fatal("large local heap allocation did not mark the runtime as needed")
	}
}

func TestArrayIndexPrivateStorage(t *testing.T) {
	prog := NewProgram(nil)
	defer prog.Dispose()
	setTestRuntime(t, prog)
	pkg := prog.NewPackage("p", "p")
	for _, size := range []uint64{llabi.MaxStackVarSize, llabi.MaxStackVarSize + 1} {
		array := types.NewArray(types.Typ[types.Byte], int64(size))
		param := types.NewParam(token.NoPos, nil, "array", array)
		result := types.NewParam(token.NoPos, nil, "", types.Typ[types.Byte])
		sig := types.NewSignatureType(nil, nil, nil, types.NewTuple(param), types.NewTuple(result), false)
		name := fmt.Sprintf("p.index%d", size)
		fn := pkg.NewFunc(name, sig, GoDecl)
		fn.SetEscapeStackBytes(llabi.MaxEscapeStackBytes)
		b := fn.MakeBody(1)
		b.Return(b.Index(b.Param(0), prog.Val(1), func() (Expr, bool) { return Nil, false }))
		b.EndBuild()

		ir := pkg.Module().NamedFunction(name).String()
		wantStack := size == llabi.MaxStackVarSize
		if strings.Contains(ir, "alloca [") != wantStack || strings.Contains(ir, "AllocAtomicU") == wantStack {
			t.Fatalf("%s uses the wrong storage for its private array copy:\n%s", name, ir)
		}
		if !strings.Contains(ir, fmt.Sprintf("store [%d x i8] %%0,", size)) || !strings.Contains(ir, "load i8, ptr") {
			t.Fatalf("%s did not read from a copy of the array argument:\n%s", name, ir)
		}
	}
}
