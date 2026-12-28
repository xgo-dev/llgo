package coro

import (
	"errors"
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type coroPtrNode struct {
	id  int
	tag string
}

type coroPtrStruct struct {
	node *coroPtrNode
	s    string
	buf  []byte
}

type coroLargePtrStruct struct {
	head *coroPtrNode
	vals [16]int64
}

type coroLargeScalarStruct struct {
	vals [16]int64
}

type coroBigArr [10]int64
type coroOver64K [8192]int64

var errCoroRecoveredNamed = errors.New("recovered-named-err")

//go:noinline
func coroDeepScalar(depth, iters int, ch chan int) int {
	if depth <= 0 {
		sum := 0
		for i := 0; i < iters; i++ {
			sum += <-ch
		}
		return sum
	}
	return coroDeepScalar(depth-1, iters, ch) + 1
}

//go:noinline
func coroDeepPtr(depth, iters int, ch chan int) *coroPtrNode {
	if depth <= 0 {
		sum := 0
		for i := 0; i < iters; i++ {
			sum += <-ch
		}
		return &coroPtrNode{id: sum, tag: fmt.Sprintf("n-%d", sum)}
	}
	n := coroDeepPtr(depth-1, iters, ch)
	n.id++
	return n
}

//go:noinline
func coroDeepPtrStruct(depth int, ch chan int) coroPtrStruct {
	if depth <= 0 {
		v := <-ch
		v += <-ch
		return coroPtrStruct{
			node: &coroPtrNode{id: v, tag: "ps"},
			s:    fmt.Sprintf("s-%d", v),
			buf:  []byte{byte(v), byte(v + 1), byte(v + 2)},
		}
	}
	r := coroDeepPtrStruct(depth-1, ch)
	r.node.id += 2
	return r
}

//go:noinline
func coroDeepSlice(depth int, ch chan int) []int {
	if depth <= 0 {
		a := <-ch
		b := <-ch
		return []int{a, b}
	}
	s := coroDeepSlice(depth-1, ch)
	s[0]++
	return s
}

//go:noinline
func coroDeepIface(depth int, ch chan int) any {
	if depth <= 0 {
		return &coroPtrNode{id: <-ch, tag: "iface"}
	}
	return coroDeepIface(depth-1, ch)
}

//go:noinline
func coroDeepLargePtr(depth int, ch chan int) coroLargePtrStruct {
	if depth <= 0 {
		v := <-ch
		v += <-ch
		var out coroLargePtrStruct
		out.head = &coroPtrNode{id: v, tag: "large"}
		for i := range out.vals {
			out.vals[i] = int64(v + i)
		}
		return out
	}
	out := coroDeepLargePtr(depth-1, ch)
	out.vals[0] += 10
	out.head.id++
	return out
}

func TestCoroDeepReturnShapes(t *testing.T) {
	for _, depth := range []int{16, 64, 128} {
		ch, done := make(chan int), make(chan int)
		go func() { done <- coroDeepScalar(depth, 16, ch) }()
		for i := 0; i < 16; i++ {
			ch <- i + 1
		}
		if got, want := <-done, 136+depth; got != want {
			t.Fatalf("deepScalar(%d) = %d, want %d", depth, got, want)
		}
	}

	ch, donePtr := make(chan int), make(chan *coroPtrNode)
	go func() { donePtr <- coroDeepPtr(64, 8, ch) }()
	for i := 0; i < 8; i++ {
		ch <- i + 1
	}
	if n := <-donePtr; n == nil || n.id != 100 || n.tag != "n-36" {
		t.Fatalf("deepPtr(64) = %+v", n)
	}

	donePS := make(chan coroPtrStruct)
	go func() { donePS <- coroDeepPtrStruct(32, ch) }()
	ch <- 10
	ch <- 20
	if ps := <-donePS; ps.node == nil || ps.node.id != 94 || ps.s != "s-30" || len(ps.buf) != 3 || ps.buf[2] != 32 {
		t.Fatalf("deepPtrStruct = %+v", ps)
	}

	doneSl := make(chan []int)
	go func() { doneSl <- coroDeepSlice(32, ch) }()
	ch <- 5
	ch <- 9
	if sl := <-doneSl; len(sl) != 2 || sl[0] != 37 || sl[1] != 9 {
		t.Fatalf("deepSlice = %v", sl)
	}

	doneIf := make(chan any)
	go func() { doneIf <- coroDeepIface(32, ch) }()
	ch <- 77
	if nd, ok := (<-doneIf).(*coroPtrNode); !ok || nd.id != 77 || nd.tag != "iface" {
		t.Fatalf("deepIface = %+v", nd)
	}

	doneLg := make(chan coroLargePtrStruct)
	go func() { doneLg <- coroDeepLargePtr(16, ch) }()
	ch <- 3
	ch <- 4
	if lg := <-doneLg; lg.head == nil || lg.head.id != 23 || lg.vals[0] != 167 || lg.vals[15] != 22 {
		t.Fatalf("deepLargePtr = %+v", lg)
	}
}

//go:noinline
func coroPanicChain(depth int, ch chan int, log *[]int, mu *sync.Mutex, recAt, repanicAt int) int {
	if depth == 24 || depth == 16 || depth == 8 || depth == 0 {
		d := depth
		defer func() {
			mu.Lock()
			*log = append(*log, d)
			mu.Unlock()
			if d == recAt {
				if recover() == nil {
					panic("expected panic")
				}
			} else if d == repanicAt {
				if r := recover(); r != nil {
					panic(fmt.Sprintf("repanic-%d:%v", d, r))
				}
			}
		}()
	}
	if depth <= 0 {
		v := <-ch + <-ch
		if v < 0 {
			panic("deep-boom")
		}
		return v
	}
	return coroPanicChain(depth-1, ch, log, mu, recAt, repanicAt) + 1
}

//go:noinline
func coroLargeRecoverMid(depth int, ch chan int, caught *atomic.Bool) coroLargeScalarStruct {
	if depth == 8 {
		defer func() {
			if recover() != nil {
				caught.Store(true)
			}
		}()
	}
	if depth <= 0 {
		<-ch
		panic("boom-large")
	}
	res := coroLargeRecoverMid(depth-1, ch, caught)
	res.vals[0]++
	return res
}

//go:noinline
func coroMidRecoverSuspendDefer(depth int, ch, deferCh chan int) int {
	if depth == 16 {
		defer func() {
			if recover() != nil {
				<-deferCh
			}
		}()
	}
	if depth <= 0 {
		<-ch
		panic("mid-rec-sus")
	}
	return coroMidRecoverSuspendDefer(depth-1, ch, deferCh) + 1
}

//go:noinline
func coroNamedRecoverSuspendMulti(depth int, ch, deferCh chan int, setAfter bool) (res int, err error) {
	if depth == 16 {
		defer func() {
			if recover() != nil {
				if !setAfter {
					res, err = 42, errCoroRecoveredNamed
				}
				if deferCh != nil {
					<-deferCh
				}
				if setAfter {
					res, err = 99, errCoroRecoveredNamed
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
	v, e := coroNamedRecoverSuspendMulti(depth-1, ch, deferCh, setAfter)
	return v + 1, e
}

//go:noinline
func coroLargeNamedRecover(ch, deferCh chan int) (res int, b coroBigArr) {
	defer func() {
		if recover() != nil {
			res = 77
			if deferCh != nil {
				<-deferCh
			}
			b[0], b[9] = 11, 99
		}
	}()
	if ch != nil {
		<-ch
	}
	panic("large-named")
}

//go:noinline
func coroWrapLargeNamed(depth int, ch, deferCh chan int) (int, coroBigArr) {
	if depth > 0 {
		r, b := coroWrapLargeNamed(depth-1, ch, deferCh)
		return r + 1, b
	}
	return coroLargeNamedRecover(ch, deferCh)
}

//go:noinline
func coroUncapturedAndCapturedNamed(ch, deferCh chan int) (captured, uncaptured int) {
	defer func() {
		if recover() != nil {
			<-deferCh
			captured = 33
		}
	}()
	uncaptured = 88
	if ch != nil {
		<-ch
	}
	panic("uncaptured")
}

//go:noinline
func coroWrapUncaptured(depth int, ch, deferCh chan int) (int, int) {
	if depth > 0 {
		a, b := coroWrapUncaptured(depth-1, ch, deferCh)
		return a + 1, b + 1
	}
	return coroUncapturedAndCapturedNamed(ch, deferCh)
}

//go:noinline
func coroFiveNamedRecover(ch, deferCh chan int) (a, b, c, d, e int) {
	defer func() {
		if recover() != nil {
			a, b = 1, 2
			<-deferCh
			c, d, e = 3, 4, 5
		}
	}()
	if ch != nil {
		<-ch
	}
	panic("five")
}

//go:noinline
func coroRepanicInSuspendingDefer(ch, deferCh chan int) (res int) {
	defer func() {
		if recover() != nil {
			<-deferCh
			panic("second-boom")
		}
	}()
	<-ch
	panic("first-boom")
}

//go:noinline
func coroCatchRepanic(depth int, ch, deferCh chan int) (caught string) {
	if depth > 0 {
		return coroCatchRepanic(depth-1, ch, deferCh)
	}
	defer func() {
		if r := recover(); r != nil {
			caught = fmt.Sprint(r)
		}
	}()
	_ = coroRepanicInSuspendingDefer(ch, deferCh)
	return "none"
}

//go:noinline
func coroOver64KRecover(ch chan int, shouldPanic bool) (out coroOver64K) {
	defer func() { _ = recover() }()
	<-ch
	if shouldPanic {
		panic("over64k")
	}
	out[0], out[8191] = 5, 9
	return out
}

//go:noinline
func coroTrailingZeroRecover(depth int, ch chan int) (int64, struct{}) {
	if depth == 8 {
		defer func() { _ = recover() }()
	}
	if depth <= 0 {
		<-ch
		panic("trailing-zero")
	}
	v, z := coroTrailingZeroRecover(depth-1, ch)
	return v + 1, z
}

func TestCoroDeepPanicAndNamedRecoverEdgeCases(t *testing.T) {
	// 1. Mid-stack recover, repanic->root recover, self-recover, large scalar zeroing, suspending defer recover.
	{
		ch, done := make(chan int), make(chan int)
		var mu sync.Mutex
		var log []int
		go func() { done <- coroPanicChain(32, ch, &log, &mu, 16, -1) }()
		ch <- -1
		ch <- -2
		if res := <-done; res != 16 || len(log) != 4 || log[0] != 0 || log[3] != 24 {
			t.Fatalf("mid recover res=%d log=%v", res, log)
		}
	}
	{
		ch, done := make(chan int), make(chan string)
		var mu sync.Mutex
		var log []int
		go func() {
			defer func() {
				if r := recover(); r != nil {
					done <- fmt.Sprint(r)
				}
			}()
			coroPanicChain(32, ch, &log, &mu, -1, 8)
		}()
		ch <- -1
		ch <- -2
		if got := <-done; got != "repanic-8:deep-boom" || len(log) != 4 {
			t.Fatalf("repanic got=%q log=%v", got, log)
		}
	}
	{
		ch, done := make(chan int), make(chan coroLargeScalarStruct)
		var caught atomic.Bool
		go func() { done <- coroLargeRecoverMid(16, ch, &caught) }()
		ch <- 1
		if got := <-done; !caught.Load() || got.vals[0] != 8 || got.vals[15] != 0 {
			t.Fatalf("largeRecoverMid caught=%v vals[0]=%d vals[15]=%d", caught.Load(), got.vals[0], got.vals[15])
		}
	}
	{
		ch, dch, done := make(chan int), make(chan int), make(chan int)
		go func() { done <- coroMidRecoverSuspendDefer(32, ch, dch) }()
		ch <- 1
		dch <- 42
		if got := <-done; got != 16 {
			t.Fatalf("midRecoverSuspendDefer = %d, want 16", got)
		}
	}

	// 2. Named (int, error) recover: no-suspend, before-suspend, after-suspend (resumed & initial).
	for _, tc := range []struct {
		withCh, withDefer, setAfter bool
		wantV                       int
	}{
		{true, false, false, 58},
		{true, true, false, 58},
		{true, true, true, 115},
		{false, true, true, 115},
	} {
		var ch, dch chan int
		if tc.withCh {
			ch = make(chan int)
		}
		if tc.withDefer {
			dch = make(chan int)
		}
		type pair struct {
			v int
			e error
		}
		done := make(chan pair)
		go func() {
			v, e := coroNamedRecoverSuspendMulti(32, ch, dch, tc.setAfter)
			done <- pair{v, e}
		}()
		if ch != nil {
			ch <- 1
		}
		if dch != nil {
			dch <- 1
		}
		if got := <-done; got.v != tc.wantV || got.e != errCoroRecoveredNamed {
			t.Fatalf("namedRecover(%+v) = (%d, %v), want (%d, %v)", tc, got.v, got.e, tc.wantV, errCoroRecoveredNamed)
		}
	}

	// 3. Large >64B named result, uncaptured+captured named results, 5 named results, re-panic in suspending defer.
	for _, withDefer := range []bool{false, true} {
		ch := make(chan int)
		var dch chan int
		if withDefer {
			dch = make(chan int)
		}
		done := make(chan struct{})
		go func() {
			r, b := coroWrapLargeNamed(10, ch, dch)
			if r != 87 || b[0] != 11 || b[5] != 0 || b[9] != 99 {
				panic(fmt.Sprintf("largeNamedRecover(%v): (%d,%d,%d,%d)", withDefer, r, b[0], b[5], b[9]))
			}
			close(done)
		}()
		ch <- 1
		if withDefer {
			dch <- 1
		}
		<-done
	}
	for _, resumed := range []bool{false, true} {
		var ch chan int
		if resumed {
			ch = make(chan int)
		}
		dch, done := make(chan int), make(chan struct{})
		go func() {
			a, b := coroWrapUncaptured(6, ch, dch)
			if a != 39 || b != 94 {
				panic(fmt.Sprintf("wrapUncaptured(%v) = (%d,%d)", resumed, a, b))
			}
			close(done)
		}()
		if resumed {
			ch <- 1
		}
		dch <- 1
		<-done
	}
	{
		ch, dch, done := make(chan int), make(chan int), make(chan struct{})
		go func() {
			a, b, c, d, e := coroFiveNamedRecover(ch, dch)
			if a != 1 || b != 2 || c != 3 || d != 4 || e != 5 {
				panic(fmt.Sprintf("fiveNamed = %d %d %d %d %d", a, b, c, d, e))
			}
			close(done)
		}()
		ch <- 1
		dch <- 1
		<-done
	}
	{
		ch, dch, done := make(chan int), make(chan int), make(chan string)
		go func() { done <- coroCatchRepanic(4, ch, dch) }()
		ch <- 1
		dch <- 1
		if got := <-done; got != "second-boom" {
			t.Fatalf("catchRepanic = %q, want second-boom", got)
		}
	}

	// 4. Over-64KiB result recovery, trailing zero-sized result recovery, oversized >4096B channel elem.
	{
		ch, done := make(chan int), make(chan int64)
		go func() {
			var sum int64
			for round := 0; round < 2; round++ {
				v := coroOver64KRecover(ch, round == 1)
				sum += v[0] + v[4096] + v[8191]
			}
			done <- sum
		}()
		ch <- 1
		ch <- 2
		if got := <-done; got != 14 {
			t.Fatalf("over64KRecover sum = %d, want 14", got)
		}
	}
	{
		ch, done := make(chan int), make(chan int64)
		go func() { v, _ := coroTrailingZeroRecover(16, ch); done <- v }()
		ch <- 1
		if got := <-done; got != 8 {
			t.Fatalf("trailingZeroRecover = %d, want 8", got)
		}
		type bigElem [600]int64
		bch, bdone := make(chan bigElem), make(chan int64)
		go func() {
			var acc int64
			for range 4 {
				e := <-bch
				acc += e[0] + e[599]
			}
			bdone <- acc
		}()
		for i := int64(1); i <= 4; i++ {
			var e bigElem
			e[0], e[599] = i, i*10
			bch <- e
		}
		if got := <-bdone; got != 110 {
			t.Fatalf("bigElem chan = %d, want 110", got)
		}
	}
}

//go:noinline
func coroGoexitDeep(depth int, ch, deferCh chan int, log *[]int, mu *sync.Mutex) {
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
	coroGoexitDeep(depth-1, ch, deferCh, log, mu)
}

//go:noinline
func coroDeepenHelper(depth int, ch chan int) int {
	if depth <= 0 {
		return <-ch
	}
	return coroDeepenHelper(depth-1, ch) + 1
}

//go:noinline
func coroMidDeepenLoop(outer int, ch chan int) int {
	if outer > 0 {
		return coroMidDeepenLoop(outer-1, ch) + 1
	}
	sum := 0
	for round := 0; round < 6; round++ {
		sum += <-ch
		sum += coroDeepenHelper(12, ch)
		runtime.Gosched()
	}
	return sum
}

func TestCoroDeepGoexitAndRecursiveDeepening(t *testing.T) {
	for _, withDeferSuspend := range []bool{false, true} {
		ch, done := make(chan int), make(chan struct{})
		var dch chan int
		if withDeferSuspend {
			dch = make(chan int)
		}
		var mu sync.Mutex
		var log []int
		go func() {
			defer close(done)
			coroGoexitDeep(32, ch, dch, &log, &mu)
		}()
		ch <- 1
		if withDeferSuspend {
			dch <- 99
		}
		<-done
		if len(log) != 5 || log[0] != 0 || log[1] != 8 || log[2] != 16 || log[3] != 24 || log[4] != 32 {
			t.Fatalf("goexit(deferSuspend=%v) order = %v, want [0 8 16 24 32]", withDeferSuspend, log)
		}
	}

	ch, done := make(chan int), make(chan int)
	go func() { done <- coroMidDeepenLoop(20, ch) }()
	for round := 0; round < 6; round++ {
		ch <- round + 1
		ch <- (round + 1) * 10
	}
	if got, want := <-done, 20+6*12+21+210; got != want {
		t.Fatalf("midDeepenLoop = %d, want %d", got, want)
	}
}

//go:noinline
func coroSuspendedSingleNamedRecover(ch chan int) (out int) {
	out = 10
	defer func() {
		if r := recover(); r != nil {
			out += 67
		}
	}()
	v := <-ch
	out += v - 1
	panic("boom-single")
}

//go:noinline
func coroSuspendedMultiNamedRecover(ch chan int) (n int, tag string, err error) {
	n = 5
	defer func() {
		if r := recover(); r != nil {
			n += 37
			tag = fmt.Sprintf("rec-%v", r)
			err = errCoroRecoveredNamed
		}
	}()
	n += <-ch
	panic("boom-multi")
}

//go:noinline
func coroSuspendedLargeNamedRecover(ch chan int) (res coroLargePtrStruct) {
	res.head = &coroPtrNode{id: 3, tag: "init"}
	defer func() {
		if r := recover(); r != nil {
			res.head.id += 90
			res.vals[0] = 123
			res.vals[15] = 456
		}
	}()
	v := <-ch
	res.head.id += v
	panic("boom-large")
}

func TestCoroSuspendedNamedResultRecover(t *testing.T) {
	// Force a real suspension before each channel send so $resume executes and
	// emitResumeRecoverReturn must load the named-result slot(s) from the frame.
	var wg sync.WaitGroup
	defer wg.Wait()
	{
		ch, done := make(chan int), make(chan int, 1)
		wg.Add(1)
		go func() { defer wg.Done(); done <- coroSuspendedSingleNamedRecover(ch) }()
		time.Sleep(5 * time.Millisecond)
		ch <- 1
		if got := <-done; got != 77 {
			t.Fatalf("suspended single named recover = %d, want 77", got)
		}
	}
	{
		ch := make(chan int)
		type resT struct {
			n   int
			tag string
			err error
		}
		done := make(chan resT, 1)
		wg.Add(1)
		go func() {
			defer wg.Done()
			n, tag, err := coroSuspendedMultiNamedRecover(ch)
			done <- resT{n, tag, err}
		}()
		time.Sleep(5 * time.Millisecond)
		ch <- 10
		got := <-done
		if got.n != 52 || got.tag != "rec-boom-multi" || got.err != errCoroRecoveredNamed {
			t.Fatalf("suspended multi named recover = %+v, want {52 rec-boom-multi %v}", got, errCoroRecoveredNamed)
		}
	}
	{
		ch, done := make(chan int), make(chan coroLargePtrStruct, 1)
		wg.Add(1)
		go func() { defer wg.Done(); done <- coroSuspendedLargeNamedRecover(ch) }()
		time.Sleep(5 * time.Millisecond)
		ch <- 7
		got := <-done
		if got.head == nil || got.head.id != 100 || got.vals[0] != 123 || got.vals[15] != 456 {
			t.Fatalf("suspended large named recover = %+v, want head.id=100 vals[0]=123 vals[15]=456", got)
		}
	}
}
