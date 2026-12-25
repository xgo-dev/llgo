package dag_test

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/build"
)

// TestE2E_OvertakeP1b_NonDeferShadowEHElision verifies end-to-end on native -O2
// under BOTH default GC and GOGC=0 that eliding cleanup BlockInvoke/OpLandingPad
// in non-deferring functions is 100% sound under aggressive GC + stack clobbering:
//  1. Deep non-deferring chain pushing multiple shadow frames -> panic("boom") ->
//     recovered in a deferring function WITH its own live GC shadow frame (Case A),
//     which clobbers the unwound stack and runs runtime.GC() before & after recover();
//  2. Deep non-deferring chain pushing multiple shadow frames -> panic("boom2") ->
//     recovered in a deferring function with ZERO own GC roots (Case B), which
//     clobbers the unwound stack and runs runtime.GC() before & after recover();
//  3. Nested panic inside a defer -> outer defer recovery + stack clobber + GC;
//  4. Spawned goroutines panicking/recovering through non-deferring chains AND
//     calling runtime.Goexit() from inside a deep non-deferring chain;
//  5. Coroutine that suspends across a channel BEFORE calling a deep non-deferring
//     chain that panics -> recovered in outer deferring coroutine frame + GC.
func TestE2E_OvertakeP1b_NonDeferShadowEHElision(t *testing.T) {
	spec, be := requireNativeToolchain(t)
	drv := newTestDriver(t, be, filepath.Join(t.TempDir(), "cache"))

	const mainSrc = `package main

import (
	"fmt"
	"runtime"
	"sync"
)

type box struct {
	id   int
	tag  string
	next *box
	buf  [4]*int
}

var sinkGlobal int

//go:noinline
func clobberStack(depth int) int {
	// Overwrite stack memory below caller SP with non-pointer poison words
	// (0xdeadbeefdeadbeef) so any dangling shadowFrame link immediately crashes
	// during runtime.GC().
	var poison [32]uintptr
	for i := range poison {
		poison[i] = 0xdeadbeefdeadbeef ^ uintptr(depth+i)
	}
	acc := int(poison[depth&31])
	if depth > 0 {
		acc ^= clobberStack(depth - 1)
	}
	sinkGlobal ^= acc
	return acc
}

//go:noinline
func makeLiveBox(id int, tag string) *box {
	v0, v1, v2, v3 := id+1, id+2, id+3, id+4
	return &box{
		id:   id,
		tag:  tag,
		next: &box{id: id * 10, tag: tag + "-inner"},
		buf:  [4]*int{&v0, &v1, &v2, &v3},
	}
}

//go:noinline
func nonDeferLeafPanic(b1, b2 *box, msg string) int {
	local := makeLiveBox(b1.id+b2.id, msg)
	runtime.GC()
	if local.id >= 0 {
		panic(msg)
	}
	return local.id + b1.id + b2.id
}

//go:noinline
func nonDeferMid(depth int, p *box, msg string) int {
	a := makeLiveBox(depth*100+1, "midA")
	b := makeLiveBox(depth*100+2, "midB")
	s := []*box{p, a, b}
	var res int
	if depth <= 0 {
		res = nonDeferLeafPanic(s[0], s[1], msg)
	} else {
		res = nonDeferMid(depth-1, a, msg)
	}
	return res + b.id + *a.buf[0]
}

// Case A: deferring function WITH its own live GC shadow frame (live roots across panic & defer).
//
//go:noinline
func deferRecoverWithOwnRoots(seed int, msg string) (got string, keptID int) {
	ownA := makeLiveBox(seed, "ownA")
	ownB := makeLiveBox(seed+1, "ownB")
	defer func() {
		clobberStack(64)
		runtime.GC()
		if r := recover(); r != nil {
			if s, ok := r.(string); ok {
				got = s
			}
		}
		clobberStack(64)
		runtime.GC()
		keptID = ownA.id + ownA.next.id + *ownA.buf[2] + ownB.id + *ownB.buf[3]
	}()
	_ = nonDeferMid(4, ownA, msg)
	return "no-panic", ownB.id
}

// Case B: deferring function with ZERO own GC roots (pure scalar args/locals).
//
//go:noinline
func deferRecoverNoOwnRoots(seed int) (ok int) {
	defer func() {
		clobberStack(64)
		runtime.GC()
		if r := recover(); r != nil {
			if r == "boom-no-roots" {
				ok = seed + 100
			}
		}
		clobberStack(64)
		runtime.GC()
	}()
	if seed > 0 {
		_ = nonDeferMid(4, makeLiveBox(seed, "seed"), "boom-no-roots")
	}
	return -1
}

// Nested panic inside a defer after unwinding a non-deferring chain.
//
//go:noinline
func nestedDeferPanicRecover(seed int) (got string, kept int) {
	outer := makeLiveBox(seed, "outer")
	defer func() {
		clobberStack(64)
		runtime.GC()
		if r := recover(); r != nil {
			if s, ok := r.(string); ok {
				got = s
			}
			kept = outer.id + outer.next.id
		}
		clobberStack(64)
		runtime.GC()
	}()
	defer func() {
		clobberStack(48)
		runtime.GC()
		_ = nonDeferMid(3, outer, "nested-inner")
	}()
	_ = nonDeferMid(3, outer, "nested-outer")
	return "unreachable", 0
}

//go:noinline
func nonDeferGoexit(depth int, p *box) int {
	a := makeLiveBox(depth+50, "goexit")
	if depth <= 0 {
		runtime.Goexit()
	}
	return nonDeferGoexit(depth-1, a) + p.id
}

// Coroutine that suspends on ch, then enters a deep non-deferring chain that panics.
//
//go:noinline
func coroNonDeferMid(depth int, ch chan int, p *box) int {
	a := makeLiveBox(depth+700, "coroMid")
	if depth <= 0 {
		v := <-ch
		return nonDeferMid(3, a, fmt.Sprintf("coro-boom-%d", v))
	}
	return coroNonDeferMid(depth-1, ch, a) + p.id
}

//go:noinline
func coroDeferRecover(ch chan int, withRoots bool) (got string, kept int) {
	if withRoots {
		keep := makeLiveBox(33, "coroKeep")
		defer func() {
			clobberStack(64)
			runtime.GC()
			if r := recover(); r != nil {
				if s, ok := r.(string); ok {
					got = s
				}
				kept = keep.id + keep.next.id
			}
			clobberStack(64)
			runtime.GC()
		}()
		_ = coroNonDeferMid(2, ch, keep)
		return "no-panic", 0
	}
	defer func() {
		clobberStack(64)
		runtime.GC()
		if r := recover(); r != nil {
			if s, ok := r.(string); ok {
				got = s
			}
		}
		clobberStack(64)
		runtime.GC()
	}()
	_ = coroNonDeferMid(2, ch, makeLiveBox(44, "tmp"))
	return "no-panic", 0
}

func main() {
	// 1. Case A: defer with own GC roots + deep non-deferring panic + stack clobber + GC.
	gotA, keptA := deferRecoverWithOwnRoots(10, "boom-with-roots")
	// keptA = 10 + 100 + 13 + 11 + 15 = 149
	if gotA != "boom-with-roots" || keptA != 149 {
		panic(fmt.Sprintf("Case A mismatch: got=%q kept=%d", gotA, keptA))
	}

	// 2. Case B: defer with NO own GC roots + deep non-deferring panic + stack clobber + GC.
	gotB := deferRecoverNoOwnRoots(7)
	if gotB != 107 {
		panic(fmt.Sprintf("Case B mismatch: got=%d", gotB))
	}

	// 3. Nested panic inside defer after non-defer unwind.
	gotNested, keptNested := nestedDeferPanicRecover(55)
	if gotNested != "nested-inner" || keptNested != 605 {
		panic(fmt.Sprintf("Nested mismatch: got=%q kept=%d", gotNested, keptNested))
	}

	// 4. Spawned goroutines: concurrent panic/recover + Goexit from deep non-defer chain + concurrent GC.
	var wg sync.WaitGroup
	stopGC := make(chan struct{})
	gcDone := make(chan struct{})
	go func() {
		defer close(gcDone)
		for i := 0; i < 40; i++ {
			select {
			case <-stopGC:
				return
			default:
				runtime.GC()
				runtime.Gosched()
			}
		}
	}()

	const nWorkers = 8
	for w := 0; w < nWorkers; w++ {
		wg.Add(2)
		wid := w
		go func() {
			defer wg.Done()
			g, k := deferRecoverWithOwnRoots(20+wid, "g-roots")
			if g != "g-roots" || k <= 0 {
				panic("goroutine Case A failed")
			}
			if deferRecoverNoOwnRoots(wid+1) != wid+101 {
				panic("goroutine Case B failed")
			}
		}()
		go func() {
			defer func() {
				clobberStack(48)
				runtime.GC()
				wg.Done()
			}()
			_ = nonDeferGoexit(4, makeLiveBox(wid, "gx"))
		}()
	}
	wg.Wait()
	close(stopGC)
	<-gcDone

	// 5. Coroutine suspend -> resume -> deep non-defer panic -> recover (both Case A and Case B).
	ch1 := make(chan int)
	res1 := make(chan string, 1)
	go func() {
		s, k := coroDeferRecover(ch1, true)
		res1 <- fmt.Sprintf("%s:%d", s, k)
	}()
	ch1 <- 1
	gotCoroA := <-res1
	if gotCoroA != "coro-boom-1:363" {
		panic(fmt.Sprintf("Coro Case A mismatch: got=%q", gotCoroA))
	}

	ch2 := make(chan int)
	res2 := make(chan string, 1)
	go func() {
		s, _ := coroDeferRecover(ch2, false)
		res2 <- s
	}()
	ch2 <- 2
	gotCoroB := <-res2
	if gotCoroB != "coro-boom-2" {
		panic(fmt.Sprintf("Coro Case B mismatch: got=%q", gotCoroB))
	}

	runtime.GC()
	fmt.Printf("OK A=%s:%d B=%d N=%s:%d CA=%s CB=%s\n", gotA, keptA, gotB, gotNested, keptNested, gotCoroA, gotCoroB)
}
`

	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/e2e-overtake-p1b\n\ngo 1.24\n")
	writeTestFile(t, modDir, "main.go", mainSrc)

	binPath := filepath.Join(t.TempDir(), "e2e-overtake-p1b")
	cfg := build.Config{
		Dir:        modDir,
		OutputPath: binPath,
		Target:     spec,
		OptLevel:   build.OptO2,
		GCProfile:  "precise",
		CoroMode:   "stackless",
	}
	if _, err := drv.Build(context.Background(), cfg, "."); err != nil {
		t.Fatalf("drv.Build failed: %v", err)
	}

	const want = "OK A=boom-with-roots:149 B=107 N=nested-inner:605 CA=coro-boom-1:363 CB=coro-boom-2"
	outDefault := strings.TrimSpace(string(runEscapeProbeBinary(t, binPath)))
	if outDefault != want {
		t.Fatalf("default GC output = %q, want %q", outDefault, want)
	}
	outGOGC0 := strings.TrimSpace(string(runEscapeProbeBinary(t, binPath, "GOGC=0")))
	if outGOGC0 != want {
		t.Fatalf("GOGC=0 output = %q, want %q", outGOGC0, want)
	}
}
