package coro_test

import (
	"fmt"
	"iter"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"weak"
)

const (
	coroSoleMagic     uint64 = 0x534f4c45524f4f54 // "SOLEROOT"
	coroSoleLeafMagic uint64 = 0x4c45414643414e59 // "LEAFCANY"
)

type coroSoleLeaf struct {
	seq   uint64
	magic uint64
	words [6]uint64
}

type coroSolePayload struct {
	seq   uint64
	magic uint64
	tag   uint64
	leaf  *coroSoleLeaf
	words [8]uint64
}

//go:noinline
func makeCoroSolePayload(seq uint64, freed *atomic.Bool) *coroSolePayload {
	leaf := &coroSoleLeaf{
		seq:   seq,
		magic: coroSoleLeafMagic ^ seq,
	}
	for i := range leaf.words {
		leaf.words[i] = seq*31 + uint64(i)*17 + 0x10101
	}
	p := &coroSolePayload{
		seq:   seq,
		magic: coroSoleMagic ^ seq,
		tag:   seq*131 + 7,
		leaf:  leaf,
	}
	for i := range p.words {
		p.words[i] = seq*97 + uint64(i)*29 + 0x20202
	}
	if freed != nil {
		runtime.AddCleanup(p, func(flag *atomic.Bool) {
			flag.Store(true)
		}, freed)
	}
	return p
}

//go:noinline
func verifyCoroSolePayload(p *coroSolePayload, seq uint64) (uint64, error) {
	if p == nil {
		return 0, fmt.Errorf("sole-root payload is nil for seq=%d", seq)
	}
	if p.seq != seq || p.magic != (coroSoleMagic^seq) || p.tag != seq*131+7 {
		return 0, fmt.Errorf("corrupted payload header seq=%d got={seq:%d magic:%#x tag:%d}", seq, p.seq, p.magic, p.tag)
	}
	if p.leaf == nil {
		return 0, fmt.Errorf("corrupted payload leaf is nil for seq=%d", seq)
	}
	if p.leaf.seq != seq || p.leaf.magic != (coroSoleLeafMagic^seq) {
		return 0, fmt.Errorf("corrupted leaf header seq=%d got={seq:%d magic:%#x}", seq, p.leaf.seq, p.leaf.magic)
	}
	var sum uint64 = p.magic ^ p.tag ^ p.leaf.magic
	for i, w := range p.words {
		want := seq*97 + uint64(i)*29 + 0x20202
		if w != want {
			return 0, fmt.Errorf("corrupted payload word[%d] seq=%d got=%#x want=%#x", i, seq, w, want)
		}
		sum ^= w
	}
	for i, w := range p.leaf.words {
		want := seq*31 + uint64(i)*17 + 0x10101
		if w != want {
			return 0, fmt.Errorf("corrupted leaf word[%d] seq=%d got=%#x want=%#x", i, seq, w, want)
		}
		sum ^= w
	}
	return sum, nil
}

//go:noinline
func allocUnreachableCoroSibling(seq uint64) weak.Pointer[coroSolePayload] {
	sib := makeCoroSolePayload(seq^0xdead0000, nil)
	return weak.Make(sib)
}

func readCoroNumGC() uint32 {
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return ms.NumGC
}

var coroGarbageSink uint64

//go:noinline
func forceGCAndVerifySiblingCollected(t *testing.T, sib weak.Pointer[coroSolePayload], minCycles uint32) (gcBefore, gcAfter uint32) {
	t.Helper()
	gcBefore = readCoroNumGC()
	var acc uint64
	for round := 0; round < 6; round++ {
		for i := 0; i < 64; i++ {
			buf := make([]byte, 512)
			buf[0] = byte(round + i)
			acc += uint64(buf[0])
		}
		runtime.GC()
		gcAfter = readCoroNumGC()
		if gcAfter >= gcBefore+minCycles && sib.Value() == nil {
			coroGarbageSink ^= acc
			return gcBefore, gcAfter
		}
		runtime.Gosched()
	}
	coroGarbageSink ^= acc
	if gcAfter <= gcBefore {
		t.Fatalf("expected GC cycles to advance: before=%d after=%d", gcBefore, gcAfter)
	}
	if sib.Value() != nil {
		t.Fatalf("unreachable sibling was NOT collected after %d GC cycles (before=%d after=%d)",
			gcAfter-gcBefore, gcBefore, gcAfter)
	}
	return gcBefore, gcAfter
}

// coroSuspendChannelSoleRoot holds the ONLY strong reference to live inside
// its own suspended coroutine frame across <-resumeCh. Only plain integers
// cross channels; live is never captured by any closure or global.
//
//go:noinline
func coroSuspendChannelSoleRoot(
	seq uint64,
	suspendedTIDCh chan<- uint64,
	resumeCh <-chan uint64,
	doneTIDCh chan<- uint64,
	checksumCh chan<- uint64,
	errCh chan<- string,
	sibOut *weak.Pointer[coroSolePayload],
	liveFreed *atomic.Bool,
) {
	*sibOut = allocUnreachableCoroSibling(seq)
	live := makeCoroSolePayload(seq, liveFreed)

	beforeTID := coroOSThreadID()
	suspendedTIDCh <- beforeTID

	// Suspend exclusively on plain uint64 token while live sits in the coro frame.
	token := <-resumeCh
	afterTID := coroOSThreadID()

	var errMsg string
	var sum uint64
	if token != seq {
		errMsg = fmt.Sprintf("resume token mismatch: got=%d want=%d", token, seq)
	} else if liveFreed.Load() {
		errMsg = fmt.Sprintf("sole-root cleanup fired prematurely for seq=%d", seq)
	} else {
		var err error
		sum, err = verifyCoroSolePayload(live, seq)
		if err != nil {
			errMsg = err.Error()
		}
	}
	doneTIDCh <- afterTID
	checksumCh <- sum
	errCh <- errMsg
}

// wakeOnDifferentOSThread runs wakeFn from a goroutine executing on an OS
// thread distinct from avoidTID while temporarily keeping avoidTID occupied
// so the woken coroutine is handed off to the waking M's runnext queue.
func wakeOnDifferentOSThread(avoidTID uint64, wakeFn func(), waitResumed *atomic.Bool) bool {
	const workers = 6
	var claimed atomic.Bool
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func() {
			defer wg.Done()
			tid := coroOSThreadID()
			if tid == avoidTID {
				deadline := time.Now().Add(3 * time.Millisecond)
				for !waitResumed.Load() && time.Now().Before(deadline) {
					for k := 0; k < 200; k++ {
						coroGarbageSink++
					}
				}
				return
			}
			if claimed.CompareAndSwap(false, true) {
				wakeFn()
				return
			}
			deadline := time.Now().Add(1 * time.Millisecond)
			for !waitResumed.Load() && time.Now().Before(deadline) {
				runtime.Gosched()
			}
		}()
	}
	wg.Wait()
	return claimed.Load()
}

// TestCoroCrossMSoleRootSurvival proves that a heap object whose ONLY live
// root resides in a suspended coroutine frame survives explicit GC cycles
// across a verified cross-M migration (beforeThreadID != afterThreadID),
// covering both channel-suspended goroutines and iter.Pull coroutines.
func TestCoroCrossMSoleRootSurvival(t *testing.T) {
	if runtime.GOOS == "wasip1" || runtime.GOOS == "js" || coroOSThreadID() == 0 {
		t.Skip("cross-M OS thread observation requires multi-threaded OS target")
	}
	prev := runtime.GOMAXPROCS(4)
	defer runtime.GOMAXPROCS(prev)

	t.Run("channel_suspend_cross_m", func(t *testing.T) {
		const maxAttempts = 64
		var observedBefore, observedAfter uint64
		var observedGCDelta uint32
		var observedAttempt int

		for attempt := 1; attempt <= maxAttempts; attempt++ {
			seq := uint64(0x10000 + attempt)
			suspendedTIDCh := make(chan uint64, 1)
			resumeCh := make(chan uint64)
			doneTIDCh := make(chan uint64, 1)
			checksumCh := make(chan uint64, 1)
			errCh := make(chan string, 1)
			var sibWP weak.Pointer[coroSolePayload]
			var liveFreed atomic.Bool
			var resumed atomic.Bool

			go coroSuspendChannelSoleRoot(
				seq, suspendedTIDCh, resumeCh, doneTIDCh, checksumCh, errCh, &sibWP, &liveFreed,
			)

			beforeTID := <-suspendedTIDCh
			if beforeTID == 0 {
				t.Fatal("beforeThreadID is 0")
			}
			// Ensure the worker has entered the blocking receive on resumeCh.
			runtime.Gosched()
			time.Sleep(200 * time.Microsecond)

			gcBefore, gcAfter := forceGCAndVerifySiblingCollected(t, sibWP, 2)
			if liveFreed.Load() {
				t.Fatalf("attempt %d: sole-root cleanup fired while suspended", attempt)
			}

			woke := wakeOnDifferentOSThread(beforeTID, func() {
				resumeCh <- seq
			}, &resumed)
			if !woke {
				resumeCh <- seq
			}

			afterTID := <-doneTIDCh
			resumed.Store(true)
			checksum := <-checksumCh
			errMsg := <-errCh
			if errMsg != "" {
				t.Fatalf("attempt %d: %s", attempt, errMsg)
			}
			if checksum == 0 {
				t.Fatalf("attempt %d: unexpected zero checksum", attempt)
			}
			if afterTID == 0 {
				t.Fatal("afterThreadID is 0")
			}
			if beforeTID != afterTID {
				observedBefore = beforeTID
				observedAfter = afterTID
				observedGCDelta = gcAfter - gcBefore
				observedAttempt = attempt
				break
			}
		}

		if observedBefore == 0 || observedAfter == 0 || observedBefore == observedAfter {
			t.Fatalf("failed to observe cross-M coroutine resume (beforeTID != afterTID) within %d attempts", maxAttempts)
		}
		t.Logf("channel_suspend_cross_m OK: attempt=%d beforeTID=%#x afterTID=%#x gcDelta=%d siblingCollected=true",
			observedAttempt, observedBefore, observedAfter, observedGCDelta)
	})

	t.Run("iter_pull_cross_m", func(t *testing.T) {
		const maxAttempts = 64
		var observedBefore, observedAfter uint64
		var observedGCDelta uint32
		var observedAttempt int

		for attempt := 1; attempt <= maxAttempts; attempt++ {
			seq := uint64(0x20000 + attempt)
			var sibWP weak.Pointer[coroSolePayload]
			var liveFreed atomic.Bool
			var errMsg string

			// Producer holds the ONLY strong pointer to live across yield().
			// Only plain uint64 values are yielded.
			producer := func(yield func(uint64) bool) {
				sibWP = allocUnreachableCoroSibling(seq)
				live := makeCoroSolePayload(seq, &liveFreed)
				beforeTID := coroOSThreadID()
				if !yield(beforeTID) {
					return
				}
				afterTID := coroOSThreadID()
				if liveFreed.Load() {
					errMsg = fmt.Sprintf("iter.Pull sole-root cleanup fired prematurely seq=%d", seq)
					yield(0)
					return
				}
				sum, err := verifyCoroSolePayload(live, seq)
				if err != nil {
					errMsg = err.Error()
					yield(0)
					return
				}
				if sum == 0 {
					errMsg = "zero checksum"
				}
				yield(afterTID)
			}

			next, stop := iter.Pull(producer)
			beforeTID, ok := next()
			if !ok || beforeTID == 0 {
				stop()
				t.Fatalf("attempt %d: first iter.Pull yield failed (ok=%v tid=%#x)", attempt, ok, beforeTID)
			}

			gcBefore, gcAfter := forceGCAndVerifySiblingCollected(t, sibWP, 2)
			if liveFreed.Load() {
				stop()
				t.Fatalf("attempt %d: iter.Pull sole-root cleanup fired while yielded", attempt)
			}

			var afterTID uint64
			var ok2 bool
			var resumed atomic.Bool
			woke := wakeOnDifferentOSThread(beforeTID, func() {
				afterTID, ok2 = next()
				resumed.Store(true)
			}, &resumed)
			if !woke {
				afterTID, ok2 = next()
				resumed.Store(true)
			}
			stop()

			if errMsg != "" {
				t.Fatalf("attempt %d: %s", attempt, errMsg)
			}
			if !ok2 || afterTID == 0 {
				t.Fatalf("attempt %d: second iter.Pull yield failed (ok=%v tid=%#x)", attempt, ok2, afterTID)
			}
			if beforeTID != afterTID {
				observedBefore = beforeTID
				observedAfter = afterTID
				observedGCDelta = gcAfter - gcBefore
				observedAttempt = attempt
				break
			}
		}

		if observedBefore == 0 || observedAfter == 0 || observedBefore == observedAfter {
			t.Fatalf("failed to observe cross-M iter.Pull resume (beforeTID != afterTID) within %d attempts", maxAttempts)
		}
		t.Logf("iter_pull_cross_m OK: attempt=%d beforeTID=%#x afterTID=%#x gcDelta=%d siblingCollected=true",
			observedAttempt, observedBefore, observedAfter, observedGCDelta)
	})
}
