package overlay_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	gotypes "go/types"
	"runtime"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/coro"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/opt"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/runtime/overlay"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/types"
)

func TestPprofTraceSignalDebugDeclsAndLinknames(t *testing.T) {
	wantDecls := []string{
		"MemProfileRate", "SetBlockProfileRate", "SetMutexProfileFraction", "SetCPUProfileRate",
		"StartTrace", "StopTrace", "ReadTrace",
		"MemProfile", "BlockProfile", "MutexProfile", "ThreadCreateProfile", "GoroutineProfile", "CPUProfile",
		"traceAdvance", "traceClockNow", "setCrashFD",
		"pprof_goroutineProfileWithLabels", "pprof_goroutineLeakProfileWithLabels",
		"pprof_memProfileInternal", "pprof_blockProfileInternal", "pprof_mutexProfileInternal",
		"pprof_threadCreateInternal", "pprof_fpunwindExpand", "pprof_makeProfStack",
	}
	for _, tc := range []struct {
		goos, goarch string
		minor        int
	}{
		{"darwin", "arm64", 24},
		{"linux", "amd64", 25},
		{"linux", "arm64", 26},
		{"windows", "amd64", 27},
	} {
		rep, err := overlay.AuditLinknames(overlay.Config{
			Target:  &target.Spec{GOOS: tc.goos, GOARCH: tc.goarch},
			GoMinor: tc.minor,
		})
		if err != nil {
			t.Fatalf("AuditLinknames(%s/%s go1.%d): %v", tc.goos, tc.goarch, tc.minor, err)
		}
		if len(rep.MissingCoreStdlibPushes) > 0 {
			t.Fatalf("%s/%s go1.%d missing core pushes: %v", tc.goos, tc.goarch, tc.minor, rep.MissingCoreStdlibPushes)
		}
		for _, sym := range wantDecls {
			if !rep.OverlayDecls[sym] {
				t.Fatalf("%s/%s go1.%d missing runtime.%s", tc.goos, tc.goarch, tc.minor, sym)
			}
		}
	}

	// Verify freestanding targets exclude pprof_trace_signal.go to stay zero-dependency.
	ps, err := overlay.Resolve("runtime", overlay.Config{
		Target:       &target.Spec{GOOS: "wasip1", GOARCH: "wasm"},
		GoMinor:      27,
		Freestanding: true,
	})
	if err != nil {
		t.Fatalf("Resolve(wasip1/wasm): %v", err)
	}
	for _, sf := range ps.Sources {
		if sf.Name == "pprof_trace_signal.go" {
			t.Fatal("freestanding runtime must not include pprof_trace_signal.go")
		}
	}
}

func compileHostGoexitAndPanicProbeObj(t *testing.T, be *llvm.Backend) []byte {
	t.Helper()
	spec := hostTarget()
	const probeSrc = `package ehprobe

import "unsafe"

//go:linkname rtGoexit runtime.Goexit
func rtGoexit()

//go:linkname rtGosched runtime.Gosched
func rtGosched()

//go:linkname rtGC runtime.GC
func rtGC()

//go:linkname rtNumGoroutine runtime.NumGoroutine
func rtNumGoroutine() int

//go:linkname rtPanicAssert runtime.panicAssert
func rtPanicAssert(wantRaw unsafe.Pointer, isEface uint8, tab unsafe.Pointer)

//go:linkname rtReadMemStats runtime.ReadMemStats
func rtReadMemStats(m *rtMemStats)

//go:linkname rtCapturePanicStack __llgo_rt_capture_panic_stack
func rtCapturePanicStack(ex unsafe.Pointer)

//go:linkname rtFindPanicTrace runtime.rtFindPanicTrace
func rtFindPanicTrace(ex unsafe.Pointer) *rtPanicTraceMirror

//go:linkname rtClearPanicTrace runtime.rtClearPanicTrace
func rtClearPanicTrace(ex unsafe.Pointer)

type rtPanicTraceMirror struct {
	ex      unsafe.Pointer
	n       int32
	pcs     [64]uintptr
	entries [64]uintptr
}

// Mirrors the leading fields of runtime.MemStats in core.go.
type rtMemStats struct {
	Alloc         uint64
	TotalAlloc    uint64
	Sys           uint64
	Lookups       uint64
	Mallocs       uint64
	Frees         uint64
	HeapAlloc     uint64
	HeapSys       uint64
	HeapIdle      uint64
	HeapInuse     uint64
	HeapReleased  uint64
	HeapObjects   uint64
	StackInuse    uint64
	StackSys      uint64
	MSpanInuse    uint64
	MSpanSys      uint64
	MCacheInuse   uint64
	MCacheSys     uint64
	BuckHashSys   uint64
	GCSys         uint64
	OtherSys      uint64
	NextGC        uint64
	LastGC        uint64
	PauseTotalNs  uint64
	PauseNs       [256]uint64
	PauseEnd      [256]uint64
	NumGC         uint32
	NumForcedGC   uint32
	GCCPUFraction float64
	EnableGC      bool
	DebugGC       bool
	BySize        [61]struct {
		Size    uint32
		Mallocs uint64
		Frees   uint64
	}
}

func testGoexitCase1() int32 {
	done := make(chan int)
	go func() {
		defer func() {
			done <- 1
		}()
		rtGoexit()
	}()
	if <-done != 1 {
		return 101
	}
	return 0
}

func testGoexitCase2() int32 {
	done := make(chan int)
	seq := 0
	recWasNil := false
	afterRan := false
	go func() {
		defer func() {
			seq = seq*10 + 1
			done <- seq
		}()
		defer func() {
			recWasNil = (recover() == nil)
			seq = seq*10 + 2
		}()
		defer func() {
			seq = seq*10 + 3
		}()
		rtGoexit()
		afterRan = true
	}()
	if <-done != 321 || !recWasNil || afterRan {
		return 102
	}
	return 0
}

func helperInnerPanic(log *int) {
	defer func() {
		if r := recover(); r != nil {
			*log = *log*10 + 2
		}
	}()
	defer func() {
		*log = *log*10 + 1
		panic("inner")
	}()
	rtGoexit()
	*log = 999
}

func testGoexitCase3() int32 {
	done := make(chan int)
	callerAfter := false
	go func() {
		log := 0
		defer func() {
			log = log*10 + 3
			done <- log
		}()
		helperInnerPanic(&log)
		callerAfter = true
	}()
	if <-done != 123 || callerAfter {
		return 103
	}
	return 0
}

func testGoexitCase4() int32 {
	ch := make(chan int)
	done := make(chan int)
	go func() {
		defer func() {
			v := <-ch
			done <- v + 1
		}()
		rtGoexit()
	}()
	rtGosched()
	ch <- 41
	if <-done != 42 {
		return 104
	}
	return 0
}

func catchOne(fn func()) (caught bool) {
	defer func() {
		if recover() != nil {
			caught = true
		}
	}()
	fn()
	return false
}

//go:noinline
func oobIdx(s []int, i int) int { return s[i] }

//go:noinline
func oobSlc(s []int, lo, hi int) []int { return s[lo:hi] }

//go:noinline
func divByZero(a, b int) int { return a / b }

//go:noinline
func nilLoad(p *int) int { return *p }

//go:noinline
func negShl(x, n int) int { return x << n }

//go:noinline
func hugeMake(n int) []byte { return make([]byte, n) }

func testRecoverableChecks() int32 {
	if !catchOne(func() { _ = oobIdx([]int{1, 2}, 5) }) {
		return 201
	}
	if !catchOne(func() { _ = oobSlc([]int{1, 2}, 1, 5) }) {
		return 202
	}
	if !catchOne(func() { _ = divByZero(10, 0) }) {
		return 203
	}
	if !catchOne(func() { _ = nilLoad(nil) }) {
		return 204
	}
	if !catchOne(func() { _ = negShl(1, -1) }) {
		return 205
	}
	const maxInt = int(^uint(0) >> 1)
	if !catchOne(func() { _ = hugeMake(maxInt) }) {
		return 206
	}
	if !catchOne(func() { rtPanicAssert(nil, 1, nil) }) {
		return 207
	}
	return 0
}

var heapSink *[128]byte

func testReadMemStatsLive() int32 {
	var m0, m1, m2 rtMemStats
	rtReadMemStats(&m0)
	if !m0.EnableGC {
		return 301
	}
	for i := 0; i < 64; i++ {
		heapSink = new([128]byte)
		heapSink[0] = byte(i)
	}
	rtReadMemStats(&m1)
	if m1.Mallocs < m0.Mallocs+64 || m1.TotalAlloc < m0.TotalAlloc+64*128 {
		return 302
	}
	if m1.Alloc == 0 || m1.HeapAlloc == 0 || m1.HeapObjects == 0 || m1.HeapSys == 0 || m1.Sys == 0 {
		return 303
	}
	heapSink = nil
	rtGC()
	rtReadMemStats(&m2)
	if m2.NumGC <= m1.NumGC || m2.Frees <= m1.Frees {
		return 304
	}
	return 0
}

//go:noinline
func captureFromOrigin(ex unsafe.Pointer) {
	rtCapturePanicStack(ex)
}

//go:noinline
func captureFromRethrow(ex unsafe.Pointer) {
	rtCapturePanicStack(ex)
}

func testCapturePanicStackRethrowNoOverwrite() int32 {
	var dummy uint64
	ex := unsafe.Pointer(&dummy)
	rtClearPanicTrace(ex)
	captureFromOrigin(ex)
	pt1 := rtFindPanicTrace(ex)
	if pt1 == nil || pt1.n <= 0 || pt1.pcs[0] == 0 {
		return 351
	}
	origPC := pt1.pcs[0]
	// Second capture for the same ex (rethrow) must be a no-op and preserve origPC.
	captureFromRethrow(ex)
	pt2 := rtFindPanicTrace(ex)
	if pt2 != pt1 || pt2.pcs[0] != origPC {
		return 352
	}
	// After unlink/clear, reusing the same address must capture the fresh call site.
	rtClearPanicTrace(ex)
	if rtFindPanicTrace(ex) != nil {
		return 353
	}
	captureFromRethrow(ex)
	pt3 := rtFindPanicTrace(ex)
	if pt3 == nil || pt3.n <= 0 || pt3.pcs[0] == 0 || pt3.pcs[0] == origPC {
		return 354
	}
	rtClearPanicTrace(ex)
	return 0
}

func RunGoexitPanicMemStatsTests() int32 {
	if rc := testGoexitCase1(); rc != 0 {
		return rc
	}
	if rc := testGoexitCase2(); rc != 0 {
		return rc
	}
	if rc := testGoexitCase3(); rc != 0 {
		return rc
	}
	if rc := testGoexitCase4(); rc != 0 {
		return rc
	}
	if rc := testRecoverableChecks(); rc != 0 {
		return rc
	}
	if rc := testReadMemStatsLive(); rc != 0 {
		return rc
	}
	if rc := testCapturePanicStackRethrowNoOverwrite(); rc != 0 {
		return rc
	}
	for i := 0; i < 8 && rtNumGoroutine() > 1; i++ {
		rtGosched()
	}
	if rtNumGoroutine() != 1 {
		return 401
	}
	return 0
}
`
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "ehprobe.go", probeSrc, parser.ParseComments)
	if err != nil {
		t.Fatalf("parse ehprobe: %v", err)
	}
	fd := directive.ParseFile(fset, f, spec.GOOS, spec.GOARCH, directive.ScopeStdPatch)
	info := &gotypes.Info{
		Types:      make(map[ast.Expr]gotypes.TypeAndValue),
		Defs:       make(map[*ast.Ident]gotypes.Object),
		Uses:       make(map[*ast.Ident]gotypes.Object),
		Selections: make(map[*ast.SelectorExpr]*gotypes.Selection),
		Scopes:     make(map[ast.Node]*gotypes.Scope),
		Implicits:  make(map[ast.Node]gotypes.Object),
		Instances:  make(map[*ast.Ident]gotypes.Instance),
	}
	tpkg, err := (&types.Config{
		Target:    spec,
		Scope:     directive.ScopeStdPatch,
		GoVersion: "go1.27",
	}).Check(fset, "ehprobe", []*ast.File{f}, []*directive.FileDirectives{fd}, info)
	if err != nil {
		t.Fatalf("types.Check(ehprobe): %v", err)
	}
	goPkg, err := goir.BuildPackage(goir.BuildConfig{
		Dirs:   []*directive.FileDirectives{fd},
		GOOS:   spec.GOOS,
		GOARCH: spec.GOARCH,
		Scope:  directive.ScopeStdPatch,
	}, tpkg, fset, []*ast.File{f}, info)
	if err != nil {
		t.Fatalf("goir.BuildPackage(ehprobe): %v", err)
	}
	rtSum := &goir.RawSummary{
		PkgPath: "runtime",
		Funcs: []goir.FuncSummary{
			{Sym: "runtime.Goexit", LocalSuspend: true, LocalSafepoint: true},
			{Sym: "runtime.Gosched", LocalSuspend: true, LocalSafepoint: true},
			{Sym: "runtime.GC", LocalSafepoint: true},
			{Sym: "runtime.NumGoroutine", LocalSafepoint: false},
			{Sym: "runtime.panicAssert", LocalSafepoint: true},
			{Sym: "runtime.ReadMemStats", LocalSafepoint: false},
			{Sym: "__llgo_rt_capture_panic_stack", LocalSafepoint: false},
			{Sym: "runtime.rtFindPanicTrace", LocalSafepoint: false},
			{Sym: "runtime.rtClearPanicTrace", LocalSafepoint: false},
		},
	}
	facts := ipa.Analyze([]*goir.RawSummary{goPkg.Summary(), rtSum}, ipa.PlanOptions{
		EntryID:             "ehprobe",
		PluginHostOpenWorld: true,
	})
	optPkg, err := opt.Run(goPkg, facts, opt.Options{Target: spec})
	if err != nil {
		t.Fatalf("opt.Run(ehprobe): %v", err)
	}
	coroPkg, err := coro.Lower(optPkg, facts, coro.Options{Mode: coro.ModeStackless})
	if err != nil {
		t.Fatalf("coro.Lower(ehprobe): %v", err)
	}
	cgu, err := lower.Run(coroPkg, facts, lower.Options{
		Target: spec,
		GCCaps: gc.ProfilePrecise.Caps(),
	})
	if err != nil {
		t.Fatalf("lower.Run(ehprobe): %v", err)
	}
	out, err := be.CompileCGU(cgu, backend.Options{
		Target:     spec,
		OptLevel:   backend.OptO2,
		EmitObject: true,
	})
	if err != nil {
		t.Fatalf("CompileCGU(ehprobe): %v", err)
	}
	return out.Object
}

const goexitPanicMemStatsHarnessC = `
#include <stdint.h>
#include <stdio.h>

extern int32_t run_tests(void) __asm__("__SYM__ehprobe.RunGoexitPanicMemStatsTests");

int main(void) {
	int32_t rc = run_tests();
	if (rc != 0) {
		fprintf(stderr, "FAIL: RunGoexitPanicMemStatsTests returned %d\n", rc);
		return 1;
	}
	printf("PASS goexit_defers_recoverable_panics_memstats\n");
	return 0;
}
`

func TestNativeGoexitDefersPanicsAndReadMemStats(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("native execution harness requires darwin or linux host")
	}
	goroot := runtime.GOROOT()
	if goroot == "" {
		t.Skip("runtime.GOROOT() is empty")
	}
	be, err := llvm.New(llvm.Config{})
	if err != nil {
		t.Fatalf("llvm.New: %v", err)
	}
	defer be.Close()
	if be.ClangPath() == "" {
		t.Skip("host clang not available")
	}

	rtObj := compileHostNonFreestandingRuntimeObj(t, be, goroot)
	probeObj := compileHostGoexitAndPanicProbeObj(t, be)
	out := runNativeCHarnessObjs(t, be.ClangPath(), [][]byte{rtObj, probeObj}, goexitPanicMemStatsHarnessC, true)
	if !strings.Contains(out, "PASS goexit_defers_recoverable_panics_memstats") {
		t.Fatalf("unexpected native output:\n%s", out)
	}
	t.Logf("native Goexit + recoverable panics + ReadMemStats output: %s", strings.TrimSpace(out))
}
