package overlay_test

import (
	"strings"
	"testing"
	"time"
)

// TestConcurrentSweepAndPreciseCoroScan verifies end-to-end:
//  1. Compiler-emitted coroutine frame pointer bitmaps scan suspended frames
//     precisely (live pointers survive while dead-object addresses held only in
//     scalar uintptr slots are reclaimed and finalized).
//  2. Concurrent sweepGen sweeping + dynamically growable 2-level workbufs keep
//     STW2 pauses tiny on large graphs (>300k nodes) and fragmented dead spans,
//     while ReadMemStats, FreeOSMemory, finalizers, and cleanups stay exact.
func TestConcurrentSweepAndPreciseCoroScan(t *testing.T) {
	llgoBin, cacheDir := getConcTestLLGO(t)

	t.Run("PreciseCoroFrameScanAndScalarReclaim", func(t *testing.T) {
		t.Parallel()
		const src = `package main

import (
	"fmt"
	"runtime"
	"sync/atomic"
	"time"
	"unsafe"
)

//go:linkname readGCCoroScanStats runtime.rtReadGCCoroScanStats
func readGCCoroScanStats(precise, fallback *uint64)

type coroBox struct {
	id    uint64
	magic uint64
	pad   [6]uint64
}

const liveMagic uint64 = 0xCAFEBABE13572468

var deadFinalized atomic.Int64

//go:noinline
func makeDeadAddr(id uint64, finCh chan uint64) uint64 {
	dead := &coroBox{id: id, magic: 0xDEAD0000 + id}
	runtime.SetFinalizer(dead, func(b *coroBox) {
		deadFinalized.Add(1)
		finCh <- b.id
	})
	return uint64(uintptr(unsafe.Pointer(dead)))
}

//go:noinline
func suspendWorker(id uint64, ready, release chan struct{}, finCh chan uint64, live *coroBox, out chan uint64) {
	// Keep both the live pointer and the dead object's full 64-bit scalar
	// address live across the channel suspend point inside the compiled frame.
	scalarAddr := makeDeadAddr(id, finCh)
	ready <- struct{}{}
	<-release
	if live == nil || live.magic != liveMagic || live.id != id {
		panic(fmt.Sprintf("live coroBox corrupted: id=%d got=%+v", id, live))
	}
	out <- live.id ^ scalarAddr ^ (scalarAddr >> 32)
}

func main() {
	runtime.GOMAXPROCS(4)
	const workers = 16
	ready := make(chan struct{}, workers)
	release := make(chan struct{})
	finCh := make(chan uint64, workers)
	out := make(chan uint64, workers)

	for i := 0; i < workers; i++ {
		id := uint64(i + 1)
		live := &coroBox{id: id, magic: liveMagic}
		go suspendWorker(id, ready, release, finCh, live, out)
	}
	for i := 0; i < workers; i++ {
		<-ready
	}
	// Let all workers settle into the parked channel recv state before GC.
	time.Sleep(15 * time.Millisecond)

	var precBefore, fallBefore uint64
	readGCCoroScanStats(&precBefore, &fallBefore)

	// Trigger GC while all 16 coroutine frames are suspended.
	runtime.GC()
	runtime.GC()

	deadline := time.After(3 * time.Second)
	for got := 0; got < workers; got++ {
		select {
		case <-finCh:
		case <-deadline:
			panic(fmt.Sprintf("only %d/%d scalar-only dead objects finalized while coro frames suspended", got, workers))
		}
	}

	var precAfter, fallAfter uint64
	readGCCoroScanStats(&precAfter, &fallAfter)

	close(release)
	var sum uint64
	for i := 0; i < workers; i++ {
		sum += <-out
	}
	if sum == 0 {
		panic("unexpected zero worker checksum")
	}
	fmt.Printf("METRIC precise=%d fallback=%d finalized=%d\n", precAfter-precBefore, fallAfter-fallBefore, deadFinalized.Load())
}
`
		bin := compileLLGOProgram(t, llgoBin, cacheDir, src)
		out := runCompiledProgram(t, bin, nil, []string{"GOMAXPROCS=4"}, 60*time.Second)
		t.Logf("precise coro scan output:\n%s", strings.TrimSpace(out))
		m := parseKeyValueMetrics(t, out)
		if m["precise"] == 0 {
			t.Fatalf("expected precise coroutine frame scans > 0, got %v", m)
		}
		if m["finalized"] != 16 {
			t.Fatalf("expected 16 scalar-disguised dead objects finalized, got %v", m)
		}
	})

	t.Run("ConcurrentSweepWorkbufGrowthAndReclaim", func(t *testing.T) {
		t.Parallel()
		const src = `package main

import (
	"fmt"
	"runtime"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"
)

//go:linkname readGCConcStats runtime.rtReadGCConcStats
func readGCConcStats(cycles, markedBytes, bgBytes, assistBytes, lastSTW1Ns, lastSTW2Ns, lastMarkNs *uint64)

//go:linkname readGCSTW2Stats runtime.rtReadGCSTW2Stats
func readGCSTW2Stats(cycles, totalNs, rescanNs, drainNs, sweepNs *uint64)

type wideNode struct {
	id    uint64
	left  *wideNode
	right *wideNode
	pad   [3]uint64
}

type deadChunk struct {
	tag uint64
	ref *uint64
	buf [30]uint64
}

func main() {
	runtime.GOMAXPROCS(4)

	// 1. Build a 350k-node live pointer graph (> old 260,096 workbuf limit)
	//    to exercise dynamic 2-level workbuf growth with zero overflow.
	const numNodes = 350000
	nodes := make([]*wideNode, numNodes)
	for i := 0; i < numNodes; i++ {
		nodes[i] = &wideNode{id: uint64(i + 1)}
	}
	for i := 0; i < numNodes; i++ {
		l := 2*i + 1
		r := 2*i + 2
		if l < numNodes {
			nodes[i].left = nodes[l]
		}
		if r < numNodes {
			nodes[i].right = nodes[r]
		}
	}
	root := nodes[0]
	nodes = nil

	// 2. Attach finalizers + cleanups to short-lived objects and churn
	//    fragmented spans concurrently across 4 goroutines.
	const tracked = 32
	var finDone, cleanDone atomic.Int64
	func() {
		for i := 0; i < tracked; i++ {
			v := uint64(i + 1)
			d := &deadChunk{tag: v, ref: &v}
			runtime.SetFinalizer(d, func(c *deadChunk) {
				if c.ref != nil && *c.ref == c.tag {
					finDone.Add(1)
				}
			})
			c2 := &deadChunk{tag: v}
			runtime.AddCleanup(c2, func(x uint64) {
				if x == v {
					cleanDone.Add(1)
				}
			}, v)
		}
	}()

	var stw2Samples [8]uint64
	var wg sync.WaitGroup
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func(wid int) {
			defer wg.Done()
			for round := 0; round < 6; round++ {
				garb := make([]*deadChunk, 4096)
				for i := range garb {
					garb[i] = &deadChunk{tag: uint64(wid*10000 + round*4096 + i)}
				}
				// Also allocate a medium/large span per round.
				large := make([]byte, 128<<10)
				large[0] = byte(round)
				_ = large[0]
			}
		}(w)
	}
	wg.Wait()

	var beforeMS, afterMS runtime.MemStats
	runtime.ReadMemStats(&beforeMS)

	// Measure STW2 across explicit concurrent cycles on the live 350k-node graph.
	for i := 0; i < len(stw2Samples); i++ {
		runtime.GC()
		var cycles, marked, bg, assist, stw1, stw2, wall uint64
		readGCConcStats(&cycles, &marked, &bg, &assist, &stw1, &stw2, &wall)
		stw2Samples[i] = stw2
	}
	for i := 1; i < len(stw2Samples); i++ {
		v := stw2Samples[i]
		j := i - 1
		for j >= 0 && stw2Samples[j] > v {
			stw2Samples[j+1] = stw2Samples[j]
			j--
		}
		stw2Samples[j+1] = v
	}
	minSTW2Ns := stw2Samples[0]
	p75STW2Ns := stw2Samples[len(stw2Samples)*3/4]
	maxSTW2Ns := stw2Samples[len(stw2Samples)-1]

	// Verify graph integrity after concurrent mark + concurrent sweep.
	cur := root
	depth := 0
	for cur != nil {
		depth++
		cur = cur.left
	}
	if depth < 18 {
		panic(fmt.Sprintf("corrupted tree depth=%d", depth))
	}

	// Drop the entire 350k-node graph, reclaim, and verify ReadMemStats + FreeOSMemory.
	root = nil
	runtime.GC()
	runtime.GC()
	debug.FreeOSMemory()
	runtime.ReadMemStats(&afterMS)

	deadline := time.Now().Add(3 * time.Second)
	for (finDone.Load() < tracked || cleanDone.Load() < tracked) && time.Now().Before(deadline) {
		runtime.Gosched()
		time.Sleep(5 * time.Millisecond)
	}
	if finDone.Load() != tracked || cleanDone.Load() != tracked {
		panic(fmt.Sprintf("reclaim mismatch fin=%d clean=%d want=%d", finDone.Load(), cleanDone.Load(), tracked))
	}

	var cycles, marked, bg, assist, stw1, stw2, wall uint64
	readGCConcStats(&cycles, &marked, &bg, &assist, &stw1, &stw2, &wall)
	var stw2Cycles, stw2Total, stw2Rescan, stw2Drain, stw2Sweep uint64
	readGCSTW2Stats(&stw2Cycles, &stw2Total, &stw2Rescan, &stw2Drain, &stw2Sweep)
	var avgRescanNs, avgDrainNs, avgSweepNs, avgSTW2WorkNs uint64
	if stw2Cycles > 0 {
		avgRescanNs = stw2Rescan / stw2Cycles
		avgDrainNs = stw2Drain / stw2Cycles
		avgSweepNs = stw2Sweep / stw2Cycles
		avgSTW2WorkNs = (stw2Rescan + stw2Drain + stw2Sweep) / stw2Cycles
	}
	fmt.Printf("METRIC cycles=%d min_stw2_ns=%d p75_stw2_ns=%d max_stw2_ns=%d avg_rescan_ns=%d avg_drain_ns=%d avg_sweep_ns=%d avg_stw2_work_ns=%d before_alloc=%d after_alloc=%d fin=%d clean=%d\n",
		cycles, minSTW2Ns, p75STW2Ns, maxSTW2Ns, avgRescanNs, avgDrainNs, avgSweepNs, avgSTW2WorkNs, beforeMS.HeapAlloc, afterMS.HeapAlloc, finDone.Load(), cleanDone.Load())
}
`
		bin := compileLLGOProgram(t, llgoBin, cacheDir, src)
		out := runCompiledProgram(t, bin, nil, []string{"GOMAXPROCS=4", "GOGC=50"}, 60*time.Second)
		t.Logf("concurrent sweep + workbuf growth output:\n%s", strings.TrimSpace(out))
		m := parseKeyValueMetrics(t, out)
		if m["cycles"] == 0 {
			t.Fatalf("expected concurrent GC cycles > 0, got %v", m)
		}
		if m["avg_sweep_ns"] >= 2_000_000 {
			t.Fatalf("in-STW2 sweep too high (avg_sweep_ns=%d >= 2ms), expected O(1) sweepGen flip", m["avg_sweep_ns"])
		}
		if m["avg_stw2_work_ns"] >= 10_000_000 {
			t.Fatalf("post-stop STW2 work too high (avg_stw2_work_ns=%d >= 10ms, rescan=%d drain=%d sweep=%d)",
				m["avg_stw2_work_ns"], m["avg_rescan_ns"], m["avg_drain_ns"], m["avg_sweep_ns"])
		}
		if m["min_stw2_ns"] >= 25_000_000 {
			t.Fatalf("min STW2 pause too high (%d ns >= 25ms), expected fast concurrent mark termination", m["min_stw2_ns"])
		}
		if m["max_stw2_ns"] >= 100_000_000 {
			t.Fatalf("max STW2 pause too high (%d ns >= 100ms), expected bounded worst-case STW2", m["max_stw2_ns"])
		}
		if m["after_alloc"] >= m["before_alloc"]/2 {
			t.Fatalf("expected ReadMemStats HeapAlloc to drop by >50%% after reclaiming 350k-node graph: before=%d after=%d",
				m["before_alloc"], m["after_alloc"])
		}
	})
}
