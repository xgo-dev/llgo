package overlay_test

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// TestFinalizerDrainGOMAXPROCS1AndBlockingSafety verifies two invariants of
// gcWaitFinalizersAfterGC:
//  1. On GOMAXPROCS=1 in a fresh process (cold rtMultiM=0 promotion and worker
//     thread boot), explicit runtime.GC() drains newly queued finalizers and
//     cleanups reliably without burning its wait budget during thread startup.
//  2. Blocking (channel-parked) and CPU-bound finalizers never stall explicit
//     runtime.GC() calls on either GOMAXPROCS=1 or GOMAXPROCS=4.
func TestFinalizerDrainGOMAXPROCS1AndBlockingSafety(t *testing.T) {
	t.Parallel()
	llgoBin, cacheDir := getConcTestLLGO(t)

	t.Run("FreshProcessDrainSingleProc", func(t *testing.T) {
		t.Parallel()
		const src = `package main

import (
	"fmt"
	"runtime"
	"sync/atomic"
)

type item struct {
	id uint64
}

func main() {
	runtime.GOMAXPROCS(1)
	var finDone atomic.Int64
	var cleanDone atomic.Int64
	func() {
		f := &item{id: 11}
		runtime.SetFinalizer(f, func(x *item) {
			if x.id == 11 {
				finDone.Add(1)
			}
		})
		c := &item{id: 22}
		runtime.AddCleanup(c, func(v uint64) {
			if v == 22 {
				cleanDone.Add(1)
			}
		}, uint64(22))
	}()
	runtime.GC()
	if finDone.Load() != 1 || cleanDone.Load() != 1 {
		panic(fmt.Sprintf("cold GOMAXPROCS=1 drain missed: fin=%d clean=%d", finDone.Load(), cleanDone.Load()))
	}
	fmt.Printf("OK fin=%d clean=%d\n", finDone.Load(), cleanDone.Load())
}
`
		bin := compileLLGOProgram(t, llgoBin, cacheDir, src)
		for i := 0; i < 8; i++ {
			out := runCompiledProgram(t, bin, nil, []string{"GOMAXPROCS=1"}, 30*time.Second)
			if !strings.Contains(out, "OK fin=1 clean=1") {
				t.Fatalf("run %d unexpected output: %q", i, out)
			}
		}
	})

	t.Run("BlockingAndSlowFinalizerNoGCStall", func(t *testing.T) {
		t.Parallel()
		const src = `package main

import (
	"fmt"
	"os"
	"runtime"
	"sync/atomic"
	"time"
)

type box struct {
	id uint64
}

func main() {
	procs := 1
	if len(os.Args) > 1 && os.Args[1] == "4" {
		procs = 4
	}
	runtime.GOMAXPROCS(procs)

	// 1. Finalizer blocked indefinitely on an unbuffered channel must not stall GC.
	blockCh := make(chan struct{})
	var blockStarted atomic.Int64
	var blockFinished atomic.Int64
	func() {
		b := &box{id: 1}
		runtime.SetFinalizer(b, func(*box) {
			blockStarted.Add(1)
			<-blockCh
			blockFinished.Add(1)
		})
	}()

	t0 := time.Now()
	runtime.GC()
	dBlockFirst := time.Since(t0)

	t1 := time.Now()
	for i := 0; i < 5; i++ {
		runtime.GC()
	}
	dBlockFollow := time.Since(t1)

	if blockStarted.Load() != 1 {
		panic(fmt.Sprintf("blocking finalizer did not start (procs=%d): started=%d", procs, blockStarted.Load()))
	}
	if blockFinished.Load() != 0 {
		panic(fmt.Sprintf("blocking finalizer exited early (procs=%d)", procs))
	}
	if dBlockFirst > 2*time.Second || dBlockFollow > 2*time.Second {
		panic(fmt.Sprintf("blocking finalizer stalled GC (procs=%d): first=%v follow5=%v", procs, dBlockFirst, dBlockFollow))
	}
	close(blockCh)
	waitUntil := time.Now().Add(5 * time.Second)
	for blockFinished.Load() == 0 && time.Now().Before(waitUntil) {
		time.Sleep(time.Millisecond)
	}
	if blockFinished.Load() != 1 {
		panic(fmt.Sprintf("blocking finalizer did not finish after unblock (procs=%d)", procs))
	}

	// 2. Active CPU-bound finalizer must not stall initial or follow-up GC calls.
	var slowStarted atomic.Bool
	var slowStop atomic.Bool
	var slowDone atomic.Bool
	func() {
		b := &box{id: 2}
		runtime.SetFinalizer(b, func(*box) {
			slowStarted.Store(true)
			limit := time.Now().Add(5 * time.Second)
			for i := 0; !slowStop.Load(); i++ {
				if (i & 1023) == 0 && time.Now().After(limit) {
					break
				}
			}
			slowDone.Store(true)
		})
	}()

	t2 := time.Now()
	runtime.GC()
	dSlowFirst := time.Since(t2)

	t3 := time.Now()
	for i := 0; i < 5; i++ {
		runtime.GC()
	}
	dSlowFollow := time.Since(t3)

	if !slowStarted.Load() {
		panic(fmt.Sprintf("slow finalizer did not start (procs=%d)", procs))
	}
	if slowDone.Load() {
		panic(fmt.Sprintf("GC stalled until slow finalizer hit its 5s safety cap (procs=%d): first=%v follow5=%v", procs, dSlowFirst, dSlowFollow))
	}
	if dSlowFirst > 2*time.Second || dSlowFollow > 2*time.Second {
		panic(fmt.Sprintf("slow finalizer stalled GC (procs=%d): first=%v follow5=%v", procs, dSlowFirst, dSlowFollow))
	}
	slowStop.Store(true)
	waitUntil = time.Now().Add(5 * time.Second)
	for !slowDone.Load() && time.Now().Before(waitUntil) {
		time.Sleep(time.Millisecond)
	}
	if !slowDone.Load() {
		panic(fmt.Sprintf("slow finalizer did not exit after stop signal (procs=%d)", procs))
	}
	fmt.Printf("OK procs=%d blockFirst=%v blockFollow5=%v slowFirst=%v slowFollow5=%v\n",
		procs, dBlockFirst, dBlockFollow, dSlowFirst, dSlowFollow)
}
`
		bin := compileLLGOProgram(t, llgoBin, cacheDir, src)
		for _, procs := range []string{"1", "4"} {
			out := runCompiledProgram(t, bin, []string{procs}, []string{"GOMAXPROCS=" + procs}, 30*time.Second)
			t.Logf("procs=%s: %s", procs, strings.TrimSpace(out))
			if !strings.Contains(out, fmt.Sprintf("OK procs=%s", procs)) {
				t.Fatalf("procs=%s unexpected output: %q", procs, out)
			}
		}
	})
}
