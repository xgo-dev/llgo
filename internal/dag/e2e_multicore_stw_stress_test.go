package dag_test

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/build"
)

// TestE2E_Multicore_STWMutexNetpollAndTimerStress compiles and executes a real
// multi-core (GOMAXPROCS=4) workload combining:
//  1. Concurrent bidirectional OS-pipe netpoll client/server I/O (rtPollOpen /
//     rtPollWait / rtPollReady / rtPollSetDeadline / rtPollClose + coroPoolAlloc
//     / coroFreeFrame / cframePoolLookupSize) with continuous back-to-back
//     runtime.GC() STW cycles and channel/select/mutex traffic, directly
//     stressing the exact tcp_http_4x100 STW/mutex deadlock pattern without
//     requiring loopback TCP sockets in restricted sandboxes.
//  2. Multi-M timer ordering, Stop, and Reset stress across repeated rounds
//     under active worker Ms and concurrent GC cycles.
func TestE2E_Multicore_STWMutexNetpollAndTimerStress(t *testing.T) {
	spec, be := requireNativeToolchain(t)
	drv := newTestDriver(t, be, filepath.Join(t.TempDir(), "cache"))

	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/stwmutexstress\n\ngo 1.24\n")
	writeTestFile(t, modDir, "main.go", `package main

import (
	"fmt"
	"io"
	"os"
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

func nonblockPipe() (*os.File, *os.File, error) {
	var fds [2]int
	if err := syscall.Pipe(fds[:]); err != nil {
		return nil, nil, err
	}
	syscall.CloseOnExec(fds[0])
	syscall.CloseOnExec(fds[1])
	if err := syscall.SetNonblock(fds[0], true); err != nil {
		syscall.Close(fds[0])
		syscall.Close(fds[1])
		return nil, nil, err
	}
	if err := syscall.SetNonblock(fds[1], true); err != nil {
		syscall.Close(fds[0])
		syscall.Close(fds[1])
		return nil, nil, err
	}
	return os.NewFile(uintptr(fds[0]), "|0"), os.NewFile(uintptr(fds[1]), "|1"), nil
}

func runPipeNetpollAndSTWGCStorm() int64 {
	const pairs = 4
	const reqsPerPair = 80

	var stopGC atomic.Bool
	var gcCycles atomic.Int64
	var gcWG sync.WaitGroup

	// Two aggressive STW GC + allocation storm goroutines running back-to-back
	// while non-blocking OS-pipe netpoll + cframe pool + channels hammer
	// runtime mutexes and STW Dekker handshakes.
	for g := 0; g < 2; g++ {
		gcWG.Add(1)
		id := g
		go func() {
			defer gcWG.Done()
			for !stopGC.Load() {
				b := make([]byte, 256)
				b[0] = byte(id)
				runtime.GC()
				gcCycles.Add(1)
				time.Sleep(100 * time.Microsecond)
			}
		}()
	}

	// Concurrent channel/select/cframe churn goroutines contending on
	// rtCFramePoolLock and ch.lock simultaneously with rtPollWait.
	var churnWG sync.WaitGroup
	for k := 0; k < 2; k++ {
		churnWG.Add(1)
		go func() {
			defer churnWG.Done()
			c1 := make(chan int)
			c2 := make(chan int)
			for i := 0; i < 160; i++ {
				v := i + 1
				go func() {
					if v%2 == 0 {
						c1 <- v
					} else {
						c2 <- v
					}
				}()
				select {
				case got := <-c1:
					if got != v {
						panic("c1 mismatch")
					}
				case got := <-c2:
					if got != v {
						panic("c2 mismatch")
					}
				}
			}
		}()
	}

	var ioWG sync.WaitGroup
	var totalBytes atomic.Int64
	for p := 0; p < pairs; p++ {
		c2sR, c2sW, err := nonblockPipe()
		if err != nil {
			panic(fmt.Sprintf("nonblockPipe c2s: %v", err))
		}
		s2cR, s2cW, err := nonblockPipe()
		if err != nil {
			panic(fmt.Sprintf("nonblockPipe s2c: %v", err))
		}
		// SetReadDeadline verifies the OS pipes are registered with netpoll
		// (internal/poll -> runtime.rtPollOpen / rtPollSetDeadline / rtPollWait).
		if derr := c2sR.SetReadDeadline(time.Now().Add(15 * time.Second)); derr != nil {
			panic(fmt.Sprintf("c2sR SetReadDeadline (netpoll inactive?): %v", derr))
		}
		if derr := s2cR.SetReadDeadline(time.Now().Add(15 * time.Second)); derr != nil {
			panic(fmt.Sprintf("s2cR SetReadDeadline (netpoll inactive?): %v", derr))
		}

		// Echo server goroutine parked in rtPollWait on c2sR.
		ioWG.Add(1)
		go func(r, w *os.File) {
			defer ioWG.Done()
			defer r.Close()
			defer w.Close()
			var buf [16]byte
			for {
				if _, rerr := io.ReadFull(r, buf[:]); rerr != nil {
					return
				}
				for j := range buf {
					buf[j] ^= 0x5A
				}
				if _, werr := w.Write(buf[:]); werr != nil {
					return
				}
			}
		}(c2sR, s2cW)

		// Client goroutine writing to c2sW and parking in rtPollWait on s2cR.
		ioWG.Add(1)
		id := p
		go func(r, w *os.File) {
			defer ioWG.Done()
			defer r.Close()
			defer w.Close()
			var req, resp [16]byte
			for round := 0; round < reqsPerPair; round++ {
				for j := range req {
					req[j] = byte(id*31 + round + j)
				}
				if _, werr := w.Write(req[:]); werr != nil {
					panic(fmt.Sprintf("client write: %v", werr))
				}
				if _, rerr := io.ReadFull(r, resp[:]); rerr != nil {
					panic(fmt.Sprintf("client read: %v", rerr))
				}
				for j := range resp {
					if resp[j] != (req[j] ^ 0x5A) {
						panic("echo payload mismatch")
					}
				}
				totalBytes.Add(int64(len(resp)))
			}
		}(s2cR, c2sW)
	}

	ioWG.Wait()
	churnWG.Wait()
	stopGC.Store(true)
	gcWG.Wait()

	if gcCycles.Load() == 0 {
		panic("expected >= 1 GC cycle during netpoll storm")
	}
	return totalBytes.Load()
}

func runMultiMTimerOrderingStress() int {
	// Verify multi-M timer firing, Stop, Reset, non-premature deadlines, and
	// AfterFunc completion while 4 OS threads are active and GC runs concurrently.
	// Note: time.AfterFunc invokes each callback in its own goroutine, so under
	// GOMAXPROCS=4 + concurrent runtime.GC() two timers expiring during a STW/VM
	// pause may acquire mu in either order. Assert exact membership, suppression
	// of the stopped timer, and monotonic non-premature firing deadlines instead
	// of racing callback goroutine lock acquisition order.
	const rounds = 6
	total := 0
	for r := 0; r < rounds; r++ {
		var mu sync.Mutex
		fired := make(map[int]time.Duration, 3)
		done := make(chan struct{}, 3)
		start := time.Now()
		record := func(id int) {
			elapsed := time.Since(start)
			mu.Lock()
			if _, dup := fired[id]; dup {
				mu.Unlock()
				panic(fmt.Sprintf("round %d duplicate timer %d", r, id))
			}
			fired[id] = elapsed
			mu.Unlock()
			done <- struct{}{}
		}

		t3 := time.AfterFunc(45*time.Millisecond, func() { record(3) })
		t1 := time.AfterFunc(15*time.Millisecond, func() { record(1) })
		tStop := time.AfterFunc(500*time.Millisecond, func() { record(99) })
		t2 := time.AfterFunc(500*time.Millisecond, func() { record(2) })
		if !tStop.Stop() {
			panic("expected active timer Stop to return true")
		}
		if tStop.Stop() {
			panic("expected second Stop to return false")
		}
		resetAt := time.Since(start)
		if !t2.Reset(30 * time.Millisecond) {
			panic("expected active timer Reset to return true")
		}
		runtime.GC()

		for i := 0; i < 3; i++ {
			<-done
		}
		_ = t1
		_ = t3
		if len(fired) != 3 {
			panic(fmt.Sprintf("round %d unexpected fired count: %v", r, fired))
		}
		if _, stopped := fired[99]; stopped {
			panic(fmt.Sprintf("round %d stopped timer 99 fired", r))
		}
		d1, ok1 := fired[1]
		d2, ok2 := fired[2]
		d3, ok3 := fired[3]
		if !ok1 || !ok2 || !ok3 {
			panic(fmt.Sprintf("round %d missing timer id: %v", r, fired))
		}
		if d1 < 10*time.Millisecond {
			panic(fmt.Sprintf("round %d timer 1 fired prematurely: %v", r, d1))
		}
		if d2 < resetAt+25*time.Millisecond {
			panic(fmt.Sprintf("round %d reset timer 2 fired prematurely: %v (resetAt=%v)", r, d2, resetAt))
		}
		if d3 < 40*time.Millisecond {
			panic(fmt.Sprintf("round %d timer 3 fired prematurely: %v", r, d3))
		}
		total += len(fired)
	}
	return total
}

func main() {
	if runtime.GOMAXPROCS(0) != 4 {
		panic(fmt.Sprintf("expected GOMAXPROCS=4, got %d", runtime.GOMAXPROCS(0)))
	}
	bytes := runPipeNetpollAndSTWGCStorm()
	timers := runMultiMTimerOrderingStress()
	fmt.Printf("PASS stw_mutex_netpoll_timer bytes=%d timers=%d\n", bytes, timers)
}
`)

	binPath := filepath.Join(t.TempDir(), "stwmutexstress")
	if _, err := drv.Build(context.Background(), build.Config{
		Dir:        modDir,
		OutputPath: binPath,
		Target:     spec,
		OptLevel:   build.OptO2,
		GCProfile:  "precise",
		CoroMode:   "stackless",
	}, "."); err != nil {
		t.Fatalf("llgo build stwmutexstress: %v", err)
	}

	const want = "PASS stw_mutex_netpoll_timer bytes=5120 timers=18"
	for run := 0; run < 3; run++ {
		got := strings.TrimSpace(string(runMulticoreBinaryWithEnv(t, binPath, "GOMAXPROCS=4")))
		if got != want {
			t.Fatalf("run %d output mismatch:\ngot:  %q\nwant: %q", run, got, want)
		}
	}
}

// TestE2E_Multicore_CoroswitchGCRootsAndFinalizerLockStress validates two P0
// runtime fixes under real GOMAXPROCS=4 execution with aggressive STW GC:
//  1. coroswitch (iter.Pull) anchors the caller's live shadow stack on
//     (*g)(prevG).gcFrame so caller heap objects survive GC triggered inside
//     the producer coroutine and by concurrent worker Ms.
//  2. SetFinalizer and runtime.AddCleanup hold gcHeapLock around gcFindObject
//     while other Ms concurrently grow the span directory (gcEnsureSpanIdxCap).
func TestE2E_Multicore_CoroswitchGCRootsAndFinalizerLockStress(t *testing.T) {
	spec, be := requireNativeToolchain(t)
	drv := newTestDriver(t, be, filepath.Join(t.TempDir(), "cache"))

	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/corofinstress\n\ngo 1.24\n")
	writeTestFile(t, modDir, "main.go", `package main

import (
	"fmt"
	"iter"
	"runtime"
	"sync"
	"sync/atomic"
)

type sentinelNode struct {
	tag   uint64
	magic uint64
	buf   [16]uint64
	next  *sentinelNode
}

func makeSentinel(id uint64) *sentinelNode {
	n := &sentinelNode{tag: id, magic: 0x5a5a5a5a00000000 ^ id}
	for i := range n.buf {
		n.buf[i] = id*31 + uint64(i)
	}
	return n
}

func verifySentinel(n *sentinelNode, id uint64) {
	if n == nil || n.tag != id || n.magic != (0x5a5a5a5a00000000^id) {
		panic(fmt.Sprintf("corrupted caller heap object across coroswitch: id=%d got=%+v", id, n))
	}
	for i := range n.buf {
		if n.buf[i] != id*31+uint64(i) {
			panic(fmt.Sprintf("corrupted payload word %d for id=%d", i, id))
		}
	}
}

func runCoroswitchGCRootsStress() int {
	// Producer triggers GC and allocates fresh objects on every single yield,
	// immediately overwriting any swept/unrooted memory from the caller's stack.
	seq := func(yield func(int) bool) {
		for i := 0; i < 120; i++ {
			for g := 0; g < 8; g++ {
				_ = make([]uint64, 64)
			}
			runtime.GC()
			if !yield(i) {
				return
			}
		}
	}

	next, stop := iter.Pull(seq)
	defer stop()

	// Caller holds newly allocated heap pointers ONLY in local variables
	// across every coroswitch (next()) call.
	a := makeSentinel(101)
	b := makeSentinel(202)
	b.next = makeSentinel(303)
	sum := 0
	for {
		v, ok := next()
		if !ok {
			break
		}
		verifySentinel(a, 101)
		verifySentinel(b, 202)
		verifySentinel(b.next, 303)
		// Allocate a fresh per-step caller object live across the next yield.
		c := makeSentinel(uint64(1000 + v))
		v2, ok2 := next()
		verifySentinel(c, uint64(1000+v))
		verifySentinel(a, 101)
		verifySentinel(b, 202)
		verifySentinel(b.next, 303)
		sum += v
		if !ok2 {
			break
		}
		sum += v2
	}
	return sum
}

func runConcurrentFinalizerSpanGrowthStress() (int64, int64) {
	var finFired atomic.Int64
	var clnFired atomic.Int64
	var stopSpam atomic.Bool
	var wg sync.WaitGroup

	// Concurrent span-directory churners (trigger gcRegisterSpan & gcEnsureSpanIdxCap).
	for w := 0; w < 2; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !stopSpam.Load() {
				s := make([]byte, 8192)
				s[0] = 1
				s[len(s)-1] = 2
				runtime.Gosched()
			}
		}()
	}

	// Concurrent SetFinalizer and AddCleanup registrants.
	var regWG sync.WaitGroup
	for w := 0; w < 2; w++ {
		regWG.Add(1)
		go func(id int) {
			defer regWG.Done()
			for i := 0; i < 40; i++ {
				obj1 := new([8]uint64)
				obj1[0] = uint64(id*100 + i)
				runtime.SetFinalizer(obj1, func(p *[8]uint64) {
					_ = p[0]
					finFired.Add(1)
				})
				obj2 := new([8]uint64)
				obj2[0] = uint64(id*100 + i)
				runtime.AddCleanup(obj2, func(v int) {
					_ = v
					clnFired.Add(1)
				}, i)
				if i%10 == 0 {
					runtime.GC()
				}
			}
		}(w)
	}
	regWG.Wait()
	stopSpam.Store(true)
	wg.Wait()

	for i := 0; i < 6; i++ {
		runtime.GC()
		runtime.Gosched()
	}
	return finFired.Load(), clnFired.Load()
}

func main() {
	sum := runCoroswitchGCRootsStress()
	fin, cln := runConcurrentFinalizerSpanGrowthStress()
	if sum != 7140 {
		panic(fmt.Sprintf("unexpected iter.Pull sum: %d", sum))
	}
	if fin == 0 || cln == 0 {
		panic(fmt.Sprintf("expected finalizers & cleanups to fire, got fin=%d cln=%d", fin, cln))
	}
	fmt.Printf("PASS coro_gc_fin sum=%d fin_ok=1 cln_ok=1\n", sum)
}
`)

	binPath := filepath.Join(t.TempDir(), "corofinstress")
	if _, err := drv.Build(context.Background(), build.Config{
		Dir:        modDir,
		OutputPath: binPath,
		Target:     spec,
		OptLevel:   build.OptO2,
		GCProfile:  "precise",
		CoroMode:   "stackless",
	}, "."); err != nil {
		t.Fatalf("llgo build corofinstress: %v", err)
	}

	const want = "PASS coro_gc_fin sum=7140 fin_ok=1 cln_ok=1"
	for run := 0; run < 3; run++ {
		got := strings.TrimSpace(string(runMulticoreBinaryWithEnv(t, binPath, "GOMAXPROCS=4", "GOGC=0")))
		if got != want {
			t.Fatalf("run %d output mismatch:\ngot:  %q\nwant: %q", run, got, want)
		}
	}
}
