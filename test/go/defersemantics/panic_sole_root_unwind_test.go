package defersemantics_test

import (
	"fmt"
	"runtime"
	"sync/atomic"
	"testing"
	"weak"
)

const (
	panicSoleMagic      uint64 = 0x50414e4943524f4f // "PANICROO"
	panicSoleChildMagic uint64 = 0x504348494c443031 // "PCHILD01"
)

type panicSoleChild struct {
	seq   uint64
	magic uint64
	data  []byte
}

type panicSolePayload struct {
	seq   uint64
	magic uint64
	tag   uint64
	child *panicSoleChild
	words [8]uint64
}

//go:noinline
func makePanicSolePayload(seq uint64, freed *atomic.Bool) *panicSolePayload {
	buf := make([]byte, 32)
	for i := range buf {
		buf[i] = byte((seq + uint64(i)*13) & 0xff)
	}
	ch := &panicSoleChild{
		seq:   seq,
		magic: panicSoleChildMagic ^ seq,
		data:  buf,
	}
	p := &panicSolePayload{
		seq:   seq,
		magic: panicSoleMagic ^ seq,
		tag:   seq*73 + 11,
		child: ch,
	}
	for i := range p.words {
		p.words[i] = seq*43 + uint64(i)*19 + 0x40404
	}
	if freed != nil {
		runtime.AddCleanup(p, func(flag *atomic.Bool) {
			flag.Store(true)
		}, freed)
	}
	return p
}

//go:noinline
func verifyPanicSolePayload(t *testing.T, recovered any, seq uint64, liveFreed *atomic.Bool) {
	t.Helper()
	if liveFreed != nil && liveFreed.Load() {
		t.Fatalf("sole-root panic payload cleanup fired prematurely for seq=%d", seq)
	}
	p, ok := recovered.(*panicSolePayload)
	if !ok || p == nil {
		t.Fatalf("recovered value = %T (%v), want non-nil *panicSolePayload", recovered, recovered)
	}
	if p.seq != seq || p.magic != (panicSoleMagic^seq) || p.tag != seq*73+11 {
		t.Fatalf("corrupted panic payload header seq=%d got={seq:%d magic:%#x tag:%d}", seq, p.seq, p.magic, p.tag)
	}
	for i, w := range p.words {
		want := seq*43 + uint64(i)*19 + 0x40404
		if w != want {
			t.Fatalf("corrupted panic payload word[%d] seq=%d got=%#x want=%#x", i, seq, w, want)
		}
	}
	if p.child == nil || p.child.seq != seq || p.child.magic != (panicSoleChildMagic^seq) {
		t.Fatalf("corrupted panic payload child seq=%d got=%+v", seq, p.child)
	}
	if len(p.child.data) != 32 {
		t.Fatalf("corrupted panic payload child data len=%d want=32", len(p.child.data))
	}
	for i, b := range p.child.data {
		want := byte((seq + uint64(i)*13) & 0xff)
		if b != want {
			t.Fatalf("corrupted panic payload child data[%d] seq=%d got=%#x want=%#x", i, seq, b, want)
		}
	}
}

//go:noinline
func allocUnreachablePanicSibling(seq uint64) weak.Pointer[panicSolePayload] {
	sib := makePanicSolePayload(seq^0xbeef0000, nil)
	return weak.Make(sib)
}

func readPanicNumGC() uint32 {
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return ms.NumGC
}

var panicGarbageSink uint64

//go:noinline
func forcePreRecoverGC(t *testing.T, sib weak.Pointer[panicSolePayload], minCycles uint32) (gcBefore, gcAfter uint32) {
	t.Helper()
	gcBefore = readPanicNumGC()
	var acc uint64
	for round := 0; round < 6; round++ {
		for i := 0; i < 64; i++ {
			b := make([]byte, 512)
			b[0] = byte(round + i)
			acc += uint64(b[0])
		}
		runtime.GC()
		gcAfter = readPanicNumGC()
		if gcAfter >= gcBefore+minCycles && sib.Value() == nil {
			panicGarbageSink ^= acc
			return gcBefore, gcAfter
		}
		runtime.Gosched()
	}
	panicGarbageSink ^= acc
	if gcAfter <= gcBefore {
		t.Fatalf("expected GC cycles to advance before recover: before=%d after=%d", gcBefore, gcAfter)
	}
	if sib.Value() != nil {
		t.Fatalf("unreachable sibling NOT collected before recover (gcBefore=%d gcAfter=%d)", gcBefore, gcAfter)
	}
	return gcBefore, gcAfter
}

// raiseSoleRootPanic allocates a fresh payload and immediately panics with it,
// leaving ZERO copies in any local, closure, channel, or global.
//
//go:noinline
func raiseSoleRootPanic(seq uint64, sibOut *weak.Pointer[panicSolePayload], liveFreed *atomic.Bool) {
	*sibOut = allocUnreachablePanicSibling(seq)
	panic(makePanicSolePayload(seq, liveFreed))
}

//go:noinline
func unwindHop(depth int, seq uint64, sibOut *weak.Pointer[panicSolePayload], liveFreed *atomic.Bool, midCycles *uint32) {
	if depth == 0 {
		raiseSoleRootPanic(seq, sibOut, liveFreed)
		return
	}
	defer func() {
		before := readPanicNumGC()
		for i := 0; i < 32; i++ {
			b := make([]byte, 256)
			panicGarbageSink += uint64(b[0])
		}
		runtime.GC()
		after := readPanicNumGC()
		if after > before {
			*midCycles += after - before
		}
	}()
	unwindHop(depth-1, seq, sibOut, liveFreed, midCycles)
}

//go:noinline
func runNestedRecoverWithPreRecoverGC(t *testing.T, nestedSeq uint64) (gcDelta uint32) {
	var sibWP weak.Pointer[panicSolePayload]
	var liveFreed atomic.Bool
	var recovered any
	func() {
		defer func() {
			before, after := forcePreRecoverGC(t, sibWP, 2)
			gcDelta = after - before
			recovered = recover()
		}()
		raiseSoleRootPanic(nestedSeq, &sibWP, &liveFreed)
	}()
	verifyPanicSolePayload(t, recovered, nestedSeq, &liveFreed)
	runtime.KeepAlive(recovered)
	return gcDelta
}

// TestPanicDeferRecoverSoleRootSurvival proves that an actively unwinding
// panic payload with NO other live reference anywhere survives explicit
// runtime.GC() cycles triggered STRICTLY BEFORE calling recover(), across
// direct defers, multi-frame unwind chains, nested panic/recover, and
// suspending defers.
func TestPanicDeferRecoverSoleRootSurvival(t *testing.T) {
	t.Run("direct_defer_pre_recover_gc", func(t *testing.T) {
		const seq uint64 = 0x31001
		var sibWP weak.Pointer[panicSolePayload]
		var liveFreed atomic.Bool
		var recovered any
		var gcBefore, gcAfter uint32

		func() {
			defer func() {
				gcBefore, gcAfter = forcePreRecoverGC(t, sibWP, 2)
				if liveFreed.Load() {
					t.Errorf("sole-root cleanup fired before recover()")
				}
				recovered = recover()
			}()
			raiseSoleRootPanic(seq, &sibWP, &liveFreed)
		}()

		verifyPanicSolePayload(t, recovered, seq, &liveFreed)
		// Verify survival through one more post-recover GC cycle too.
		runtime.GC()
		verifyPanicSolePayload(t, recovered, seq, &liveFreed)
		runtime.KeepAlive(recovered)
		t.Logf("direct_defer_pre_recover_gc OK: gcBefore=%d gcAfter=%d gcDelta=%d siblingCollected=true",
			gcBefore, gcAfter, gcAfter-gcBefore)
	})

	t.Run("multi_frame_unwind_chain_pre_recover_gc", func(t *testing.T) {
		const seq uint64 = 0x32002
		var sibWP weak.Pointer[panicSolePayload]
		var liveFreed atomic.Bool
		var recovered any
		var midCycles uint32
		var gcBefore, gcAfter uint32

		func() {
			defer func() {
				gcBefore, gcAfter = forcePreRecoverGC(t, sibWP, 2)
				recovered = recover()
			}()
			unwindHop(5, seq, &sibWP, &liveFreed, &midCycles)
		}()

		if midCycles < 5 {
			t.Fatalf("expected >= 5 intermediate unwind GC cycles, got %d", midCycles)
		}
		verifyPanicSolePayload(t, recovered, seq, &liveFreed)
		runtime.KeepAlive(recovered)
		t.Logf("multi_frame_unwind_chain_pre_recover_gc OK: midCycles=%d outerDelta=%d siblingCollected=true",
			midCycles, gcAfter-gcBefore)
	})

	t.Run("nested_defer_and_repanic_pre_recover_gc", func(t *testing.T) {
		const outerSeq uint64 = 0x33001
		const innerSeq uint64 = 0x33002
		var outerSib weak.Pointer[panicSolePayload]
		var outerFreed atomic.Bool
		var outerRecovered any
		var innerDelta, outerDelta uint32

		func() {
			defer func() {
				// Run a complete nested panic+GC+recover while outer panic stays
				// actively unwinding as sole root in the outer EH slot chain.
				innerDelta = runNestedRecoverWithPreRecoverGC(t, innerSeq)
				before, after := forcePreRecoverGC(t, outerSib, 2)
				outerDelta = after - before
				outerRecovered = recover()
			}()
			raiseSoleRootPanic(outerSeq, &outerSib, &outerFreed)
		}()

		verifyPanicSolePayload(t, outerRecovered, outerSeq, &outerFreed)
		runtime.KeepAlive(outerRecovered)

		// Also verify repanic inside defer keeps the new sole-root payload alive
		// across pre-recover GC in the outer catching defer.
		const repanicSeq uint64 = 0x33003
		var repanicSib weak.Pointer[panicSolePayload]
		var repanicFreed atomic.Bool
		var repanicRecovered any
		var repanicDelta uint32

		func() {
			defer func() {
				before, after := forcePreRecoverGC(t, repanicSib, 2)
				repanicDelta = after - before
				repanicRecovered = recover()
			}()
			func() {
				var firstSib weak.Pointer[panicSolePayload]
				var firstFreed atomic.Bool
				defer func() {
					_, _ = forcePreRecoverGC(t, firstSib, 1)
					raiseSoleRootPanic(repanicSeq, &repanicSib, &repanicFreed)
				}()
				raiseSoleRootPanic(0x33004, &firstSib, &firstFreed)
			}()
		}()

		verifyPanicSolePayload(t, repanicRecovered, repanicSeq, &repanicFreed)
		runtime.KeepAlive(repanicRecovered)
		t.Logf("nested_defer_and_repanic_pre_recover_gc OK: innerDelta=%d outerDelta=%d repanicDelta=%d",
			innerDelta, outerDelta, repanicDelta)
	})

	t.Run("suspending_defer_pre_recover_gc", func(t *testing.T) {
		prev := runtime.GOMAXPROCS(2)
		defer runtime.GOMAXPROCS(prev)

		const seq uint64 = 0x34001
		var sibWP weak.Pointer[panicSolePayload]
		var liveFreed atomic.Bool
		suspendedCh := make(chan uint64, 1)
		resumeCh := make(chan uint64)
		doneCh := make(chan string, 1)

		go func() {
			defer func() {
				// Suspend inside defer strictly BEFORE calling recover(), so the
				// unwinding panic payload lives solely inside panicDeferWrapFrame.ex.
				suspendedCh <- seq
				tok := <-resumeCh
				r := recover()
				if tok != seq {
					doneCh <- fmt.Sprintf("token mismatch: got=%d want=%d", tok, seq)
					return
				}
				if liveFreed.Load() {
					doneCh <- "sole-root cleanup fired while defer suspended"
					return
				}
				p, ok := r.(*panicSolePayload)
				if !ok || p == nil || p.seq != seq || p.magic != (panicSoleMagic^seq) ||
					p.child == nil || p.child.magic != (panicSoleChildMagic^seq) {
					doneCh <- fmt.Sprintf("corrupted payload after suspending defer: %#v", r)
					return
				}
				doneCh <- ""
			}()
			raiseSoleRootPanic(seq, &sibWP, &liveFreed)
		}()

		if got := <-suspendedCh; got != seq {
			t.Fatalf("suspendedCh = %d, want %d", got, seq)
		}
		runtime.Gosched()
		gcBefore, gcAfter := forcePreRecoverGC(t, sibWP, 3)
		resumeCh <- seq
		if errMsg := <-doneCh; errMsg != "" {
			t.Fatal(errMsg)
		}
		t.Logf("suspending_defer_pre_recover_gc OK: gcBefore=%d gcAfter=%d gcDelta=%d siblingCollected=true",
			gcBefore, gcAfter, gcAfter-gcBefore)
	})
}
