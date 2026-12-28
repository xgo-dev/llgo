package multicore

import (
	"fmt"
	"runtime"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type wbStressNode struct {
	id   uint64
	tag  uint64
	next *wbStressNode
	alt  *wbStressNode
	big  []*wbStressNode
}

const wbStressMagic uint64 = 0x51A7C0DE99887766

//go:noinline
func buildWBStressTail(anchor *wbStressNode, bigLen, depth int) *wbStressNode {
	big := make([]*wbStressNode, bigLen)
	big[0] = anchor
	tail := &wbStressNode{id: 999999, tag: wbStressMagic ^ 999999, big: big}
	for d := 0; d < depth; d++ {
		id := uint64(100000 + d)
		tail = &wbStressNode{id: id, tag: wbStressMagic ^ id, next: tail}
	}
	return tail
}

// TestConcGCWorkBufSTWTrimAndEmptyCurBuf stresses concurrent marking workers
// transitioning curBuf.count from 1 to 0 right as STW2 runs gcWorkTrimSlabsSTW
// (detaching excess slabs above gcWorkWarmSlabs and rebuilding gcWorkFreeTop),
// followed immediately by back-to-back concurrent cycles.
func TestConcGCWorkBufSTWTrimAndEmptyCurBuf(t *testing.T) {
	origProcs := runtime.GOMAXPROCS(4)
	defer runtime.GOMAXPROCS(origProcs)
	origGC := debug.SetGCPercent(1)
	defer debug.SetGCPercent(origGC)

	const wideN = 32000
	wide := make([]*wbStressNode, wideN)
	for i := range wide {
		id := uint64(i + 1)
		wide[i] = &wbStressNode{id: id, tag: wbStressMagic ^ id}
	}
	for i := range wide {
		wide[i].next = wide[(i+17)%wideN]
		wide[i].alt = wide[(i+257)%wideN]
	}
	tail := buildWBStressTail(wide[0], 16_000_000, 4000)

	holders := make([][]*[16]byte, 3)
	for w := range holders {
		holders[w] = make([]*[16]byte, 250000)
	}

	for round := 0; round < 10; round++ {
		for w := range holders {
			clear(holders[w])
		}
		debug.FreeOSMemory()
		var wg sync.WaitGroup
		for w := range 3 {
			wg.Add(1)
			go func(wid int) {
				defer wg.Done()
				h := holders[wid]
				for i := range h {
					p := new([16]byte)
					p[0] = byte(round + wid + i)
					h[i] = p
					if (i & 1023) == 0 {
						idx := (round*131 + wid*997 + i) % wideN
						wide[idx].alt = wide[(idx+31)%wideN]
					}
				}
			}(w)
		}
		wg.Wait()
	}

	runtime.GC()
	for i, nd := range wide {
		wantID := uint64(i + 1)
		if nd == nil || nd.id != wantID || nd.tag != (wbStressMagic^wantID) {
			t.Fatalf("corrupted wide[%d]: got %+v", i, nd)
		}
		if nd.next == nil || nd.alt == nil {
			t.Fatalf("nil edge on wide[%d]", i)
		}
	}
	cur := tail
	for d := 0; d < 4000; d++ {
		if cur == nil || cur.tag != (wbStressMagic^cur.id) {
			t.Fatalf("corrupted tail node at depth %d", d)
		}
		cur = cur.next
	}
	if cur == nil || cur.id != 999999 || len(cur.big) != 16_000_000 || cur.big[0] != wide[0] {
		t.Fatalf("corrupted tail anchor: %+v", cur)
	}
	runtime.KeepAlive(holders)
}

// TestConcGCBackToBackSTWAndNonGCSTWChurn hammers concurrent marking under
// GOGC=1 with mutators active throughout while independent concurrent
// goroutines simultaneously issue runtime.GC(), GOMAXPROCS 4->1->4 shrink/grow
// STWs, and runtime.Stack(buf, true) non-GC STWs.
func TestConcGCBackToBackSTWAndNonGCSTWChurn(t *testing.T) {
	origProcs := runtime.GOMAXPROCS(4)
	defer runtime.GOMAXPROCS(origProcs)
	origGC := debug.SetGCPercent(1)
	defer debug.SetGCPercent(origGC)

	const graphN = 16000
	nodes := make([]*wbStressNode, graphN)
	for i := range nodes {
		id := uint64(i + 1)
		nodes[i] = &wbStressNode{id: id, tag: wbStressMagic ^ id}
	}
	for i := range nodes {
		nodes[i].next = nodes[(i+1)%graphN]
		nodes[i].alt = nodes[(i+131)%graphN]
	}

	var stop atomic.Bool
	var mutSteps, gcDone, procsDone, stackDone atomic.Int64
	var mutWG, ctrlWG sync.WaitGroup

	// Mutators stay continuously active until all independent stop requesters
	// complete, yielding periodically so GOMAXPROCS(1) windows stay responsive.
	for w := range 3 {
		mutWG.Add(1)
		go func(wid int) {
			defer mutWG.Done()
			ring := make([]*wbStressNode, 64)
			for i := 0; !stop.Load(); i++ {
				id := uint64(wid*100000 + i + 1)
				a := &wbStressNode{id: id, tag: wbStressMagic ^ id}
				b := &wbStressNode{id: id + 500000, tag: wbStressMagic ^ (id + 500000), next: a}
				a.next = b
				a.alt = nodes[(wid*997+i)%graphN]
				old := ring[i&63]
				ring[i&63] = a
				if old != nil && old.tag != (wbStressMagic^old.id) {
					panic(fmt.Sprintf("corrupted ring node id=%d tag=%x", old.id, old.tag))
				}
				if (i & 31) == 0 {
					tmp := make([]*wbStressNode, 128)
					tmp[0] = a
					tmp[127] = b
					_ = tmp
					mutSteps.Add(1)
					runtime.Gosched()
				}
			}
			for _, nd := range ring {
				if nd != nil && (nd.tag != (wbStressMagic^nd.id) || nd.next == nil) {
					panic("corrupted final ring node")
				}
			}
		}(w)
	}

	// Independent concurrent stop requesters: explicit GC, GOMAXPROCS 4->1->4
	// shrink/grow, and runtime.Stack(buf, true) running in parallel.
	const reqRounds = 24
	ctrlWG.Add(3)
	go func() {
		defer ctrlWG.Done()
		for range reqRounds {
			runtime.GC()
			gcDone.Add(1)
			runtime.Gosched()
		}
	}()
	go func() {
		defer ctrlWG.Done()
		seq := [4]int{1, 4, 2, 4}
		for step := range reqRounds {
			runtime.GOMAXPROCS(seq[step&3])
			procsDone.Add(1)
			runtime.Gosched()
		}
		runtime.GOMAXPROCS(4)
	}()
	go func() {
		defer ctrlWG.Done()
		stackBuf := make([]byte, 4096)
		for range reqRounds {
			if n := runtime.Stack(stackBuf, true); n <= 0 {
				panic("empty runtime.Stack snapshot")
			}
			stackDone.Add(1)
			runtime.Gosched()
		}
	}()

	finished := make(chan struct{})
	go func() {
		ctrlWG.Wait()
		runtime.GOMAXPROCS(4)
		stop.Store(true)
		mutWG.Wait()
		close(finished)
	}()

	select {
	case <-finished:
	case <-time.After(10 * time.Second):
		stop.Store(true)
		runtime.GOMAXPROCS(4)
		t.Fatalf("concurrent stop requester watchdog timeout (gc=%d procs=%d stack=%d mut=%d)",
			gcDone.Load(), procsDone.Load(), stackDone.Load(), mutSteps.Load())
	}

	if gcDone.Load() != reqRounds || procsDone.Load() != reqRounds || stackDone.Load() != reqRounds || mutSteps.Load() == 0 {
		t.Fatalf("incomplete concurrent churn progress: gc=%d procs=%d stack=%d mut=%d",
			gcDone.Load(), procsDone.Load(), stackDone.Load(), mutSteps.Load())
	}

	runtime.GC()
	for i, nd := range nodes {
		wantID := uint64(i + 1)
		if nd == nil || nd.id != wantID || nd.tag != (wbStressMagic^wantID) {
			t.Fatalf("corrupted graph node[%d]: got %+v", i, nd)
		}
	}
}
