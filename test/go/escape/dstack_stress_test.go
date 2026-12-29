package escape_test

import (
	"iter"
	"runtime"
	"runtime/debug"
	"sync"
	"testing"
)

type dstackPair struct {
	a int64
	b int64
}

type dstackPtrNode struct {
	tag int64
	ptr *int64
	str string
}

type dstackValuer interface {
	Val() int64
}

type dstackBoxed struct {
	x int64
	y int64
}

func (b dstackBoxed) Val() int64 { return b.x + b.y }

//go:noinline
func dstackYieldOnce() {
	runtime.Gosched()
}

//go:noinline
func dstackConsumePtr(p *dstackPair) int64 {
	dstackYieldOnce()
	return p.a + p.b
}

//go:noinline
func dstackConsumeSlice(s []int64) int64 {
	dstackYieldOnce()
	var sum int64
	for _, v := range s {
		sum += v
	}
	return sum
}

//go:noinline
func dstackConsumeIface(v any) int64 {
	dstackYieldOnce()
	return v.(dstackBoxed).Val()
}

//go:noinline
func dstackConsumeFunc(f func(int64) int64, x int64) int64 {
	dstackYieldOnce()
	return f(x)
}

//go:noinline
func dstackCrossSuspendLocal(x int64) int64 {
	p := &dstackPair{a: x, b: x + 1}
	v1 := dstackConsumePtr(p)
	p.a += 3
	return v1 + p.a
}

//go:noinline
func dstackCrossSuspendSlice(x int64) int64 {
	buf := make([]int64, 8)
	buf[0] = x
	buf[7] = x * 2
	return dstackConsumeSlice(buf)
}

//go:noinline
func dstackCrossSuspendIface(x int64) int64 {
	var v any = dstackBoxed{x: x, y: x + 5}
	return dstackConsumeIface(v)
}

//go:noinline
func dstackCrossSuspendClosure(x int64) int64 {
	bias := x + 7
	fn := func(v int64) int64 { return v + bias }
	return dstackConsumeFunc(fn, x)
}

func TestDStackZeroHeapAllocsAcrossSuspend(t *testing.T) {
	// Warm up dstack chunk lazily on the current goroutine before measuring.
	if got := dstackCrossSuspendLocal(10); got != 34 {
		t.Fatalf("dstackCrossSuspendLocal(10) = %d, want 34", got)
	}
	if got := dstackCrossSuspendSlice(10); got != 30 {
		t.Fatalf("dstackCrossSuspendSlice(10) = %d, want 30", got)
	}
	if got := dstackCrossSuspendIface(10); got != 25 {
		t.Fatalf("dstackCrossSuspendIface(10) = %d, want 25", got)
	}
	if got := dstackCrossSuspendClosure(10); got != 27 {
		t.Fatalf("dstackCrossSuspendClosure(10) = %d, want 27", got)
	}

	// Verify 0 heap allocs/op on llgo (and Go 1.27 where stack handles them).
	for _, tc := range []struct {
		name string
		fn   func()
	}{
		{"local_struct", func() { _ = dstackCrossSuspendLocal(42) }},
		{"const_slice", func() { _ = dstackCrossSuspendSlice(42) }},
		{"iface_box", func() { _ = dstackCrossSuspendIface(42) }},
		{"closure", func() { _ = dstackCrossSuspendClosure(42) }},
	} {
		allocs := testing.AllocsPerRun(100, tc.fn)
		if allocs != 0 {
			t.Errorf("%s: got %.1f allocs/op across suspend, want 0", tc.name, allocs)
		}
	}
}

//go:noinline
func dstackHeapInt(v int64) *int64 {
	p := new(int64)
	*p = v
	return p
}

//go:noinline
func dstackMakeStr(v int64) string {
	b := make([]byte, 24)
	for i := range b {
		b[i] = byte('a' + (int(v)+i)%26)
	}
	return string(b)
}

//go:noinline
func dstackGCPtrWorker(ch <-chan int64, id int64) int64 {
	node := &dstackPtrNode{
		tag: id,
		ptr: dstackHeapInt(id * 13),
		str: dstackMakeStr(id),
	}
	ptrs := make([]*int64, 4)
	for i := range ptrs {
		ptrs[i] = dstackHeapInt(id*100 + int64(i))
	}
	// Suspend on channel while GC churn runs on other goroutines.
	delta := <-ch
	runtime.GC()
	sum := node.tag + *node.ptr + int64(len(node.str)) + delta
	for _, p := range ptrs {
		sum += *p
	}
	return sum
}

func TestDStackGOGC1PointerLivenessStress(t *testing.T) {
	old := debug.SetGCPercent(1)
	defer debug.SetGCPercent(old)

	const nWorkers = 32
	const nRounds = 8
	var wg sync.WaitGroup
	errs := make(chan string, nWorkers*nRounds)

	// Background concurrent GC churn goroutine.
	stopChurn := make(chan struct{})
	var churnWG sync.WaitGroup
	churnWG.Add(1)
	go func() {
		defer churnWG.Done()
		for {
			select {
			case <-stopChurn:
				return
			default:
				garbage := make([]*int64, 64)
				for i := range garbage {
					garbage[i] = dstackHeapInt(int64(i))
				}
				runtime.Gosched()
			}
		}
	}()

	for r := 0; r < nRounds; r++ {
		chs := make([]chan int64, nWorkers)
		for w := 0; w < nWorkers; w++ {
			chs[w] = make(chan int64)
			id := int64(r*nWorkers + w + 1)
			wg.Add(1)
			go func(ch chan int64, id int64) {
				defer wg.Done()
				got := dstackGCPtrWorker(ch, id)
				want := id + id*13 + 24 + (id + 7) + (id*100)*4 + 6
				if got != want {
					errs <- "mismatch in dstackGCPtrWorker"
				}
			}(chs[w], id)
		}
		runtime.GC()
		for w := 0; w < nWorkers; w++ {
			id := int64(r*nWorkers + w + 1)
			chs[w] <- id + 7
		}
		wg.Wait()
	}

	close(stopChurn)
	churnWG.Wait()
	close(errs)
	for msg := range errs {
		t.Fatal(msg)
	}
}

//go:noinline
func dstackDeepRecurse(depth int, ch <-chan int64) int64 {
	// 256B local array crosses chunk boundaries (> 16 KiB) at depth >= 80.
	var buf [32]int64
	buf[0] = int64(depth)
	buf[31] = int64(depth * 2)
	if depth == 0 {
		return <-ch
	}
	s := buf[:]
	dstackYieldOnce()
	sub := dstackDeepRecurse(depth-1, ch)
	return sub + s[0] + s[31]
}

func TestDStackMultiChunkRecursion(t *testing.T) {
	ch := make(chan int64, 1)
	ch <- 5
	const depth = 120
	got := dstackDeepRecurse(depth, ch)
	// sum_{k=1..depth} (k + 2k) + 5 = 3 * depth*(depth+1)/2 + 5
	want := int64(3*depth*(depth+1)/2 + 5)
	if got != want {
		t.Fatalf("dstackDeepRecurse(%d) = %d, want %d", depth, got, want)
	}
}

//go:noinline
func dstackLoopZeroCheck(n int) int64 {
	var total int64
	for i := 0; i < n; i++ {
		var p dstackPair
		if i%2 == 0 {
			p.a = 10
		}
		total += dstackConsumePtr(&p)
	}
	return total
}

func TestDStackLoopReentryZeroing(t *testing.T) {
	// On odd iterations p.a must be freshly zeroed (0, not stale 10).
	if got := dstackLoopZeroCheck(10); got != 50 {
		t.Fatalf("dstackLoopZeroCheck(10) = %d, want 50", got)
	}
}

//go:noinline
func dstackPanicNoDefer(x int64, doPanic bool) int64 {
	p := &dstackPair{a: x, b: x + 1}
	dstackYieldOnce()
	if doPanic {
		panic("dstack-nodefer-boom")
	}
	return p.a + p.b
}

//go:noinline
func dstackPanicWithSuspendedDeferVoid(ch <-chan int64, out *int64) {
	p := &dstackPair{a: 11, b: 22}
	defer func() {
		if r := recover(); r != nil {
			delta := <-ch
			*out = p.a + p.b + delta
		}
	}()
	dstackYieldOnce()
	panic("dstack-void-recover")
}

//go:noinline
func dstackPanicWithSuspendedDeferNamed(ch <-chan int64) (res int64) {
	p := &dstackPair{a: 100, b: 200}
	res = 7
	defer func() {
		if r := recover(); r != nil {
			delta := <-ch
			res += p.a + p.b + delta
		}
	}()
	dstackYieldOnce()
	panic("dstack-named-recover")
}

func TestDStackPanicRecoverAndSuspendedDefers(t *testing.T) {
	// 1. Panic unwinding through defer-free dstack frame into outer recover.
	for i := 0; i < 64; i++ {
		var caught any
		func() {
			defer func() { caught = recover() }()
			_ = dstackPanicNoDefer(int64(i), true)
		}()
		if caught != "dstack-nodefer-boom" {
			t.Fatalf("iter %d: caught=%v, want dstack-nodefer-boom", i, caught)
		}
	}

	// 2. Void function with post-recover suspended defer.
	ch1 := make(chan int64)
	var out1 int64
	done1 := make(chan struct{})
	go func() {
		defer close(done1)
		dstackPanicWithSuspendedDeferVoid(ch1, &out1)
	}()
	ch1 <- 9
	<-done1
	if out1 != 42 {
		t.Fatalf("void suspended defer recover = %d, want 42", out1)
	}

	// 3. Named-return function with post-recover suspended defer.
	ch2 := make(chan int64)
	var out2 int64
	done2 := make(chan struct{})
	go func() {
		defer close(done2)
		out2 = dstackPanicWithSuspendedDeferNamed(ch2)
	}()
	ch2 <- 5
	<-done2
	if out2 != 312 {
		t.Fatalf("named suspended defer recover = %d, want 312", out2)
	}
}

func TestDStackGoexitAndIterPull(t *testing.T) {
	// 1. Goexit while owning active dstack frames.
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func(v int64) {
			defer wg.Done()
			p := &dstackPair{a: v, b: v + 1}
			dstackYieldOnce()
			if p.a+p.b >= 0 {
				runtime.Goexit()
			}
		}(int64(i))
	}
	wg.Wait()

	// 2. iter.Pull producer using dstack across yields + early stop.
	seq := func(yield func(int64) bool) {
		p := &dstackPair{a: 1, b: 2}
		for i := int64(0); i < 10; i++ {
			p.a += i
			dstackYieldOnce()
			if !yield(p.a + p.b) {
				return
			}
		}
	}
	next, stop := iter.Pull(seq)
	var sum int64
	for i := 0; i < 4; i++ {
		v, ok := next()
		if !ok {
			t.Fatalf("iter.Pull ended early at %d", i)
		}
		sum += v
	}
	stop()
	// Values: i=0 -> 1+2=3, i=1 -> 2+2=4, i=2 -> 4+2=6, i=3 -> 7+2=9 => sum = 22.
	if sum != 22 {
		t.Fatalf("iter.Pull sum = %d, want 22", sum)
	}
}

var dstackBenchSink int64

func BenchmarkDStackCrossSuspendLocal(b *testing.B) {
	b.ReportAllocs()
	var acc int64
	for i := 0; i < b.N; i++ {
		acc += dstackCrossSuspendLocal(int64(i))
	}
	dstackBenchSink = acc
}

func BenchmarkDStackCrossSuspendSlice(b *testing.B) {
	b.ReportAllocs()
	var acc int64
	for i := 0; i < b.N; i++ {
		acc += dstackCrossSuspendSlice(int64(i))
	}
	dstackBenchSink = acc
}

func BenchmarkDStackCrossSuspendIfaceBox(b *testing.B) {
	b.ReportAllocs()
	var acc int64
	for i := 0; i < b.N; i++ {
		acc += dstackCrossSuspendIface(int64(i))
	}
	dstackBenchSink = acc
}

func BenchmarkDStackCrossSuspendClosure(b *testing.B) {
	b.ReportAllocs()
	var acc int64
	for i := 0; i < b.N; i++ {
		acc += dstackCrossSuspendClosure(int64(i))
	}
	dstackBenchSink = acc
}

type dstackFinTarget [4]int64

//go:noinline
func dstackAliasSlicePair(x []*dstackFinTarget) ([]*dstackFinTarget, []*dstackFinTarget) {
	return x, x
}

//go:noinline
func dstackWaitFin(done <-chan struct{}) bool {
	for i := 0; i < 16; i++ {
		runtime.GC()
		runtime.Gosched()
		select {
		case <-done:
			return true
		default:
		}
	}
	return false
}

//go:noinline
func dstackCallOverflowClosure(f func(int64) int64, x int64) int64 {
	dstackYieldOnce()
	return f(x)
}

func TestDStackDeadObjectFinalizerCollected(t *testing.T) {
	// 1. Array + boxed slice interface packed into dstack across suspend must keep
	// target alive until last use, then allow GC + finalizer before function return.
	t.Run("BoxedSliceArray", func(t *testing.T) {
		const magic = 8675309
		s := [10]*dstackFinTarget{{magic}}
		done := make(chan struct{})
		runtime.SetFinalizer(s[0], func(p *dstackFinTarget) { close(done) })

		var h, _ any = dstackAliasSlicePair(s[:])
		if dstackWaitFin(done) {
			t.Fatal("dstack target GC'd early before last use")
		}
		if h.([]*dstackFinTarget)[0][0] != magic {
			t.Fatal("corrupted target value")
		}
		if !dstackWaitFin(done) {
			t.Fatal("dstack target never GC'd after last use before function return")
		}
	})

	// 2. Two staggered pointer-bearing dstack objects in the same frame: first dies
	// and is collected while second remains live, then second is collected.
	t.Run("StaggeredLifetimes", func(t *testing.T) {
		a := &[2]*dstackFinTarget{{111}}
		b := &[2]*dstackFinTarget{{222}}
		doneA := make(chan struct{})
		doneB := make(chan struct{})
		runtime.SetFinalizer(a[0], func(p *dstackFinTarget) { close(doneA) })
		runtime.SetFinalizer(b[0], func(p *dstackFinTarget) { close(doneB) })

		dstackYieldOnce()
		if a[0][0] != 111 {
			t.Fatal("lost a[0]")
		}
		// a is dead now; b is still live.
		if !dstackWaitFin(doneA) {
			t.Fatal("first dstack object never GC'd after its last use")
		}
		if dstackWaitFin(doneB) {
			t.Fatal("second dstack object GC'd early while still live")
		}
		if b[0][0] != 222 {
			t.Fatal("lost b[0]")
		}
		// b is dead now.
		if !dstackWaitFin(doneB) {
			t.Fatal("second dstack object never GC'd after its last use")
		}
	})

	// 3. Loop-allocated pointer-bearing dstack object must be re-armed on each
	// iteration and collected after last use before the next iteration.
	t.Run("LoopReentry", func(t *testing.T) {
		for iter := int64(1); iter <= 3; iter++ {
			box := &[2]*dstackFinTarget{{iter * 10}}
			done := make(chan struct{})
			runtime.SetFinalizer(box[0], func(p *dstackFinTarget) { close(done) })

			if dstackWaitFin(done) {
				t.Fatalf("iter %d: GC'd early", iter)
			}
			if box[0][0] != iter*10 {
				t.Fatalf("iter %d: got %d, want %d", iter, box[0][0], iter*10)
			}
			if !dstackWaitFin(done) {
				t.Fatalf("iter %d: never GC'd after last use", iter)
			}
		}
	})

	// 4. Cross-suspend closure with integer + interface captures overflowing the 512B
	// dstack frame must fall back cleanly to heap without clobbering captures.
	t.Run("OverflowClosureCaptures", func(t *testing.T) {
		var big [63]int64 // 504B fills dstack frame so trailing closure overflows
		big[0] = 7
		big[62] = 9
		bias := int64(100)
		tag := any(int64(23))
		fn := func(x int64) int64 {
			return x + bias + tag.(int64)
		}
		got := dstackCallOverflowClosure(fn, big[0]+big[62])
		if got != 139 {
			t.Fatalf("overflow closure got %d, want 139", got)
		}
	})
}
