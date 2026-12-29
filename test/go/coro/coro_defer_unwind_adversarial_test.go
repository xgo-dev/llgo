package coro

import (
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func runWithGate(fn func(gate chan struct{}), pulses int) {
	runWithGateMode(fn, pulses, false)
	runWithGateMode(fn, pulses, true)
}

func runWithGateMode(fn func(gate chan struct{}), pulses int, delay bool) {
	gate := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn(gate)
	}()
	for range pulses {
		if delay {
			time.Sleep(time.Millisecond)
		}
		gate <- struct{}{}
	}
	<-done
}

// --- 1. ind: tail-passthrough deferred function must preserve indirect recover() depth ---

//go:noinline
func advParkedRecoverHelper(gate chan struct{}, bad *atomic.Bool) {
	<-gate
	if recover() != nil {
		bad.Store(true)
		panic("BAD indirect parked recover")
	}
}

//go:noinline
func advTailWrap(gate chan struct{}, bad *atomic.Bool) {
	advParkedRecoverHelper(gate, bad)
}

//go:noinline
func advIndirectTailDefer(gate chan struct{}, bad *atomic.Bool) {
	defer advTailWrap(gate, bad)
	panic("outer-ind")
}

// --- 2. named: named results preserved across suspending defer recovery & nested recovery ---

//go:noinline
func advNamedRecover(gate chan struct{}, nested bool) (res int, tag string) {
	res = 10
	tag = "init"
	defer func() {
		<-gate
		if r := recover(); r != nil {
			res += 32
			tag = fmt.Sprintf("rec:%v", r)
		}
	}()
	if nested {
		defer func() {
			<-gate
			res += 5
			panic("inner-named")
		}()
	} else {
		defer func() {
			<-gate
			res += 1
		}()
	}
	panic("outer-named")
}

// --- 3. exit: Goexit with suspending defers + recovered nested panic still exits ---

//go:noinline
func advExitSuspendedNestedRecover(gate chan struct{}, steps *[]string, mu *sync.Mutex) {
	defer func() {
		<-gate
		r := recover()
		mu.Lock()
		*steps = append(*steps, fmt.Sprintf("D0:%v", r))
		mu.Unlock()
	}()
	defer func() {
		<-gate
		mu.Lock()
		*steps = append(*steps, "D1-panic")
		mu.Unlock()
		panic("inner-exit")
	}()
	runtime.Goexit()
}

// --- 4. early: conditional/partial defer registration before panic + suspend ---

//go:noinline
func advEarlyCondDefer(gate chan struct{}, pushSecond bool, log *[]string, mu *sync.Mutex) (caught any) {
	defer func() {
		<-gate
		caught = recover()
		mu.Lock()
		*log = append(*log, "D0")
		mu.Unlock()
	}()
	if pushSecond {
		defer func() {
			<-gate
			mu.Lock()
			*log = append(*log, "D1")
			mu.Unlock()
		}()
	}
	panic("early-boom")
}

// --- 5. nested: D2 suspends & panics "inner", D1 suspends & recovers "inner", D0 sees nil ---

//go:noinline
func advNested(gate chan struct{}, count *int, bad *string) {
	defer func() {
		<-gate
		if r := recover(); r != nil {
			*bad = fmt.Sprintf("D0 expected nil, got %v", r)
		}
		*count++
	}()
	defer func() {
		<-gate
		if r := recover(); r != "inner" {
			*bad = fmt.Sprintf("D1 expected inner, got %v", r)
		}
		*count++
	}()
	defer func() {
		<-gate
		panic("inner")
	}()
	panic("outer")
}

// --- 6. loop: dynamic loop defers with suspend + nested panic + recovery ---

//go:noinline
func advLoopNestedRecover(gate chan struct{}, n int, log *[]int, mu *sync.Mutex, bad *string) {
	for i := 0; i < n; i++ {
		idx := i
		defer func() {
			<-gate
			switch idx {
			case n - 1:
				mu.Lock()
				*log = append(*log, idx)
				mu.Unlock()
				panic("loop-inner")
			case n - 2:
				if r := recover(); r != "loop-inner" {
					*bad = fmt.Sprintf("idx %d expected loop-inner, got %v", idx, r)
				}
				mu.Lock()
				*log = append(*log, idx)
				mu.Unlock()
			default:
				if r := recover(); r != nil {
					*bad = fmt.Sprintf("idx %d expected nil, got %v", idx, r)
				}
				mu.Lock()
				*log = append(*log, idx)
				mu.Unlock()
			}
		}()
	}
	panic("loop-outer")
}

// --- 7. rec: nested function sub() with suspending defers panics "sub"; rec() recovers "sub", NOT "top" ---

//go:noinline
func advRecSub(gate chan struct{}, count *int) {
	defer func() {
		<-gate
		*count = *count*10 + 1
	}()
	defer func() {
		<-gate
		*count = *count*10 + 2
	}()
	panic("sub")
}

//go:noinline
func advRec(gate chan struct{}, count *int, bad *string) {
	defer func() {
		<-gate
		if r := recover(); r != "sub" {
			*bad = fmt.Sprintf("want sub, got %v", r)
		}
		*count = *count*10 + 3
	}()
	defer advRecSub(gate, count)
	panic("top")
}

// --- 8. inherited: innerfn recovers its own "inner", outer "outer" MUST remain active ---

//go:noinline
func advInnerFn(gate chan struct{}, count *int, bad *string) {
	defer func() {
		<-gate
		if r := recover(); r != "inner" {
			*bad = fmt.Sprintf("innerfn want inner, got %v", r)
		}
		*count++
	}()
	panic("inner")
}

//go:noinline
func advInherited(gate chan struct{}, count *int, bad *string) {
	defer func() {
		<-gate
		if r := recover(); r != "outer" {
			*bad = fmt.Sprintf("inherited want outer, got %v", r)
		}
		*count++
	}()
	defer func() {
		<-gate
		advInnerFn(gate, count, bad)
	}()
	panic("outer")
}

// --- 9. self: recursive user function loop-defer runs ALL n iterations ---

//go:noinline
func advSelf(gate chan struct{}, n int, count *int) {
	if n == 0 {
		<-gate
		*count++
		panic("leaf")
	}
	for i := 0; i < n; i++ {
		defer advSelf(gate, 0, count)
	}
	panic("top")
}

// --- 12a. 3-level nested panic supersession ---

//go:noinline
func advThreeLevelNested(gate chan struct{}, count *int, bad *string) {
	defer func() {
		<-gate
		if r := recover(); r != nil {
			*bad = fmt.Sprintf("D0 want nil, got %v", r)
		}
		*count = *count*10 + 4
	}()
	defer func() {
		<-gate
		if r := recover(); r != "p3" {
			*bad = fmt.Sprintf("D1 want p3, got %v", r)
		}
		*count = *count*10 + 3
	}()
	defer func() {
		<-gate
		*count = *count*10 + 2
		panic("p3")
	}()
	defer func() {
		<-gate
		*count = *count*10 + 1
		panic("p2")
	}()
	panic("p1")
}

// --- 12b. Goexit raised inside a suspended panic defer supersedes outer panic ---

//go:noinline
func advGoexitInPanicDefer(gate chan struct{}, log *[]string, mu *sync.Mutex) {
	defer func() {
		<-gate
		mu.Lock()
		*log = append(*log, "D0")
		mu.Unlock()
	}()
	defer func() {
		<-gate
		mu.Lock()
		*log = append(*log, "D1-goexit")
		mu.Unlock()
		runtime.Goexit()
	}()
	panic("outer-superseded-by-goexit")
}

// --- 13. runtime.Callers + debug.Stack internal frame filtering ---

func checkNoInternalCoroDeferFrames(t *testing.T, label string) {
	t.Helper()
	var pcs [64]uintptr
	n := runtime.Callers(1, pcs[:])
	frames := runtime.CallersFrames(pcs[:n])
	var names []string
	for {
		fr, more := frames.Next()
		names = append(names, fr.Function)
		if !more {
			break
		}
	}
	stackStr := string(debug.Stack())
	forbidden := []string{
		"runtime.panicDeferResume",
		"runtime.goexitDeferResume",
		"runtime.ehDrivePanicDeferChild",
		"$deferUnwind",
		"$resumeUnwind",
	}
	for _, fn := range names {
		for _, bad := range forbidden {
			if strings.Contains(fn, bad) {
				t.Errorf("%s: runtime.Callers leaked internal frame %q (all=%v)", label, fn, names)
			}
		}
	}
	for _, bad := range forbidden {
		if strings.Contains(stackStr, bad) {
			t.Errorf("%s: debug.Stack leaked internal frame %q:\n%s", label, bad, stackStr)
		}
	}
}

func TestCoroDeferUnwindAdversarialSuite(t *testing.T) {
	// 1. ind
	t.Run("ind_tail_recover_depth", func(t *testing.T) {
		for _, delay := range []bool{false, true} {
			var bad atomic.Bool
			var got any
			runWithGateMode(func(gate chan struct{}) {
				defer func() { got = recover() }()
				advIndirectTailDefer(gate, &bad)
			}, 1, delay)
			if bad.Load() {
				t.Fatalf("delay=%v: indirect parked tail callee illegally recovered outer panic", delay)
			}
			if got != "outer-ind" {
				t.Fatalf("delay=%v: caller recovered %v, want outer-ind", delay, got)
			}
		}
	})

	// 2. named (single + nested)
	t.Run("named_results", func(t *testing.T) {
		for _, delay := range []bool{false, true} {
			var r1, r2 int
			var t1, t2 string
			runWithGateMode(func(gate chan struct{}) {
				r1, t1 = advNamedRecover(gate, false)
			}, 2, delay)
			if r1 != 43 || t1 != "rec:outer-named" {
				t.Fatalf("delay=%v: named(nested=false) = (%d, %q), want (43, rec:outer-named)", delay, r1, t1)
			}
			runWithGateMode(func(gate chan struct{}) {
				r2, t2 = advNamedRecover(gate, true)
			}, 2, delay)
			if r2 != 47 || t2 != "rec:inner-named" {
				t.Fatalf("delay=%v: named(nested=true) = (%d, %q), want (47, rec:inner-named)", delay, r2, t2)
			}
		}
	})

	// 3. exit
	t.Run("exit_goexit_survives_recovered_inner_panic", func(t *testing.T) {
		for _, delay := range []bool{false, true} {
			var mu sync.Mutex
			var steps []string
			returnedAfterExit := false
			runWithGateMode(func(gate chan struct{}) {
				defer func() {
					mu.Lock()
					steps = append(steps, "Parent")
					mu.Unlock()
				}()
				advExitSuspendedNestedRecover(gate, &steps, &mu)
				returnedAfterExit = true
			}, 2, delay)
			if returnedAfterExit {
				t.Fatalf("delay=%v: Goexit unexpectedly returned normally after recovered inner panic", delay)
			}
			assertStringsEqual(t, fmt.Sprintf("exit(delay=%v)", delay), steps, []string{"D1-panic", "D0:inner-exit", "Parent"})
		}
	})

	// 4. early
	t.Run("early_conditional_defer", func(t *testing.T) {
		for _, delay := range []bool{false, true} {
			for _, pushSecond := range []bool{false, true} {
				var mu sync.Mutex
				var log []string
				var caught any
				pulses := 1
				want := []string{"D0"}
				if pushSecond {
					pulses = 2
					want = []string{"D1", "D0"}
				}
				runWithGateMode(func(gate chan struct{}) {
					caught = advEarlyCondDefer(gate, pushSecond, &log, &mu)
				}, pulses, delay)
				if caught != "early-boom" {
					t.Fatalf("delay=%v early(pushSecond=%v) caught %v, want early-boom", delay, pushSecond, caught)
				}
				assertStringsEqual(t, fmt.Sprintf("early(delay=%v,%v)", delay, pushSecond), log, want)
			}
		}
	})

	// 5. nested
	t.Run("nested_supersedes_outer", func(t *testing.T) {
		for _, delay := range []bool{false, true} {
			count := 0
			bad := ""
			var escaped any
			runWithGateMode(func(gate chan struct{}) {
				defer func() { escaped = recover() }()
				advNested(gate, &count, &bad)
			}, 3, delay)
			if bad != "" {
				t.Fatalf("delay=%v: %s", delay, bad)
			}
			if escaped != nil {
				t.Fatalf("delay=%v: nested resurrected superseded outer panic: %v", delay, escaped)
			}
			if count != 2 {
				t.Fatalf("delay=%v: nested count = %d, want 2", delay, count)
			}
		}
	})

	// 6. loop
	t.Run("loop_nested_recover", func(t *testing.T) {
		for _, delay := range []bool{false, true} {
			var mu sync.Mutex
			var log []int
			bad := ""
			var escaped any
			runWithGateMode(func(gate chan struct{}) {
				defer func() { escaped = recover() }()
				advLoopNestedRecover(gate, 4, &log, &mu, &bad)
			}, 4, delay)
			if bad != "" {
				t.Fatalf("delay=%v: %s", delay, bad)
			}
			if escaped != nil {
				t.Fatalf("delay=%v: loop resurrected superseded outer panic: %v", delay, escaped)
			}
			want := []int{3, 2, 1, 0}
			if len(log) != len(want) {
				t.Fatalf("delay=%v: loop log = %v, want %v", delay, log, want)
			}
			for i := range want {
				if log[i] != want[i] {
					t.Fatalf("delay=%v: loop log = %v, want %v", delay, log, want)
				}
			}
		}
	})

	// 7. rec
	t.Run("rec_sub_supersedes_top", func(t *testing.T) {
		for _, delay := range []bool{false, true} {
			count := 0
			bad := ""
			var escaped any
			runWithGateMode(func(gate chan struct{}) {
				defer func() { escaped = recover() }()
				advRec(gate, &count, &bad)
			}, 3, delay)
			if bad != "" {
				t.Fatalf("delay=%v: %s", delay, bad)
			}
			if escaped != nil {
				t.Fatalf("delay=%v: rec resurrected superseded top panic: %v", delay, escaped)
			}
			if count != 213 {
				t.Fatalf("delay=%v: rec count = %d, want 213", delay, count)
			}
		}
	})

	// 8. inherited
	t.Run("inherited_child_recover_preserves_outer", func(t *testing.T) {
		for _, delay := range []bool{false, true} {
			count := 0
			bad := ""
			var escaped any
			runWithGateMode(func(gate chan struct{}) {
				defer func() { escaped = recover() }()
				advInherited(gate, &count, &bad)
			}, 3, delay)
			if bad != "" {
				t.Fatalf("delay=%v: %s", delay, bad)
			}
			if escaped != nil {
				t.Fatalf("delay=%v: inherited unexpected escaped panic: %v", delay, escaped)
			}
			if count != 2 {
				t.Fatalf("delay=%v: inherited count = %d, want 2", delay, count)
			}
		}
	})

	// 9. self
	t.Run("self_recursive_loop_defer_all_run", func(t *testing.T) {
		for _, delay := range []bool{false, true} {
			count := 0
			var escaped any
			runWithGateMode(func(gate chan struct{}) {
				defer func() { escaped = recover() }()
				advSelf(gate, 3, &count)
			}, 3, delay)
			if count != 3 {
				t.Fatalf("delay=%v: self(3) ran %d defers, want 3", delay, count)
			}
			if escaped != "leaf" {
				t.Fatalf("delay=%v: self(3) recovered %v, want leaf", delay, escaped)
			}
		}
	})

	// 12a. 3-level nested panic supersession
	t.Run("three_level_nested_supersession", func(t *testing.T) {
		for _, delay := range []bool{false, true} {
			count := 0
			bad := ""
			var escaped any
			runWithGateMode(func(gate chan struct{}) {
				defer func() { escaped = recover() }()
				advThreeLevelNested(gate, &count, &bad)
			}, 4, delay)
			if bad != "" {
				t.Fatalf("delay=%v: %s", delay, bad)
			}
			if escaped != nil {
				t.Fatalf("delay=%v: three-level nested resurrected superseded panic: %v", delay, escaped)
			}
			if count != 1234 {
				t.Fatalf("delay=%v: three-level nested count = %d, want 1234", delay, count)
			}
		}
	})

	// 12b. Goexit inside suspended panic defer
	t.Run("goexit_in_suspended_panic_defer", func(t *testing.T) {
		for _, delay := range []bool{false, true} {
			var mu sync.Mutex
			var log []string
			var escaped any
			runWithGateMode(func(gate chan struct{}) {
				defer func() {
					escaped = recover()
					mu.Lock()
					log = append(log, "Parent")
					mu.Unlock()
				}()
				advGoexitInPanicDefer(gate, &log, &mu)
			}, 2, delay)
			if escaped != nil {
				t.Fatalf("delay=%v: Goexit inside panic defer resurrected outer panic: %v", delay, escaped)
			}
			assertStringsEqual(t, fmt.Sprintf("goexit_in_panic(delay=%v)", delay), log, []string{"D1-goexit", "D0", "Parent"})
		}
	})

	// 13. runtime.Callers & debug.Stack internal frame filtering
	t.Run("callers_and_stack_filter_internal_frames", func(t *testing.T) {
		// Inside resumed panic defer:
		runWithGate(func(gate chan struct{}) {
			defer func() {
				<-gate
				_ = recover()
				checkNoInternalCoroDeferFrames(t, "resumed-panic-defer")
			}()
			defer func() {
				<-gate
			}()
			panic("trace-check")
		}, 2)

		// Inside resumed Goexit defer:
		runWithGate(func(gate chan struct{}) {
			defer func() {
				<-gate
				checkNoInternalCoroDeferFrames(t, "resumed-goexit-defer")
			}()
			defer func() {
				<-gate
			}()
			runtime.Goexit()
		}, 2)
	})
}

// --- 10 & 11. unc & gounc: uncaught panic & uncaught panic inside suspended Goexit defer ---

func TestCoroDeferUnwindUncaughtHelper(t *testing.T) {
	mode := os.Getenv("LLGO_ADV_UNCAUGHT_MODE")
	if mode == "" {
		return
	}
	gate := make(chan struct{})
	go func() {
		time.Sleep(time.Millisecond)
		gate <- struct{}{}
		time.Sleep(time.Millisecond)
		gate <- struct{}{}
	}()
	switch mode {
	case "unc":
		defer func() {
			<-gate
			fmt.Fprintln(os.Stderr, "UNC_D0_RAN")
		}()
		defer func() {
			<-gate
			fmt.Fprintln(os.Stderr, "UNC_D1_RAN")
		}()
		panic("uncaught-boom")
	case "gounc":
		go func() {
			defer func() {
				<-gate
				fmt.Fprintln(os.Stderr, "GOUNC_D0_RAN")
			}()
			defer func() {
				<-gate
				fmt.Fprintln(os.Stderr, "GOUNC_D1_PANIC")
				panic("goexit-uncaught-boom")
			}()
			runtime.Goexit()
		}()
		select {}
	}
}

func TestCoroDeferUnwindUncaughtSubprocess(t *testing.T) {
	for _, tc := range []struct {
		mode   string
		expect []string
	}{
		{"unc", []string{"UNC_D1_RAN", "UNC_D0_RAN", "panic: uncaught-boom"}},
		{"gounc", []string{"GOUNC_D1_PANIC", "GOUNC_D0_RAN", "panic: goexit-uncaught-boom"}},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			cmd := exec.Command(os.Args[0], "-test.run=^TestCoroDeferUnwindUncaughtHelper$")
			cmd.Env = append(os.Environ(), "LLGO_ADV_UNCAUGHT_MODE="+tc.mode)
			out, err := cmd.CombinedOutput()
			if err == nil {
				t.Fatalf("mode=%s expected non-zero exit, got nil:\n%s", tc.mode, string(out))
			}
			s := string(out)
			for _, want := range tc.expect {
				if !strings.Contains(s, want) {
					t.Fatalf("mode=%s output missing %q:\n%s", tc.mode, want, s)
				}
			}
			for _, bad := range []string{"runtime.panicDeferResume", "runtime.goexitDeferResume", "runtime.ehDrivePanicDeferChild"} {
				if strings.Contains(s, bad) {
					t.Fatalf("mode=%s uncaught traceback leaked internal frame %q:\n%s", tc.mode, bad, s)
				}
			}
		})
	}
}
