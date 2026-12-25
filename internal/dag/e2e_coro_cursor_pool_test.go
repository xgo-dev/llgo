package dag_test

import (
	"context"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/build"
)

// TestE2E_CoroCursorAndUnifiedPool verifies end-to-end correctness of:
//  1. Unified per-M lock-free cframe pool across cross-M churn and dynamic
//     GOMAXPROCS shrink/grow (worker retirement cache flush, zero leaks).
//  2. O(1) deep-stack activeFrame resume cursor across depths 16, 64, and 128
//     returning scalars, heap pointers, structs-with-pointers, slices,
//     interfaces, and >64B large structs (both pointer-bearing and scalar).
//  3. Exact Go defer + panic + recover semantics at root, middle, and leaf
//     depths (including re-panic, self-recover, and >64B recover zeroing).
//  4. runtime.Goexit() at depth 32 running all ancestor defers in strict LIFO
//     order, including a mid-stack defer that suspends on a channel during Goexit.
//  5. Multi-level recursive deepening & unwind under GOMAXPROCS=1, GOMAXPROCS=4,
//     and aggressive GOGC=0 stress.
func TestE2E_CoroCursorAndUnifiedPool(t *testing.T) {
	spec, be := requireNativeToolchain(t)
	drv := newTestDriver(t, be, filepath.Join(t.TempDir(), "cache"))
	modDir := t.TempDir()

	writeTestFile(t, modDir, "go.mod", "module example.com/corocursor-e2e\n\ngo 1.24\n")
	writeTestFile(t, modDir, "main.go", coroCursorE2ESrc)

	cfg := build.Config{
		Dir:        modDir,
		OutputPath: filepath.Join(t.TempDir(), "corocursor-e2e"),
		Target:     spec,
		OptLevel:   build.OptO2,
		GCProfile:  "precise",
		CoroMode:   "stackless",
	}
	res, err := drv.Build(context.Background(), cfg, ".")
	if err != nil {
		t.Fatalf("Build failed: %v", err)
	}

	runs := []struct {
		name string
		env  []string
	}{
		{"GOMAXPROCS=1", []string{"GOMAXPROCS=1"}},
		{"GOMAXPROCS=4", []string{"GOMAXPROCS=4"}},
		{"GOMAXPROCS=4_GOGC=0", []string{"GOMAXPROCS=4", "GOGC=0"}},
	}
	for _, tc := range runs {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command(res.OutputPath)
			cmd.Env = append(cmd.Environ(), tc.env...)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("%s failed: %v\noutput:\n%s", tc.name, err, string(out))
			}
			got := strings.TrimSpace(string(out))
			if got != "coro-cursor-pool-e2e-ok" {
				t.Fatalf("%s unexpected output: %q", tc.name, got)
			}
		})
	}
}

const coroCursorE2ESrc = `package main

import (
	"errors"
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	_ "unsafe"
)

//go:linkname readCFrameStats runtime.rtReadCFrameStats
func readCFrameStats(inUse, freeSlots, reused, osBytes *uint64)

type ptrNode struct {
	id  int
	tag string
}

type ptrStruct struct {
	node *ptrNode
	s    string
	buf  []byte
}

type largePtrStruct struct {
	head *ptrNode
	vals [16]int64
}

type largeScalarStruct struct {
	vals [16]int64
}

//go:noinline
func deepScalar(depth, iters int, ch chan int) int {
	if depth <= 0 {
		sum := 0
		for i := 0; i < iters; i++ {
			sum += <-ch
		}
		return sum
	}
	return deepScalar(depth-1, iters, ch) + 1
}

//go:noinline
func deepPtr(depth, iters int, ch chan int) *ptrNode {
	if depth <= 0 {
		sum := 0
		for i := 0; i < iters; i++ {
			sum += <-ch
		}
		return &ptrNode{id: sum, tag: fmt.Sprintf("n-%d", sum)}
	}
	n := deepPtr(depth-1, iters, ch)
	n.id += 1
	return n
}

//go:noinline
func deepPtrStruct(depth int, ch chan int) ptrStruct {
	if depth <= 0 {
		v := <-ch
		v += <-ch
		return ptrStruct{
			node: &ptrNode{id: v, tag: "ps"},
			s:    fmt.Sprintf("s-%d", v),
			buf:  []byte{byte(v), byte(v + 1), byte(v + 2)},
		}
	}
	r := deepPtrStruct(depth-1, ch)
	r.node.id += 2
	return r
}

//go:noinline
func deepSlice(depth int, ch chan int) []int {
	if depth <= 0 {
		a := <-ch
		b := <-ch
		return []int{a, b}
	}
	s := deepSlice(depth-1, ch)
	s[0]++
	return s
}

//go:noinline
func deepIface(depth int, ch chan int) any {
	if depth <= 0 {
		v := <-ch
		return &ptrNode{id: v, tag: "iface"}
	}
	return deepIface(depth-1, ch)
}

//go:noinline
func deepLargePtr(depth int, ch chan int) largePtrStruct {
	if depth <= 0 {
		v := <-ch
		v += <-ch
		var out largePtrStruct
		out.head = &ptrNode{id: v, tag: "large"}
		for i := range out.vals {
			out.vals[i] = int64(v + i)
		}
		return out
	}
	out := deepLargePtr(depth-1, ch)
	out.vals[0] += 10
	out.head.id += 1
	return out
}

func testDeepReturnShapes() {
	for _, depth := range []int{16, 64, 128} {
		ch := make(chan int)
		done := make(chan int)
		go func() {
			done <- deepScalar(depth, 16, ch)
		}()
		for i := 0; i < 16; i++ {
			ch <- i + 1
		}
		if got, want := <-done, 136+depth; got != want {
			panic(fmt.Sprintf("deepScalar(%d): got %d want %d", depth, got, want))
		}
	}

	// Pointer return across depth 64.
	{
		ch := make(chan int)
		done := make(chan *ptrNode)
		go func() {
			done <- deepPtr(64, 8, ch)
		}()
		for i := 0; i < 8; i++ {
			ch <- i + 1
		}
		n := <-done
		if n == nil || n.id != 36+64 || n.tag != "n-36" {
			panic(fmt.Sprintf("deepPtr(64) bad: %+v", n))
		}
	}

	// Struct-with-pointers, slice, interface, and >64B large struct across depth 32.
	{
		ch := make(chan int)
		donePS := make(chan ptrStruct)
		go func() { donePS <- deepPtrStruct(32, ch) }()
		ch <- 10
		ch <- 20
		ps := <-donePS
		if ps.node == nil || ps.node.id != 30+64 || ps.s != "s-30" || len(ps.buf) != 3 || ps.buf[2] != 32 {
			panic(fmt.Sprintf("deepPtrStruct bad: %+v", ps))
		}

		doneSl := make(chan []int)
		go func() { doneSl <- deepSlice(32, ch) }()
		ch <- 5
		ch <- 9
		sl := <-doneSl
		if len(sl) != 2 || sl[0] != 5+32 || sl[1] != 9 {
			panic(fmt.Sprintf("deepSlice bad: %v", sl))
		}

		doneIf := make(chan any)
		go func() { doneIf <- deepIface(32, ch) }()
		ch <- 77
		iv := <-doneIf
		nd, ok := iv.(*ptrNode)
		if !ok || nd.id != 77 || nd.tag != "iface" {
			panic(fmt.Sprintf("deepIface bad: %#v", iv))
		}

		doneLg := make(chan largePtrStruct)
		go func() { doneLg <- deepLargePtr(16, ch) }()
		ch <- 3
		ch <- 4
		lg := <-doneLg
		if lg.head == nil || lg.head.id != 7+16 || lg.vals[0] != 7+160 || lg.vals[15] != 7+15 {
			panic(fmt.Sprintf("deepLargePtr bad: %+v", lg))
		}
	}
}

//go:noinline
func panicChain(depth int, ch chan int, log *[]int, mu *sync.Mutex, recAt int, repanicAt int) int {
	if depth == 24 || depth == 16 || depth == 8 || depth == 0 {
		d := depth
		defer func() {
			mu.Lock()
			*log = append(*log, d)
			mu.Unlock()
			if d == recAt {
				if r := recover(); r == nil {
					panic("expected panic to recover")
				}
			} else if d == repanicAt {
				if r := recover(); r != nil {
					panic(fmt.Sprintf("repanic-%d:%v", d, r))
				}
			}
		}()
	}
	if depth <= 0 {
		v := <-ch
		v += <-ch
		if v < 0 {
			panic("deep-boom")
		}
		return v
	}
	return panicChain(depth-1, ch, log, mu, recAt, repanicAt) + 1
}

//go:noinline
func largeRecoverMid(depth int, ch chan int, caught *atomic.Bool) largeScalarStruct {
	if depth == 8 {
		defer func() {
			if r := recover(); r != nil {
				caught.Store(true)
			}
		}()
	}
	if depth <= 0 {
		<-ch
		panic("boom-large")
	}
	res := largeRecoverMid(depth-1, ch, caught)
	res.vals[0] += 1
	return res
}

//go:noinline
func midRecoverSuspendDefer(depth int, ch, deferCh chan int) int {
	if depth == 16 {
		defer func() {
			if r := recover(); r != nil {
				<-deferCh
			}
		}()
	}
	if depth <= 0 {
		<-ch
		panic("mid-rec-sus")
	}
	return midRecoverSuspendDefer(depth-1, ch, deferCh) + 1
}

func testDeepPanicRecover() {
	// Case 1: panic at leaf (depth 0), recovered at depth 16, outer 17..32 continue normally!
	{
		ch := make(chan int)
		done := make(chan int)
		var mu sync.Mutex
		var log []int
		go func() {
			done <- panicChain(32, ch, &log, &mu, 16, -1)
		}()
		ch <- -1
		ch <- -2
		res := <-done
		// Frames 32..17 each add +1 to recovered zero from depth 16 => 16.
		if res != 16 {
			panic(fmt.Sprintf("mid recover res=%d want 16", res))
		}
		// Defers run strictly LIFO: 0, 8, 16 (recovered!), then normal returns at 24.
		if len(log) != 4 || log[0] != 0 || log[1] != 8 || log[2] != 16 || log[3] != 24 {
			panic(fmt.Sprintf("mid recover defer order=%v want [0 8 16 24]", log))
		}
	}

	// Case 2: panic at leaf (depth 0), re-panic at depth 8, recovered at root (depth 32)!
	{
		ch := make(chan int)
		done := make(chan string)
		var mu sync.Mutex
		var log []int
		go func() {
			defer func() {
				if r := recover(); r != nil {
					done <- fmt.Sprintf("%v", r)
				}
			}()
			panicChain(32, ch, &log, &mu, -1, 8)
		}()
		ch <- -1
		ch <- -2
		got := <-done
		if got != "repanic-8:deep-boom" {
			panic(fmt.Sprintf("repanic msg=%q want repanic-8:deep-boom", got))
		}
		if len(log) != 4 || log[0] != 0 || log[1] != 8 || log[2] != 16 || log[3] != 24 {
			panic(fmt.Sprintf("repanic defer order=%v want [0 8 16 24]", log))
		}
	}

	// Case 3: self-recover at leaf (depth 0).
	{
		ch := make(chan int)
		done := make(chan int)
		var mu sync.Mutex
		var log []int
		go func() {
			done <- panicChain(24, ch, &log, &mu, 0, -1)
		}()
		ch <- -5
		ch <- -1
		res := <-done
		if res != 24 {
			panic(fmt.Sprintf("self recover res=%d want 24", res))
		}
		if len(log) != 4 || log[0] != 0 || log[1] != 8 || log[2] != 16 || log[3] != 24 {
			panic(fmt.Sprintf("self recover defer order=%v want [0 8 16 24]", log))
		}
	}

	// Case 4: >64B large scalar struct frame at depth 8 recovers panic from depth 0;
	// verifies rtZeroChildResume zeroes caller's stack retSlot cleanly.
	{
		ch := make(chan int)
		done := make(chan largeScalarStruct)
		var caught atomic.Bool
		go func() {
			done <- largeRecoverMid(16, ch, &caught)
		}()
		ch <- 1
		got := <-done
		if !caught.Load() || got.vals[0] != 8 || got.vals[15] != 0 {
			panic(fmt.Sprintf("largeRecoverMid bad: caught=%v vals[0]=%d vals[15]=%d",
				caught.Load(), got.vals[0], got.vals[15]))
		}
	}

	// Case 5: non-root mid-stack defer (depth 16) recovers panic AND suspends
	// on deferCh before returning zero to depths 17..32.
	{
		ch := make(chan int)
		deferCh := make(chan int)
		done := make(chan int)
		go func() {
			done <- midRecoverSuspendDefer(32, ch, deferCh)
		}()
		ch <- 1
		deferCh <- 42
		if got := <-done; got != 16 {
			panic(fmt.Sprintf("midRecoverSuspendDefer got %d want 16", got))
		}
	}

	testNamedResultRecoverAndEdgeShapes()
}

var errRecoveredNamed = errors.New("recovered-named-err")

//go:noinline
func namedRecoverNoSuspend(depth int, ch chan int) (res int) {
	if depth == 16 {
		defer func() {
			if recover() != nil {
				res = 42
			}
		}()
	}
	if depth <= 0 {
		<-ch
		panic("named-no-sus")
	}
	return namedRecoverNoSuspend(depth-1, ch) + 1
}

//go:noinline
func namedRecoverSuspendMulti(depth int, ch, deferCh chan int, setAfter bool) (res int, err error) {
	if depth == 16 {
		defer func() {
			if recover() != nil {
				if !setAfter {
					res = 42
					err = errRecoveredNamed
				}
				<-deferCh
				if setAfter {
					res = 99
					err = errRecoveredNamed
				}
			}
		}()
	}
	if depth <= 0 {
		if ch != nil {
			<-ch
		}
		panic("named-sus-multi")
	}
	v, e := namedRecoverSuspendMulti(depth-1, ch, deferCh, setAfter)
	return v + 1, e
}

//go:noinline
func trailingZeroResultRecover(depth int, ch chan int) (int64, struct{}) {
	if depth == 8 {
		defer func() { _ = recover() }()
	}
	if depth <= 0 {
		<-ch
		panic("trailing-zero")
	}
	v, z := trailingZeroResultRecover(depth-1, ch)
	return v + 1, z
}

func testNamedResultRecoverAndEdgeShapes() {
	// 1. Named result set by recovering defer across resumed deep stack (no defer suspend).
	{
		ch := make(chan int)
		done := make(chan int)
		go func() { done <- namedRecoverNoSuspend(32, ch) }()
		ch <- 1
		if got := <-done; got != 42+16 {
			panic(fmt.Sprintf("namedRecoverNoSuspend got %d want 58", got))
		}
	}
	// 2. Named (int, error) set BEFORE defer suspends on deferCh (resumed stack).
	{
		ch := make(chan int)
		deferCh := make(chan int)
		type pair struct {
			v int
			e error
		}
		done := make(chan pair)
		go func() {
			v, e := namedRecoverSuspendMulti(32, ch, deferCh, false)
			done <- pair{v, e}
		}()
		ch <- 1
		deferCh <- 1
		got := <-done
		if got.v != 42+16 || got.e != errRecoveredNamed {
			panic(fmt.Sprintf("namedRecoverSuspendMulti(before) got (%d, %v) want (58, %v)", got.v, got.e, errRecoveredNamed))
		}
	}
	// 3. Named (int, error) set AFTER defer suspends on deferCh (both resumed and initial stack!).
	for _, initialOnly := range []bool{false, true} {
		var ch chan int
		if !initialOnly {
			ch = make(chan int)
		}
		deferCh := make(chan int)
		type pair struct {
			v int
			e error
		}
		done := make(chan pair)
		go func() {
			v, e := namedRecoverSuspendMulti(32, ch, deferCh, true)
			done <- pair{v, e}
		}()
		if ch != nil {
			ch <- 1
		}
		deferCh <- 1
		got := <-done
		if got.v != 99+16 || got.e != errRecoveredNamed {
			panic(fmt.Sprintf("namedRecoverSuspendMulti(after,init=%v) got (%d, %v) want (115, %v)", initialOnly, got.v, got.e, errRecoveredNamed))
		}
	}
	// 4. Trailing zero-sized result (int64, struct{}) recovery + oversized (>4096B) channel elem.
	{
		ch := make(chan int)
		done := make(chan int64)
		go func() {
			v, _ := trailingZeroResultRecover(16, ch)
			done <- v
		}()
		ch <- 1
		if got := <-done; got != 8 {
			panic(fmt.Sprintf("trailingZeroResultRecover got %d want 8", got))
		}

		type bigElem [600]int64 // 4800 B > 4096 B cframeMaxPayload
		bigCh := make(chan bigElem)
		bigDone := make(chan int64)
		go func() {
			var acc int64
			for i := 0; i < 4; i++ {
				e := <-bigCh
				acc += e[0] + e[599]
			}
			bigDone <- acc
		}()
		for i := int64(1); i <= 4; i++ {
			var e bigElem
			e[0] = i
			e[599] = i * 10
			bigCh <- e
		}
		if got := <-bigDone; got != 110 {
			panic(fmt.Sprintf("bigElem chan got %d want 110", got))
		}
	}
}

//go:noinline
func goexitDeep(depth int, ch, deferCh chan int, log *[]int, mu *sync.Mutex) {
	if depth == 32 || depth == 24 || depth == 16 || depth == 8 || depth == 0 {
		d := depth
		defer func() {
			if d == 16 && deferCh != nil {
				<-deferCh
			}
			mu.Lock()
			*log = append(*log, d)
			mu.Unlock()
		}()
	}
	if depth <= 0 {
		<-ch
		runtime.Goexit()
	}
	goexitDeep(depth-1, ch, deferCh, log, mu)
}

func testDeepGoexit() {
	// Plain Goexit at depth 32 running all 5 ancestor defers in strict LIFO order.
	{
		ch := make(chan int)
		done := make(chan struct{})
		var mu sync.Mutex
		var log []int
		go func() {
			defer close(done)
			goexitDeep(32, ch, nil, &log, &mu)
		}()
		ch <- 1
		<-done
		if len(log) != 5 || log[0] != 0 || log[1] != 8 || log[2] != 16 || log[3] != 24 || log[4] != 32 {
			panic(fmt.Sprintf("goexit defer order=%v want [0 8 16 24 32]", log))
		}
	}

	// Goexit at depth 32 where mid-stack defer (depth 16) SUSPENDS on deferCh
	// before completing, then continues unwinding depths 24, 32, and root!
	{
		ch := make(chan int)
		deferCh := make(chan int)
		done := make(chan struct{})
		var mu sync.Mutex
		var log []int
		go func() {
			defer close(done)
			goexitDeep(32, ch, deferCh, &log, &mu)
		}()
		ch <- 1
		deferCh <- 99
		<-done
		if len(log) != 5 || log[0] != 0 || log[1] != 8 || log[2] != 16 || log[3] != 24 || log[4] != 32 {
			panic(fmt.Sprintf("goexit suspending defer order=%v want [0 8 16 24 32]", log))
		}
	}
}

//go:noinline
func deepenHelper(depth int, ch chan int) int {
	if depth <= 0 {
		return <-ch
	}
	return deepenHelper(depth-1, ch) + 1
}

//go:noinline
func midDeepenLoop(outer int, ch chan int) int {
	if outer > 0 {
		return midDeepenLoop(outer-1, ch) + 1
	}
	sum := 0
	for round := 0; round < 6; round++ {
		sum += <-ch
		sum += deepenHelper(12, ch)
		runtime.Gosched()
	}
	return sum
}

func testRecursiveDeepeningAndMultiMChurn() {
	// Recursive deepening + pop-up + resuspend + unwind.
	{
		ch := make(chan int)
		done := make(chan int)
		go func() {
			done <- midDeepenLoop(20, ch)
		}()
		for round := 0; round < 6; round++ {
			ch <- round + 1
			ch <- (round + 1) * 10
		}
		want := 20 + 6*12 + 21 + 210
		if got := <-done; got != want {
			panic(fmt.Sprintf("midDeepenLoop got %d want %d", got, want))
		}
	}

	// Multi-M cframe churn + dynamic GOMAXPROCS shrink/grow (worker cache flush).
	origProcs := runtime.GOMAXPROCS(0)
	for cycle := 0; cycle < 3; cycle++ {
		if origProcs >= 2 {
			runtime.GOMAXPROCS(4)
		}
		var wg sync.WaitGroup
		var total atomic.Int64
		for w := 0; w < 16; w++ {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				ch := make(chan int, 1)
				done := make(chan int)
				go func() {
					done <- deepScalar(24, 4, ch)
				}()
				for i := 0; i < 4; i++ {
					ch <- id + i
					runtime.Gosched()
				}
				total.Add(int64(<-done))
			}(w)
		}
		wg.Wait()
		if total.Load() <= 0 {
			panic("unexpected zero total")
		}
		runtime.GC()
		if origProcs >= 2 {
			runtime.GOMAXPROCS(1)
			runtime.Gosched()
		}
	}
	runtime.GOMAXPROCS(origProcs)
}

func main() {
	testDeepReturnShapes()
	testDeepPanicRecover()
	testDeepGoexit()
	testRecursiveDeepeningAndMultiMChurn()
	for i := 0; i < 64 && runtime.NumGoroutine() > 1; i++ {
		runtime.Gosched()
	}
	if n := runtime.NumGoroutine(); n != 1 {
		panic(fmt.Sprintf("leaked goroutines: NumGoroutine=%d want 1", n))
	}
	var inUse, freeSlots, reused, osBytes uint64
	readCFrameStats(&inUse, &freeSlots, &reused, &osBytes)
	if inUse != 0 || reused == 0 {
		panic(fmt.Sprintf("cframe leak or zero reuse: inUse=%d freeSlots=%d reused=%d osBytes=%d",
			inUse, freeSlots, reused, osBytes))
	}
	fmt.Println("coro-cursor-pool-e2e-ok")
}
`
