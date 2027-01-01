package overlay_test

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	gotypes "go/types"
	"os"
	"runtime"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/coro"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/opt"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/runtime/overlay"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/packages"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
	"github.com/xgo-dev/llgo/types"
)

type effCompiledPkg struct {
	pkgPath string
	facts   *ipa.ProgramFacts
	coroPkg *goir.Package
	layouts map[string]*coro.FrameLayout
	cgu     *lir.CGU
}

type effFuncMetrics struct {
	sym                string
	exists             bool
	maySuspend         bool
	hasResumeFunc      bool
	layoutSites        int
	usesCFrame         bool
	promotedAllocs     int
	entryGoIRHeapAlloc int
	resGoIRHeapAlloc   int
	entryGoIRCoroSusp  int
	resGoIRCoroSusp    int
	entryLIRCoroAlloc  int
	resLIRCoroAlloc    int
	entryLIRCoroSusp   int
	resLIRCoroSusp     int
	entryLIRHeapAlloc  int
	resLIRHeapAlloc    int
	entryLIRGCPush     int
	resLIRGCPush       int
	entryB0CoroAlloc   int
	entryB0HeapAlloc   int
	entryB0GCPush      int
}

func isEffHeapAllocSym(sym string) bool {
	return strings.HasPrefix(sym, "runtime.gcAlloc") ||
		sym == "runtime.rtAllocZeroed" ||
		strings.HasPrefix(sym, "runtime.makeslice") ||
		strings.HasPrefix(sym, "runtime.growslice") ||
		strings.HasPrefix(sym, "runtime.makemap") ||
		sym == "runtime.makechan" ||
		sym == "runtime.makeClosure" ||
		sym == "runtime.convT"
}

func isEffCoroAllocSym(sym string) bool {
	return sym == "runtime.coroAllocFrame" || sym == "runtime.coroAllocFrameDesc" ||
		sym == "__llgo.pm.coroAllocFrame" || sym == "__llgo.pm.coroAllocFrameDesc" ||
		sym == "runtime.coroPoolAlloc"
}

func isEffCoroSuspSym(sym string) bool { return sym == "runtime.coroSuspend" }
func isEffGCPushSym(sym string) bool   { return strings.HasPrefix(sym, "runtime.gcPush") }

func countEffGoIROp(fn goir.Func, op goir.Op) int {
	if !fn.Valid() {
		return 0
	}
	n := 0
	for bi := range fn.NumBlocks() {
		b := fn.Block(ssa.BlockID(bi))
		for vi := range b.NumValues() {
			if fn.Value(b.ValueID(vi)).Op() == op {
				n++
			}
		}
	}
	return n
}

func countEffLIRBlockCalls(fn *lir.Func, blockIdx int, match func(string) bool) int {
	if fn == nil || blockIdx < 0 || blockIdx >= fn.NumBlocks() {
		return 0
	}
	n := 0
	blk := fn.BlockAt(blockIdx)
	for vi := range blk.NumValues() {
		if v := blk.Value(vi); v.Op == lir.OpCall && match(v.AuxSym) {
			n++
		}
	}
	return n
}

func countEffLIRCalls(fn *lir.Func, match func(string) bool) int {
	if fn == nil {
		return 0
	}
	n := 0
	for bi := range fn.NumBlocks() {
		n += countEffLIRBlockCalls(fn, bi, match)
	}
	return n
}

func measureEffFunc(cp *effCompiledPkg, sym string) effFuncMetrics {
	m := effFuncMetrics{
		sym:        sym,
		maySuspend: cp.facts.Func(sym).MaySuspend(),
	}
	if fl := cp.layouts[sym]; fl != nil {
		m.layoutSites = len(fl.Sites)
		m.usesCFrame = fl.UsesCFrame()
		m.promotedAllocs = len(fl.PromotedAllocs())
	}
	resSym := sym + coro.ResumeSymSuffix
	entryGoFn, resGoFn := cp.coroPkg.Func(sym), cp.coroPkg.Func(resSym)
	entryLIRFn, resLIRFn := cp.cgu.Func(sym), cp.cgu.Func(resSym)
	if !resGoFn.Valid() && resLIRFn == nil {
		sbSym := sym + coro.SingleBodyResumeSymSuffix
		resGoFn = cp.coroPkg.Func(sbSym)
		resLIRFn = cp.cgu.Func(sbSym)
	}

	m.exists = entryGoFn.Valid() && entryLIRFn != nil
	m.hasResumeFunc = resGoFn.Valid() || resLIRFn != nil
	m.entryGoIRHeapAlloc = countEffGoIROp(entryGoFn, goir.OpHeapAlloc)
	m.resGoIRHeapAlloc = countEffGoIROp(resGoFn, goir.OpHeapAlloc)
	m.entryGoIRCoroSusp = countEffGoIROp(entryGoFn, goir.OpCoroSuspend)
	m.resGoIRCoroSusp = countEffGoIROp(resGoFn, goir.OpCoroSuspend)
	m.entryLIRCoroAlloc = countEffLIRCalls(entryLIRFn, isEffCoroAllocSym)
	m.resLIRCoroAlloc = countEffLIRCalls(resLIRFn, isEffCoroAllocSym)
	m.entryLIRCoroSusp = countEffLIRCalls(entryLIRFn, isEffCoroSuspSym)
	m.resLIRCoroSusp = countEffLIRCalls(resLIRFn, isEffCoroSuspSym)
	m.entryLIRHeapAlloc = countEffLIRCalls(entryLIRFn, isEffHeapAllocSym)
	m.resLIRHeapAlloc = countEffLIRCalls(resLIRFn, isEffHeapAllocSym)
	m.entryLIRGCPush = countEffLIRCalls(entryLIRFn, isEffGCPushSym)
	m.resLIRGCPush = countEffLIRCalls(resLIRFn, isEffGCPushSym)
	m.entryB0CoroAlloc = countEffLIRBlockCalls(entryLIRFn, 0, isEffCoroAllocSym)
	m.entryB0HeapAlloc = countEffLIRBlockCalls(entryLIRFn, 0, isEffHeapAllocSym)
	m.entryB0GCPush = countEffLIRBlockCalls(entryLIRFn, 0, isEffGCPushSym)
	return m
}

type effSrcFile struct {
	name string
	src  []byte
}

func buildEffGoIRPkg(
	t *testing.T,
	spec *target.Spec,
	goVer string,
	imp gotypes.Importer,
	pkgPath string,
	scope directive.PackageScope,
	files []effSrcFile,
) (*gotypes.Package, *goir.Package) {
	t.Helper()
	fset := token.NewFileSet()
	astFiles := make([]*ast.File, 0, len(files))
	fileDirs := make([]*directive.FileDirectives, 0, len(files))
	for _, sf := range files {
		af, err := parser.ParseFile(fset, sf.name, sf.src, parser.ParseComments)
		if err != nil {
			t.Fatalf("parse %s: %v", sf.name, err)
		}
		fd := directive.ParseFile(fset, af, spec.GOOS, spec.GOARCH, scope)
		if ds := fd.Diagnostics(); len(ds) != 0 {
			t.Fatalf("directive errors in %s: %v", sf.name, ds)
		}
		astFiles = append(astFiles, af)
		fileDirs = append(fileDirs, fd)
	}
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
		Target: spec, Scope: scope, GoVersion: goVer, Importer: imp,
	}).Check(fset, pkgPath, astFiles, fileDirs, info)
	if err != nil {
		t.Fatalf("types.Check(%s): %v", pkgPath, err)
	}
	gp, err := goir.BuildPackage(goir.BuildConfig{
		Dirs:         fileDirs,
		GOOS:         spec.GOOS,
		GOARCH:       spec.GOARCH,
		Scope:        scope,
		GoWordSize:   spec.WordSize(),
		PhysAddrSize: spec.PtrSize(),
	}, tpkg, fset, astFiles, info)
	if err != nil {
		t.Fatalf("goir.BuildPackage(%s): %v", pkgPath, err)
	}
	return tpkg.GoPackage(), gp
}

type effStdlibBase struct {
	spec    *target.Spec
	goVer   string
	imp     mapImporter
	depSums []*goir.RawSummary
	goPkgs  map[string]*goir.Package
}

func loadEffStdlibBase(t *testing.T, spec *target.Spec, roots ...string) *effStdlibBase {
	t.Helper()
	goroot := runtime.GOROOT()
	if goroot == "" {
		t.Skip("runtime.GOROOT() is empty")
	}
	goTC, err := toolchain.ResolveGo(toolchain.GoOptions{GOROOT: goroot})
	if err != nil {
		t.Fatalf("toolchain.ResolveGo: %v", err)
	}
	goVer := fmt.Sprintf("go1.%d", goTC.Minor)
	ov, err := overlay.BuildOverlayMap(overlay.Config{
		Target: spec, GOROOT: goroot, GoMinor: goTC.Minor, Freestanding: false,
	})
	if err != nil {
		t.Fatalf("overlay.BuildOverlayMap: %v", err)
	}
	g, err := (&packages.Config{
		Target: spec, GoToolchain: goTC, Overlay: ov,
	}).LoadGraph(roots...)
	if err != nil {
		t.Fatalf("LoadGraph(%v): %v", roots, err)
	}

	imp := make(mapImporter, len(g.Nodes))
	depSums := make([]*goir.RawSummary, 0, len(g.Nodes))
	goPkgs := make(map[string]*goir.Package, len(g.Nodes))
	for _, node := range g.TopologicalOrder() {
		scope := directive.ScopeStdPatch
		if node.PkgPath == "runtime" {
			scope = directive.ScopeRuntime
		}
		files := make([]effSrcFile, 0, len(node.GoFiles))
		for _, gf := range node.GoFiles {
			src, ok := node.SourceOverlay[gf]
			if !ok {
				src, ok = ov[gf]
			}
			if !ok {
				src, err = os.ReadFile(gf)
				if err != nil {
					t.Fatalf("read %s: %v", gf, err)
				}
			}
			files = append(files, effSrcFile{name: gf, src: src})
		}
		goPkg, gp := buildEffGoIRPkg(t, spec, goVer, imp, node.PkgPath, scope, files)
		imp[node.PkgPath] = goPkg
		depSums = append(depSums, gp.Summary())
		goPkgs[node.PkgPath] = gp
	}
	return &effStdlibBase{spec: spec, goVer: goVer, imp: imp, depSums: depSums, goPkgs: goPkgs}
}

func compileEffPipeline(
	t *testing.T,
	base *effStdlibBase,
	pkgPath, src string,
	extraStdPkgs ...string,
) (*effCompiledPkg, map[string]*effCompiledPkg) {
	t.Helper()
	_, userGoPkg := buildEffGoIRPkg(t, base.spec, base.goVer, base.imp, pkgPath, directive.ScopeUser, []effSrcFile{
		{name: "effgate.go", src: []byte(src)},
	})
	allSums := make([]*goir.RawSummary, 0, len(base.depSums)+1)
	allSums = append(allSums, base.depSums...)
	allSums = append(allSums, userGoPkg.Summary())
	facts := ipa.Analyze(allSums, ipa.PlanOptions{
		EntryID:           pkgPath,
		EnableLoopPreempt: true,
	})

	lowerOne := func(gp *goir.Package) *effCompiledPkg {
		optPkg, err := opt.Run(gp, facts, opt.Options{Target: base.spec})
		if err != nil {
			t.Fatalf("opt.Run(%s): %v", gp.PkgPath(), err)
		}
		layouts := make(map[string]*coro.FrameLayout)
		coroPkg, err := coro.Lower(optPkg, facts, coro.Options{
			Mode:    coro.ModeStackless,
			Layouts: layouts,
		})
		if err != nil {
			t.Fatalf("coro.Lower(%s): %v", gp.PkgPath(), err)
		}
		cgu, err := lower.Run(coroPkg, facts, lower.Options{
			Target: base.spec,
			GCCaps: gc.ProfilePrecise.Caps(),
		})
		if err != nil {
			t.Fatalf("lower.Run(%s): %v", gp.PkgPath(), err)
		}
		return &effCompiledPkg{pkgPath: gp.PkgPath(), facts: facts, coroPkg: coroPkg, layouts: layouts, cgu: cgu}
	}

	userOut := lowerOne(userGoPkg)
	extras := make(map[string]*effCompiledPkg, len(extraStdPkgs))
	for _, stdPath := range extraStdPkgs {
		if gp := base.goPkgs[stdPath]; gp != nil {
			extras[stdPath] = lowerOne(gp)
		}
	}
	return userOut, extras
}

const effGatePkgSrc = `package main

import (
	"sync"
	"sync/atomic"
)

type effNode struct {
	Val  int
	Next *effNode
}

var (
	effSinkInt  int
	effSinkBool bool
	effSinkNode *effNode
	effGlobalMu sync.Mutex
	effGlobalAt atomic.Int64
)

//go:noinline
func LeafArith(a, b int) int {
	if a > b {
		return a*3 + b
	}
	return b*5 - a
}

//go:noinline
func SmallBoundedLoop(base int) int {
	sum := base
	for i := 0; i < 64; i++ {
		sum += i ^ base
	}
	return sum
}

//go:noinline
func AtomicAddLoad(p *atomic.Int64, delta int64) int64 { return p.Add(delta) + p.Load() }

//go:noinline
func AtomicCASOnce(p *atomic.Int64, oldVal, newVal int64) bool {
	return p.CompareAndSwap(oldVal, newVal)
}

//go:noinline
func ChanLenCap(ch chan int) int { return len(ch) + cap(ch) }

//go:noinline
func StackSliceBuf(seed byte) int {
	buf := make([]byte, 32)
	for i := 0; i < 32; i++ {
		buf[i] = seed + byte(i)
	}
	return int(buf[0]) + int(buf[31])
}

//go:noinline
func MutexTryLockOnly(mu *sync.Mutex) bool { return mu.TryLock() }

//go:noinline
func NonBlockingSelect1(ch chan int) int {
	select {
	case v := <-ch:
		return v
	default:
		return -1
	}
}

//go:noinline
func NonBlockingSelect2(a, b chan int) int {
	select {
	case v := <-a:
		return v
	case v := <-b:
		return v + 1
	default:
		return -1
	}
}

//go:noinline
func UnboundedAtomicSpin(p *atomic.Int64) int64 {
	for p.Load() == 0 {
	}
	return p.Load()
}

//go:noinline
func Recv1(ch chan int) int { return <-ch + 1 }

//go:noinline
func Ping2(a, b chan int) int {
	x := <-a
	b <- x
	return x
}

//go:noinline
func MixLeafHelper(ch chan int) int {
	x := <-ch
	return LeafArith(x, 7) + 1
}

//go:noinline
func BlockingSelect2(a, b chan int) int {
	select {
	case v := <-a:
		return v
	case v := <-b:
		return v + 2
	}
}

//go:noinline
func PreSuspendStackSlice(ch chan int) int {
	s := make([]int, 8)
	for i := 0; i < 8; i++ {
		s[i] = i + 1
	}
	acc := s[0] + s[7]
	x := <-ch
	return acc + x
}

//go:noinline
func PostSuspendStackSlice(ch chan int) int {
	x := <-ch
	s := make([]int, 8)
	for i := 0; i < 8; i++ {
		s[i] = x + i
	}
	return s[0] + s[7]
}

//go:noinline
func MutexLockUnlock(mu *sync.Mutex, dst *int) int {
	mu.Lock()
	*dst++
	v := *dst
	mu.Unlock()
	return v
}

// Negative self-test reference functions proving the counters are non-vacuous.

//go:noinline
func MutantRecv2(ch chan int) int {
	x := <-ch
	y := <-ch
	return x + y
}

//go:noinline
func MutantEscapingAlloc(v int) *effNode { return &effNode{Val: v} }

//go:noinline
func MutantBlockingSelect1(ch chan int) int {
	select {
	case v := <-ch:
		return v
	}
}

//go:noinline
func MutantCrossSuspendSlice(ch chan int) int {
	s := make([]int, 128) // >512B exceeds Per-G LIFO dstack cap, forcing heap makeslice
	s[0] = 7
	x := <-ch
	return s[0] + x
}

//go:noinline
func MutantRootedPtrAcrossAlloc(n *effNode, v int) int {
	other := MutantEscapingAlloc(v)
	return n.Val + other.Val
}

func main() {
	chA := make(chan int, 1)
	chB := make(chan int, 1)
	go func() {
		effGlobalAt.Store(1)
		chA <- 10
		chB <- 20
	}()
	v := 0
	effSinkInt += LeafArith(3, 4) + SmallBoundedLoop(5) + int(AtomicAddLoad(&effGlobalAt, 1))
	effSinkBool = AtomicCASOnce(&effGlobalAt, 1, 2) && MutexTryLockOnly(&effGlobalMu)
	effSinkInt += ChanLenCap(chA) + StackSliceBuf(9)
	effSinkInt += NonBlockingSelect1(chA) + NonBlockingSelect2(chA, chB)
	effSinkInt += int(UnboundedAtomicSpin(&effGlobalAt))
	effSinkInt += Recv1(chA) + Ping2(chA, chB) + MixLeafHelper(chA) + BlockingSelect2(chA, chB)
	effSinkInt += PreSuspendStackSlice(chA) + PostSuspendStackSlice(chA)
	effSinkInt += MutexLockUnlock(&effGlobalMu, &v)
	effSinkInt += MutantRecv2(chA) + MutantBlockingSelect1(chA) + MutantCrossSuspendSlice(chA)
	effSinkNode = MutantEscapingAlloc(11)
	effSinkInt += MutantRootedPtrAcrossAlloc(effSinkNode, 12)
}
`

func assertEffZeroSuspend(t *testing.T, m effFuncMetrics, maxEntryHeapAlloc int) {
	t.Helper()
	if !m.exists {
		t.Fatalf("%s: function missing from compiled GoIR/LIR", m.sym)
	}
	if m.maySuspend || m.hasResumeFunc || m.layoutSites != 0 {
		t.Errorf("%s: want non-suspending (maySusp=false, resume=false, sites=0), got (%v, %v, %d)",
			m.sym, m.maySuspend, m.hasResumeFunc, m.layoutSites)
	}
	if m.entryGoIRCoroSusp != 0 || m.resGoIRCoroSusp != 0 || m.entryLIRCoroAlloc != 0 || m.resLIRCoroAlloc != 0 || m.entryLIRCoroSusp != 0 || m.resLIRCoroSusp != 0 {
		t.Errorf("%s: unexpected coro ops goirSusp=(%d,%d) lirCoroAlloc=(%d,%d) lirCoroSusp=(%d,%d)",
			m.sym, m.entryGoIRCoroSusp, m.resGoIRCoroSusp, m.entryLIRCoroAlloc, m.resLIRCoroAlloc, m.entryLIRCoroSusp, m.resLIRCoroSusp)
	}
	if m.entryGoIRHeapAlloc > maxEntryHeapAlloc || m.resGoIRHeapAlloc != 0 || m.entryLIRHeapAlloc > maxEntryHeapAlloc || m.resLIRHeapAlloc != 0 {
		t.Errorf("%s: heap allocs goir=(%d,%d) lir=(%d,%d), want (<=%d,0)",
			m.sym, m.entryGoIRHeapAlloc, m.resGoIRHeapAlloc, m.entryLIRHeapAlloc, m.resLIRHeapAlloc, maxEntryHeapAlloc)
	}
}

type effSuspendExpect struct {
	sites             int
	maxEntryHeapAlloc int
	maxResHeapAlloc   int
	maxPromoted       int
	maxEntryGCPush    int
	maxResGCPush      int
}

func assertEffSuspending(t *testing.T, m effFuncMetrics, want effSuspendExpect) {
	t.Helper()
	if !m.exists {
		t.Fatalf("%s: function missing from compiled GoIR/LIR", m.sym)
	}
	if !m.maySuspend || !m.hasResumeFunc || !m.usesCFrame {
		t.Errorf("%s: want suspending cframe pair (maySusp=true, resume=true, cframe=true), got (%v, %v, %v)",
			m.sym, m.maySuspend, m.hasResumeFunc, m.usesCFrame)
	}
	if m.layoutSites != want.sites || m.entryGoIRCoroSusp != want.sites {
		t.Errorf("%s: sites=%d entryGoIRCoroSusp=%d, want exact %d", m.sym, m.layoutSites, m.entryGoIRCoroSusp, want.sites)
	}
	if m.entryLIRCoroAlloc != want.sites || m.resLIRCoroAlloc != 0 {
		t.Errorf("%s: LIR coroAllocFrame=(%d,%d), want (%d,0)", m.sym, m.entryLIRCoroAlloc, m.resLIRCoroAlloc, want.sites)
	}
	if m.entryLIRCoroSusp != 0 || m.resLIRCoroSusp != 0 {
		t.Errorf("%s: LIR coroSuspend=(%d,%d), want (0,0)", m.sym, m.entryLIRCoroSusp, m.resLIRCoroSusp)
	}
	if m.promotedAllocs > want.maxPromoted {
		t.Errorf("%s: promotedAllocs=%d, want <= %d", m.sym, m.promotedAllocs, want.maxPromoted)
	}
	if m.entryGoIRHeapAlloc > want.maxEntryHeapAlloc || m.resGoIRHeapAlloc > want.maxResHeapAlloc ||
		m.entryLIRHeapAlloc > want.maxEntryHeapAlloc || m.resLIRHeapAlloc > want.maxResHeapAlloc {
		t.Errorf("%s: heap allocs goir=(%d,%d) lir=(%d,%d), want (<=%d,<=%d)",
			m.sym, m.entryGoIRHeapAlloc, m.resGoIRHeapAlloc, m.entryLIRHeapAlloc, m.resLIRHeapAlloc,
			want.maxEntryHeapAlloc, want.maxResHeapAlloc)
	}
	if m.entryLIRGCPush > want.maxEntryGCPush || m.resLIRGCPush > want.maxResGCPush {
		t.Errorf("%s: LIR gcPush=(%d,%d), want (<=%d,<=%d)", m.sym, m.entryLIRGCPush, m.resLIRGCPush, want.maxEntryGCPush, want.maxResGCPush)
	}
}

func assertEffEntryBlockClean(t *testing.T, m effFuncMetrics) {
	t.Helper()
	if m.entryB0CoroAlloc != 0 || m.entryB0HeapAlloc != 0 || m.entryB0GCPush != 0 {
		t.Errorf("%s: fast-path entry b0 must have 0 coroAlloc/heapAlloc/gcPush, got (%d,%d,%d)",
			m.sym, m.entryB0CoroAlloc, m.entryB0HeapAlloc, m.entryB0GCPush)
	}
}

// TestEfficiencySuspendAndAllocGate compiles a realistic synthetic Go package
// against the real LLGo runtime, sync, and sync/atomic packages through the
// full compiler pipeline (goir -> ipa -> opt -> coro -> lower) and enforces
// exact MaySuspend, suspend-site, $resume, coroAllocFrame, heap-alloc, and
// gcPush regression gates plus a negative self-test proving non-vacuity.
func TestEfficiencySuspendAndAllocGate(t *testing.T) {
	for _, tc := range []struct {
		goos, goarch    string
		lockSlowEntryGP int
		lockSlowResGP   int
	}{
		{"darwin", "arm64", 3, 4},
		{"linux", "amd64", 4, 6},
	} {
		t.Run(tc.goos+"_"+tc.goarch, func(t *testing.T) {
			t.Parallel()
			spec := resolveSpec(t, tc.goos, tc.goarch)
			base := loadEffStdlibBase(t, spec, "sync", "sync/atomic")
			userOut, stdOuts := compileEffPipeline(t, base, "main", effGatePkgSrc, "sync", "internal/sync")
			runEffSuspendAndAllocChecks(t, userOut, stdOuts, tc.lockSlowEntryGP, tc.lockSlowResGP)
		})
	}
}

func runEffSuspendAndAllocChecks(
	t *testing.T,
	userOut *effCompiledPkg,
	stdOuts map[string]*effCompiledPkg,
	lockSlowEntryGP, lockSlowResGP int,
) {
	t.Helper()

	t.Run("ZeroSuspendFunctions", func(t *testing.T) {
		for _, sym := range []string{
			"main.LeafArith",
			"main.SmallBoundedLoop",
			"main.AtomicAddLoad",
			"main.AtomicCASOnce",
			"main.ChanLenCap",
			"main.StackSliceBuf",
			"main.MutexTryLockOnly",
		} {
			m := measureEffFunc(userOut, sym)
			assertEffZeroSuspend(t, m, 0)
			if m.entryLIRGCPush != 0 || m.resLIRGCPush != 0 {
				t.Errorf("%s: gcPush=(%d,%d), want (0,0)", sym, m.entryLIRGCPush, m.resLIRGCPush)
			}
		}

		// Non-blocking select with default must remain strictly non-suspending.
		for _, sym := range []string{"main.NonBlockingSelect1", "main.NonBlockingSelect2"} {
			assertEffZeroSuspend(t, measureEffFunc(userOut, sym), 1)
		}
	})

	t.Run("ExactSuspendSiteCounts", func(t *testing.T) {
		cases := []struct {
			sym  string
			want effSuspendExpect
		}{
			{"main.Recv1", effSuspendExpect{sites: 1, maxEntryGCPush: 1}},
			{"main.Ping2", effSuspendExpect{sites: 2, maxEntryGCPush: 1, maxResGCPush: 1}},
			// Non-suspending helper must not add a spurious suspend site.
			{"main.MixLeafHelper", effSuspendExpect{sites: 1, maxEntryGCPush: 1}},
			{"main.BlockingSelect2", effSuspendExpect{sites: 1, maxEntryHeapAlloc: 1, maxEntryGCPush: 1}},
			// Local slices strictly before or after suspend must stay on stack.
			{"main.PreSuspendStackSlice", effSuspendExpect{sites: 1, maxEntryGCPush: 1}},
			{"main.PostSuspendStackSlice", effSuspendExpect{sites: 1, maxEntryGCPush: 1}},
			// Unbounded atomic spin loop retains 1 cooperative preempt site.
			{"main.UnboundedAtomicSpin", effSuspendExpect{sites: 1, maxEntryGCPush: 1, maxResGCPush: 1}},
			// Mutex.Lock suspends while Mutex.Unlock is a non-suspending CAS+Semrelease.
			{"main.MutexLockUnlock", effSuspendExpect{sites: 1, maxEntryGCPush: 1}},
		}
		for _, tc := range cases {
			assertEffSuspending(t, measureEffFunc(userOut, tc.sym), tc.want)
		}
	})

	t.Run("SyncMutexFastAndSlowPaths", func(t *testing.T) {
		syncOut := stdOuts["sync"]
		if syncOut == nil {
			t.Fatal("missing compiled sync package")
		}
		assertEffZeroSuspend(t, measureEffFunc(syncOut, "(*sync.Mutex).TryLock"), 0)

		lockM := measureEffFunc(syncOut, "(*sync.Mutex).Lock")
		assertEffSuspending(t, lockM, effSuspendExpect{sites: 1})
		assertEffEntryBlockClean(t, lockM)

		unlockM := measureEffFunc(syncOut, "(*sync.Mutex).Unlock")
		assertEffZeroSuspend(t, unlockM, 0)
		assertEffEntryBlockClean(t, unlockM)

		if intSync := stdOuts["internal/sync"]; intSync != nil {
			assertEffZeroSuspend(t, measureEffFunc(intSync, "(*internal/sync.Mutex).TryLock"), 0)

			iLock := measureEffFunc(intSync, "(*internal/sync.Mutex).Lock")
			assertEffSuspending(t, iLock, effSuspendExpect{sites: 1})
			assertEffEntryBlockClean(t, iLock)

			assertEffSuspending(t, measureEffFunc(intSync, "(*internal/sync.Mutex).lockSlow"),
				effSuspendExpect{sites: 2, maxEntryGCPush: lockSlowEntryGP, maxResGCPush: lockSlowResGP})

			iUnlock := measureEffFunc(intSync, "(*internal/sync.Mutex).Unlock")
			assertEffZeroSuspend(t, iUnlock, 0)
			assertEffEntryBlockClean(t, iUnlock)

			assertEffZeroSuspend(t, measureEffFunc(intSync, "(*internal/sync.Mutex).unlockSlow"), 0)
		}
	})

	t.Run("NegativeSelfTestNonVacuous", func(t *testing.T) {
		recv1 := measureEffFunc(userOut, "main.Recv1")
		recv2 := measureEffFunc(userOut, "main.MutantRecv2")
		if recv2.layoutSites != recv1.layoutSites+1 || recv2.entryGoIRCoroSusp != recv1.entryGoIRCoroSusp+1 || recv2.entryLIRCoroAlloc != recv1.entryLIRCoroAlloc+1 {
			t.Fatalf("adding a second <-ch must increment suspend-site and coroAllocFrame counts by 1: Recv1=%+v MutantRecv2=%+v", recv1, recv2)
		}

		leaf := measureEffFunc(userOut, "main.LeafArith")
		esc := measureEffFunc(userOut, "main.MutantEscapingAlloc")
		if leaf.entryLIRHeapAlloc != 0 || esc.entryLIRHeapAlloc != 1 || esc.entryGoIRHeapAlloc != 1 {
			t.Fatalf("escaping &effNode{} must increment heap allocs from 0 to 1: leaf=%+v esc=%+v", leaf, esc)
		}

		nbSel := measureEffFunc(userOut, "main.NonBlockingSelect1")
		blkSel := measureEffFunc(userOut, "main.MutantBlockingSelect1")
		if nbSel.maySuspend || nbSel.hasResumeFunc || nbSel.layoutSites != 0 ||
			!blkSel.maySuspend || !blkSel.hasResumeFunc || blkSel.layoutSites != 1 || blkSel.entryLIRCoroAlloc != 1 {
			t.Fatalf("removing default from select must flip MaySuspend/resume/sites to (true,true,1): nb=%+v blk=%+v", nbSel, blkSel)
		}

		preSlice := measureEffFunc(userOut, "main.PreSuspendStackSlice")
		crossSlice := measureEffFunc(userOut, "main.MutantCrossSuspendSlice")
		if preSlice.entryLIRHeapAlloc != 0 || crossSlice.entryLIRHeapAlloc < 1 {
			t.Fatalf("slice crossing suspend site must increase LIR heap allocs from 0 to >=1: pre=%+v cross=%+v", preSlice, crossSlice)
		}

		rooted := measureEffFunc(userOut, "main.MutantRootedPtrAcrossAlloc")
		if leaf.entryLIRGCPush != 0 || rooted.entryLIRGCPush < 1 {
			t.Fatalf("live pointer across allocation safepoint must increase gcPush from 0 to >=1: leaf=%+v rooted=%+v", leaf, rooted)
		}
	})
}
