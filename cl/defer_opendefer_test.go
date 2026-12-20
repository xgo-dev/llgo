package cl

import (
	"fmt"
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

import "unsafe"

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
	defer record(1)
	if p == nil {
		return 0
	}
	return *p
}

func arithmetic(a int, b uint, x float64) (int, float64, int64) {
	defer record(1)
	return -a + ((a|2) &^ (a^3)) / 7 + a%5 + (a<<b) + (a>>2), x/x, int64(a)
}

func safeBuiltins(a, b []int, x any, c complex64) (int, bool, complex64) {
	defer record(1)
	_, ok := x.(int)
	return max(len(a), cap(b)), ok, complex(real(c), imag(c))
}

func nonNilArray(p *[3]int, a [3]int) int {
	if nil != p {
		defer record(1)
		p[0] = a[1]
		return p[2]
	}
	return 0
}

type SmallKey struct{ a [2]int }
type InterfaceKey struct{ a [2]any }

func concreteCompositeKey(m map[SmallKey]int, k SmallKey) int {
	defer record(1)
	return m[k]
}

func interfaceCompositeKey(m map[InterfaceKey]int, k InterfaceKey) int {
	defer record(1)
	return m[k]
}

func checkedBeforeRegistration(p *int) int {
	*p = 17
	defer record(1)
	return *p
}

func dereferencedBeforeRegistration(p *int) int {
	first := *p
	defer record(1)
	return first + *p
}

func addrOfProvenArrayElement(p *[3]int) *int {
	if p == nil {
		return nil
	}
	defer record(1)
	return &p[2]
}

func selectArrayValue(a [3]int) int {
	defer record(1)
	return struct{ a [3]int }{a}.a[1]
}

func neverReturns() {
	defer record(1)
	for {}
}

func deferInRangeFunc(seq func(func(int) bool)) {
	for v := range seq {
		defer record(v)
	}
}


func checkedInSibling(p *int, yes bool) int {
	if yes {
		*p = 17
	}
	defer record(1)
	return *p
}

func methodValueAfterRegistration(c *Counter) func() {
	defer record(1)
	return c.mu.Unlock
}

func checkedBoxAndCompare(p *BigArr, q *BigZeroCmp) (any, bool) {
	if p == nil || q == nil {
		return nil, false
	}
	defer record(1)
	return *p, *q == BigZeroCmp{}
}

func indexArrayDynamically(a [3]int, n int) int {
	defer record(1)
	return a[n]
}

func receivesAfterDefer(ch chan int) int {
	defer record(1)
	return <-ch
}

func receiverCheckedAtRegistration(c *Counter) int {
	defer (*c).mu.Unlock()
	return c.n
}

func directReceiverCheckedAtRegistration(l *Lock) int {
	defer (*l).Unlock()
	return l.state
}

func localReceiverNeedsNoCheck() int {
	var l Lock
	l.Lock()
	defer l.Unlock()
	return l.state
}

func methodValueNeedsCheck(l *Lock) func() {
	defer record(1)
	return (*l).Unlock
}

func deferredCheckFailedInSibling(p *int, q bool) int {
	defer record(1)
	if q && p != nil {
		return *p
	}
	return *p
}

func branchConditionWithNoComparison(p *int, q bool) int {
	defer record(1)
	if q {
		return 0
	}
	return *p
}

func effectfulArrayRange(f func() *[3]int) int {
	for i := range *f() {
		Sink += i
	}
	defer record(1)
	return Sink
}

func discardedDerefProvesNonNil(p *int) int {
	_ = *p
	defer record(1)
	return *p
}

var Empty struct{ field struct{} }

func zeroSizedGlobalsAreNonNil() struct{} {
	p := &Empty
	x := p.field
	p.field = x
	defer record(1)
	return p.field
}

var libc_sched_yield_trampoline_addr uintptr

func trampolineAddress() uintptr { return libc_sched_yield_trampoline_addr }


func convertPointer(p *int) unsafe.Pointer {
	defer record(1)
	return unsafe.Pointer(p)
}

func builtinMayPanic(v []int) []int {
	defer record(1)
	return append(v, 9)
}

type Worker interface { Do() }

func invokeAfterDefer(w Worker) {
	defer record(1)
	w.Do()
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

type BigArr [1 << 19]int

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

func stringEqualAfterDefer(a, b string) bool {
	defer record(1)
	return a == b
}

func stringOrderAfterDefer(a, b string) bool {
	defer record(1)
	return a < b
}

func stringMinAfterDefer(a, b string) string {
	defer record(1)
	return min(a, b)
}

func stringKeyAfterDefer(m map[[1]string]int, key [1]string) int {
	defer record(1)
	return m[key]
}

func runeToStringAfterDefer(r rune) string {
	defer record(1)
	return string(r)
}
`
	elidedFuncs := []string{
		"opendefer.deferredPanic",
		"opendefer.condPanicFree",
		"opendefer.mutuallyExclusiveDefers",
		"opendefer.multiReturnPanicFree",
		"opendefer.namedReturnClosure",
		"opendefer.arithmetic",
		"opendefer.addrOfProvenArrayElement",
		"opendefer.selectArrayValue",
		"opendefer.neverReturns",
		"opendefer.localReceiverNeedsNoCheck",
		"opendefer.effectfulArrayRange",
		"opendefer.zeroSizedGlobalsAreNonNil",
		"opendefer.safeBuiltins",
		"opendefer.concreteCompositeKey",
		"opendefer.convertPointer",
	}
	retainedFuncs := []string{
		"opendefer.checkedBoxAndCompare",
		"opendefer.dereferencedBeforeRegistration",
		"opendefer.checkedBeforeRegistration",
		"opendefer.discardedDerefProvesNonNil",
		"opendefer.directReceiverCheckedAtRegistration",
		"opendefer.receiverCheckedAtRegistration",
		"opendefer.guardedPtrDeref",
		"opendefer.lockMapGet",
		"opendefer.lockGet",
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
		"opendefer.stringEqualAfterDefer",
		"opendefer.stringOrderAfterDefer",
		"opendefer.stringMinAfterDefer",
		"opendefer.stringKeyAfterDefer",
		"opendefer.runeToStringAfterDefer",
		"opendefer.interfaceCompositeKey",
		"opendefer.checkedInSibling",
		"opendefer.methodValueAfterRegistration",
		"opendefer.indexArrayDynamically",
		"opendefer.nonNilArray",
		"opendefer.deferInRangeFunc",
		"opendefer.builtinMayPanic",
		"opendefer.invokeAfterDefer",
		"opendefer.receivesAfterDefer",
		"opendefer.methodValueNeedsCheck",
		"opendefer.deferredCheckFailedInSibling",
		"opendefer.branchConditionWithNoComparison",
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

func TestOpenCodedDeferUsesTargetActivationLimit(t *testing.T) {
	for _, target := range []struct {
		llssa.Target
		bits int
	}{
		{llssa.Target{GOOS: "wasip1", GOARCH: "wasm"}, 32},
		{llssa.Target{GOOS: "linux", GOARCH: "amd64"}, 64},
	} {
		t.Run(target.GOARCH, func(t *testing.T) {
			var source strings.Builder
			source.WriteString("package limits\nvar sink int\nfunc record(n int) { sink += n }\n")
			for _, sites := range []int{target.bits, target.bits + 1} {
				fmt.Fprintf(&source, "func choose%d(n int) { switch n {\n", sites)
				for i := 0; i < sites; i++ {
					fmt.Fprintf(&source, "case %d: defer record(%d)\n", i, i)
				}
				source.WriteString("} }\n")
			}
			ir := compileOpenDeferIR(t, source.String(), &target.Target, false)
			for _, sites := range []int{target.bits, target.bits + 1} {
				name := fmt.Sprintf("limits.choose%d", sites)
				fn := llvmFunction(t, ir, name)
				if got, want := strings.Contains(fn, "ThreadDeferSlot"), sites > target.bits; got != want {
					t.Errorf("%s runtime defer frame = %v, want %v", name, got, want)
				}
			}
		})
	}
}
