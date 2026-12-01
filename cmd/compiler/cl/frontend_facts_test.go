package cl

import (
	"testing"

	"github.com/xgo-dev/llgo/ssa"
)

func TestImportedFrontendPreservesCallerAndRecoverContracts(t *testing.T) {
	dep, root := buildCallerFrameSSAProgram(t, "example/dep", `package dep
import "runtime"
func Where(){runtime.Caller(0)}
func Catch(){recover();runtime.Caller(0)}
func Add(x int)int{return x+1}
type Marker struct{}
func (Marker) Inspect(){runtime.Caller(0)}
`, "example/root", `package root
import "example/dep"
func Run(){defer dep.Catch();dep.Where()}
func Inspect(m dep.Marker){m.Inspect()}
`)
	cold := NewCallerTracking()
	cold.Precompute([]*ssa.Package{dep, root})
	want := cold.ExportFrontendFacts(root, root.Func("Run"))
	if !runtimeCallerFuncSet(cold, root)[root.Func("Inspect")] {
		t.Fatal("fixture did not exercise a caller of an imported method")
	}
	imports := make(map[*ssa.Function]FrontendFacts)
	for _, member := range dep.Members {
		if fn, ok := member.(*ssa.Function); ok {
			imports[fn] = cold.ExportFrontendFacts(dep, fn)
		}
	}
	for _, fn := range cold.MaterializeFrontendMethods([]*ssa.Package{dep}, nil)[dep] {
		imports[fn] = cold.ExportFrontendFacts(dep, fn)
	}
	if !imports[dep.Func("Where")].CallerBase || !imports[dep.Func("Catch")].UsesRecover {
		t.Fatal("fixture did not exercise caller/recover contracts")
	}
	if imports[dep.Func("Add")].InlineCost > inlineBodyBudget {
		t.Fatal("eligible inline-body contract was not exported")
	}
	for fn := range imports {
		fn.Blocks = nil
	}
	warm := NewCallerTracking()
	warm.ImportFrontendFacts(dep, imports)
	warm.Precompute([]*ssa.Package{dep, root})
	if got := warm.ExportFrontendFacts(root, root.Func("Run")); got != want {
		t.Fatalf("caller behavior changed with opaque dependency: got %+v want %+v", got, want)
	}
	if !runtimeCallerFuncSet(warm, root)[root.Func("Inspect")] {
		t.Fatal("caller frame lost after importing method facts")
	}
	if !warm.recoverAnalysis().functionUsesRecover(dep.Func("Catch")) {
		t.Fatal("recover classification was inferred from an empty body")
	}
}
