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

var errDeferUnwindRec = errors.New("defer-unwind-recovered")

// largeSingleBodyDeferTarget is intentionally >= 48 non-plumbing instructions
// with a suspend site so Stage 5 lowers it as a single-body coroutine whose
// entry checks `tls.suspFrame != nil`. Calling it while tls.suspFrame != nil
// previously caused immediate frame type confusion (SIGSEGV) or skipped entry.
//
//go:noinline
func largeSingleBodyDeferTarget(ch chan int, sink *int64, tag int64) int64 {
	acc := tag + 1
	acc = (acc * 3) ^ 0x11
	acc += (tag << 1) + 5
	acc ^= (acc >> 2) + 7
	acc += (tag * 5) + 11
	acc ^= (acc << 3) + 13
	acc += (tag * 7) + 17
	acc ^= (acc >> 1) + 19
	acc += (tag * 11) + 23
	acc ^= (acc << 2) + 29
	acc += (tag * 13) + 31
	acc ^= (acc >> 3) + 37
	if ch != nil {
		acc += int64(<-ch)
	}
	acc += (tag * 17) + 41
	acc ^= (acc << 1) + 43
	acc += (tag * 19) + 47
	if sink != nil {
		atomic.AddInt64(sink, acc)
	}
	return acc
}

//go:noinline
func coroGoexitMultiDefer(resumed bool, preCh, d1Ch, d0Ch chan int, log *[]string, mu *sync.Mutex, sink *int64) {
	// D0 (runs SECOND in LIFO): invokes a large single-body coroutine!
	defer func() {
		largeSingleBodyDeferTarget(d0Ch, sink, 10)
		mu.Lock()
		*log = append(*log, "D0")
		mu.Unlock()
	}()
	// D1 (runs FIRST in LIFO): suspends on d1Ch!
	defer func() {
		<-d1Ch
		mu.Lock()
		*log = append(*log, "D1")
		mu.Unlock()
	}()
	if resumed {
		<-preCh
	}
	runtime.Goexit()
}

//go:noinline
func coroGoexitThreeDefers(resumed bool, preCh, d2Ch, d1Ch, d0Ch chan int, log *[]string, mu *sync.Mutex, sink *int64) {
	defer func() {
		largeSingleBodyDeferTarget(d0Ch, sink, 30)
		mu.Lock()
		*log = append(*log, "D0")
		mu.Unlock()
	}()
	defer func() {
		<-d1Ch
		mu.Lock()
		*log = append(*log, "D1")
		mu.Unlock()
	}()
	defer func() {
		<-d2Ch
		mu.Lock()
		*log = append(*log, "D2")
		mu.Unlock()
	}()
	if resumed {
		<-preCh
	}
	runtime.Goexit()
}

//go:noinline
func coroPanicUnrecMultiDefer(resumed bool, preCh, d1Ch, d0Ch chan int, log *[]string, mu *sync.Mutex, sink *int64) {
	defer func() {
		largeSingleBodyDeferTarget(d0Ch, sink, 20)
		mu.Lock()
		*log = append(*log, "D0")
		mu.Unlock()
	}()
	defer func() {
		<-d1Ch
		mu.Lock()
		*log = append(*log, "D1")
		mu.Unlock()
	}()
	if resumed {
		<-preCh
	}
	panic("unrec-multi-boom")
}

//go:noinline
func coroPanicD1SuspD0Recovers(resumed bool, preCh, d1Ch chan int, log *[]string, mu *sync.Mutex) (val int, tag string, err error) {
	val = 7
	defer func() {
		if r := recover(); r != nil {
			val += 35
			tag = fmt.Sprintf("rec:%v", r)
			err = errDeferUnwindRec
		}
		mu.Lock()
		*log = append(*log, "D0")
		mu.Unlock()
	}()
	defer func() {
		<-d1Ch
		mu.Lock()
		*log = append(*log, "D1")
		mu.Unlock()
	}()
	if resumed {
		val += <-preCh
	}
	panic("d0-rec")
}

//go:noinline
func coroPanicD1SuspThenRecovers(resumed bool, preCh, d1Ch, d0Ch chan int, log *[]string, mu *sync.Mutex, sink *int64) (val int, err error) {
	val = 10
	defer func() {
		largeSingleBodyDeferTarget(d0Ch, sink, 40)
		mu.Lock()
		*log = append(*log, "D0")
		mu.Unlock()
	}()
	defer func() {
		<-d1Ch
		if r := recover(); r != nil {
			val += 90
			err = errDeferUnwindRec
		}
		mu.Lock()
		*log = append(*log, "D1")
		mu.Unlock()
	}()
	if resumed {
		val += <-preCh
	}
	panic("d1-post-susp-rec")
}

//go:noinline
func coroPanicOnlyMultiDefer(d1Ch, d0Ch chan int, log *[]string, mu *sync.Mutex, sink *int64) int {
	defer func() {
		largeSingleBodyDeferTarget(d0Ch, sink, 50)
		mu.Lock()
		*log = append(*log, "D0")
		mu.Unlock()
	}()
	defer func() {
		<-d1Ch
		mu.Lock()
		*log = append(*log, "D1")
		mu.Unlock()
	}()
	panic("panic-only-boom")
}

//go:noinline
func coroLoopSuspDeferUnwind(doGoexit bool, preCh, dCh chan int, n int, log *[]int, mu *sync.Mutex) {
	for i := 0; i < n; i++ {
		idx := i
		defer func() {
			<-dCh
			mu.Lock()
			*log = append(*log, idx)
			mu.Unlock()
		}()
	}
	if preCh != nil {
		<-preCh
	}
	if doGoexit {
		runtime.Goexit()
	}
	panic("loop-unwind-boom")
}

//go:noinline
func coroGoexitNestedPanicRecovered(preCh, d1Ch chan int, log *[]string, mu *sync.Mutex) {
	defer func() {
		if r := recover(); r != nil {
			mu.Lock()
			*log = append(*log, fmt.Sprintf("D0-rec:%v", r))
			mu.Unlock()
		}
	}()
	defer func() {
		<-d1Ch
		mu.Lock()
		*log = append(*log, "D1-panic")
		mu.Unlock()
		panic("inner-goexit-panic")
	}()
	<-preCh
	runtime.Goexit()
}

//go:noinline
func coroPanicNestedPanic(preCh, d1Ch chan int, log *[]string, mu *sync.Mutex, sink *int64) {
	defer func() {
		largeSingleBodyDeferTarget(nil, sink, 60)
		mu.Lock()
		*log = append(*log, "D0")
		mu.Unlock()
	}()
	defer func() {
		<-d1Ch
		mu.Lock()
		*log = append(*log, "D1-repanic")
		mu.Unlock()
		panic("inner-repanic")
	}()
	<-preCh
	panic("outer-panic")
}

//go:noinline
func indirectRecoverHelper() any {
	return recover()
}

//go:noinline
func coroPanicD1SuspD0IndirectRecover(preCh, d1Ch chan int, indirectGot *atomic.Bool) {
	defer func() {
		if indirectRecoverHelper() != nil {
			indirectGot.Store(true)
		}
	}()
	defer func() {
		<-d1Ch
	}()
	<-preCh
	panic("must-not-indirect-recover")
}

//go:noinline
func coroPanicD1SuspDirectDeferRecover(preCh, d1Ch chan int) {
	defer recover()
	defer func() {
		<-d1Ch
	}()
	<-preCh
	panic("must-not-direct-defer-recover")
}

func assertStringsEqual(t *testing.T, label string, got, want []string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s: got %v, want %v", label, got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("%s: got %v, want %v", label, got, want)
		}
	}
}

func TestCoroDeferUnwindSuspendMultiDeferAndGC(t *testing.T) {
	// 1. Goexit with 2 & 3 suspending defers (initial stack $deferState AND
	//    resumed inline-in-frame $deferState), forcing GC while parked to prove
	//    zero stack/cframe UAF on $deferState and zero single-body entry corruption.
	for _, resumed := range []bool{false, true} {
		preCh, d1Ch, d0Ch := make(chan int), make(chan int), make(chan int)
		done := make(chan struct{})
		var mu sync.Mutex
		var log []string
		var sink int64
		go func() {
			defer func() {
				mu.Lock()
				log = append(log, "Parent")
				mu.Unlock()
				close(done)
			}()
			coroGoexitMultiDefer(resumed, preCh, d1Ch, d0Ch, &log, &mu, &sink)
		}()
		if resumed {
			time.Sleep(2 * time.Millisecond)
			preCh <- 1
		}
		time.Sleep(2 * time.Millisecond)
		runtime.GC()
		d1Ch <- 1
		time.Sleep(2 * time.Millisecond)
		runtime.GC()
		d0Ch <- 5
		<-done
		assertStringsEqual(t, fmt.Sprintf("GoexitMulti(resumed=%v)", resumed), log, []string{"D1", "D0", "Parent"})
		if atomic.LoadInt64(&sink) == 0 {
			t.Fatalf("GoexitMulti(resumed=%v): single-body D0 did not execute", resumed)
		}
	}

	// 2. Three suspending defers (exercises sharedSuspCollector on $deferUnwind).
	for _, resumed := range []bool{false, true} {
		preCh, d2Ch, d1Ch, d0Ch := make(chan int), make(chan int), make(chan int), make(chan int)
		done := make(chan struct{})
		var mu sync.Mutex
		var log []string
		var sink int64
		go func() {
			defer close(done)
			coroGoexitThreeDefers(resumed, preCh, d2Ch, d1Ch, d0Ch, &log, &mu, &sink)
		}()
		if resumed {
			preCh <- 1
		}
		runtime.GC()
		d2Ch <- 1
		runtime.GC()
		d1Ch <- 1
		runtime.GC()
		d0Ch <- 2
		<-done
		assertStringsEqual(t, fmt.Sprintf("GoexitThree(resumed=%v)", resumed), log, []string{"D2", "D1", "D0"})
	}

	// 3. Unrecovered panic with 2 suspending defers (single-body D0), recovered by Parent.
	for _, resumed := range []bool{false, true} {
		preCh, d1Ch, d0Ch := make(chan int), make(chan int), make(chan int)
		caught := make(chan string, 1)
		var mu sync.Mutex
		var log []string
		var sink int64
		go func() {
			defer func() {
				if r := recover(); r != nil {
					mu.Lock()
					log = append(log, "Parent")
					mu.Unlock()
					caught <- fmt.Sprint(r)
				}
			}()
			coroPanicUnrecMultiDefer(resumed, preCh, d1Ch, d0Ch, &log, &mu, &sink)
		}()
		if resumed {
			preCh <- 1
		}
		time.Sleep(2 * time.Millisecond)
		runtime.GC()
		d1Ch <- 1
		time.Sleep(2 * time.Millisecond)
		runtime.GC()
		d0Ch <- 3
		if got := <-caught; got != "unrec-multi-boom" {
			t.Fatalf("PanicUnrec(resumed=%v): caught=%q, want unrec-multi-boom", resumed, got)
		}
		assertStringsEqual(t, fmt.Sprintf("PanicUnrec(resumed=%v)", resumed), log, []string{"D1", "D0", "Parent"})
	}

	// 4. Panic where D1 suspends, GC runs, D1 completes, then D0 recovers with named returns!
	for _, resumed := range []bool{false, true} {
		preCh, d1Ch := make(chan int), make(chan int)
		type resT struct {
			v   int
			tag string
			err error
		}
		done := make(chan resT, 1)
		var mu sync.Mutex
		var log []string
		go func() {
			v, tag, err := coroPanicD1SuspD0Recovers(resumed, preCh, d1Ch, &log, &mu)
			done <- resT{v, tag, err}
		}()
		if resumed {
			time.Sleep(2 * time.Millisecond)
			preCh <- 10
		}
		time.Sleep(2 * time.Millisecond)
		runtime.GC()
		d1Ch <- 1
		got := <-done
		wantV := 42
		if resumed {
			wantV = 52
		}
		if got.v != wantV || got.tag != "rec:d0-rec" || got.err != errDeferUnwindRec {
			t.Fatalf("D1SuspD0Recovers(resumed=%v): got %+v, want v=%d tag=rec:d0-rec err=%v",
				resumed, got, wantV, errDeferUnwindRec)
		}
		assertStringsEqual(t, fmt.Sprintf("D1SuspD0Recovers(resumed=%v)", resumed), log, []string{"D1", "D0"})
	}

	// 5. Panic where D1 suspends and THEN recovers on resume, followed by suspending D0!
	for _, resumed := range []bool{false, true} {
		preCh, d1Ch, d0Ch := make(chan int), make(chan int), make(chan int)
		type resT struct {
			v   int
			err error
		}
		done := make(chan resT, 1)
		var mu sync.Mutex
		var log []string
		var sink int64
		go func() {
			v, err := coroPanicD1SuspThenRecovers(resumed, preCh, d1Ch, d0Ch, &log, &mu, &sink)
			done <- resT{v, err}
		}()
		if resumed {
			preCh <- 5
		}
		time.Sleep(2 * time.Millisecond)
		runtime.GC()
		d1Ch <- 1
		time.Sleep(2 * time.Millisecond)
		runtime.GC()
		d0Ch <- 4
		got := <-done
		wantV := 100
		if resumed {
			wantV = 105
		}
		if got.v != wantV || got.err != errDeferUnwindRec {
			t.Fatalf("D1SuspThenRecovers(resumed=%v): got %+v, want v=%d err=%v", resumed, got, wantV, errDeferUnwindRec)
		}
		assertStringsEqual(t, fmt.Sprintf("D1SuspThenRecovers(resumed=%v)", resumed), log, []string{"D1", "D0"})
	}

	// 6. Panic-only multi-defer function (zero OpDeferRun, zero body suspend ops).
	{
		d1Ch, d0Ch := make(chan int), make(chan int)
		caught := make(chan string, 1)
		var mu sync.Mutex
		var log []string
		var sink int64
		go func() {
			defer func() {
				if r := recover(); r != nil {
					mu.Lock()
					log = append(log, "Parent")
					mu.Unlock()
					caught <- fmt.Sprint(r)
				}
			}()
			_ = coroPanicOnlyMultiDefer(d1Ch, d0Ch, &log, &mu, &sink)
		}()
		time.Sleep(2 * time.Millisecond)
		runtime.GC()
		d1Ch <- 1
		time.Sleep(2 * time.Millisecond)
		runtime.GC()
		d0Ch <- 1
		if got := <-caught; got != "panic-only-boom" {
			t.Fatalf("PanicOnlyMultiDefer: caught=%q", got)
		}
		assertStringsEqual(t, "PanicOnlyMultiDefer", log, []string{"D1", "D0", "Parent"})
	}

	// 7. Loop-resident suspending defers during Goexit and panic.
	for _, doGoexit := range []bool{true, false} {
		preCh, dCh := make(chan int), make(chan int)
		done := make(chan string, 1)
		var mu sync.Mutex
		var log []int
		go func() {
			defer func() {
				if r := recover(); r != nil {
					done <- fmt.Sprint(r)
				} else {
					done <- "goexit"
				}
			}()
			coroLoopSuspDeferUnwind(doGoexit, preCh, dCh, 5, &log, &mu)
		}()
		preCh <- 1
		for i := 0; i < 5; i++ {
			runtime.GC()
			dCh <- i
		}
		got := <-done
		want := "loop-unwind-boom"
		if doGoexit {
			want = "goexit"
		}
		if got != want {
			t.Fatalf("LoopSuspDeferUnwind(goexit=%v): got=%q want=%q", doGoexit, got, want)
		}
		wantOrder := []int{4, 3, 2, 1, 0}
		if len(log) != len(wantOrder) {
			t.Fatalf("LoopSuspDeferUnwind(goexit=%v): log=%v want=%v", doGoexit, log, wantOrder)
		}
		for i := range wantOrder {
			if log[i] != wantOrder[i] {
				t.Fatalf("LoopSuspDeferUnwind(goexit=%v): log=%v want=%v", doGoexit, log, wantOrder)
			}
		}
	}

	// 8. Nested panic during Goexit recovered by D0 -> Goexit resumes and runs Parent defer!
	{
		preCh, d1Ch := make(chan int), make(chan int)
		done := make(chan struct{})
		var mu sync.Mutex
		var log []string
		go func() {
			defer func() {
				mu.Lock()
				log = append(log, "Parent")
				mu.Unlock()
				close(done)
			}()
			coroGoexitNestedPanicRecovered(preCh, d1Ch, &log, &mu)
		}()
		preCh <- 1
		runtime.GC()
		d1Ch <- 1
		<-done
		assertStringsEqual(t, "GoexitNestedPanicRecovered", log, []string{"D1-panic", "D0-rec:inner-goexit-panic", "Parent"})
	}

	// 9. Nested panic during panic: inner panic replaces outer panic, D0 runs, Parent recovers inner.
	{
		preCh, d1Ch := make(chan int), make(chan int)
		caught := make(chan string, 1)
		var mu sync.Mutex
		var log []string
		var sink int64
		go func() {
			defer func() {
				if r := recover(); r != nil {
					mu.Lock()
					log = append(log, "Parent")
					mu.Unlock()
					caught <- fmt.Sprint(r)
				}
			}()
			coroPanicNestedPanic(preCh, d1Ch, &log, &mu, &sink)
		}()
		preCh <- 1
		runtime.GC()
		d1Ch <- 1
		if got := <-caught; got != "inner-repanic" {
			t.Fatalf("PanicNestedPanic: caught=%q, want inner-repanic", got)
		}
		assertStringsEqual(t, "PanicNestedPanic", log, []string{"D1-repanic", "D0", "Parent"})
	}

	// 10. Negative recover() depth tests after defer suspension: indirect helper
	//     and direct `defer recover()` MUST NOT recover F's panic!
	{
		preCh, d1Ch := make(chan int), make(chan int)
		caught := make(chan string, 1)
		var indirectGot atomic.Bool
		go func() {
			defer func() {
				if r := recover(); r != nil {
					caught <- fmt.Sprint(r)
				}
			}()
			coroPanicD1SuspD0IndirectRecover(preCh, d1Ch, &indirectGot)
		}()
		preCh <- 1
		d1Ch <- 1
		if got := <-caught; got != "must-not-indirect-recover" || indirectGot.Load() {
			t.Fatalf("IndirectRecover: caught=%q indirectGot=%v", got, indirectGot.Load())
		}
	}
	{
		preCh, d1Ch := make(chan int), make(chan int)
		caught := make(chan string, 1)
		go func() {
			defer func() {
				if r := recover(); r != nil {
					caught <- fmt.Sprint(r)
				}
			}()
			coroPanicD1SuspDirectDeferRecover(preCh, d1Ch)
		}()
		preCh <- 1
		d1Ch <- 1
		if got := <-caught; got != "must-not-direct-defer-recover" {
			t.Fatalf("DirectDeferRecover: caught=%q", got)
		}
	}
}
