package cl

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"runtime"
	"strings"
	"testing"

	"github.com/goplus/gogen/packages"
	llssa "github.com/xgo-dev/llgo/ssa"
	"github.com/xgo-dev/llvm"
	"golang.org/x/tools/go/ssa"
	"golang.org/x/tools/go/ssa/ssautil"
)

func compileOpenDeferIR(t *testing.T, src string, target *llssa.Target, gcRoots bool) string {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "opendefer.go", src, parser.ParseComments)
	if err != nil {
		t.Fatal(err)
	}
	files := []*ast.File{file}
	imp := packages.NewImporter(fset)
	info := &types.Info{
		Types:      make(map[ast.Expr]types.TypeAndValue),
		Defs:       make(map[*ast.Ident]types.Object),
		Uses:       make(map[*ast.Ident]types.Object),
		Implicits:  make(map[ast.Node]types.Object),
		Selections: make(map[*ast.SelectorExpr]*types.Selection),
		Scopes:     make(map[ast.Node]*types.Scope),
	}
	pkg, _, err := ssautil.BuildPackage(&types.Config{Importer: imp}, fset, types.NewPackage(file.Name.Name, file.Name.Name), files, ssa.InstantiateGenerics)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := (&types.Config{Importer: imp}).Check(file.Name.Name, fset, files, info); err != nil {
		t.Fatal(err)
	}
	checks := CollectReceiverNilChecks(files, info)
	prog := newLLSSAProgForTarget(t, target)
	defer prog.Dispose()
	if target == nil {
		prog.TypeSizes(types.SizesFor("gc", runtime.GOARCH))
	}
	prog.EnableGCRoots(gcRoots)
	compiled, _, err := NewPackageExWithEmbedMetaOptions(
		prog, nil, nil, nil, pkg, files, nil, false,
		Options{ReceiverNilChecks: checks},
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := llvm.VerifyModule(compiled.Module(), llvm.ReturnStatusAction); err != nil {
		t.Fatalf("VerifyModule failed: %v\n%s", err, compiled.Module().String())
	}
	return compiled.String()
}

func TestOpenCodedDeferSetjmpElisionIR(t *testing.T) {
	const src = `package opendefer

type Lock struct{ state int }

//go:noinline
func (l *Lock) Lock() { l.state = 1 }

//go:noinline
func (l *Lock) Unlock() { l.state = 0 }

type Counter struct {
	mu Lock
	n  int
	m  map[string]int
}

var Sink int
var Work func()

//go:noinline
func record(v int) { Sink += v }

// Positive cases: MUST elide ThreadDeferSlot / sigsetjmp / indirectbr.

func deferredPanic(v any) {
	defer panic(v)
}

func lockGet(c *Counter) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.n
}

func lockMapGet(c *Counter, k string) (int, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	v, ok := c.m[k]
	return v, ok
}

func condPanicFree(cond bool, x int) int {
	if cond {
		defer record(x)
	}
	return x + 1
}

func mutuallyExclusiveDefers(cond bool, x int) int {
	if cond {
		defer record(x)
	} else {
		defer record(x + 2)
	}
	return x * 3
}

func multiReturnPanicFree(x int) int {
	defer record(x)
	if x > 0 {
		return x + 1
	}
	return x - 1
}

func namedReturnClosure(x int) (res int) {
	defer func() { res += 10 }()
	res = x + 5
	return
}

func guardedPtrDeref(p *int) int {
	if p == nil {
		return 0
	}
	defer record(1)
	return *p
}

// Negative / adversarial cases: MUST retain ThreadDeferSlot + sigsetjmp.

func deferredPanicWithCall(v any) {
	defer panic(v)
	Work()
}

func callsUnknown(x int) int {
	defer record(x)
	Work()
	return x
}

func twoDefersSamePath(x int) int {
	defer record(x)
	defer record(x + 1)
	return x
}

func uncheckedPtrDeref(p *int) int {
	defer record(1)
	return *p
}

func divNonConst(a, b int) int {
	defer record(1)
	return a / b
}

func signedShiftNonConst(a, n int) int {
	defer record(1)
	return a << n
}

func ifaceEqual(a, b any) bool {
	defer record(1)
	return a == b
}

func mapWrite(m map[string]int, k string, v int) {
	defer record(1)
	m[k] = v
}

func mapReadAnyKey(m map[any]int, k any) int {
	defer record(1)
	return m[k]
}

func sliceIndex(s []int, i int) int {
	defer record(1)
	return s[i]
}

func typeAssertUnchecked(x any) int {
	defer record(1)
	return x.(int)
}

func deferWithRecover() {
	defer func() { _ = recover() }()
}

func deferInLoop(n int) {
	for i := 0; i < n; i++ {
		defer record(i)
	}
}

func rangeNilArrayThenDeref(p *[3]int) [3]int {
	for i := range *p {
		Sink += i
	}
	defer record(1)
	return *p
}

type BigArr [1024]int

func deferredLargeMakeInterfaceDeref(p *BigArr) any {
	defer record(1)
	return *p
}

type BigZeroCmp struct {
	a [16]int
}

func deferredStructZeroCompareDeref(p *BigZeroCmp) bool {
	defer record(1)
	return *p == BigZeroCmp{}
}

func stringConcatTwoAfterDefer(a, b string) string {
	defer record(1)
	return a + b
}

func stringConcatThreeAfterDefer(s string) string {
	defer record(1)
	return s + s + s
}

func runeToStringAfterDefer(r rune) string {
	defer record(1)
	return string(r)
}
`
	elidedFuncs := []string{
		"opendefer.deferredPanic",
		"opendefer.lockGet",
		"opendefer.lockMapGet",
		"opendefer.condPanicFree",
		"opendefer.mutuallyExclusiveDefers",
		"opendefer.multiReturnPanicFree",
		"opendefer.namedReturnClosure",
		"opendefer.guardedPtrDeref",
	}
	retainedFuncs := []string{
		"opendefer.deferredPanicWithCall",
		"opendefer.callsUnknown",
		"opendefer.twoDefersSamePath",
		"opendefer.uncheckedPtrDeref",
		"opendefer.divNonConst",
		"opendefer.signedShiftNonConst",
		"opendefer.ifaceEqual",
		"opendefer.mapWrite",
		"opendefer.mapReadAnyKey",
		"opendefer.sliceIndex",
		"opendefer.typeAssertUnchecked",
		"opendefer.deferWithRecover",
		"opendefer.deferInLoop",
		"opendefer.rangeNilArrayThenDeref",
		"opendefer.deferredLargeMakeInterfaceDeref",
		"opendefer.deferredStructZeroCompareDeref",
		"opendefer.stringConcatTwoAfterDefer",
		"opendefer.stringConcatThreeAfterDefer",
		"opendefer.runeToStringAfterDefer",
	}

	for _, target := range []llssa.Target{
		{GOOS: "linux", GOARCH: "amd64"},
		{GOOS: "darwin", GOARCH: "arm64"},
		{GOOS: "windows", GOARCH: "386"},
		{GOOS: "wasip1", GOARCH: "wasm"},
	} {
		t.Run(target.GOOS+"/"+target.GOARCH, func(t *testing.T) {
			ir := compileOpenDeferIR(t, src, &target, target.GOARCH == "wasm")
			for _, name := range elidedFuncs {
				fnIR := llvmFunction(t, ir, name)
				for _, forbidden := range []string{"ThreadDeferSlot", "sigsetjmp", "setjmp", "indirectbr", "blockaddress"} {
					if strings.Contains(fnIR, forbidden) {
						t.Errorf("%s unexpectedly retained %q:\n%s", name, forbidden, fnIR)
					}
				}
			}
			for _, name := range retainedFuncs {
				fnIR := llvmFunction(t, ir, name)
				if !strings.Contains(fnIR, "ThreadDeferSlot") {
					t.Errorf("%s unexpectedly elided ThreadDeferSlot:\n%s", name, fnIR)
				}
			}
		})
	}
}
