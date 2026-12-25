package goir_test

import (
	"encoding/binary"
	"go/ast"
	"go/parser"
	"go/token"
	gotypes "go/types"
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/types"
)

type fakeImporter struct {
	pkgs map[string]*gotypes.Package
}

func (f fakeImporter) Import(path string) (*gotypes.Package, error) {
	if p, ok := f.pkgs[path]; ok {
		return p, nil
	}
	return nil, gotypes.Error{Msg: "unknown package " + path}
}

func makeStubPkg(path, name string, build func(p *gotypes.Package)) *gotypes.Package {
	p := gotypes.NewPackage(path, name)
	build(p)
	p.MarkComplete()
	return p
}

func buildFromSource(
	t *testing.T,
	pkgPath string,
	src string,
	spec *target.Spec,
	scope directive.PackageScope,
	imp gotypes.Importer,
	embedFiles map[string][]byte,
) *goir.Package {
	t.Helper()
	if spec == nil {
		var err error
		spec, err = target.Resolve("linux", "amd64", "")
		if err != nil {
			t.Fatalf("target.Resolve: %v", err)
		}
	}
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "main.go", src, parser.ParseComments)
	if err != nil {
		t.Fatalf("ParseFile failed: %v\n%s", err, src)
	}
	fd := directive.ParseFile(fset, file, spec.GOOS, spec.GOARCH, scope)
	info := &gotypes.Info{
		Types:      make(map[ast.Expr]gotypes.TypeAndValue),
		Instances:  make(map[*ast.Ident]gotypes.Instance),
		Defs:       make(map[*ast.Ident]gotypes.Object),
		Uses:       make(map[*ast.Ident]gotypes.Object),
		Implicits:  make(map[ast.Node]gotypes.Object),
		Selections: make(map[*ast.SelectorExpr]*gotypes.Selection),
		Scopes:     make(map[ast.Node]*gotypes.Scope),
	}
	tcfg := types.Config{
		Target:    spec,
		GoVersion: "go1.24",
		Scope:     scope,
		Importer:  imp,
	}
	tpkg, err := tcfg.Check(fset, pkgPath, []*ast.File{file}, []*directive.FileDirectives{fd}, info)
	if err != nil {
		t.Fatalf("types.Config.Check failed: %v", err)
	}
	bcfg := goir.BuildConfig{
		Dirs:         []*directive.FileDirectives{fd},
		GOOS:         spec.GOOS,
		GOARCH:       spec.GOARCH,
		Scope:        scope,
		GoWordSize:   spec.WordSize(),
		PhysAddrSize: spec.PtrSize(),
		EmbedFiles:   embedFiles,
	}
	pkg, err := goir.BuildPackage(bcfg, tpkg, fset, []*ast.File{file}, info)
	if err != nil {
		t.Fatalf("BuildPackage failed: %v", err)
	}
	if !pkg.IsFrozen() {
		t.Fatal("BuildPackage must return a verified, frozen Package")
	}
	if err := pkg.Verify(); err != nil {
		t.Fatalf("pkg.Verify() failed on built package: %v", err)
	}
	return pkg
}

func countOp(fn goir.Func, op goir.Op) int {
	n := 0
	for bi := range fn.NumBlocks() {
		b := fn.BlockAt(bi)
		for vi := range b.NumValues() {
			if fn.Value(b.ValueID(vi)).Op() == op {
				n++
			}
		}
	}
	return n
}

func TestBuildArithmeticControlFlowAndSSA(t *testing.T) {
	src := `package arith

func Add(a, b int) int {
	c := a + b
	c += 1
	c--
	return c
}

func ShortCircuit(a, b int) bool {
	return a > 0 && b > 0 || a == 42
}

func SumLoop(n int) int {
	sum := 0
	for i := 0; i < n; i++ {
		if i == 3 {
			continue
		}
		if i == 10 {
			break
		}
		sum += i
	}
	return sum
}

func LabeledAndGoto(n int) int {
	total := 0
outer:
	for i := 0; i < n; i++ {
		for j := 0; j < n; j++ {
			if i+j > 5 {
				break outer
			}
			if j == 1 {
				continue outer
			}
			total += i + j
		}
	}
	if total == 0 {
		goto done
	}
	total += 1
done:
	return total
}

func SwitchTest(x int) int {
	res := 0
	switch x {
	case 1, 2:
		res = 10
		fallthrough
	case 3:
		res += 5
	default:
		res = -1
	}
	switch {
	case res > 10:
		return res
	default:
		return res + 1
	}
}

func SwapAndNamed(a, b int) (x, y int) {
	x, y = a, b
	x, y = y, x
	if a >= 0 {
		return
		x = 999 // unreachable dead code after return
	}
	return
}

func Fib(n int) int {
	if n <= 1 {
		return n
	}
	return Fib(n-1) + Fib(n-2)
}
`
	pkg := buildFromSource(t, "example.com/arith", src, nil, directive.ScopeUser, nil, nil)

	// Mem2Reg must promote pure scalar locals in Add to pure SSA with zero allocs/loads/stores.
	fnAdd := pkg.Func("example.com/arith.Add")
	if !fnAdd.IsDefined() {
		t.Fatal("missing example.com/arith.Add")
	}
	if countOp(fnAdd, goir.OpAlloc) != 0 || countOp(fnAdd, goir.OpLoad) != 0 || countOp(fnAdd, goir.OpStore) != 0 {
		t.Fatalf("expected Mem2Reg to eliminate all scalar allocas in Add:\n%s", fnAdd.String())
	}
	if countOp(fnAdd, goir.OpInitMem) != 0 {
		t.Fatalf("pure arithmetic function Add should not require OpInitMem:\n%s", fnAdd.String())
	}

	// ShortCircuit must compile to clean SSA with OpPhi.
	fnSC := pkg.Func("example.com/arith.ShortCircuit")
	if countOp(fnSC, goir.OpPhi) == 0 || countOp(fnSC, goir.OpAlloc) != 0 {
		t.Fatalf("expected ShortCircuit to use OpPhi with zero allocas:\n%s", fnSC.String())
	}

	// SumLoop must have OpPhi for loop induction/accumulator, zero allocas, and HasLoop=true.
	fnLoop := pkg.Func("example.com/arith.SumLoop")
	if countOp(fnLoop, goir.OpPhi) < 2 || countOp(fnLoop, goir.OpAlloc) != 0 {
		t.Fatalf("expected SumLoop to promote i and sum to OpPhi:\n%s", fnLoop.String())
	}

	// SwitchTest must emit a native BlockSwitch for integer constant switch.
	fnSw := pkg.Func("example.com/arith.SwitchTest")
	hasBlockSwitch := false
	for bi := range fnSw.NumBlocks() {
		if fnSw.BlockAt(bi).Kind() == goir.BlockSwitch {
			hasBlockSwitch = true
			break
		}
	}
	if !hasBlockSwitch {
		t.Fatalf("expected SwitchTest to emit BlockSwitch:\n%s", fnSw.String())
	}

	// Verify RawSummary accuracy.
	sum := pkg.Summary()
	if sum == nil || sum.Hash == ([32]byte{}) {
		t.Fatal("missing or zero RawSummary")
	}
	addSum, ok := sum.Func("example.com/arith.Add")
	if !ok || !addSum.IsLocallyPureLeaf() || !addSum.InlineCandidate || addSum.InlineBodyHash == ([32]byte{}) {
		t.Fatalf("unexpected Add FuncSummary: %+v", addSum)
	}
	loopSum, ok := sum.Func("example.com/arith.SumLoop")
	if !ok || !loopSum.HasLoop || loopSum.LocalSuspend || loopSum.LocalSafepoint {
		t.Fatalf("unexpected SumLoop FuncSummary: %+v", loopSum)
	}
	fibSum, ok := sum.Func("example.com/arith.Fib")
	if !ok || !slices.Contains(fibSum.DirectCalls, "example.com/arith.Fib") {
		t.Fatalf("expected Fib DirectCalls to include self-recursion: %+v", fibSum)
	}
}

func TestBuildDeferPanicRecoverAndConcurrency(t *testing.T) {
	src := `package conc

func SafeDiv(a, b int) (res int) {
	defer func() {
		if recover() != nil {
			res = -1
		}
	}()
	if b == 0 {
		panic("div by zero")
	}
	return a / b
}

func Worker(ch chan int, out chan<- int) {
	defer close(out)
	for v := range ch {
		out <- v * 2
	}
}

func SelectBlocking(a, b <-chan int, c chan<- int) int {
	select {
	case v := <-a:
		return v
	case v, ok := <-b:
		if !ok {
			return -1
		}
		return v
	case c <- 7:
		return 7
	}
}

func SelectNonBlocking(a <-chan int) int {
	select {
	case v := <-a:
		return v
	default:
		return 0
	}
}

func SpawnDemo() int {
	ch := make(chan int, 1)
	out := make(chan int, 1)
	go Worker(ch, out)
	go func(x int) {
		ch <- x
		close(ch)
	}(21)
	v, ok := <-out
	if !ok {
		return 0
	}
	return v + len(ch) + cap(out)
}
`
	pkg := buildFromSource(t, "example.com/conc", src, nil, directive.ScopeUser, nil, nil)
	sum := pkg.Summary()

	safeDiv := pkg.Func("example.com/conc.SafeDiv")
	if countOp(safeDiv, goir.OpDeferPush) != 1 || countOp(safeDiv, goir.OpDeferRun) != 1 || countOp(safeDiv, goir.OpPanic) != 1 {
		t.Fatalf("unexpected SafeDiv defer/panic ops:\n%s", safeDiv.String())
	}
	// Named return `res` is captured by deferred closure so it must remain allocated in memory!
	if countOp(safeDiv, goir.OpHeapAlloc) == 0 {
		t.Fatalf("expected captured named return `res` to remain in heap cell:\n%s", safeDiv.String())
	}
	safeSum, ok := sum.Func("example.com/conc.SafeDiv")
	if !ok || !safeSum.LocalSafepoint || safeSum.InlineCandidate || safeSum.RuntimeInit&goir.UsesPanic == 0 {
		t.Fatalf("unexpected SafeDiv summary: %+v", safeSum)
	}
	if !slices.Contains(safeSum.DirectCalls, "example.com/conc.SafeDiv$func1") {
		t.Fatalf("expected SafeDiv DirectCalls to record deferred closure body: %+v", safeSum.DirectCalls)
	}

	fnDeferBody := pkg.Func("example.com/conc.SafeDiv$func1")
	if !fnDeferBody.IsDefined() || countOp(fnDeferBody, goir.OpRecover) != 1 || countOp(fnDeferBody, goir.OpClosureEnv) != 1 {
		t.Fatalf("unexpected deferred closure body:\n%s", fnDeferBody.String())
	}

	workerSum, ok := sum.Func("example.com/conc.Worker")
	if !ok || !workerSum.LocalSuspend || !workerSum.LocalSafepoint || workerSum.RuntimeInit&goir.UsesConcurrency == 0 {
		t.Fatalf("unexpected Worker summary: %+v", workerSum)
	}

	blkSelSum, _ := sum.Func("example.com/conc.SelectBlocking")
	if !blkSelSum.LocalSuspend {
		t.Fatalf("blocking select must set LocalSuspend=true: %+v", blkSelSum)
	}
	nbSelSum, _ := sum.Func("example.com/conc.SelectNonBlocking")
	if nbSelSum.LocalSuspend {
		t.Fatalf("non-blocking select with default should not mark LocalSuspend=true: %+v", nbSelSum)
	}

	spawnSum, _ := sum.Func("example.com/conc.SpawnDemo")
	if !spawnSum.LocalSuspend || !spawnSum.LocalSafepoint || !slices.Contains(spawnSum.DataRefs, "example.com/conc.Worker") || slices.Contains(spawnSum.DirectCalls, "example.com/conc.Worker") {
		t.Fatalf("unexpected SpawnDemo summary: %+v", spawnSum)
	}
}

func TestBuildDirectivesAndForeignCalls(t *testing.T) {
	t.Run("LinuxDirectives", func(t *testing.T) {
		src := `package dirs

import "unsafe"

//llgo:cdecl
type CCallback func(int32) int32

//llgo:link cPuts C.puts
func cPuts(s *byte) int32 { return 0 }

//llgo:link cFast C.fast_math
//llgo:nonblocking
func cFast(x int32) int32 { return 0 }

//go:noescape
//go:linkname extNoEsc runtime.extNoEsc
func extNoEsc(p *int)

//go:noinline
func NoInl(x int) int { return x + 1 }

//go:uintptrescapes
func SyscallLike(p uintptr) uintptr { return p }

//export ExportedAdd
func ExportedAdd(a, b int32) int32 { return a + b }

func CallBlocking(s *byte) int32 {
	return cPuts(s)
}

func CallNonBlocking(x int32) int32 {
	return cFast(x)
}

func CallUintptrEsc(x *int) uintptr {
	return SyscallLike(uintptr(unsafe.Pointer(x)))
}

func CallNativePtr(cb CCallback, x int32) int32 {
	return cb(x)
}
`
		pkg := buildFromSource(t, "example.com/dirs", src, nil, directive.ScopeUser, nil, nil)
		sum := pkg.Summary()

		// //go:noinline
		fnNoInl := pkg.Func("example.com/dirs.NoInl")
		if !fnNoInl.IsNoInline() {
			t.Fatal("expected NoInl to carry PolicyNoInline")
		}
		if s, _ := sum.Func("example.com/dirs.NoInl"); s.InlineCandidate {
			t.Fatal("NoInl must not be marked InlineCandidate")
		}

		// //go:uintptrescapes + OpKeepAlive at call site
		fnUptr := pkg.Func("example.com/dirs.SyscallLike")
		if !fnUptr.HasUintptrEscapes() {
			t.Fatal("expected SyscallLike to carry PolicyUintptrEscapes")
		}
		if s, _ := sum.Func("example.com/dirs.SyscallLike"); s.InlineCandidate {
			t.Fatal("PolicyUintptrEscapes function must not be marked InlineCandidate")
		}
		fnCallUptr := pkg.Func("example.com/dirs.CallUintptrEsc")
		if countOp(fnCallUptr, goir.OpKeepAlive) != 1 {
			t.Fatalf("expected OpKeepAlive for //go:uintptrescapes call site:\n%s", fnCallUptr.String())
		}

		// //llgo:link C.puts (blocking) vs //llgo:nonblocking C.fast_math
		putsDecl := pkg.Func("puts")
		if !putsDecl.Valid() || !putsDecl.IsDecl() || putsDecl.Sig().CallConv() != directive.CallConvCdecl {
			t.Fatalf("expected cdecl decl for puts, got valid=%v decl=%v", putsDecl.Valid(), putsDecl.IsDecl())
		}
		fastDecl := pkg.Func("fast_math")
		if !fastDecl.Valid() || !fastDecl.IsDecl() || fastDecl.Policy()&goir.PolicyNonBlocking == 0 {
			t.Fatalf("expected nonblocking decl for fast_math, got policy=%#x", fastDecl.Policy())
		}

		blkSum, _ := sum.Func("example.com/dirs.CallBlocking")
		if !blkSum.LocalSafepoint {
			t.Fatalf("blocking C.puts call must set LocalSafepoint=true: %+v", blkSum)
		}
		nbSum, _ := sum.Func("example.com/dirs.CallNonBlocking")
		if nbSum.LocalSafepoint {
			t.Fatalf("nonblocking C.fast_math call must NOT set LocalSafepoint: %+v", nbSum)
		}

		// //go:noescape external decl
		noEscSum, ok := sum.Func("runtime.extNoEsc")
		if !ok || noEscSum.Escape.NoEscapeParamMask != 0b1 {
			t.Fatalf("expected //go:noescape decl to set NoEscapeParamMask=1, got %+v", noEscSum)
		}

		// //export ExportedAdd
		expFn := pkg.Func("ExportedAdd")
		if !expFn.IsDefined() || !expFn.IsExported() || !sum.HasCCallback {
			t.Fatalf("expected ExportedAdd with PolicyExported and HasCCallback=true")
		}

		// //llgo:cdecl type has IsNativeFunc=true and HasPointers=false
		cbT := pkg.Func("example.com/dirs.CallNativePtr").Sig().Param(0)
		if !cbT.IsNativeFunc() || cbT.HasPointers() {
			t.Fatalf("expected CCallback to be native non-GC func pointer: %+v", cbT)
		}
	})

	t.Run("WasmImportExportAndRuntimeTLS", func(t *testing.T) {
		specWasm, err := target.Resolve("wasip1", "wasm", "")
		if err != nil {
			t.Fatalf("target.Resolve(wasip1/wasm): %v", err)
		}
		src := `package wasmrt

//llgointernal:tls
var curG uintptr

//go:wasmimport env host_log
func hostLog(x int32)

//go:wasmexport run
func Run(x int32) int32 {
	hostLog(x)
	return int32(curG) + x
}
`
		pkg := buildFromSource(t, "runtime", src, specWasm, directive.ScopeRuntime, nil, nil)
		if pkg.WordSize() != 8 || pkg.AddrSize() != 4 {
			t.Fatalf("expected wasip1/wasm word=8 addr=4, got %d/%d", pkg.WordSize(), pkg.AddrSize())
		}
		if pkg.NumGlobals() != 1 || !pkg.Global(0).IsTLS() {
			t.Fatalf("expected 1 TLS global curG, got %d globals", pkg.NumGlobals())
		}
		if !pkg.Func("env.host_log").IsDecl() {
			t.Fatal("expected bodyless decl for //go:wasmimport env.host_log")
		}
		runFn := pkg.Func("run")
		if !runFn.IsDefined() || !runFn.IsExported() || !runFn.SuppressLoopPreempt() || !runFn.SkipCrossPkgInline() {
			t.Fatalf("unexpected runtime wasmexport policy on run: %#x", runFn.Policy())
		}
	})
}

func TestBuildEscapeSummariesAndLocalDataflow(t *testing.T) {
	src := `package esc

var globalSink *int

func ReadOnly(b []byte) byte {
	return b[0]
}

func Mutate(b []byte) {
	b[0] = 1
}

func Leak(p *int) {
	globalSink = p
}

func ReturnSecond(a, b *int) (*int, int) {
	return b, *a
}
`
	pkg := buildFromSource(t, "example.com/esc", src, nil, directive.ScopeUser, nil, nil)
	sum := pkg.Summary()

	ro, _ := sum.Func("example.com/esc.ReadOnly")
	if ro.Escape.NoEscapeParamMask != 0b1 || ro.Escape.ReadOnlyParamMask != 0b1 || ro.Escape.RetAliasParamMask != 0 {
		t.Fatalf("ReadOnly escape summary wrong: %+v", ro.Escape)
	}

	mut, _ := sum.Func("example.com/esc.Mutate")
	if mut.Escape.NoEscapeParamMask != 0b1 || mut.Escape.ReadOnlyParamMask != 0 {
		t.Fatalf("Mutate escape summary wrong: %+v", mut.Escape)
	}

	leak, _ := sum.Func("example.com/esc.Leak")
	if leak.Escape.NoEscapeParamMask != 0 {
		t.Fatalf("Leak must mark param 0 escaping: %+v", leak.Escape)
	}

	ret2, _ := sum.Func("example.com/esc.ReturnSecond")
	if ret2.Escape.NoEscapeParamMask != 0b11 || ret2.Escape.ReadOnlyParamMask != 0b11 ||
		ret2.Escape.RetAliasParamMask != 0b10 || !slices.Equal(ret2.Escape.RetSlotParamMasks, []uint64{0b10}) {
		t.Fatalf("ReturnSecond escape summary wrong: %+v", ret2.Escape)
	}
}

func TestBuildHttpJsonCheckFixtureAndBuildRevHashStability(t *testing.T) {
	makeSrc := func(rev string) string {
		return `package httpcheck

var buildRev = ` + rev + `
var serviceName = "http-json-check"
var bootCounter int

func init() {
	bootCounter = buildRev * 10
}

type Handler interface {
	Handle(code int) int
}

type Payload struct {
	Code int
	Tag  string
}

type JsonHandler struct {
	DefaultCode int
}

func (h *JsonHandler) Handle(code int) int {
	if code <= 0 {
		return h.DefaultCode
	}
	return code
}

func privateFormatCode(p Payload) int {
	offset := 100
	adjust := func(x int) int {
		return x + offset
	}
	return adjust(p.Code) + len(p.Tag)
}

func privateSafeDispatch(h Handler, p Payload) (status int) {
	defer func() {
		if recover() != nil {
			status = 500
		}
	}()
	if h == nil {
		panic("nil handler")
	}
	return h.Handle(privateFormatCode(p))
}

func RunCheck() int {
	h := &JsonHandler{DefaultCode: 200}
	return privateSafeDispatch(h, Payload{Code: 200, Tag: serviceName}) + buildRev + bootCounter
}
`
	}

	pkgRev1 := buildFromSource(t, "example.com/httpcheck", makeSrc("1"), nil, directive.ScopeUser, nil, nil)
	pkgRev2 := buildFromSource(t, "example.com/httpcheck", makeSrc("2"), nil, directive.ScopeUser, nil, nil)

	// Verify global static initializer preserved untouched (no -X overrides in Stage 2).
	if pkgRev1.NumGlobals() != 3 {
		t.Fatalf("expected 3 globals, got %d", pkgRev1.NumGlobals())
	}
	gRev1 := pkgRev1.Global(0)
	gRev2 := pkgRev2.Global(0)
	if gRev1.Sym != "example.com/httpcheck.buildRev" || gRev1.DataLen() != 8 {
		t.Fatalf("unexpected buildRev global: %+v len=%d", gRev1, gRev1.DataLen())
	}
	if binary.LittleEndian.Uint64(gRev1.DataCopy()) != 1 || binary.LittleEndian.Uint64(gRev2.DataCopy()) != 2 {
		t.Fatalf("global buildRev static bytes mismatch: v1=%x v2=%x", gRev1.DataCopy(), gRev2.DataCopy())
	}
	if string(pkgRev1.Global(1).DataCopy()) != "http-json-check" {
		t.Fatalf("serviceName static bytes = %q, want %q", string(pkgRev1.Global(1).DataCopy()), "http-json-check")
	}

	// Verify buildRev is folded directly into Global.Data (zero runtime init
	// store in pkg.init), keeping pkg.init and all unrelated private functions'
	// FuncBodyHash 100% IDENTICAL across static constant edits!
	init1 := pkgRev1.Func("example.com/httpcheck.init")
	init2 := pkgRev2.Func("example.com/httpcheck.init")
	if !init1.IsDefined() || !init2.IsDefined() {
		t.Fatal("missing synthesized pkg.init")
	}
	if goir.FuncBodyHash(init1) != goir.FuncBodyHash(init2) {
		t.Fatal("pure-constant buildRev = 1 -> 2 is statically folded into Global.Data and should keep pkg.init FuncBodyHash stable")
	}

	for _, stableSym := range []string{
		"example.com/httpcheck.privateFormatCode",
		"example.com/httpcheck.privateFormatCode$func1",
		"example.com/httpcheck.privateSafeDispatch",
		"example.com/httpcheck.privateSafeDispatch$func1",
		"(*example.com/httpcheck.JsonHandler).Handle",
		"example.com/httpcheck.RunCheck",
	} {
		f1 := pkgRev1.Func(stableSym)
		f2 := pkgRev2.Func(stableSym)
		if !f1.IsDefined() || !f2.IsDefined() {
			t.Fatalf("missing function %q", stableSym)
		}
		h1 := goir.FuncBodyHash(f1)
		h2 := goir.FuncBodyHash(f2)
		if h1 == ([32]byte{}) || h1 != h2 {
			t.Fatalf("editing buildRev = 1 -> 2 invalidated unrelated function %q FuncBodyHash:\n  v1=%x\n  v2=%x\n--- v1 ---\n%s\n--- v2 ---\n%s",
				stableSym, h1, h2, f1.String(), f2.String())
		}
	}

	// Verify deterministic Print() and RawSummary.Digest() across repeated builds.
	wantPrint := pkgRev1.Print()
	wantDigest := pkgRev1.Summary().Digest()
	if wantPrint == "" || !strings.Contains(wantPrint, "package example.com/httpcheck") {
		t.Fatalf("unexpected Print() output:\n%s", wantPrint)
	}
	for run := range 5 {
		again := buildFromSource(t, "example.com/httpcheck", makeSrc("1"), nil, directive.ScopeUser, nil, nil)
		if again.Print() != wantPrint {
			t.Fatalf("non-deterministic Print() on run %d:\nwant:\n%s\ngot:\n%s", run, wantPrint, again.Print())
		}
		if again.Summary().Digest() != wantDigest {
			t.Fatalf("non-deterministic RawSummary.Digest() on run %d", run)
		}
	}

	// Verify standalone ComputeSummary(pkg) matches frozen package summary cleanly.
	recomputed := goir.ComputeSummary(pkgRev1)
	if recomputed == nil || recomputed.Digest() != wantDigest {
		t.Fatalf("ComputeSummary digest mismatch:\n  built=%x\n  recomputed=%x", wantDigest, recomputed.Digest())
	}
}
