package ipa_test

import (
	"crypto/sha256"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/coro"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/opt/preempt"
)

func analyzeMatrixSuite(
	t *testing.T,
	suite *precisionSuite,
	salt string,
	mutate func(s *goir.RawSummary),
) *ipa.ProgramDiag {
	t.Helper()
	var sums []*goir.RawSummary
	for _, p := range suite.pkgs {
		s := p.Summary().Clone()
		if mutate != nil {
			mutate(s)
		}
		sums = append(sums, s)
	}
	return ipa.ExplainProgram(sums, ipa.PlanOptions{
		EntryID:           "main",
		EnableLoopPreempt: true,
		BuildConfigSalt:   sha256.Sum256([]byte(salt)),
	})
}

func lowerWithFacts(t *testing.T, pkg *goir.Package, pf *ipa.ProgramFacts) *goir.Package {
	t.Helper()
	work := pkg.Derive()
	if err := preempt.Run(work, pf, preempt.Options{}); err != nil {
		t.Fatalf("preempt.Run(%s): %v", pkg.PkgPath(), err)
	}
	if err := coro.LowerInto(work, pf, coro.Options{}); err != nil {
		t.Fatalf("coro.LowerInto(%s): %v", pkg.PkgPath(), err)
	}
	if err := work.Verify(); err != nil {
		t.Fatalf("Verify(%s): %v", pkg.PkgPath(), err)
	}
	return work
}

// TestTaintScenarioMatrixS5ToS10 verifies dual-sided precision and soundness for:
//   - S5: Global and local slices/arrays of pure vs blocking/escaping closures;
//   - S6: Variadic ...any -> receiver field -> type-assert dispatch (fmt.Sprintf pattern);
//   - S7: Second-order iter.Seq factory closures (pure vs blocking seq / yield);
//   - S8: Parametric LoopsNoSuspendIfNoAtomicCall (non-atomic vs atomic CAS vs blocking);
//   - S9: MayBareRecover / DeferBareRecover and MayPanic isolation;
//   - S10: Non-escaping local channel/closure vs blocking/escaping channel.
func TestTaintScenarioMatrixS5ToS10(t *testing.T) {
	t.Run("S5_SliceAndArrayOfClosures", func(t *testing.T) {
		const appSrc = `package app

import "reflect"

var sinkCh chan int

//go:noinline
func addOne(x int) int { return x + 1 }

//go:noinline
func addTwo(x int) int { return x + 2 }

//go:noinline
func blockAdd(x int) int { return x + <-sinkCh }

var (
	pureSlice    = []func(int) int{addOne, addTwo}
	pureArray    = [2]func(int) int{addOne, addTwo}
	blockSlice   = []func(int) int{addOne, blockAdd}
	escapedSlice = []func(int) int{addOne, addTwo}
)

var leaked []func(int) int

//go:noinline
func leakSlice(s []func(int) int) {
	leaked = s
}

//go:noinline
func CallGlobalPureSlice(x int) int {
	sum := 0
	for _, fn := range pureSlice {
		sum += fn(x)
	}
	return sum
}

//go:noinline
func CallGlobalPureArray(x int) int {
	sum := 0
	for i := range pureArray {
		sum += pureArray[i](x)
	}
	return sum
}

//go:noinline
func CallLocalPureSlice(x int) int {
	fns := []func(int) int{addOne, addTwo}
	sum := 0
	for _, fn := range fns {
		sum += fn(x)
	}
	return sum
}

//go:noinline
func CallGlobalBlockSlice(x int) int {
	sum := 0
	for _, fn := range blockSlice {
		sum += fn(x)
	}
	return sum
}

//go:noinline
func CallGlobalEscapedSlice(x int) int {
	sum := 0
	for _, fn := range escapedSlice {
		sum += fn(x)
	}
	return sum
}

//go:noinline
func CallLocalUnknownSlice(x int, opaque any) int {
	fns := []func(int) int{addOne, opaque.(func(int) int)}
	sum := 0
	for _, fn := range fns {
		sum += fn(x)
	}
	return sum
}

//go:noinline
func Setup(ch chan int) any {
	sinkCh = ch
	ft := reflect.TypeOf((func(int) int)(nil))
	mf := reflect.MakeFunc(ft, func(in []reflect.Value) []reflect.Value {
		<-ch
		return []reflect.Value{reflect.ValueOf(1)}
	})
	leakSlice(escapedSlice)
	leaked[0] = mf.Interface().(func(int) int)
	return mf.Interface()
}
`
		const mainSrc = `package main

import "example.com/app"

func bg(ch chan int) { ch <- 1 }

func main() {
	ch := make(chan int, 2)
	go bg(ch)
	opaque := app.Setup(ch)
	_ = app.CallGlobalPureSlice(1)
	_ = app.CallGlobalPureArray(1)
	_ = app.CallLocalPureSlice(1)
	_ = app.CallGlobalBlockSlice(1)
	_ = app.CallGlobalEscapedSlice(1)
	_ = app.CallLocalUnknownSlice(1, opaque)
}
`
		suite := buildPrecisionSuite(t, []precisionPkgSpec{
			{path: "reflect", scope: directive.ScopeStdPatch, src: stubReflectMakeFuncSrc},
			{path: "example.com/app", scope: directive.ScopeUser, src: appSrc},
			{path: "main", scope: directive.ScopeUser, src: mainSrc},
		})
		diag := analyzeMatrixSuite(t, suite, "s5", nil)
		lowered := lowerWithFacts(t, suite.pkgs["example.com/app"], diag.Facts)
		assertScenarioMatrix(t, diag, lowered, []scenarioExpect{
			{sym: "example.com/app.CallGlobalPureSlice", maySuspend: false, checkRec: true, mayRec: false},
			{sym: "example.com/app.CallGlobalPureArray", maySuspend: false, checkRec: true, mayRec: false},
			{sym: "example.com/app.CallLocalPureSlice", maySuspend: false, checkRec: true, mayRec: false},
			{sym: "example.com/app.CallGlobalBlockSlice", maySuspend: true},
			{sym: "example.com/app.CallGlobalEscapedSlice", maySuspend: true},
			{sym: "example.com/app.CallLocalUnknownSlice", maySuspend: true},
		})
	})

	t.Run("S6_VariadicAnyReceiverFieldTypeAssertDispatch", func(t *testing.T) {
		const appSrc = `package app

type Stringer interface {
	String() string
}

type PureVal struct{ s string }

//go:noinline
func (p PureVal) String() string { return p.s }

type BlockVal struct{ Ch chan int }

//go:noinline
func (b BlockVal) String() string {
	<-b.Ch
	return "blocked"
}

type printer struct {
	arg any
	out int
}

//go:noinline
func (p *printer) printArg() {
	if s, ok := p.arg.(Stringer); ok {
		p.out += len(s.String())
		return
	}
	if n, ok := p.arg.(int); ok {
		p.out += n
	}
}

//go:noinline
func formatValues(args ...any) int {
	p := &printer{}
	for _, a := range args {
		p.arg = a
		p.printArg()
	}
	return p.out
}

//go:noinline
func CallFormatPure() int {
	return formatValues(42, PureVal{s: "hello"})
}

//go:noinline
func CallFormatBlocking(ch chan int) int {
	return formatValues(BlockVal{Ch: ch}) + 1
}

//go:noinline
func CallFormatOpaqueAny(v any) int {
	return formatValues(v) + 1
}
`
		const mainSrc = `package main

import "example.com/app"

func bg(ch chan int) { ch <- 1 }

func main() {
	ch := make(chan int, 2)
	go bg(ch)
	_ = app.CallFormatPure()
	_ = app.CallFormatBlocking(ch)
	var opaque any = app.BlockVal{Ch: ch}
	_ = app.CallFormatOpaqueAny(opaque)
}
`
		suite := buildPrecisionSuite(t, []precisionPkgSpec{
			{path: "example.com/app", scope: directive.ScopeUser, src: appSrc},
			{path: "main", scope: directive.ScopeUser, src: mainSrc},
		})
		diag := analyzeMatrixSuite(t, suite, "s6", nil)
		lowered := lowerWithFacts(t, suite.pkgs["example.com/app"], diag.Facts)
		assertScenarioMatrix(t, diag, lowered, []scenarioExpect{
			{sym: "example.com/app.CallFormatPure", maySuspend: false, checkRec: true, mayRec: false},
			{sym: "example.com/app.CallFormatBlocking", maySuspend: true},
			{sym: "example.com/app.CallFormatOpaqueAny", maySuspend: true},
		})
	})

	t.Run("S7_SecondOrderIterSeqFactoryClosures", func(t *testing.T) {
		const appSrc = `package app

import "reflect"

//go:noinline
func pureSeq(n int) func(func(int) bool) {
	return func(yield func(int) bool) {
		for i := 0; i < n; i++ {
			if !yield(i) {
				return
			}
		}
	}
}

//go:noinline
func blockSeq(ch chan int) func(func(int) bool) {
	return func(yield func(int) bool) {
		v := <-ch
		yield(v)
	}
}

//go:noinline
func collectPure(seq func(func(int) bool)) int {
	sum := 0
	seq(func(v int) bool {
		sum += v
		return true
	})
	return sum
}

//go:noinline
func collectBlocking(seq func(func(int) bool), ch chan int) int {
	sum := 0
	seq(func(v int) bool {
		sum += v + <-ch
		return true
	})
	return sum
}

//go:noinline
func CallPureSeq(n int) int {
	return collectPure(pureSeq(n))
}

//go:noinline
func CallBlockSeq(ch chan int) int {
	return collectPure(blockSeq(ch)) + 1
}

//go:noinline
func CallBlockYield(n int, ch chan int) int {
	return collectBlocking(pureSeq(n), ch) + 1
}

//go:noinline
func TouchMakeFunc(ch chan int) {
	ft := reflect.TypeOf((func(func(int) bool))(nil))
	_ = reflect.MakeFunc(ft, func(in []reflect.Value) []reflect.Value {
		<-ch
		return nil
	})
}
`
		const mainSrc = `package main

import "example.com/app"

func bg(ch chan int) { ch <- 1 }

func main() {
	ch := make(chan int, 2)
	go bg(ch)
	app.TouchMakeFunc(ch)
	_ = app.CallPureSeq(4)
	_ = app.CallBlockSeq(ch)
	_ = app.CallBlockYield(4, ch)
}
`
		suite := buildPrecisionSuite(t, []precisionPkgSpec{
			{path: "reflect", scope: directive.ScopeStdPatch, src: stubReflectMakeFuncSrc},
			{path: "example.com/app", scope: directive.ScopeUser, src: appSrc},
			{path: "main", scope: directive.ScopeUser, src: mainSrc},
		})
		diag := analyzeMatrixSuite(t, suite, "s7", nil)
		lowered := lowerWithFacts(t, suite.pkgs["example.com/app"], diag.Facts)
		assertScenarioMatrix(t, diag, lowered, []scenarioExpect{
			{sym: "example.com/app.CallPureSeq", maySuspend: false, checkRec: true, mayRec: false},
			{sym: "example.com/app.CallBlockSeq", maySuspend: true},
			{sym: "example.com/app.CallBlockYield", maySuspend: true},
		})
	})

	t.Run("S8_ParametricLoopsNoSuspendIfNoAtomicCall", func(t *testing.T) {
		const appSrc = `package app

import "sync/atomic"

var counter int32

//go:noinline
func retryPureStep() bool {
	counter++
	return counter > 3
}

//go:noinline
func retryAtomicStep(flag *atomic.Uint32) bool {
	return flag.CompareAndSwap(0, 1)
}

//go:noinline
func retryLoop(step func() bool) int {
	n := 0
	for !step() {
		n++
	}
	return n
}

//go:noinline
func CallPureRetry() int {
	return retryLoop(retryPureStep)
}

//go:noinline
func CallAtomicSpin(flag *atomic.Uint32) int {
	return retryLoop(func() bool { return retryAtomicStep(flag) }) + 1
}

//go:noinline
func CallBlockingRetry(ch chan int) int {
	return retryLoop(func() bool { return <-ch > 0 }) + 1
}
`
		const pureMainSrc = `package main

import "example.com/app"

func bg(ch chan int) { ch <- 1 }

func main() {
	ch := make(chan int, 1)
	go bg(ch)
	<-ch
	_ = app.CallPureRetry()
}
`
		const mixedMainSrc = `package main

import (
	"example.com/app"
	"sync/atomic"
)

func bg(ch chan int) { ch <- 1 }

func main() {
	ch := make(chan int, 1)
	go bg(ch)
	var flag atomic.Uint32
	_ = app.CallPureRetry()
	_ = app.CallAtomicSpin(&flag)
	_ = app.CallBlockingRetry(ch)
}
`
		pureSuite := buildPrecisionSuite(t, []precisionPkgSpec{
			{path: "sync/atomic", scope: directive.ScopeStdPatch, src: stubAtomicSrc},
			{path: "example.com/app", scope: directive.ScopeUser, src: appSrc},
			{path: "main", scope: directive.ScopeUser, src: pureMainSrc},
		})
		diagPure := analyzeMatrixSuite(t, pureSuite, "s8-pure", nil)
		loweredPure := lowerWithFacts(t, pureSuite.pkgs["example.com/app"], diagPure.Facts)
		assertScenarioMatrix(t, diagPure, loweredPure, []scenarioExpect{
			{sym: "example.com/app.CallPureRetry", maySuspend: false, checkAtom: true, mayAtomic: false},
			{sym: "example.com/app.retryLoop", maySuspend: false, checkAtom: true, mayAtomic: false},
		})

		mixedSuite := buildPrecisionSuite(t, []precisionPkgSpec{
			{path: "sync/atomic", scope: directive.ScopeStdPatch, src: stubAtomicSrc},
			{path: "example.com/app", scope: directive.ScopeUser, src: appSrc},
			{path: "main", scope: directive.ScopeUser, src: mixedMainSrc},
		})
		diagMixed := analyzeMatrixSuite(t, mixedSuite, "s8-mixed", nil)
		loweredMixed := lowerWithFacts(t, mixedSuite.pkgs["example.com/app"], diagMixed.Facts)
		assertScenarioMatrix(t, diagMixed, loweredMixed, []scenarioExpect{
			{sym: "example.com/app.CallAtomicSpin", maySuspend: true, checkAtom: true, mayAtomic: true},
			{sym: "example.com/app.CallBlockingRetry", maySuspend: true},
		})
	})

	t.Run("S9_BareRecoverDeferBareRecoverAndMayPanicIsolation", func(t *testing.T) {
		const appSrc = `package app

var sink int

//go:noinline
func pureCleanup() { sink++ }

//go:noinline
func helperRecover() {
	if recover() != nil {
		sink = -1
	}
}

//go:noinline
func OrdinaryDefer(x int) int {
	defer pureCleanup()
	return x + 1
}

//go:noinline
func DirectRecover(x int) (r int) {
	defer func() {
		if recover() != nil {
			r = -1
		}
	}()
	return x + 1
}

//go:noinline
func BareRecoverInBody(x int) int {
	if recover() != nil {
		return -1
	}
	return x + 1
}

//go:noinline
func HelperDeferRecover(x int) int {
	defer helperRecover()
	return x + 1
}

//go:noinline
func DirectCallHelperRecover(x int) int {
	helperRecover()
	return x + 1
}

//go:noinline
func PureNoPanic(x int) int {
	return x*2 + 1
}

//go:noinline
func ExplicitPanic(x int) int {
	if x < 0 {
		panic("bad")
	}
	return x
}
`
		const mainSrc = `package main

import "example.com/app"

func bg(ch chan int) { ch <- 1 }

func main() {
	ch := make(chan int, 1)
	go bg(ch)
	x := <-ch
	_ = app.OrdinaryDefer(x)
	_ = app.DirectRecover(x)
	_ = app.BareRecoverInBody(x)
	_ = app.HelperDeferRecover(x)
	_ = app.DirectCallHelperRecover(x)
	_ = app.PureNoPanic(x)
	_ = app.ExplicitPanic(x)
}
`
		suite := buildPrecisionSuite(t, []precisionPkgSpec{
			{path: "example.com/app", scope: directive.ScopeUser, src: appSrc},
			{path: "main", scope: directive.ScopeUser, src: mainSrc},
		})
		diag := analyzeMatrixSuite(t, suite, "s9", nil)
		lowered := lowerWithFacts(t, suite.pkgs["example.com/app"], diag.Facts)
		assertScenarioMatrix(t, diag, lowered, []scenarioExpect{
			{
				sym: "example.com/app.OrdinaryDefer", maySuspend: false,
				checkPanic: true, mayPanic: false,
				checkRec: true, mayRec: false,
				checkBare: true, mayBare: false,
				checkDBare: true, deferBare: false,
			},
			{
				sym: "example.com/app.DirectRecover", maySuspend: false,
				checkRec: true, mayRec: true,
				checkBare: true, mayBare: false,
				checkDBare: true, deferBare: true,
			},
			{
				sym: "example.com/app.DirectRecover$func1", maySuspend: false,
				checkRec: true, mayRec: true,
				checkBare: true, mayBare: true,
				checkDBare: true, deferBare: false,
			},
			{
				sym: "example.com/app.BareRecoverInBody", maySuspend: false,
				checkRec: true, mayRec: true,
				checkBare: true, mayBare: true,
				checkDBare: true, deferBare: false,
			},
			{
				sym: "example.com/app.HelperDeferRecover", maySuspend: false,
				checkRec: true, mayRec: true,
				checkBare: true, mayBare: false,
				checkDBare: true, deferBare: true,
			},
			{
				sym: "example.com/app.DirectCallHelperRecover", maySuspend: false,
				checkRec: true, mayRec: true,
				checkBare: true, mayBare: true,
				checkDBare: true, deferBare: false,
			},
			{
				sym: "example.com/app.PureNoPanic", maySuspend: false,
				checkSP: true, maySP: false,
				checkPanic: true, mayPanic: false,
				checkAlloc: true, mayAlloc: false,
			},
			{
				sym: "example.com/app.ExplicitPanic", maySuspend: false,
				checkSP: true, maySP: true,
				checkPanic: true, mayPanic: true,
			},
		})
	})

	t.Run("S10_LocalNonEscapingChanAndClosureVsEscapingChan", func(t *testing.T) {
		const appSrc = `package app

//go:noinline
func LocalNonBlockAndPureClosure(x int) int {
	ch := make(chan int, 1)
	ch <- x
	v := <-ch
	add := func(a int) int { return a + 5 }
	return add(v)
}

//go:noinline
func BlockingUnbufferedChan(x int) int {
	ch := make(chan int)
	ch <- x
	return <-ch
}

//go:noinline
func sender(ch chan int, x int) { ch <- x }

//go:noinline
func EscapingChanRecv(x int) int {
	ch := make(chan int, 1)
	go sender(ch, x)
	return <-ch
}
`
		const mainSrc = `package main

import "example.com/app"

var runBlocking bool

func main() {
	_ = app.LocalNonBlockAndPureClosure(3)
	_ = app.EscapingChanRecv(4)
	if runBlocking {
		_ = app.BlockingUnbufferedChan(5)
	}
}
`
		suite := buildPrecisionSuite(t, []precisionPkgSpec{
			{path: "example.com/app", scope: directive.ScopeUser, src: appSrc},
			{path: "main", scope: directive.ScopeUser, src: mainSrc},
		})
		diag := analyzeMatrixSuite(t, suite, "s10", nil)
		lowered := lowerWithFacts(t, suite.pkgs["example.com/app"], diag.Facts)
		assertScenarioMatrix(t, diag, lowered, []scenarioExpect{
			{sym: "example.com/app.LocalNonBlockAndPureClosure", maySuspend: false},
			{sym: "example.com/app.BlockingUnbufferedChan", maySuspend: true, checkSP: true, maySP: true},
			{sym: "example.com/app.EscapingChanRecv", maySuspend: true, checkSP: true, maySP: true},
		})
	})
}
