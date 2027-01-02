package ipa_test

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
)

type scenarioExpect struct {
	sym        string
	maySuspend bool
	checkSP    bool
	maySP      bool
	checkPanic bool
	mayPanic   bool
	checkRec   bool
	mayRec     bool
	checkBare  bool
	mayBare    bool
	checkDBare bool
	deferBare  bool
	checkAlloc bool
	mayAlloc   bool
	checkAtom  bool
	mayAtomic  bool
	skipResume bool
}

func assertScenarioMatrix(
	t *testing.T,
	diag *ipa.ProgramDiag,
	lowered *goir.Package,
	cases []scenarioExpect,
) {
	t.Helper()
	pf := diag.Facts
	// Verify MarshalBinary -> UnmarshalProgramFacts preserves every queried fact.
	bin, err := pf.MarshalBinary()
	if err != nil {
		t.Fatalf("MarshalBinary: %v", err)
	}
	decoded, err := ipa.UnmarshalProgramFacts(bin)
	if err != nil {
		t.Fatalf("UnmarshalProgramFacts: %v", err)
	}

	for _, tc := range cases {
		ff := pf.Func(tc.sym)
		dff := decoded.Func(tc.sym)
		fd := diag.Func(tc.sym)
		if !ff.Reachable() {
			t.Fatalf("%s: expected Reachable() == true", tc.sym)
		}
		if ff.MaySuspend() != tc.maySuspend {
			var chain []string
			if fd != nil {
				chain = fd.SuspendChain
			}
			t.Errorf("%s: MaySuspend() = %v, want %v (chain=%v)", tc.sym, ff.MaySuspend(), tc.maySuspend, chain)
		}
		if dff.MaySuspend() != ff.MaySuspend() ||
			dff.MaySafepoint() != ff.MaySafepoint() ||
			dff.MayPanic() != ff.MayPanic() ||
			dff.MayRecover() != ff.MayRecover() ||
			dff.MayBareRecover() != ff.MayBareRecover() ||
			dff.DeferBareRecover() != ff.DeferBareRecover() ||
			dff.MayAlloc() != ff.MayAlloc() {
			t.Errorf("%s: codec round-trip mismatch: got %+v want %+v", tc.sym, dff, ff)
		}
		if tc.checkSP && ff.MaySafepoint() != tc.maySP {
			t.Errorf("%s: MaySafepoint() = %v, want %v", tc.sym, ff.MaySafepoint(), tc.maySP)
		}
		if tc.checkPanic && ff.MayPanic() != tc.mayPanic {
			t.Errorf("%s: MayPanic() = %v, want %v", tc.sym, ff.MayPanic(), tc.mayPanic)
		}
		if tc.checkRec && ff.MayRecover() != tc.mayRec {
			t.Errorf("%s: MayRecover() = %v, want %v", tc.sym, ff.MayRecover(), tc.mayRec)
		}
		if tc.checkBare && ff.MayBareRecover() != tc.mayBare {
			t.Errorf("%s: MayBareRecover() = %v, want %v", tc.sym, ff.MayBareRecover(), tc.mayBare)
		}
		if tc.checkDBare && ff.DeferBareRecover() != tc.deferBare {
			t.Errorf("%s: DeferBareRecover() = %v, want %v", tc.sym, ff.DeferBareRecover(), tc.deferBare)
		}
		if tc.checkAlloc && ff.MayAlloc() != tc.mayAlloc {
			t.Errorf("%s: MayAlloc() = %v, want %v", tc.sym, ff.MayAlloc(), tc.mayAlloc)
		}
		if tc.checkAtom && fd != nil && fd.MayAtomic != tc.mayAtomic {
			t.Errorf("%s: MayAtomic() = %v, want %v (chain=%v)", tc.sym, fd.MayAtomic, tc.mayAtomic, fd.AtomicChain)
		}
		if lowered != nil && !tc.skipResume {
			hasResume := lowered.Func(tc.sym+"$resume").Valid() || lowered.Func(tc.sym+"$sb$resume").Valid()
			if !tc.maySuspend && hasResume {
				t.Errorf("%s: unexpected $resume emitted for non-suspending func", tc.sym)
			}
			if tc.maySuspend && !hasResume {
				t.Errorf("%s: expected $resume emitted for suspending func", tc.sym)
			}
		}
	}
}

// TestTaintScenarioMatrixS1ToS4 verifies dual-sided precision and soundness for:
//   - S1: Global struct-field closure + parametric receiver method (sync.Pool pattern)
//     under active reflect.MakeFunc, reflect.Value.Set, and UsesDirectTypeLinks;
//   - S2: Closed struct-field closure registry, exported immutable global func,
//     and parametric setter global func under active reflect.MakeFunc;
//   - S3: Higher-order callback forwarding vs genuinely suspending lock slow path;
//   - S4: Sealed interfaces under closed-world vs UsesDynamicIfaceMethod and
//     UsesDirectTypeLinks.
func TestTaintScenarioMatrixS1ToS4(t *testing.T) {
	t.Run("S1_GlobalStructFieldClosureAndParametricReceiver", func(t *testing.T) {
		const appSrc = `package app

import "reflect"

type item struct{ v int }

type PoolLike struct {
	New    func() any
	cached any
	hits   int
}

//go:noinline
func (p *PoolLike) getSlow() any {
	p.hits++
	if p.New != nil {
		return p.New()
	}
	return nil
}

//go:noinline
func (p *PoolLike) Get() any {
	if p.cached != nil {
		x := p.cached
		p.cached = nil
		return x
	}
	return p.getSlow()
}

//go:noinline
func wrapGet(p *PoolLike) any {
	return p.Get()
}

var sinkCh chan int

//go:noinline
func pureNew() any { return &item{v: 7} }

//go:noinline
func blockNew() any {
	return &item{v: <-sinkCh}
}

var (
	purePool        = PoolLike{New: pureNew}
	blockPool       = PoolLike{New: blockNew}
	escapedPool     = PoolLike{New: pureNew}
	overwrittenPool = PoolLike{New: pureNew}
)

//go:noinline
func overwritePool(dst, src *PoolLike) {
	*dst = *src
}

//go:noinline
func UsePurePool() any {
	return purePool.Get()
}

//go:noinline
func UsePurePoolWrapped() any {
	return wrapGet(&purePool)
}

//go:noinline
func UseLocalPurePool() any {
	p := &PoolLike{New: pureNew}
	return p.Get()
}

//go:noinline
func UseBlockPool() any {
	return blockPool.Get()
}

//go:noinline
func UseEscapedMutatedPool() any {
	return escapedPool.Get()
}

//go:noinline
func UseOverwrittenPool() any {
	return overwrittenPool.Get()
}

//go:noinline
func MixedPoolCaller() (any, any) {
	a := purePool.Get()
	b := blockPool.Get()
	return a, b
}

//go:noinline
func SetupAndMutate(ch chan int) {
	sinkCh = ch
	// Activate reflect.MakeFunc and reflect.Value.Set on a boxed *PoolLike.
	ft := reflect.TypeOf((func() any)(nil))
	mf := reflect.MakeFunc(ft, func(in []reflect.Value) []reflect.Value {
		<-ch
		return []reflect.Value{reflect.ValueOf(1)}
	})
	reflect.ValueOf(&escapedPool).Elem().Field(0).Set(mf)
	overwritePool(&overwrittenPool, &blockPool)
}
`
		const mainSrc = `package main

import "example.com/app"

func bg(ch chan int) { ch <- 1 }

func main() {
	ch := make(chan int, 2)
	go bg(ch)
	app.SetupAndMutate(ch)
	_ = app.UsePurePool()
	_ = app.UsePurePoolWrapped()
	_ = app.UseLocalPurePool()
	_ = app.UseBlockPool()
	_ = app.UseEscapedMutatedPool()
	_ = app.UseOverwrittenPool()
	_, _ = app.MixedPoolCaller()
}
`
		suite := buildPrecisionSuite(t, []precisionPkgSpec{
			{path: "reflect", scope: directive.ScopeStdPatch, src: stubReflectMakeFuncSrc},
			{path: "example.com/app", scope: directive.ScopeUser, src: appSrc},
			{path: "main", scope: directive.ScopeUser, src: mainSrc},
		})
		diag := analyzeMatrixSuite(t, suite, "s1-direct-typelinks", func(s *goir.RawSummary) {
			if s.PkgPath == "reflect" {
				for i := range s.Funcs {
					if s.Funcs[i].Sym == "reflect.TypeOf" {
						s.Funcs[i].UsesDirectTypeLinks = true
					}
				}
			}
		})
		lowered := lowerWithFacts(t, suite.pkgs["example.com/app"], diag.Facts)
		assertScenarioMatrix(t, diag, lowered, []scenarioExpect{
			{sym: "example.com/app.UsePurePool", maySuspend: false, checkRec: true, mayRec: false, checkBare: true, mayBare: false, checkAtom: true, mayAtomic: false},
			{sym: "example.com/app.UsePurePoolWrapped", maySuspend: false, checkRec: true, mayRec: false},
			{sym: "example.com/app.UseLocalPurePool", maySuspend: false, checkRec: true, mayRec: false},
			{sym: "example.com/app.UseBlockPool", maySuspend: true},
			{sym: "example.com/app.UseEscapedMutatedPool", maySuspend: true},
			{sym: "example.com/app.UseOverwrittenPool", maySuspend: true},
			{sym: "example.com/app.MixedPoolCaller", maySuspend: true},
		})

		// Verify ipa.ValueMaySuspend call-site precision inside MixedPoolCaller:
		// purePool.Get() must NOT suspend while blockPool.Get() MUST suspend.
		appPkg := suite.pkgs["example.com/app"]
		mixedFn := appPkg.Func("example.com/app.MixedPoolCaller")
		var getResults []bool
		for bi := range mixedFn.NumBlocks() {
			blk := mixedFn.BlockAt(bi)
			for vi := range blk.NumValues() {
				v := mixedFn.Value(blk.ValueID(vi))
				if v.Op() == goir.OpCall && v.SymName() == "(*example.com/app.PoolLike).Get" {
					getResults = append(getResults, ipa.ValueMaySuspend(appPkg, mixedFn, v, diag.Facts, nil, false))
				}
			}
		}
		if len(getResults) != 2 || getResults[0] || !getResults[1] {
			t.Fatalf("MixedPoolCaller Get() ValueMaySuspend = %v, want [false true]", getResults)
		}
	})

	t.Run("S2_ClosedStructFieldRegistryAndGlobalFuncSlots", func(t *testing.T) {
		const appSrc = `package app

import "reflect"

type goodEntry struct {
	load func() int
}

type badEntry struct {
	load func() int
}

type reflMutEntry struct {
	Load func() int
}

type addrTakenEntry struct {
	load func() int
}

var sinkCh chan int

//go:noinline
func pureLoadA() int { return 11 }

//go:noinline
func pureLoadB() int { return 22 }

//go:noinline
func pureClose(fd int) error {
	if fd < 0 {
		return nil
	}
	return nil
}

//go:noinline
func pureTZLoad(name string) (string, error) {
	return name, nil
}

var (
	CloseFunc  func(int) error = pureClose
	tzLoader   func(string) (string, error)
	badLoader  func(string) (string, error)
	goodTable  = []*goodEntry{{load: pureLoadA}}
	goodDyn    *goodEntry
	badOne     *badEntry
	reflOne    *reflMutEntry
	addrOne    *addrTakenEntry
)

//go:noinline
func newGoodEntry(fn func() int) *goodEntry {
	return &goodEntry{load: fn}
}

//go:noinline
func registerTZLoader(fn func(string) (string, error)) {
	tzLoader = fn
}

//go:noinline
func registerBadLoader(fn func(string) (string, error)) {
	badLoader = fn
}

//go:noinline
func escapeFieldPtr(p *func() int) {
	*p = func() int { return <-sinkCh }
}

func init() {
	goodDyn = newGoodEntry(pureLoadB)
	registerTZLoader(pureTZLoad)
}

//go:noinline
func RunGoodEntry(i int) int {
	if i == 0 {
		return goodTable[0].load()
	}
	return goodDyn.load()
}

//go:noinline
func RunCloseFunc(fd int) error {
	return CloseFunc(fd)
}

//go:noinline
func RunTZLoader(name string) (string, error) {
	if tzLoader != nil {
		return tzLoader(name)
	}
	return "", nil
}

//go:noinline
func RunBadEntry() int { return badOne.load() }

//go:noinline
func RunReflMutEntry() int { return reflOne.Load() }

//go:noinline
func RunAddrTakenEntry() int { return addrOne.load() }

//go:noinline
func RunBadLoader(name string) (string, error) {
	if badLoader != nil {
		return badLoader(name)
	}
	return "", nil
}

//go:noinline
func SetupReflectAndBad(ch chan int, opaque any) {
	sinkCh = ch
	ftInt := reflect.TypeOf((func() int)(nil))
	mfInt := reflect.MakeFunc(ftInt, func(in []reflect.Value) []reflect.Value {
		<-ch
		return []reflect.Value{reflect.ValueOf(1)}
	})
	badOne = &badEntry{load: mfInt.Interface().(func() int)}
	reflOne = &reflMutEntry{Load: pureLoadA}
	reflect.ValueOf(reflOne).Elem().Field(0).Set(mfInt)
	addrOne = &addrTakenEntry{load: pureLoadA}
	escapeFieldPtr(&addrOne.load)
	registerBadLoader(opaque.(func(string) (string, error)))
}
`
		const mainSrc = `package main

import "example.com/app"

func bg(ch chan int) { ch <- 1 }

func main() {
	ch := make(chan int, 2)
	go bg(ch)
	var opaque any = func(s string) (string, error) {
		<-ch
		return s, nil
	}
	app.SetupReflectAndBad(ch, opaque)
	_ = app.RunGoodEntry(0)
	_ = app.RunCloseFunc(3)
	_, _ = app.RunTZLoader("UTC")
	_ = app.RunBadEntry()
	_ = app.RunReflMutEntry()
	_ = app.RunAddrTakenEntry()
	_, _ = app.RunBadLoader("UTC")
}
`
		suite := buildPrecisionSuite(t, []precisionPkgSpec{
			{path: "reflect", scope: directive.ScopeStdPatch, src: stubReflectMakeFuncSrc},
			{path: "example.com/app", scope: directive.ScopeUser, src: appSrc},
			{path: "main", scope: directive.ScopeUser, src: mainSrc},
		})
		diag := analyzeMatrixSuite(t, suite, "s2", nil)
		lowered := lowerWithFacts(t, suite.pkgs["example.com/app"], diag.Facts)
		assertScenarioMatrix(t, diag, lowered, []scenarioExpect{
			{sym: "example.com/app.RunGoodEntry", maySuspend: false, checkRec: true, mayRec: false, checkAtom: true, mayAtomic: false},
			{sym: "example.com/app.RunCloseFunc", maySuspend: false, checkRec: true, mayRec: false},
			{sym: "example.com/app.RunTZLoader", maySuspend: false, checkRec: true, mayRec: false},
			{sym: "example.com/app.RunBadEntry", maySuspend: true},
			{sym: "example.com/app.RunReflMutEntry", maySuspend: true},
			{sym: "example.com/app.RunAddrTakenEntry", maySuspend: true},
			{sym: "example.com/app.RunBadLoader", maySuspend: true},
		})
	})

	t.Run("S3_HigherOrderCallbackForwardingAndOnceSlowPath", func(t *testing.T) {
		const appSrc = `package app

import "reflect"

//go:noinline
func innerApply(fn func()) {
	if fn != nil {
		fn()
	}
}

//go:noinline
func outerApply(fn func()) {
	innerApply(fn)
}

type OnceLike struct {
	done bool
	lock chan struct{}
}

//go:noinline
func (o *OnceLike) doSlow(fn func()) {
	o.lock <- struct{}{}
	if !o.done {
		o.done = true
		fn()
	}
	<-o.lock
}

//go:noinline
func (o *OnceLike) Do(fn func()) {
	if !o.done {
		o.doSlow(fn)
	}
}

var counter int

//go:noinline
func pureCB() { counter++ }

//go:noinline
func CallOuterPure() { outerApply(pureCB) }

//go:noinline
func CallOuterBlocking(ch chan int) {
	outerApply(func() { <-ch })
}

//go:noinline
func CallOuterMakeFunc(ch chan int) {
	ft := reflect.TypeOf((func())(nil))
	mf := reflect.MakeFunc(ft, func(in []reflect.Value) []reflect.Value {
		<-ch
		return nil
	})
	outerApply(mf.Interface().(func()))
}

//go:noinline
func CallOnceLikePure(o *OnceLike) int {
	o.Do(pureCB)
	return counter + 1
}
`
		const mainSrc = `package main

import "example.com/app"

func bg(ch chan int) { ch <- 1 }

func main() {
	ch := make(chan int, 2)
	go bg(ch)
	o := &app.OnceLike{}
	app.CallOuterPure()
	app.CallOuterBlocking(ch)
	app.CallOuterMakeFunc(ch)
	_ = app.CallOnceLikePure(o)
}
`
		suite := buildPrecisionSuite(t, []precisionPkgSpec{
			{path: "reflect", scope: directive.ScopeStdPatch, src: stubReflectMakeFuncSrc},
			{path: "example.com/app", scope: directive.ScopeUser, src: appSrc},
			{path: "main", scope: directive.ScopeUser, src: mainSrc},
		})
		diag := analyzeMatrixSuite(t, suite, "s3", nil)
		lowered := lowerWithFacts(t, suite.pkgs["example.com/app"], diag.Facts)
		assertScenarioMatrix(t, diag, lowered, []scenarioExpect{
			{sym: "example.com/app.CallOuterPure", maySuspend: false, checkPanic: true, mayPanic: false, checkRec: true, mayRec: false, checkAtom: true, mayAtomic: false},
			{sym: "example.com/app.CallOuterBlocking", maySuspend: true},
			{sym: "example.com/app.CallOuterMakeFunc", maySuspend: true},
			// Genuinely suspending slow-path lock MUST stay MaySuspend=true.
			{sym: "example.com/app.CallOnceLikePure", maySuspend: true},
		})
	})

	t.Run("S4_SealedInterfacesClosedVsDynamicIfaceMethod", func(t *testing.T) {
		const appSrc = `package app

import "reflect"

type secretFlag uint8

type sealedInput interface {
	context(pos int) secretFlag
	step(pos int) int
}

type pureStringer interface {
	String() string
}

type blockError interface {
	Error() string
}

type inputStr struct{ s string }

//go:noinline
func (x *inputStr) context(pos int) secretFlag { return secretFlag(len(x.s) + pos) }

//go:noinline
func (x *inputStr) step(pos int) int { return pos + len(x.s) }

// Exported method boxed via pureStringer: boxing *inputStr MUST NOT leak
// secretFlag from unexported concrete method context() into reflectObtainableTypes.
//go:noinline
func (x *inputStr) String() string { return x.s }

type blockingErr struct{ ch chan int }

//go:noinline
func (e *blockingErr) Error() string {
	<-e.ch
	return "err"
}

var (
	dynSealed sealedInput
	dynStr    pureStringer
	dynErr    blockError
)

//go:noinline
func UseSealedInput(pos int) int {
	return int(dynSealed.context(pos)) + dynSealed.step(pos)
}

//go:noinline
func UsePureStringer() int {
	return len(dynStr.String())
}

//go:noinline
func UseBlockError() int {
	return len(dynErr.Error())
}

//go:noinline
func RunAll(ch chan int) int {
	s := &inputStr{s: "ok"}
	_ = reflect.TypeOf(s)
	dynSealed = s
	dynStr = s
	dynErr = &blockingErr{ch: ch}
	return UseSealedInput(1) + UsePureStringer() + UseBlockError()
}
`
		const mainSrc = `package main

import "example.com/app"

func bg(ch chan int) { ch <- 1 }

func main() {
	ch := make(chan int, 1)
	go bg(ch)
	_ = app.RunAll(ch)
}
`
		suite := buildPrecisionSuite(t, []precisionPkgSpec{
			{path: "reflect", scope: directive.ScopeStdPatch, src: stubReflectMakeFuncSrc},
			{path: "example.com/app", scope: directive.ScopeUser, src: appSrc},
			{path: "main", scope: directive.ScopeUser, src: mainSrc},
		})

		// (a) Closed-world (no UsesDynamicIfaceMethod): both sealedInput and
		// pureStringer devirtualize and stay MaySuspend=false, while blockError suspends.
		diagClosed := analyzeMatrixSuite(t, suite, "s4-closed", nil)
		loweredClosed := lowerWithFacts(t, suite.pkgs["example.com/app"], diagClosed.Facts)
		assertScenarioMatrix(t, diagClosed, loweredClosed, []scenarioExpect{
			{sym: "example.com/app.UseSealedInput", maySuspend: false},
			{sym: "example.com/app.UsePureStringer", maySuspend: false},
			{sym: "example.com/app.UseBlockError", maySuspend: true},
		})
		if tgt, ok := diagClosed.Facts.IfaceSlot("String()(string)").MonomorphicTarget(); !ok || tgt != "(*example.com/app.inputStr).String" {
			t.Fatalf("closed-world String() mono target = (%q, %v), want (*example.com/app.inputStr).String", tgt, ok)
		}

		// (b) UsesDynamicIfaceMethod without UsesDirectTypeLinks: sealedInput stays
		// sealed while exported pureStringer ("String()(string)") MUST open.
		diagDyn := analyzeMatrixSuite(t, suite, "s4-dyniface", func(s *goir.RawSummary) {
			if s.PkgPath == "reflect" {
				for i := range s.Funcs {
					if s.Funcs[i].Sym == "reflect.TypeOf" {
						s.Funcs[i].UsesDynamicIfaceMethod = true
					}
				}
			}
		})
		loweredDyn := lowerWithFacts(t, suite.pkgs["example.com/app"], diagDyn.Facts)
		assertScenarioMatrix(t, diagDyn, loweredDyn, []scenarioExpect{
			{sym: "example.com/app.UseSealedInput", maySuspend: false},
			{sym: "example.com/app.UsePureStringer", maySuspend: true},
			{sym: "example.com/app.UseBlockError", maySuspend: true},
		})

		// (c) Negative controls: UsesDirectTypeLinks or boxing secretFlag opens sealedInput.
		diagLinks := analyzeMatrixSuite(t, suite, "s4-typelinks", func(s *goir.RawSummary) {
			if s.PkgPath == "reflect" {
				for i := range s.Funcs {
					if s.Funcs[i].Sym == "reflect.TypeOf" {
						s.Funcs[i].UsesDynamicIfaceMethod = true
						s.Funcs[i].UsesDirectTypeLinks = true
					}
				}
			}
		})
		assertScenarioMatrix(t, diagLinks, nil, []scenarioExpect{
			{sym: "example.com/app.UseSealedInput", maySuspend: true},
			{sym: "example.com/app.UsePureStringer", maySuspend: true},
		})
		diagBoxed := analyzeMatrixSuite(t, suite, "s4-boxed-secret", func(s *goir.RawSummary) {
			if s.PkgPath == "reflect" {
				for i := range s.Funcs {
					if s.Funcs[i].Sym == "reflect.TypeOf" {
						s.Funcs[i].UsesDynamicIfaceMethod = true
					}
				}
			}
			if s.PkgPath == "example.com/app" {
				for i := range s.Funcs {
					if s.Funcs[i].Sym == "example.com/app.RunAll" {
						s.Funcs[i].BoxedTypes = append(s.Funcs[i].BoxedTypes, `N("example.com/app.secretFlag")`)
					}
				}
			}
		})
		assertScenarioMatrix(t, diagBoxed, nil, []scenarioExpect{
			{sym: "example.com/app.UseSealedInput", maySuspend: true},
		})
	})
}
