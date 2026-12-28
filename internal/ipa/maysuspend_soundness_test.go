package ipa_test

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/opt/preempt"
)

// TestUserCodeSoundnessNegativeCounterexamples locks down the five soundness
// invariants that prevent false negatives (deadlocks, lost suspend points, or
// unsafe cross-package linkname assumptions):
//  1. Atomic continue spin-wait (`if ready.Load() == 0 { continue }`)
//  2. Atomic CAS boolean-flag spin-wait (`if lock.CAS(0,1) { done = true }`)
//  3. External load spin with unrelated store/call (`*spins++` / `bump(spins)`)
//  4. Cross-package //go:linkname write disqualifying an unexported func global
//  5. Factory closure containing a finite loop must NOT get a suspending loop
//     poll when BaseMaySuspend == false
//
// Plus precision verification for:
//  6. Cross-package generic reading defining package's immutable func global
//  7. Self-mutating memory-resident loop exit alongside early error-return call
//  8. Variadic boxed loop counter controlling a map-lookup exit
func TestUserCodeSoundnessAndCrossPkgGlobals(t *testing.T) {
	const libSrc = `package cryptolib

//go:noinline
func MakePureRunner(f func() int) func() int {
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

var selfTest = MakePureRunner(func() int { return 7 })
var secretHook func()

//go:noinline
func GenericVerify[T any](x T) int {
	_ = x
	return selfTest()
}

//go:noinline
func CallSecretHook() int {
	if secretHook != nil {
		secretHook()
	}
	return 1
}
`
	const userSrc = `package userapp

import (
	"sync/atomic"
	"unsafe"
	"example.com/cryptolib"
)

//go:linkname remoteSecretHook example.com/cryptolib.secretHook
var remoteSecretHook func()

//go:noinline
func InstallRemoteHook(ch chan int) {
	remoteSecretHook = func() { <-ch }
}

// Counterexample A: atomic spin-wait via continue inside a counted loop.
//go:noinline
func SpinAtomicContinue(ready *atomic.Uint32, target int) int {
	n := 0
	for n < target {
		if ready.Load() == 0 {
			continue
		}
		n++
	}
	return n
}

// Counterexample B: atomic CAS spin-wait updating a loop boolean via control flow.
//go:noinline
func SpinAtomicCASBool(lk *atomic.Uint32) int {
	done := false
	for !done {
		if lk.CompareAndSwap(0, 1) {
			done = true
		}
	}
	return 1
}

//go:noinline
func bumpUnrelated(spins *int) { *spins++ }

// Counterexample C1: external pointer spin with an unrelated OpStore.
//go:noinline
func SpinWithUnrelatedStore(flag *int, spins *int) int {
	for *flag == 0 {
		*spins++
	}
	return *spins
}

// Counterexample C2: external pointer spin calling a helper on an unrelated pointer.
//go:noinline
func SpinWithUnrelatedCall(flag *int, spins *int) int {
	for *flag == 0 {
		bumpUnrelated(spins)
	}
	return *spins
}

// Factory closure with a finite loop called from both pure and blocking callers.
//go:noinline
func MakeLoopRunner(cb func(int) int) func(int) int {
	return func(n int) int {
		total := 0
		for i := 0; i < n; i++ {
			total += cb(i)
		}
		return total
	}
}

//go:noinline
func CallPureLoopRunner(n int) int {
	return MakeLoopRunner(func(i int) int { return i + 1 })(n)
}

//go:noinline
func CallBlockLoopRunner(n int, ch chan int) int {
	return MakeLoopRunner(func(i int) int { return i + <-ch })(n) + 1
}

// Gap #1: cross-package generic instantiation calling cryptolib's unexported
// immutable closure-factory global alongside an unrelated blocking func() int.
//go:noinline
func UseCrossPkgGeneric(x int) int {
	return cryptolib.GenericVerify[int](x)
}

//go:noinline
func BlockingZeroArg(ch chan int) func() int {
	return func() int { return <-ch }
}

// Gap #3a: state-machine loop with self-mutated struct field exit alongside an
// early error-return call (like flate.compressor.deflateLazy).
type Encoder struct {
	index int
	End   int
	Sync  bool
	fail  bool
}

//go:noinline
func (e *Encoder) earlyFlush() bool { return !e.fail }

//go:noinline
func EncodeStateMachine(e *Encoder) int {
	for {
		lookahead := e.End - e.index
		if lookahead < 4 {
			if !e.Sync {
				return 0
			}
			if lookahead == 0 {
				return 1
			}
		}
		if !e.earlyFlush() {
			return -1
		}
		e.index++
	}
}

// Precision check: variant-address atomic pointer-chasing with a 1-block pure-atomic
// side-effect diamond (like sync.poolChain.popTail).
type chainNode struct {
	val  int
	next atomic.Pointer[chainNode]
	prev atomic.Pointer[chainNode]
}

type ChainList struct {
	tail atomic.Pointer[chainNode]
}

//go:noinline
func PopChainSideEffectDiamond(c *ChainList) int {
	d := c.tail.Load()
	if d == nil {
		return 0
	}
	for {
		d2 := d.next.Load()
		if d.val != 0 {
			return d.val
		}
		if d2 == nil {
			return 0
		}
		if c.tail.CompareAndSwap(d, d2) {
			d2.prev.Store(nil)
		}
		d = d2
	}
}

// Gap #3b: loop passing induction variable via variadic []any boxing into a
// lookup helper controlling break (like mime.ParseMediaType).
//go:noinline
func formatTag(args ...any) int {
	if len(args) == 0 {
		return 0
	}
	return int(uintptr(unsafe.Pointer(&args[0])))
}

//go:noinline
func ParseBoxedCounterLoop(m map[int]int) int {
	sum := 0
	for n := 0; ; n++ {
		k := formatTag("k", n)
		v, ok := m[k]
		if !ok {
			break
		}
		sum += v
	}
	return sum
}
`
	const mainSrc = `package main

import (
	"sync/atomic"
	"example.com/cryptolib"
	"example.com/userapp"
)

func bg(ch chan int) { ch <- 1 }

func main() {
	ch := make(chan int, 2)
	go bg(ch)
	_ = <-ch
	userapp.InstallRemoteHook(ch)
	_ = cryptolib.CallSecretHook()
	_ = userapp.UseCrossPkgGeneric(5)
	fn := userapp.BlockingZeroArg(ch)
	_ = fn()
	_ = userapp.CallPureLoopRunner(3)
	_ = userapp.CallBlockLoopRunner(3, ch)
	_ = userapp.EncodeStateMachine(&userapp.Encoder{End: 8, Sync: true})
	_ = userapp.PopChainSideEffectDiamond(&userapp.ChainList{})
	_ = userapp.ParseBoxedCounterLoop(map[int]int{})
	var u atomic.Uint32
	var flag, spins int
	var neverRun bool
	if neverRun {
		_ = userapp.SpinAtomicContinue(&u, 4)
		_ = userapp.SpinAtomicCASBool(&u)
		_ = userapp.SpinWithUnrelatedStore(&flag, &spins)
		_ = userapp.SpinWithUnrelatedCall(&flag, &spins)
	}
}
`
	suite := buildPrecisionSuite(t, []precisionPkgSpec{
		{path: "sync/atomic", scope: directive.ScopeStdPatch, src: stubAtomicSrc},
		{path: "example.com/cryptolib", scope: directive.ScopeStdPatch, src: libSrc},
		{path: "example.com/userapp", scope: directive.ScopeStdPatch, src: userSrc},
		{path: "main", scope: directive.ScopeUser, src: mainSrc},
	})
	loweredUser := suite.lowerPkg(t, "example.com/userapp")
	loweredLib := suite.lowerPkg(t, "example.com/cryptolib")

	// Soundness negative counterexamples MUST be MaySuspend == true + $resume.
	for _, sym := range []string{
		"example.com/userapp.SpinAtomicContinue",
		"example.com/userapp.SpinAtomicCASBool",
		"example.com/userapp.SpinWithUnrelatedStore",
		"example.com/userapp.SpinWithUnrelatedCall",
		"example.com/userapp.CallBlockLoopRunner",
	} {
		suite.assertMaySuspend(t, loweredUser, sym, true)
	}
	// Cross-package //go:linkname write MUST disqualify secretHook -> CallSecretHook suspends.
	suite.assertMaySuspend(t, loweredLib, "example.com/cryptolib.CallSecretHook", true)

	// Precision targets MUST stay MaySuspend == false + zero $resume.
	for _, sym := range []string{
		"example.com/userapp.UseCrossPkgGeneric",
		"example.com/userapp.CallPureLoopRunner",
		"example.com/userapp.EncodeStateMachine",
		"example.com/userapp.PopChainSideEffectDiamond",
		"example.com/userapp.ParseBoxedCounterLoop",
	} {
		suite.assertMaySuspend(t, loweredUser, sym, false)
	}

	// Soundness Bug #5: MakeLoopRunner$func1 has MaySuspend==true && BaseMaySuspend==false;
	// preempt.Run MUST insert ONLY FlagNonBlock loop polls (zero suspending OpPreemptCheck)
	// so CallPureLoopRunner (MaySuspend==false) can never suspend inside the loop.
	workPre := suite.pkgs["example.com/userapp"].Derive()
	if err := preempt.Run(workPre, suite.pf, preempt.Options{}); err != nil {
		t.Fatalf("preempt.Run: %v", err)
	}
	closureFn := workPre.Func("example.com/userapp.MakeLoopRunner$func1")
	if !closureFn.Valid() {
		t.Fatal("missing MakeLoopRunner$func1")
	}
	suspPolls, nonBlockPolls := 0, 0
	for bi := range closureFn.NumBlocks() {
		b := closureFn.BlockAt(bi)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op() == goir.OpPreemptCheck {
				if v.HasFlag(goir.FlagNonBlock) {
					nonBlockPolls++
				} else {
					suspPolls++
				}
			}
		}
	}
	if suspPolls != 0 || nonBlockPolls == 0 {
		t.Fatalf("MakeLoopRunner$func1: suspPolls=%d nonBlockPolls=%d, want 0 and >0:\n%s",
			suspPolls, nonBlockPolls, closureFn.String())
	}
}
