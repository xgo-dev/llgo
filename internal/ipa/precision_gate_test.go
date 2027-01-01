package ipa_test

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/coro"
)

// TestPrecisionGate_ParametricVariadicFieldGlobalFactoryAndLoopAtomic is the
// core dual-sided IPA precision + soundness regression gate locking:
//  1. Variadic ...any / []any forwarding + local scratch receiver-field
//     pass-through + OpTypeAssert interface calls (and coro ValueMaySuspend
//     per-call-site parity in a mixed suspending/pure caller).
//  2. Immutable package-global concrete interface initialization.
//  3. Second-order iter.Seq / FactoryClosureCalls (higher-order consumer
//     passing a pure yield to a parametric factory closure).
//  4. Parametric LoopsNoSuspendIfNoAtomicCall (ignoringEINTR-style wrapper
//     with non-atomic vs atomic callbacks).
func TestPrecisionGate_ParametricVariadicFieldGlobalFactoryAndLoopAtomic(t *testing.T) {
	const atomicSrc = `package atomic

type Uint32 struct{ v uint32 }

//go:noinline
func (u *Uint32) Load() uint32 { return u.v }
`

	const gateSrc = `package gatepkg

import "sync/atomic"

type Stringer interface {
	String() string
}

type pureItem struct{ n int }

//go:noinline
func (p pureItem) String() string {
	if p.n > 0 {
		return "pos"
	}
	return "zero"
}

type blockingItem struct{ ch chan string }

//go:noinline
func (b blockingItem) String() string {
	return <-b.ch
}

// 1. Variadic ...any -> []any forwarding -> scratch receiver field -> OpTypeAssert.
type scratchPrinter struct {
	arg any
	out string
}

//go:noinline
func (p *scratchPrinter) handle() {
	if s, ok := p.arg.(Stringer); ok {
		p.out += s.String()
		return
	}
	if s, ok := p.arg.(string); ok {
		p.out += s
	}
}

//go:noinline
func FormatAll(args ...any) string {
	var p scratchPrinter
	for i := 0; i < len(args); i++ {
		p.arg = args[i]
		p.handle()
	}
	return p.out
}

//go:noinline
func CallFormatPure(n int, s string) string {
	return FormatAll(n, s, pureItem{n: n})
}

//go:noinline
func CallFormatBlocking(ch chan string) string {
	return FormatAll("tag", blockingItem{ch: ch}) + "!"
}

//go:noinline
func WaitOne(ch chan int) int {
	return <-ch
}

// MixedSuspAndPureVariadic has 1 genuine suspend site (WaitOne) and 3 pure
// FormatAll calls; ValueMaySuspend must keep suspend site count == 1.
//go:noinline
func MixedSuspAndPureVariadic(ch chan int, n int) string {
	a := FormatAll(n, "a")
	k := WaitOne(ch)
	b := FormatAll(k, pureItem{n: k})
	c := FormatAll(a, b)
	return c
}

// 2. Immutable concrete interface globals (pure vs blocking).
var (
	pureGlobalFmt  Stringer = pureItem{n: 7}
	blockGlobalFmt Stringer
)

//go:noinline
func InitBlockGlobal(ch chan string) {
	blockGlobalFmt = blockingItem{ch: ch}
}

//go:noinline
func UsePureGlobalIface() string {
	return pureGlobalFmt.String()
}

//go:noinline
func UseBlockGlobalIface() string {
	if blockGlobalFmt == nil {
		return ""
	}
	return blockGlobalFmt.String() + "!"
}

// 3. Second-order iter.Seq / FactoryClosureCalls.
type IntSeq func(yield func(int) bool)

//go:noinline
func MakeSliceSeq(xs []int) IntSeq {
	return func(yield func(int) bool) {
		for i := 0; i < len(xs); i++ {
			if !yield(xs[i]) {
				return
			}
		}
	}
}

//go:noinline
func CollectSeq(seq IntSeq) int {
	sum := 0
	seq(func(v int) bool {
		sum += v
		return true
	})
	return sum
}

//go:noinline
func CollectSeqBlocking(seq IntSeq, ch chan int) int {
	sum := 0
	seq(func(v int) bool {
		sum += v + <-ch
		return true
	})
	return sum
}

//go:noinline
func UseSecondOrderPure(xs []int) int {
	return CollectSeq(MakeSliceSeq(xs))
}

//go:noinline
func UseSecondOrderBlocking(xs []int, ch chan int) int {
	return CollectSeqBlocking(MakeSliceSeq(xs), ch) + 1
}

// 4. Parametric LoopsNoSuspendIfNoAtomicCall (ignoringEINTR-style wrapper):
//    an unrelated atomic func() int in the program must NOT poison RetryPure,
//    while passing an atomic closure directly into RetryAtomic MUST taint it.
//go:noinline
func RetryPure(fn func() int) int {
	for {
		if r := fn(); r >= 0 {
			return r
		}
	}
}

//go:noinline
func RetryAtomic(fn func() int) int {
	for {
		if r := fn(); r >= 0 {
			return r
		}
	}
}

var atomicHook func() int

//go:noinline
func RegisterUnrelatedAtomic(flag *atomic.Uint32) {
	atomicHook = func() int {
		if flag.Load() == 0 {
			return -1
		}
		return 1
	}
}

//go:noinline
func CallRetryPure(n int) int {
	i := 0
	return RetryPure(func() int {
		i++
		if i < n {
			return -1
		}
		return i
	})
}

//go:noinline
func CallRetryAtomic(flag *atomic.Uint32) int {
	return RetryAtomic(func() int {
		if flag.Load() == 0 {
			return -1
		}
		return 1
	}) + 1
}
`

	const mainSrc = `package main

import (
	"sync/atomic"

	"example.com/gatepkg"
)

func main() {
	ch := make(chan int, 1)
	sch := make(chan string, 1)
	go func() {
		ch <- 1
		sch <- "ok"
	}()
	_ = gatepkg.CallFormatPure(3, "x")
	_ = gatepkg.CallFormatBlocking(sch)
	_ = gatepkg.MixedSuspAndPureVariadic(ch, 5)
	gatepkg.InitBlockGlobal(sch)
	_ = gatepkg.UsePureGlobalIface()
	_ = gatepkg.UseBlockGlobalIface()
	xs := []int{1, 2, 3}
	_ = gatepkg.UseSecondOrderPure(xs)
	_ = gatepkg.UseSecondOrderBlocking(xs, ch)
	_ = gatepkg.CallRetryPure(4)
	var u atomic.Uint32
	gatepkg.RegisterUnrelatedAtomic(&u)
	var runAtomic bool
	if runAtomic {
		_ = gatepkg.CallRetryAtomic(&u)
	}
}
`

	suite := buildPrecisionSuite(t, []precisionPkgSpec{
		{path: "sync/atomic", scope: directive.ScopeStdPatch, src: atomicSrc},
		{path: "example.com/gatepkg", scope: directive.ScopeUser, src: gateSrc},
		{path: "main", scope: directive.ScopeUser, src: mainSrc},
	})
	lowered := suite.lowerPkg(t, "example.com/gatepkg")

	for _, sym := range []string{
		"example.com/gatepkg.CallFormatPure",
		"example.com/gatepkg.UsePureGlobalIface",
		"example.com/gatepkg.UseSecondOrderPure",
		"example.com/gatepkg.CallRetryPure",
	} {
		suite.assertMaySuspend(t, lowered, sym, false)
	}
	for _, sym := range []string{
		"example.com/gatepkg.CallFormatBlocking",
		"example.com/gatepkg.MixedSuspAndPureVariadic",
		"example.com/gatepkg.UseBlockGlobalIface",
		"example.com/gatepkg.UseSecondOrderBlocking",
		"example.com/gatepkg.CallRetryAtomic",
	} {
		suite.assertMaySuspend(t, lowered, sym, true)
	}

	// Verify coro.AnalyzeFrame honors ValueMaySuspend parametric precision:
	// MixedSuspAndPureVariadic has 1 blocking WaitOne + 3 pure FormatAll calls,
	// so it must lower with ONLY 1 suspend site (not 4).
	pkg := suite.pkgs["example.com/gatepkg"]
	fl, err := coro.AnalyzeFrame(pkg, pkg.Func("example.com/gatepkg.MixedSuspAndPureVariadic"), suite.pf, coro.Options{Mode: coro.ModeStackless})
	if err != nil {
		t.Fatalf("AnalyzeFrame(MixedSuspAndPureVariadic): %v", err)
	}
	if fl == nil || len(fl.Sites) != 1 {
		n := 0
		if fl != nil {
			n = len(fl.Sites)
		}
		t.Fatalf("MixedSuspAndPureVariadic suspend sites = %d, want 1 (3 pure variadic calls must not create suspend sites)", n)
	}
}
