package ssa

import (
	"go/types"
	"testing"

	"github.com/xgo-dev/llvm"
)

func TestInlineCallHookOnlyForDirectCall(t *testing.T) {
	Initialize(InitAllTargets | InitAllTargetInfos | InitAllTargetMCs)
	prog := NewProgram(&Target{GOOS: "linux", GOARCH: "amd64"})
	defer prog.Dispose()
	setTestRuntime(t, prog)
	pkg := prog.NewPackage("p", "example.com/p")
	direct := pkg.NewFunc("example.com/p.direct", NoArgsNoRet, GoDecl)
	param := types.NewTuple(types.NewVar(0, nil, "callback", NoArgsNoRet))
	caller := pkg.NewFunc("example.com/p.caller", types.NewSignatureType(nil, nil, nil, param, nil, false), GoDecl)
	b := caller.MakeBody(1)

	var requested []string
	b.InlineCallHook = func(name string) { requested = append(requested, name) }
	b.InlineCall(direct.Expr)
	b.InlineCall(caller.Param(0))
	b.Return()
	b.EndBuild()
	if len(requested) != 1 || requested[0] != direct.Name() {
		t.Fatalf("inline requests = %v, want just %s", requested, direct.Name())
	}
	if err := llvm.VerifyModule(pkg.Module(), llvm.ReturnStatusAction); err != nil {
		t.Fatal(err)
	}
}
