package concurrency_test

import (
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type mutexProtectedRecord struct{ a, b, checksum int64 }

type rwProtectedState struct{ x, y, z int64 }

type immutableSnapshot struct {
	gen      uint64
	vals     [4]uint64
	checksum uint64
}

func makeSnapshot(gen, writerID uint64) *immutableSnapshot {
	s := &immutableSnapshot{gen: gen}
	var chk uint64 = 0x51a7c0de12345678 ^ gen
	for i := range s.vals {
		v := gen*31 + writerID*131 + uint64(i)*17
		s.vals[i] = v
		chk ^= v*(uint64(i)+3) + (v >> 5)
	}
	s.checksum = chk
	return s
}

func verifySnapshot(s *immutableSnapshot) bool {
	if s == nil {
		return false
	}
	var chk uint64 = 0x51a7c0de12345678 ^ s.gen
	for i, v := range s.vals {
		chk ^= v*(uint64(i)+3) + (v >> 5)
	}
	return chk == s.checksum
}

// TestL1_SyncPrimitivesInvariants verifies core synchronization invariants
// across Mutex, RWMutex, Cond, Once, sync.Map, and atomic.Pointer concurrently.
// Subtests run in parallel and respect the active GOMAXPROCS (e.g. -cpu=1,4).
func TestL1_SyncPrimitivesInvariants(t *testing.T) {
	for _, tc := range []struct {
		name string
		fn   func(*testing.T)
	}{
		{"mutex", testL1MutexInvariant},
		{"rwmutex", testL1RWMutexInvariant},
		{"cond_signal_and_broadcast", testL1CondInvariant},
		{"once", testL1OnceInvariant},
		{"sync_map", testL1SyncMapInvariant},
		{"atomic_pointer_snapshots", testL1AtomicPointerInvariant},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) { t.Parallel(); tc.fn(t) })
	}
}

func testL1MutexInvariant(t *testing.T) {
	workers := stressScale(8, 4, 16)
	iters := stressScale(400, 100, 2000)

	var mu sync.Mutex
	rec := mutexProtectedRecord{}
	var firstErr atomic.Pointer[string]
	var wg sync.WaitGroup
	start := make(chan struct{})

	for w := 0; w < workers; w++ {
		wg.Add(1)
		delta := int64(w + 1)
		go func() {
			defer wg.Done()
			<-start
			for i := 0; i < iters; i++ {
				mu.Lock()
				if rec.checksum != (rec.a ^ (rec.b * 31)) {
					mu.Unlock()
					recordFirstErr(&firstErr, "torn mutex record: %+v", rec)
					return
				}
				rec.a += delta
				rec.b++
				rec.checksum = rec.a ^ (rec.b * 31)
				mu.Unlock()
			}
		}()
	}
	close(start)
	waitWGTimeout(t, &wg, deadlineScale(5*time.Second), "L1_mutex", nil)
	checkFirstErr(t, &firstErr)

	wantB := int64(workers * iters)
	wantA := int64(workers*(workers+1)/2) * int64(iters)
	if rec.a != wantA || rec.b != wantB || rec.checksum != (wantA^(wantB*31)) {
		t.Fatalf("mutex conservation mismatch: got=%+v want=(a=%d b=%d)", rec, wantA, wantB)
	}
}

func testL1RWMutexInvariant(t *testing.T) {
	var rw sync.RWMutex
	var firstErr atomic.Pointer[string]

	// Step 1: confirm reader concurrency with zero writers contending.
	if runtime.GOARCH != "wasm" && runtime.NumCPU() >= 2 {
		var r1In, r2In, abort, overlap atomic.Int32
		var rwg sync.WaitGroup
		rwg.Add(2)
		go func() {
			defer rwg.Done()
			rw.RLock()
			defer rw.RUnlock()
			r1In.Store(1)
			for acc := uint64(1); r2In.Load() == 0 && abort.Load() == 0; {
				acc = spinMix(acc, 32)
				runtime.Gosched()
				_ = acc
			}
			if r2In.Load() == 1 {
				overlap.Store(1)
			}
		}()
		go func() {
			defer rwg.Done()
			for acc := uint64(2); r1In.Load() == 0 && abort.Load() == 0; {
				acc = spinMix(acc, 32)
				runtime.Gosched()
				_ = acc
			}
			rw.RLock()
			defer rw.RUnlock()
			if r1In.Load() == 1 {
				r2In.Store(1)
			}
		}()
		done := make(chan struct{})
		go func() { defer close(done); rwg.Wait() }()
		timer := time.NewTimer(deadlineScale(5 * time.Second))
		select {
		case <-done:
			timer.Stop()
		case <-timer.C:
			abort.Store(1)
			t.Fatalf("rwmutex concurrent reader handshake timed out (%s)", diagSummary("L1_rwmutex_readers", nil))
		}
		if overlap.Load() != 1 {
			t.Fatalf("failed to observe concurrent RWMutex readers")
		}
	}

	// Step 2: writer exclusivity and reader/writer state consistency.
	writers := stressScale(4, 2, 8)
	readers := stressScale(6, 4, 12)
	writeOps := stressScale(150, 50, 800)

	state := rwProtectedState{x: 0, y: 3, z: 3}
	var activeWriters, activeReaders atomic.Int32
	var stopReaders atomic.Bool
	var wWG, rWG sync.WaitGroup

	for r := 0; r < readers; r++ {
		rWG.Add(1)
		go func() {
			defer rWG.Done()
			for !stopReaders.Load() {
				rw.RLock()
				if activeWriters.Load() != 0 {
					rw.RUnlock()
					recordFirstErr(&firstErr, "reader observed active writer")
					return
				}
				activeReaders.Add(1)
				x, y, z := state.x, state.y, state.z
				activeReaders.Add(-1)
				rw.RUnlock()
				if y != x*7+3 || z != (x^y) {
					recordFirstErr(&firstErr, "inconsistent RWMutex state: x=%d y=%d z=%d", x, y, z)
					return
				}
				runtime.Gosched()
			}
		}()
	}

	for w := 0; w < writers; w++ {
		wWG.Add(1)
		go func() {
			defer wWG.Done()
			for i := 0; i < writeOps; i++ {
				rw.Lock()
				n := activeWriters.Add(1)
				nr := activeReaders.Load()
				if n != 1 || nr != 0 {
					activeWriters.Add(-1)
					rw.Unlock()
					recordFirstErr(&firstErr, "writer exclusivity violated: writers=%d readers=%d", n, nr)
					return
				}
				state.x++
				state.y = state.x*7 + 3
				state.z = state.x ^ state.y
				activeWriters.Add(-1)
				rw.Unlock()
			}
		}()
	}

	waitWGTimeout(t, &wWG, deadlineScale(5*time.Second), "L1_rwmutex_writers", nil)
	stopReaders.Store(true)
	waitWGTimeout(t, &rWG, deadlineScale(5*time.Second), "L1_rwmutex_readers_stop", nil)
	checkFirstErr(t, &firstErr)

	wantX := int64(writers * writeOps)
	if state.x != wantX || state.y != wantX*7+3 || state.z != (wantX^(wantX*7+3)) {
		t.Fatalf("rwmutex final state mismatch: got=%+v wantX=%d", state, wantX)
	}
}

func testL1CondInvariant(t *testing.T) {
	consumers := stressScale(4, 3, 8)
	totalItems := stressScale(400, 120, 2000)
	var mu sync.Mutex
	cond := sync.NewCond(&mu)
	var queue []int64
	closed := false
	var consumedCount, consumedSum atomic.Int64
	var cWG sync.WaitGroup

	for c := 0; c < consumers; c++ {
		cWG.Add(1)
		go func() {
			defer cWG.Done()
			for {
				mu.Lock()
				for len(queue) == 0 && !closed {
					cond.Wait()
				}
				if len(queue) == 0 && closed {
					mu.Unlock()
					return
				}
				v := queue[0]
				queue = queue[1:]
				mu.Unlock()
				consumedCount.Add(1)
				consumedSum.Add(v)
			}
		}()
	}
	for i := int64(1); i <= int64(totalItems); i++ {
		mu.Lock()
		queue = append(queue, i)
		cond.Signal()
		mu.Unlock()
	}
	mu.Lock()
	closed = true
	cond.Broadcast()
	mu.Unlock()
	waitWGTimeout(t, &cWG, deadlineScale(5*time.Second), "L1_cond_signal", nil)
	wantSum := int64(totalItems) * int64(totalItems+1) / 2
	if consumedCount.Load() != int64(totalItems) || consumedSum.Load() != wantSum {
		t.Fatalf("cond Signal mismatch: count=%d/%d sum=%d/%d",
			consumedCount.Load(), totalItems, consumedSum.Load(), wantSum)
	}

	waiters := stressScale(6, 4, 12)
	rounds := stressScale(24, 12, 80)
	var bmu sync.Mutex
	bcond := sync.NewCond(&bmu)
	var waiting, gen int
	var wakeTotal atomic.Int64
	var bWG sync.WaitGroup
	for w := 0; w < waiters; w++ {
		bWG.Add(1)
		go func() {
			defer bWG.Done()
			for r := 1; r <= rounds; r++ {
				bmu.Lock()
				waiting++
				for gen < r {
					bcond.Wait()
				}
				bmu.Unlock()
				wakeTotal.Add(1)
			}
		}()
	}
	cancel := requireDeadline(t, deadlineScale(5*time.Second), "L1_cond_broadcast", func() string {
		return fmt.Sprintf("wakeTotal=%d want=%d", wakeTotal.Load(), waiters*rounds)
	})
	defer cancel()
	for r := 1; r <= rounds; r++ {
		for {
			bmu.Lock()
			if waiting == waiters {
				waiting = 0
				gen = r
				bcond.Broadcast()
				bmu.Unlock()
				break
			}
			bmu.Unlock()
			runtime.Gosched()
		}
	}
	waitWGTimeout(t, &bWG, deadlineScale(5*time.Second), "L1_cond_broadcast_join", nil)
	if wakeTotal.Load() != int64(waiters*rounds) {
		t.Fatalf("cond Broadcast wakeup count=%d want=%d", wakeTotal.Load(), waiters*rounds)
	}
}

func testL1OnceInvariant(t *testing.T) {
	rounds := stressScale(24, 12, 96)
	contenders := stressScale(8, 4, 16)
	var firstErr atomic.Pointer[string]

	for r := 0; r < rounds; r++ {
		var once sync.Once
		var initCalls atomic.Int32
		var payload *immutableSnapshot
		start := make(chan struct{})
		var wg sync.WaitGroup
		for c := 0; c < contenders; c++ {
			wg.Add(1)
			go func(round int) {
				defer wg.Done()
				<-start
				once.Do(func() { payload = makeSnapshot(uint64(round+1), 99); initCalls.Add(1) })
				if !verifySnapshot(payload) || payload.gen != uint64(round+1) {
					recordFirstErr(&firstErr, "Once round %d observed bad payload: %+v", round, payload)
				}
			}(r)
		}
		close(start)
		waitWGTimeout(t, &wg, deadlineScale(5*time.Second), "L1_once", nil)
		checkFirstErr(t, &firstErr)
		if initCalls.Load() != 1 {
			t.Fatalf("Once round %d ran %d times, want 1", r, initCalls.Load())
		}
	}
}

func testL1SyncMapInvariant(t *testing.T) {
	workers := stressScale(6, 4, 12)
	keysPerWorker := stressScale(60, 25, 250)
	var m sync.Map
	var firstErr atomic.Pointer[string]
	var wg sync.WaitGroup

	for w := 0; w < workers; w++ {
		wg.Add(1)
		wid := w
		go func() {
			defer wg.Done()
			base := wid * 10000
			for k := 0; k < keysPerWorker; k++ {
				key := base + k
				val := int64(key*3 + 7)
				if actual, loaded := m.LoadOrStore(key, val); loaded || actual.(int64) != val {
					recordFirstErr(&firstErr, "LoadOrStore failed key=%d loaded=%v actual=%v", key, loaded, actual)
					return
				}
				prev, loaded := m.Swap(key, val+1)
				if !loaded || prev.(int64) != val {
					recordFirstErr(&firstErr, "Swap failed key=%d loaded=%v prev=%v", key, loaded, prev)
					return
				}
				if !m.CompareAndSwap(key, val+1, val+2) {
					recordFirstErr(&firstErr, "CompareAndSwap failed key=%d", key)
					return
				}
				if k%2 == 0 {
					delVal, ok := m.LoadAndDelete(key)
					if !ok || delVal.(int64) != val+2 {
						recordFirstErr(&firstErr, "LoadAndDelete failed key=%d ok=%v val=%v", key, ok, delVal)
						return
					}
				}
			}
			sharedKey := -1 - (wid % 2)
			for i := 0; i < keysPerWorker; i++ {
				for {
					curAny, ok := m.Load(sharedKey)
					if !ok {
						if _, loaded := m.LoadOrStore(sharedKey, int64(1)); !loaded {
							break
						}
						continue
					}
					cur := curAny.(int64)
					if m.CompareAndSwap(sharedKey, cur, cur+1) {
						break
					}
				}
			}
		}()
	}
	waitWGTimeout(t, &wg, deadlineScale(5*time.Second), "L1_sync_map", nil)
	checkFirstErr(t, &firstErr)

	var disjointCount int
	var sharedTotal int64
	m.Range(func(k, v any) bool {
		ki := k.(int)
		vi := v.(int64)
		if ki < 0 {
			sharedTotal += vi
			return true
		}
		if (ki%10000)%2 == 0 {
			t.Errorf("deleted even key %d remained in sync.Map", ki)
			return false
		}
		if want := int64(ki*3 + 9); vi != want {
			t.Errorf("key %d value=%d want=%d", ki, vi, want)
			return false
		}
		disjointCount++
		return true
	})
	wantDisjoint := workers * (keysPerWorker / 2)
	wantShared := int64(workers * keysPerWorker)
	if disjointCount != wantDisjoint || sharedTotal != wantShared {
		t.Fatalf("sync.Map conservation mismatch: disjoint=%d/%d shared=%d/%d",
			disjointCount, wantDisjoint, sharedTotal, wantShared)
	}
}

func testL1AtomicPointerInvariant(t *testing.T) {
	writers := stressScale(4, 2, 8)
	readers := stressScale(4, 3, 8)
	writeSteps := stressScale(250, 80, 1200)

	var ptr atomic.Pointer[immutableSnapshot]
	ptr.Store(makeSnapshot(0, 0))
	var firstErr atomic.Pointer[string]
	var stop atomic.Bool
	var reads atomic.Int64
	var wWG, rWG sync.WaitGroup

	for r := 0; r < readers; r++ {
		rWG.Add(1)
		go func(rid int) {
			defer rWG.Done()
			var lastGen uint64
			for !stop.Load() {
				snap := ptr.Load()
				if !verifySnapshot(snap) {
					recordFirstErr(&firstErr, "reader %d observed corrupt snapshot: %+v", rid, snap)
					return
				}
				if snap.gen < lastGen {
					recordFirstErr(&firstErr, "reader %d observed non-monotonic gen %d < %d", rid, snap.gen, lastGen)
					return
				}
				lastGen = snap.gen
				if reads.Add(1)&63 == 0 {
					runtime.Gosched()
				}
			}
		}(r)
	}

	for w := 0; w < writers; w++ {
		wWG.Add(1)
		wid := uint64(w + 1)
		go func() {
			defer wWG.Done()
			for i := 0; i < writeSteps; i++ {
				for {
					cur := ptr.Load()
					next := makeSnapshot(cur.gen+1, wid)
					if ptr.CompareAndSwap(cur, next) {
						break
					}
				}
			}
		}()
	}

	waitWGTimeout(t, &wWG, deadlineScale(5*time.Second), "L1_atomic_ptr_writers", nil)
	stop.Store(true)
	waitWGTimeout(t, &rWG, deadlineScale(5*time.Second), "L1_atomic_ptr_readers", nil)
	checkFirstErr(t, &firstErr)

	final := ptr.Load()
	wantGen := uint64(writers * writeSteps)
	if !verifySnapshot(final) || final.gen != wantGen {
		t.Fatalf("atomic.Pointer final snapshot mismatch: got=%+v wantGen=%d", final, wantGen)
	}
}
