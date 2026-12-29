package ipa_test

import (
	"crypto/sha256"
	"go/ast"
	goparser "go/parser"
	"go/token"
	gotypes "go/types"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/coro"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/goir/summary"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/opt/preempt"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/types"
)

type precisionPkgSpec struct {
	path  string
	scope directive.PackageScope
	src   string
}

type precisionSuite struct {
	pkgs map[string]*goir.Package
	rep  *ipa.MaySuspendReport
	pf   *ipa.ProgramFacts
}

func buildPrecisionSuite(t *testing.T, specs []precisionPkgSpec) *precisionSuite {
	t.Helper()
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}
	exports := make(map[string][]byte, len(specs))
	pkgs := make(map[string]*goir.Package, len(specs))
	sums := make([]*goir.RawSummary, 0, len(specs))
	for _, ps := range specs {
		fset := token.NewFileSet()
		f, perr := goparser.ParseFile(fset, ps.path+".go", ps.src, goparser.ParseComments)
		if perr != nil {
			t.Fatalf("parse %s: %v", ps.path, perr)
		}
		fd := directive.ParseFile(fset, f, spec.GOOS, spec.GOARCH, ps.scope)
		if ds := fd.Diagnostics(); len(ds) > 0 {
			t.Fatalf("directives %s: %v", ps.path, ds)
		}
		info := &gotypes.Info{
			Types:      make(map[ast.Expr]gotypes.TypeAndValue),
			Defs:       make(map[*ast.Ident]gotypes.Object),
			Uses:       make(map[*ast.Ident]gotypes.Object),
			Implicits:  make(map[ast.Node]gotypes.Object),
			Selections: make(map[*ast.SelectorExpr]*gotypes.Selection),
			Scopes:     make(map[ast.Node]*gotypes.Scope),
			Instances:  make(map[*ast.Ident]gotypes.Instance),
		}
		tcfg := &types.Config{
			Target:    spec,
			Scope:     ps.scope,
			GoVersion: "go1.24",
		}
		if len(exports) > 0 {
			tcfg.Importer = types.ImporterFromExportData(exports, nil)
		}
		tpkg, cerr := tcfg.Check(fset, ps.path, []*ast.File{f}, []*directive.FileDirectives{fd}, info)
		if cerr != nil {
			t.Fatalf("typecheck %s: %v", ps.path, cerr)
		}
		gpkg, berr := goir.BuildPackage(goir.BuildConfig{
			Dirs:         []*directive.FileDirectives{fd},
			GOOS:         spec.GOOS,
			GOARCH:       spec.GOARCH,
			Scope:        ps.scope,
			GoWordSize:   spec.WordSize(),
			PhysAddrSize: spec.PtrSize(),
		}, tpkg, fset, []*ast.File{f}, info)
		if berr != nil {
			t.Fatalf("BuildPackage %s: %v", ps.path, berr)
		}
		exports[ps.path] = tpkg.ExportData()
		pkgs[ps.path] = gpkg

		raw := gpkg.Summary()
		// Exercise summary binary codec round-trip on every package.
		enc, eerr := summary.Encode(raw)
		if eerr != nil {
			t.Fatalf("summary.Encode(%s): %v", ps.path, eerr)
		}
		dec, derr := summary.Decode(enc)
		if derr != nil {
			t.Fatalf("summary.Decode(%s): %v", ps.path, derr)
		}
		sums = append(sums, dec)
	}
	opts := ipa.PlanOptions{
		EntryID:           "main",
		EnableLoopPreempt: true,
		BuildConfigSalt:   sha256.Sum256([]byte("maysuspend-precision-test")),
	}
	rep := ipa.ExplainMaySuspend(sums, opts)
	if !rep.Facts.LoopPreemptActive() {
		t.Fatal("expected LoopPreemptActive == true in concurrent test program")
	}
	// Exercise ProgramFacts binary round-trip to verify plan codec fidelity.
	rawPF, merr := rep.Facts.MarshalBinary()
	if merr != nil {
		t.Fatalf("ProgramFacts.MarshalBinary: %v", merr)
	}
	pfRT, uerr := ipa.UnmarshalProgramFacts(rawPF)
	if uerr != nil {
		t.Fatalf("UnmarshalProgramFacts: %v", uerr)
	}
	return &precisionSuite{pkgs: pkgs, rep: rep, pf: pfRT}
}

func (s *precisionSuite) lowerPkg(t *testing.T, pkgPath string) *goir.Package {
	t.Helper()
	p := s.pkgs[pkgPath]
	if p == nil {
		t.Fatalf("unknown package %s", pkgPath)
	}
	work := p.Derive()
	if err := preempt.Run(work, s.pf, preempt.Options{}); err != nil {
		t.Fatalf("preempt.Run(%s): %v", pkgPath, err)
	}
	if err := work.Verify(); err != nil {
		t.Fatalf("Verify after preempt(%s): %v", pkgPath, err)
	}
	if err := coro.LowerInto(work, s.pf, coro.Options{}); err != nil {
		t.Fatalf("coro.LowerInto(%s): %v", pkgPath, err)
	}
	if err := work.Verify(); err != nil {
		t.Fatalf("Verify after coro(%s): %v", pkgPath, err)
	}
	return work
}

func (s *precisionSuite) assertMaySuspend(t *testing.T, lowered *goir.Package, sym string, want bool) {
	t.Helper()
	ff := s.pf.Func(sym)
	if !ff.Reachable() {
		t.Fatalf("%s: expected Reachable() == true", sym)
	}
	if ff.MaySuspend() != want {
		t.Errorf("%s: MaySuspend() = %v, want %v (chain=%v)", sym, ff.MaySuspend(), want, s.rep.Chain(sym))
	}
	if want && len(s.rep.Chain(sym)) == 0 {
		t.Errorf("%s: ExplainMaySuspend chain is empty for suspending func", sym)
	}
	if !want && len(s.rep.Chain(sym)) != 0 {
		t.Errorf("%s: ExplainMaySuspend chain = %v, want empty for non-suspending func", sym, s.rep.Chain(sym))
	}
	if lowered != nil {
		hasResume := lowered.Func(sym+"$resume").Valid() || lowered.Func(sym+"$sb$resume").Valid()
		if !want && hasResume {
			t.Errorf("%s: unexpected $resume/$sb$resume emitted for non-suspending func", sym)
		}
		if want && !hasResume {
			t.Errorf("%s: expected $resume/$sb$resume emitted for suspending func", sym)
		}
	}
}

const stubAtomicSrc = `package atomic

type Uint32 struct{ v uint32 }

func (x *Uint32) Load() uint32 { return x.v }
func (x *Uint32) Store(v uint32) { x.v = v }
func (x *Uint32) CompareAndSwap(old, new uint32) bool {
	if x.v == old {
		x.v = new
		return true
	}
	return false
}

type Int32 struct{ v int32 }

func (x *Int32) Load() int32 { return x.v }
func (x *Int32) CompareAndSwap(old, new int32) bool {
	if x.v == old {
		x.v = new
		return true
	}
	return false
}

type Pointer[T any] struct{ v *T }

func (x *Pointer[T]) Load() *T { return x.v }
func (x *Pointer[T]) Store(v *T) { x.v = v }
func (x *Pointer[T]) CompareAndSwap(old, new *T) bool {
	if x.v == old {
		x.v = new
		return true
	}
	return false
}
`

const stubRuntimeSrc = `package runtime

func rtSemaAcquire(addr *uint32) {
	ch := make(chan struct{})
	<-ch
	_ = addr
}

func rtSemaRelease(addr *uint32) { _ = addr }
func rtNoSuspendEnter() {}
func rtNoSuspendExit() {}
`

const stubSyncSrc = `package sync

import "sync/atomic"

type Mutex struct {
	state uint32
	sema  uint32
}

//go:noinline
func (m *Mutex) Lock() {
	if m.state != 0 {
		m.lockSlow()
	}
	m.state = 1
}

//go:noinline
func (m *Mutex) lockSlow() {
	ch := make(chan struct{})
	<-ch
}

//go:noinline
func (m *Mutex) Unlock() {
	m.state = 0
}

type RWMutex struct {
	w      Mutex
	reader atomic.Int32
}

//go:noinline
func (rw *RWMutex) RLock() {
	if rw.reader.Load() < 0 {
		rw.w.lockSlow()
	}
}

//go:noinline
func (rw *RWMutex) RUnlock() {
	_ = rw.reader.Load()
}

//go:noinline
func (rw *RWMutex) Lock() {
	rw.w.Lock()
}

//go:noinline
func (rw *RWMutex) Unlock() {
	rw.w.Unlock()
}

type Once struct {
	done atomic.Uint32
	m    Mutex
}

func (o *Once) Do(f func()) {
	if o.done.Load() == 0 {
		o.doSlow(f)
	}
}

//go:noinline
func (o *Once) doSlow(f func()) {
	o.m.Lock()
	defer o.m.Unlock()
	if o.done.Load() == 0 {
		defer o.done.Store(1)
		f()
	}
}
`

func TestUserCodeLoopPreemptionPrecision(t *testing.T) {
	const userSrc = `package userapp

import "sync/atomic"

type Parser struct{ Buf []byte }

type Cursor struct {
	pos int
	end int
}

//go:noinline
func (c *Cursor) done() bool { return c.pos >= c.end }

//go:noinline
func (c *Cursor) advance() { c.pos++ }

type Buf struct{ data []byte }

//go:noinline
func (b *Buf) consume(n int) int {
	if n > len(b.data) {
		n = len(b.data)
	}
	b.data = b.data[n:]
	return n
}

type Node struct {
	val  int
	next atomic.Pointer[Node]
}

//go:noinline
func CountedSum(xs []int) int {
	total := 0
	for i := 0; i < len(xs); i++ {
		total += xs[i]
	}
	return total
}

//go:noinline
func ParseBytes(p *Parser) int {
	acc := 0
	for len(p.Buf) > 0 {
		acc += int(p.Buf[0])
		p.Buf = p.Buf[1:]
	}
	return acc
}

//go:noinline
func IterNext(c *Cursor) int {
	n := 0
	for !c.done() {
		c.advance()
		n++
	}
	return n
}

//go:noinline
func MutateBuf(b *Buf) int {
	n := 0
	for len(b.data) > 0 {
		n += b.consume(1)
	}
	return n
}

//go:noinline
func AtomicWalkNodes(head *Node) int {
	s := 0
	for p := head; p != nil; p = p.next.Load() {
		s += p.val
	}
	return s
}

//go:noinline
func AtomicCasAdd(c *atomic.Int32, delta int32) int32 {
	for {
		old := c.Load()
		if c.CompareAndSwap(old, old+delta) {
			return old + delta
		}
	}
}

//go:noinline
func AtomicLazyInit(slot *atomic.Pointer[int], v *int) *int {
	for {
		if cur := slot.Load(); cur != nil {
			return cur
		}
		if slot.CompareAndSwap(nil, v) {
			return v
		}
	}
}

//go:noinline
func isZero(u *atomic.Uint32) bool { return u.Load() == 0 }

//go:noinline
func InfiniteLoop() {
	for {
	}
}

//go:noinline
func SpinPtr(flag *int) int {
	for *flag == 0 {
	}
	return *flag
}

//go:noinline
func SpinAtomic(stop *atomic.Uint32) int {
	for stop.Load() == 0 {
	}
	return 1
}

//go:noinline
func SpinAtomicHelper(stop *atomic.Uint32) int {
	for isZero(stop) {
	}
	return 1
}

//go:noinline
func SpinAtomicCASLock(lk *atomic.Uint32) {
	for !lk.CompareAndSwap(0, 1) {
	}
}

//go:noinline
func IrreducibleLoop(cond bool, n int) int {
	i := 0
	if cond {
		goto mid
	}
top:
	i++
	if i >= n {
		return i
	}
mid:
	i += 2
	if i < n {
		goto top
	}
	return i
}
`
	const mainSrc = `package main

import (
	"sync/atomic"
	"example.com/userapp"
)

func bg(ch chan int) { ch <- 1 }

func main() {
	ch := make(chan int, 1)
	go bg(ch)
	_ = <-ch
	_ = userapp.CountedSum([]int{1, 2, 3})
	_ = userapp.ParseBytes(&userapp.Parser{Buf: []byte("abc")})
	_ = userapp.IterNext(&userapp.Cursor{})
	_ = userapp.MutateBuf(&userapp.Buf{})
	_ = userapp.AtomicWalkNodes(&userapp.Node{})
	var c atomic.Int32
	_ = userapp.AtomicCasAdd(&c, 1)
	var slot atomic.Pointer[int]
	v := 7
	_ = userapp.AtomicLazyInit(&slot, &v)
	var flag int
	var u atomic.Uint32
	var neverRun bool
	if neverRun {
		userapp.InfiniteLoop()
		_ = userapp.SpinPtr(&flag)
		_ = userapp.SpinAtomic(&u)
		_ = userapp.SpinAtomicHelper(&u)
		userapp.SpinAtomicCASLock(&u)
		_ = userapp.IrreducibleLoop(true, 10)
	}
}
`
	suite := buildPrecisionSuite(t, []precisionPkgSpec{
		{path: "sync/atomic", scope: directive.ScopeStdPatch, src: stubAtomicSrc},
		{path: "example.com/userapp", scope: directive.ScopeUser, src: userSrc},
		{path: "main", scope: directive.ScopeUser, src: mainSrc},
	})
	lowered := suite.lowerPkg(t, "example.com/userapp")

	for _, sym := range []string{
		"example.com/userapp.CountedSum",
		"example.com/userapp.ParseBytes",
		"example.com/userapp.IterNext",
		"example.com/userapp.MutateBuf",
		"example.com/userapp.AtomicWalkNodes",
		"example.com/userapp.AtomicCasAdd",
		"example.com/userapp.AtomicLazyInit",
	} {
		suite.assertMaySuspend(t, lowered, sym, false)
	}
	for _, sym := range []string{
		"example.com/userapp.InfiniteLoop",
		"example.com/userapp.SpinPtr",
		"example.com/userapp.SpinAtomic",
		"example.com/userapp.SpinAtomicHelper",
		"example.com/userapp.SpinAtomicCASLock",
		"example.com/userapp.IrreducibleLoop",
	} {
		suite.assertMaySuspend(t, lowered, sym, true)
	}
}

func TestUserCodeParametricCallbacksFactoriesAndIterators(t *testing.T) {
	const userSrc = `package userapp

import "sync/atomic"

//go:noinline
func Walk(xs []int, cb func(int) int) int {
	sum := 0
	for i := 0; i < len(xs); i++ {
		sum += cb(xs[i])
	}
	return sum
}

//go:noinline
func pureInc(x int) int { return x + 1 }

//go:noinline
func UseWalkPure(xs []int) int {
	return Walk(xs, pureInc)
}

//go:noinline
func UseWalkBlock(xs []int, ch chan int) int {
	return Walk(xs, func(x int) int { return <-ch + x }) + 1
}

//go:noinline
func RetryPure(fn func() bool) int {
	n := 0
	for !fn() {
		n++
	}
	return n
}

//go:noinline
func RetryAtomic(fn func() bool) int {
	n := 0
	for !fn() {
		n++
	}
	return n
}

//go:noinline
func UseRetryPure(limit int) int {
	i := 0
	return RetryPure(func() bool {
		i++
		return i >= limit
	})
}

//go:noinline
func UseRetryAtomic(stop *atomic.Uint32) int {
	return RetryAtomic(func() bool { return stop.Load() != 0 }) + 1
}

//go:noinline
func MakeMemo(f func() int) func() int {
	var done bool
	var val int
	return func() int {
		if !done {
			val = f()
			done = true
		}
		return val
	}
}

var (
	memoCh    = make(chan int, 1)
	pureMemo  = MakeMemo(func() int { return 42 })
	blockMemo = MakeMemo(func() int { return <-memoCh })
)

//go:noinline
func CallPureMemo() int { return pureMemo() }

//go:noinline
func CallBlockMemo() int { return blockMemo() }

//go:noinline
func CallInlinePureMemo() int {
	return MakeMemo(func() int { return 7 })()
}

//go:noinline
func CallInlineBlockMemo(ch chan int) int {
	return MakeMemo(func() int { return <-ch })()
}

var debugHook func(string)

//go:noinline
func LogIfHooked(s string) int {
	if debugHook != nil {
		debugHook(s)
	}
	return len(s)
}

//go:noinline
func BlockStringConsumer(ch chan string) func(string) {
	return func(s string) { ch <- s }
}

//go:noinline
func RangeSeq(xs []int) func(func(int) bool) {
	return func(yield func(int) bool) {
		for i := 0; i < len(xs); i++ {
			if !yield(xs[i]) {
				return
			}
		}
	}
}

//go:noinline
func SumRange(xs []int) int {
	s := 0
	for v := range RangeSeq(xs) {
		s += v
	}
	return s
}

//go:noinline
func BlockRange(xs []int, ch chan int) int {
	s := 0
	for v := range RangeSeq(xs) {
		s += v + <-ch
	}
	return s
}

//go:noinline
func ApplyScopedOnly(cb func(int64, int64) int64, a, b int64) int64 {
	return cb(a, b) + 1
}

//go:noinline
func CallScopedOnlyBlock(ch chan int64) int64 {
	return ApplyScopedOnly(func(a, b int64) int64 { return a + b + <-ch }, 1, 2) + 1
}
`
	const mainSrc = `package main

import (
	"sync/atomic"
	"example.com/userapp"
)

func bg(ch chan int) { ch <- 1 }

func main() {
	ch := make(chan int, 1)
	go bg(ch)
	_ = <-ch
	xs := []int{1, 2, 3}
	_ = userapp.UseWalkPure(xs)
	_ = userapp.UseWalkBlock(xs, ch)
	_ = userapp.UseRetryPure(3)
	var u atomic.Uint32
	var neverRun bool
	if neverRun {
		_ = userapp.UseRetryAtomic(&u)
	}
	_ = userapp.CallPureMemo()
	_ = userapp.CallBlockMemo()
	_ = userapp.CallInlinePureMemo()
	_ = userapp.CallInlineBlockMemo(ch)
	_ = userapp.LogIfHooked("ok")
	sch := make(chan string, 1)
	fn := userapp.BlockStringConsumer(sch)
	fn("x")
	_ = userapp.SumRange(xs)
	_ = userapp.BlockRange(xs, ch)
	ch64 := make(chan int64, 1)
	_ = userapp.CallScopedOnlyBlock(ch64)
}
`
	suite := buildPrecisionSuite(t, []precisionPkgSpec{
		{path: "sync/atomic", scope: directive.ScopeStdPatch, src: stubAtomicSrc},
		{path: "example.com/userapp", scope: directive.ScopeUser, src: userSrc},
		{path: "main", scope: directive.ScopeUser, src: mainSrc},
	})
	lowered := suite.lowerPkg(t, "example.com/userapp")

	for _, sym := range []string{
		"example.com/userapp.UseWalkPure",
		"example.com/userapp.RetryPure",
		"example.com/userapp.UseRetryPure",
		"example.com/userapp.CallPureMemo",
		"example.com/userapp.CallInlinePureMemo",
		"example.com/userapp.LogIfHooked",
		"example.com/userapp.SumRange",
	} {
		suite.assertMaySuspend(t, lowered, sym, false)
	}
	for _, sym := range []string{
		"example.com/userapp.Walk",
		"example.com/userapp.UseWalkBlock",
		"example.com/userapp.RetryAtomic",
		"example.com/userapp.UseRetryAtomic",
		"example.com/userapp.CallBlockMemo",
		"example.com/userapp.CallInlineBlockMemo",
		"example.com/userapp.BlockRange",
		"example.com/userapp.ApplyScopedOnly",
		"example.com/userapp.CallScopedOnlyBlock",
	} {
		suite.assertMaySuspend(t, lowered, sym, true)
	}
}
