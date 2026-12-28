package coro

import (
	"math"
	"runtime"
	"runtime/debug"
	"sync"
	"testing"
	"unsafe"
)

type lockedCounter struct {
	mu sync.Mutex
	rw sync.RWMutex
	v  int64
}

//go:noinline
func (c *lockedCounter) incDirect(delta int64) int64 {
	c.mu.Lock()
	c.v += delta
	out := c.v
	c.mu.Unlock()
	return out
}

//go:noinline
func (c *lockedCounter) incDefer(delta int64) int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.v += delta
	return c.v
}

//go:noinline
func (c *lockedCounter) readRLock() int64 {
	c.rw.RLock()
	out := c.v
	c.rw.RUnlock()
	return out
}

func TestUncontendedMutexZeroHeapAlloc(t *testing.T) {
	var c lockedCounter
	var sink int64
	if allocs := testing.AllocsPerRun(200, func() {
		sink += c.incDirect(1)
		sink += c.incDefer(2)
		sink += c.readRLock()
	}); allocs != 0 {
		t.Fatalf("uncontended Mutex/RWMutex callers allocated %.1f times/run, want 0", allocs)
	}
	if sink == 0 || c.v == 0 {
		t.Fatalf("unexpected zero counter sink=%d v=%d", sink, c.v)
	}
}

type rematPayload struct {
	a int64
	b int64
	c int64
	s string
	p *int64
}

//go:noinline
func compressedFrameSuspendKernel(
	mu *sync.Mutex,
	ch chan int64,
	rec *rematPayload,
	sl []int64,
	seedI64 int64,
	seedF64 float64,
	flag bool,
	tag uint8,
) (int64, uint64, string) {
	// Multiple field pointers off rec (Phase-1 address-chain base consolidation).
	pa := &rec.a
	pb := &rec.b
	pc := &rec.c

	// Single-store local alloca across suspend.
	localVal := seedI64 * 3

	// Site 1: contended mutex lock (rec, pa/pb/pc, sl, localVal, seedI64, flag live).
	mu.Lock()
	v1 := *pa + *pb + *pc + localVal + sl[0] + int64(cap(sl))
	if flag {
		v1 += seedI64
	}
	mu.Unlock()

	// Disjoint float64 + uint8 live ONLY across site 2 (tests cross-type scalar
	// coloring bit-exactness with earlier int64/bool slots).
	fBits := math.Float64frombits(math.Float64bits(seedF64))
	uTag := tag ^ 0x5a

	// Site 2: blocking channel receive while GC runs concurrently.
	got := <-ch
	v2 := v1 + got + int64(uTag) + *rec.p + int64(len(rec.s))
	return v2, math.Float64bits(fBits), rec.s
}

//go:noinline
func tailCalleeMutate(p *int64, ch chan int64) int64 {
	v := <-ch
	*p += v
	return *p * 2
}

//go:noinline
func tailWrapperWithLocalAddr(init int64, ch chan int64) int64 {
	local := init + 11
	return tailCalleeMutate(&local, ch)
}

//go:noinline
//go:uintptrescapes
func uintptrEscapesAcrossSuspend(raw uintptr, ch chan int64) int64 {
	p := (*int64)(unsafe.Pointer(raw))
	v := <-ch
	runtime.GC()
	return *p + v
}

//go:noinline
func multiReturnDeferUnlock(mu *sync.Mutex, ch chan int64, branch int) (int64, bool) {
	mu.Lock()
	defer mu.Unlock()
	v := <-ch
	if branch == 0 {
		return v + 1, false
	}
	if branch == 1 {
		return v + 2, true
	}
	return v + 3, v%2 == 0
}

func TestContendedMutexAndCompressedFrameGCStress(t *testing.T) {
	origProcs := runtime.GOMAXPROCS(4)
	defer runtime.GOMAXPROCS(origProcs)
	prevGC := debug.SetGCPercent(10)
	defer debug.SetGCPercent(prevGC)

	var mu sync.Mutex
	const workers = 8
	const iters = 16

	// Hold mu initially to force real contention and coroutine suspension inside
	// compressedFrameSuspendKernel and multiReturnDeferUnlock.
	mu.Lock()
	var wg sync.WaitGroup
	errCh := make(chan string, workers*4)

	negZero := math.Copysign(0, -1)
	wantBits := math.Float64bits(negZero)

	for w := range workers {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			var sendWG sync.WaitGroup
			defer sendWG.Wait()
			for it := range iters {
				heapInt := new(int64)
				*heapInt = int64(id*100 + it + 7)
				rec := &rematPayload{
					a: int64(id + 1),
					b: int64(it + 2),
					c: 13,
					s: string([]byte{'k', byte('a' + (id+it)%26), 'z'}),
					p: heapInt,
				}
				sl := make([]int64, 3, 7)
				sl[0] = int64(id + it)

				ch := make(chan int64)
				sendWG.Add(1)
				go func(val int64) {
					defer sendWG.Done()
					runtime.Gosched()
					runtime.GC()
					ch <- val
				}(int64(it + 5))

				gotSum, gotBits, gotStr := compressedFrameSuspendKernel(
					&mu, ch, rec, sl, int64(id+3), negZero, it%2 == 0, uint8(id+it),
				)
				wantV1 := rec.a + rec.b + rec.c + int64(id+3)*3 + sl[0] + int64(cap(sl))
				if it%2 == 0 {
					wantV1 += int64(id + 3)
				}
				wantSum := wantV1 + int64(it+5) + int64(uint8(id+it)^0x5a) + *heapInt + int64(len(rec.s))
				if gotSum != wantSum || gotBits != wantBits || gotStr != rec.s {
					errCh <- "compressedFrameSuspendKernel mismatch"
					return
				}

				// Tail-suspend passthrough with stack local address.
				chTail := make(chan int64)
				sendWG.Add(1)
				go func(v int64) {
					defer sendWG.Done()
					runtime.Gosched()
					runtime.GC()
					chTail <- v
				}(int64(it + 9))
				if gotTail, wantTail := tailWrapperWithLocalAddr(int64(id), chTail), (int64(id)+11+int64(it+9))*2; gotTail != wantTail {
					errCh <- "tailWrapperWithLocalAddr mismatch"
					return
				}

				// Multi-return defer mu.Unlock() merged return blocks.
				chDef := make(chan int64)
				sendWG.Add(1)
				go func(v int64) {
					defer sendWG.Done()
					runtime.Gosched()
					chDef <- v
				}(int64(id + it))
				dv, dok := multiReturnDeferUnlock(&mu, chDef, it%3)
				wantDV := int64(id+it) + int64(it%3) + 1
				wantDOK := (it%3 == 1) || (it%3 == 2 && (id+it)%2 == 0)
				if dv != wantDV || dok != wantDOK {
					errCh <- "multiReturnDeferUnlock mismatch"
					return
				}
			}
		}(w)
	}

	// Force GC while goroutines are parked waiting on mu, then release mu.
	runtime.Gosched()
	runtime.GC()
	mu.Unlock()
	wg.Wait()
	close(errCh)
	for msg := range errCh {
		t.Fatal(msg)
	}

	// Verify //go:uintptrescapes keeps the pointed-to object alive across suspend + GC.
	target := new(int64)
	*target = 0x12345678
	chU := make(chan int64)
	var uWG sync.WaitGroup
	uWG.Add(1)
	go func() {
		defer uWG.Done()
		runtime.Gosched()
		runtime.GC()
		chU <- 42
	}()
	if got := uintptrEscapesAcrossSuspend(uintptr(unsafe.Pointer(target)), chU); got != 0x12345678+42 {
		t.Fatalf("uintptrEscapesAcrossSuspend = %d, want %d", got, int64(0x12345678+42))
	}
	uWG.Wait()
	runtime.KeepAlive(target)
}
