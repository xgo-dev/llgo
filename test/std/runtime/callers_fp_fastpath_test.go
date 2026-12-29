package runtime_test

import (
	"iter"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
)

//go:noinline
func fpBenchSink(x int) int {
	runtime.KeepAlive(x)
	return x + 1
}

//go:noinline
func fpShallowL5(pcs []uintptr) int {
	n := runtime.Callers(2, pcs)
	return fpBenchSink(n) - 1
}

//go:noinline
func fpShallowL4(pcs []uintptr) int { return fpBenchSink(fpShallowL5(pcs)) - 1 }

//go:noinline
func fpShallowL3(pcs []uintptr) int { return fpBenchSink(fpShallowL4(pcs)) - 1 }

//go:noinline
func fpShallowL2(pcs []uintptr) int { return fpBenchSink(fpShallowL3(pcs)) - 1 }

//go:noinline
func fpShallowL1(pcs []uintptr) int { return fpBenchSink(fpShallowL2(pcs)) - 1 }

//go:noinline
func fpHelperInner(tb testing.TB) {
	tb.Helper()
}

//go:noinline
func fpHelperL4(tb testing.TB) int { fpHelperInner(tb); return fpBenchSink(4) }

//go:noinline
func fpHelperL3(tb testing.TB) int { return fpBenchSink(fpHelperL4(tb)) }

//go:noinline
func fpHelperL2(tb testing.TB) int { return fpBenchSink(fpHelperL3(tb)) }

//go:noinline
func fpHelperL1(tb testing.TB) int { return fpBenchSink(fpHelperL2(tb)) }

//go:noinline
func fpRecurseCallers(depth int, pcs []uintptr) int {
	if depth <= 0 {
		n := runtime.Callers(0, pcs)
		return fpBenchSink(n) - 1
	}
	n := fpRecurseCallers(depth-1, pcs)
	return fpBenchSink(n) - 1
}

//go:noinline
func fpRecurseBench(depth int, b *testing.B, pcs []uintptr) int {
	if depth > 0 {
		n := fpRecurseBench(depth-1, b, pcs)
		return fpBenchSink(n) - 1
	}
	b.ReportAllocs()
	b.ResetTimer()
	var total int
	for i := 0; i < b.N; i++ {
		total += runtime.Callers(0, pcs)
	}
	b.StopTimer()
	return fpBenchSink(total)
}

//go:noinline
func fpIterPullConsumerMarker(next func() (int, bool)) (int, bool) {
	v, ok := next()
	fpBenchSink(v)
	return v, ok
}

//go:noinline
func fpIterPullProducer(prodN *int, prodNames *[]string) iter.Seq[int] {
	return func(yield func(int) bool) {
		var pcs [32]uintptr
		*prodN = runtime.Callers(1, pcs[:])
		*prodNames = resolveFrameNames(pcs[:*prodN])
		yield(1)
	}
}

func resolveFrameNames(pcs []uintptr) []string {
	frames := runtime.CallersFrames(pcs)
	var names []string
	for {
		fr, more := frames.Next()
		names = append(names, fr.Function)
		if !more {
			break
		}
	}
	return names
}

func TestCallersFPFastPathAccuracyAndFallbacks(t *testing.T) {
	t.Run("ShallowFramesAndZeroAlloc", func(t *testing.T) {
		var pcs [16]uintptr
		n := fpShallowL1(pcs[:])
		if n < 5 {
			t.Fatalf("fpShallowL1 captured %d frames, want >= 5", n)
		}
		names := resolveFrameNames(pcs[:n])
		wantPrefix := []string{
			"fpShallowL4",
			"fpShallowL3",
			"fpShallowL2",
			"fpShallowL1",
		}
		for i, want := range wantPrefix {
			if i >= len(names) || !strings.HasSuffix(names[i], "."+want) {
				t.Fatalf("frame[%d] = %q, want suffix %q (all=%v)", i, names[i], "."+want, names)
			}
		}

		// Verify runtime.Caller(0) returns accurate file and line.
		pc, file, line, ok := runtime.Caller(0)
		if !ok || pc == 0 || !strings.HasSuffix(file, "callers_fp_fastpath_test.go") || line <= 0 {
			t.Fatalf("Caller(0) = (%#x, %q, %d, %v), want callers_fp_fastpath_test.go with line > 0", pc, file, line, ok)
		}

		// Verify 0 allocs/op on warmed shallow Callers path.
		var small [8]uintptr
		_ = fpShallowL1(small[:])
		allocs := testing.AllocsPerRun(50, func() {
			if got := fpShallowL1(small[:]); got == 0 {
				t.Fatal("Callers returned 0")
			}
		})
		if allocs != 0 {
			t.Fatalf("shallow Callers allocated %.1f times/run, want 0", allocs)
		}
	})

	t.Run("ConcurrentCacheStress", func(t *testing.T) {
		prev := runtime.GOMAXPROCS(4)
		defer runtime.GOMAXPROCS(prev)
		var wg sync.WaitGroup
		errCh := make(chan string, 8)
		for range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				var pcs [16]uintptr
				for range 256 {
					n := fpShallowL1(pcs[:])
					if n < 4 {
						errCh <- "concurrent Callers returned < 4 frames"
						return
					}
					fn := runtime.FuncForPC(pcs[0] - 1)
					if fn == nil || !strings.HasSuffix(fn.Name(), ".fpShallowL4") {
						errCh <- "concurrent Callers frame[0] mismatch"
						return
					}
				}
			}()
		}
		wg.Wait()
		select {
		case msg := <-errCh:
			t.Fatal(msg)
		default:
		}
	})

	t.Run("Deep4000FramesMainAndWorkerG", func(t *testing.T) {
		const depth = 4000
		checkDeep := func(label string) {
			pcs := make([]uintptr, depth+64)
			n := fpRecurseCallers(depth, pcs)
			if n < depth+2 {
				t.Fatalf("%s: captured %d frames, want >= %d", label, n, depth+2)
			}
			// Verify innermost, midpoint, and outermost recursive frames resolve cleanly.
			for _, idx := range []int{2, depth / 2, depth} {
				fn := runtime.FuncForPC(pcs[idx] - 1)
				if fn == nil || !strings.HasSuffix(fn.Name(), ".fpRecurseCallers") {
					gotName := "<nil>"
					if fn != nil {
						gotName = fn.Name()
					}
					t.Fatalf("%s: frame[%d] = %q, want *.fpRecurseCallers", label, idx, gotName)
				}
			}
		}

		checkDeep("test-goroutine")

		prev := runtime.GOMAXPROCS(4)
		defer runtime.GOMAXPROCS(prev)
		errCh := make(chan string, 1)
		go func() {
			pcs := make([]uintptr, depth+64)
			n := fpRecurseCallers(depth, pcs)
			if n < depth+2 {
				errCh <- "worker goroutine captured too few frames"
				return
			}
			fn := runtime.FuncForPC(pcs[depth] - 1)
			if fn == nil || !strings.HasSuffix(fn.Name(), ".fpRecurseCallers") {
				errCh <- "worker goroutine recursive frame mismatch"
				return
			}
			errCh <- ""
		}()
		if msg := <-errCh; msg != "" {
			t.Fatal(msg)
		}
	})

	t.Run("ReflectMakeFuncFallback", func(t *testing.T) {
		fnType := reflect.TypeOf((func() int)(nil))
		var captured []string
		mv := reflect.MakeFunc(fnType, func(args []reflect.Value) []reflect.Value {
			var pcs [32]uintptr
			n := runtime.Callers(1, pcs[:])
			captured = resolveFrameNames(pcs[:n])
			return []reflect.Value{reflect.ValueOf(n)}
		})
		n := mv.Interface().(func() int)()
		if n < 3 {
			t.Fatalf("MakeFunc Callers returned %d frames, want >= 3 (%v)", n, captured)
		}
		foundCaller := false
		for _, name := range captured {
			if strings.Contains(name, "TestCallersFPFastPathAccuracyAndFallbacks") {
				foundCaller = true
				break
			}
		}
		if !foundCaller {
			t.Fatalf("MakeFunc Callers lost outer test frame: %v", captured)
		}
	})

	t.Run("IterPullBoundary", func(t *testing.T) {
		var prodN int
		var prodNames []string
		next, stop := iter.Pull(fpIterPullProducer(&prodN, &prodNames))
		defer stop()
		v, ok := fpIterPullConsumerMarker(next)
		if !ok || v != 1 {
			t.Fatalf("iter.Pull next = (%d,%v), want (1,true)", v, ok)
		}
		if prodN == 0 {
			t.Fatalf("iter.Pull producer captured 0 frames")
		}
		for _, name := range prodNames {
			if strings.Contains(name, "fpIterPullConsumerMarker") ||
				strings.Contains(name, "TestCallersFPFastPathAccuracyAndFallbacks") {
				t.Fatalf("iter.Pull producer leaked consumer frame: %v", prodNames)
			}
		}
	})

	t.Run("ActivePanicDeferSplicing", func(t *testing.T) {
		var panicNames []string
		func() {
			defer func() {
				var pcs [32]uintptr
				n := runtime.Callers(1, pcs[:])
				panicNames = resolveFrameNames(pcs[:n])
				_ = recover()
			}()
			panic("fp-fastpath-panic-check")
		}()
		foundTest := false
		for _, name := range panicNames {
			if strings.Contains(name, "TestCallersFPFastPathAccuracyAndFallbacks") {
				foundTest = true
				break
			}
		}
		if !foundTest {
			t.Fatalf("active panic Callers missing panicking test frame: %v", panicNames)
		}
	})
}

func BenchmarkCallersShallow_Helper(b *testing.B) {
	var pcs [1]uintptr
	_ = fpShallowL1(pcs[:])
	b.ReportAllocs()
	b.ResetTimer()
	var sum int
	for i := 0; i < b.N; i++ {
		sum += fpShallowL1(pcs[:])
	}
	b.StopTimer()
	fpBenchSink(sum)
}

func BenchmarkTestingTHelper(b *testing.B) {
	_ = fpHelperL1(b)
	b.ReportAllocs()
	b.ResetTimer()
	var sum int
	for i := 0; i < b.N; i++ {
		sum += fpHelperL1(b)
	}
	b.StopTimer()
	fpBenchSink(sum)
}

func BenchmarkCaller0(b *testing.B) {
	_, _, _, _ = runtime.Caller(0)
	b.ReportAllocs()
	b.ResetTimer()
	var sum int
	for i := 0; i < b.N; i++ {
		pc, _, line, ok := runtime.Caller(0)
		if ok {
			sum += int(pc) + line
		}
	}
	b.StopTimer()
	fpBenchSink(sum)
}

func BenchmarkCallersDeep_4000(b *testing.B) {
	const depth = 4000
	pcs := make([]uintptr, depth+64)
	_ = fpRecurseBench(depth, b, pcs)
}
