package concurrency_test

import (
	"fmt"
	"iter"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type pullItem struct {
	seq    int
	canary uint64
	note   string
}

func makePullItem(seq int) *pullItem {
	return &pullItem{
		seq:    seq,
		canary: graphCanaryMagic ^ uint64(seq*97+13),
		note:   fmt.Sprintf("pull-%d", seq),
	}
}

func verifyPullItem(it *pullItem, wantSeq int) bool {
	if it == nil || it.seq != wantSeq {
		return false
	}
	return it.canary == (graphCanaryMagic^uint64(wantSeq*97+13)) && len(it.note) > 4
}

type transferredPull struct {
	round       int
	next        func() (*pullItem, bool)
	stop        func()
	deferRan    *atomic.Int32
	expectCount int
	panicAt     int
}

func consumeL5Pull(tp transferredPull) string {
	switch tp.panicAt {
	case -2:
		if it, ok := tp.next(); !ok || !verifyPullItem(it, 1) {
			tp.stop()
			return fmt.Sprintf("L5 iter early pull1 failed rid=%d", tp.round)
		}
		tp.stop()
	case -1:
		for k := 1; k < tp.expectCount; k++ {
			if it, ok := tp.next(); !ok || !verifyPullItem(it, k) {
				tp.stop()
				return fmt.Sprintf("L5 iter normal pull %d failed rid=%d", k, tp.round)
			}
		}
		tp.stop()
	default:
		var rec any
		pulled := 1
		var bad string
		func() {
			defer func() { rec = recover() }()
			for {
				it, ok := tp.next()
				if !ok {
					break
				}
				if !verifyPullItem(it, pulled) {
					bad = fmt.Sprintf("L5 iter pre-panic mismatch rid=%d", tp.round)
					return
				}
				pulled++
			}
		}()
		if bad != "" {
			tp.stop()
			return bad
		}
		if rec != fmt.Sprintf("l5-iter-panic-%d", tp.round) || pulled != tp.panicAt {
			tp.stop()
			return fmt.Sprintf("L5 iter panic mismatch rid=%d rec=%v pulled=%d", tp.round, rec, pulled)
		}
		tp.stop()
	}
	if tp.deferRan.Load() != 1 {
		return fmt.Sprintf("L5 iter defer count=%d rid=%d", tp.deferRan.Load(), tp.round)
	}
	return ""
}

//go:noinline
func spawnEarlyStoppedPull(id int, deferTotal *atomic.Int32, cleanupCount *atomic.Int64, ch chan<- transferredPull) {
	sentinel := newGraphLeaf(uint64(id+1), 7)
	runtime.AddCleanup(sentinel, func(c *atomic.Int64) {
		c.Add(1)
	}, cleanupCount)

	df := new(atomic.Int32)
	next, stop := iter.Pull(func(yield func(*pullItem) bool) {
		defer func() {
			df.Add(1)
			deferTotal.Add(1)
		}()
		for k := 0; k < 10; k++ {
			if !verifyGraphLeaf(sentinel) {
				panic("early-stopped iterator sentinel corrupted")
			}
			if !yield(makePullItem(k)) {
				return
			}
		}
	})
	item, ok := next()
	if !ok || !verifyPullItem(item, 0) {
		panic("early-stopped iterator failed first pull")
	}
	ch <- transferredPull{round: id, next: next, stop: stop, deferRan: df}
}

//go:noinline
func spawnUnstoppedAbandonedPull(id int) {
	sentinel := newGraphLeaf(uint64(id+5000), 9)
	next, _ := iter.Pull(func(yield func(*pullItem) bool) {
		for i := 0; i < 10; i++ {
			if !verifyGraphLeaf(sentinel) {
				panic("abandoned iterator sentinel corrupted")
			}
			if !yield(makePullItem(i)) {
				return
			}
		}
	})
	item, ok := next()
	if !ok || !verifyPullItem(item, 0) {
		panic("abandoned iterator failed first pull")
	}
	// Intentionally drop next and stop without calling stop() to ensure GC
	// scanning of parked abandoned coroutines causes zero stack/root corruption.
}

// TestL4_IterPullCrossMMigrationPanicAndAbandon transfers unlocked iter.Pull
// iterators across goroutines and Ms via channels and verifies normal
// exhaustion, mid-stream panic/recover isolation, early stop defer execution,
// and unstopped abandonment under concurrent GC.
func TestL4_IterPullCrossMMigrationPanicAndAbandon(t *testing.T) {
	rounds := stressScale(24, 12, 96)
	consumers := stressScale(4, 2, 6)
	const itemsPerSeq = 8

	var firstErr atomic.Pointer[string]
	var gcStop atomic.Bool
	gcDone := make(chan struct{})
	go func() {
		defer close(gcDone)
		for !gcStop.Load() {
			runtime.GC()
			runtime.Gosched()
		}
	}()

	// Part 1 & 2: cross-goroutine/cross-M normal exhaustion and mid-stream panic/recover.
	ch := make(chan transferredPull, 8)
	var prodWG, consWG sync.WaitGroup
	var consumedRounds atomic.Int64

	prodWG.Add(1)
	go func() {
		defer prodWG.Done()
		defer close(ch)

		for r := 0; r < rounds; r++ {
			roundID := r
			panicAt := -1
			if roundID%2 == 1 {
				panicAt = itemsPerSeq / 2
			}
			deferFlag := new(atomic.Int32)
			next, stop := iter.Pull(func(yield func(*pullItem) bool) {
				defer deferFlag.Add(1)
				for i := 0; i < itemsPerSeq; i++ {
					if panicAt >= 0 && i == panicAt {
						panic(fmt.Sprintf("iter-pull-sentinel-%d", roundID))
					}
					if !yield(makePullItem(i)) {
						return
					}
				}
			})
			// Pull item 0 on producer before migrating over channel to worker Ms.
			first, ok := next()
			if !ok || !verifyPullItem(first, 0) {
				recordFirstErr(&firstErr, "round %d producer initial pull failed", roundID)
				stop()
				return
			}
			ch <- transferredPull{
				round:       roundID,
				next:        next,
				stop:        stop,
				deferRan:    deferFlag,
				expectCount: itemsPerSeq,
				panicAt:     panicAt,
			}
			if roundID&3 == 3 {
				runtime.Gosched()
			}
		}
	}()

	for c := 0; c < consumers; c++ {
		consWG.Add(1)
		go func() {
			defer consWG.Done()
			for tp := range ch {
				if tp.panicAt < 0 {
					for want := 1; want < tp.expectCount; want++ {
						it, ok := tp.next()
						if !ok || !verifyPullItem(it, want) {
							recordFirstErr(&firstErr, "round %d normal pull %d failed: ok=%v it=%+v", tp.round, want, ok, it)
							tp.stop()
							return
						}
					}
					if _, ok := tp.next(); ok {
						recordFirstErr(&firstErr, "round %d expected exhaustion", tp.round)
						tp.stop()
						return
					}
					tp.stop()
					tp.stop() // Idempotent stop after exhaustion.
					if tp.deferRan.Load() != 1 {
						recordFirstErr(&firstErr, "round %d defer count=%d want=1", tp.round, tp.deferRan.Load())
						return
					}
				} else {
					var recovered any
					pulled := 1
					func() {
						defer func() {
							recovered = recover()
						}()
						for {
							it, ok := tp.next()
							if !ok {
								break
							}
							if !verifyPullItem(it, pulled) {
								recordFirstErr(&firstErr, "round %d pre-panic item %d mismatch", tp.round, pulled)
								return
							}
							pulled++
						}
					}()
					wantPanic := fmt.Sprintf("iter-pull-sentinel-%d", tp.round)
					if recovered != wantPanic || pulled != tp.panicAt {
						recordFirstErr(&firstErr, "round %d panic mismatch: rec=%v want=%q pulled=%d/%d",
							tp.round, recovered, wantPanic, pulled, tp.panicAt)
						return
					}
					if tp.deferRan.Load() != 1 {
						recordFirstErr(&firstErr, "round %d panic defer count=%d want=1", tp.round, tp.deferRan.Load())
						return
					}
					tp.stop()
					if _, ok := tp.next(); ok {
						recordFirstErr(&firstErr, "round %d next() after panic returned ok=true", tp.round)
						return
					}
				}
				consumedRounds.Add(1)
			}
		}()
	}

	waitWGTimeout(t, &prodWG, deadlineScale(10*time.Second), "L4_iterpull_prod", nil)
	waitWGTimeout(t, &consWG, deadlineScale(10*time.Second), "L4_iterpull_cons", nil)

	// Part 3: early stop() across channels (must reclaim captured state via GC)
	// plus unstopped abandonment under GC (zero stack/root corruption).
	earlyN := stressScale(24, 12, 80)
	earlyCh := make(chan transferredPull, earlyN)
	var earlyDeferTotal atomic.Int32
	var earlyCleaned atomic.Int64
	for i := 0; i < earlyN; i++ {
		spawnEarlyStoppedPull(i, &earlyDeferTotal, &earlyCleaned, earlyCh)
	}
	close(earlyCh)
	var earlyWG sync.WaitGroup
	for w := 0; w < 2; w++ {
		earlyWG.Add(1)
		go func() {
			defer earlyWG.Done()
			for tp := range earlyCh {
				if it, ok := tp.next(); !ok || !verifyPullItem(it, 1) {
					recordFirstErr(&firstErr, "early stop second pull failed round=%d", tp.round)
					tp.stop()
					return
				}
				tp.stop()
				if tp.deferRan.Load() != 1 {
					recordFirstErr(&firstErr, "early stop defer count=%d want=1", tp.deferRan.Load())
					return
				}
			}
		}()
	}
	waitWGTimeout(t, &earlyWG, deadlineScale(5*time.Second), "L4_iterpull_early_stop", nil)

	const unstoppedN = 6
	for i := 0; i < unstoppedN; i++ {
		spawnUnstoppedAbandonedPull(i)
	}

	gcStop.Store(true)
	requireChanReady(t, gcDone, deadlineScale(5*time.Second), "L4_iterpull_gc_stop", nil)
	checkFirstErr(t, &firstErr)

	if consumedRounds.Load() != int64(rounds) {
		t.Fatalf("consumed rounds=%d want=%d", consumedRounds.Load(), rounds)
	}

	// Confirm early-stopped iterators release their captured state to GC cleanly,
	// while parked unstopped iterators survive repeated GC cycles without corrupting roots.
	for attempt := 0; attempt < 30 && earlyCleaned.Load() < int64(earlyN); attempt++ {
		runtime.GC()
		runtime.Gosched()
		tm := time.NewTimer(5 * time.Millisecond)
		<-tm.C
	}
	if earlyDeferTotal.Load() != int32(earlyN) {
		t.Fatalf("early stop defer total=%d want=%d", earlyDeferTotal.Load(), earlyN)
	}
	if earlyCleaned.Load() != int64(earlyN) {
		t.Fatalf("early-stopped iter.Pull GC reclamation=%d want=%d", earlyCleaned.Load(), earlyN)
	}

	// Verify fresh iter.Pull still functions cleanly after unstopped abandonment + GC.
	next, stop := iter.Pull(func(yield func(*pullItem) bool) {
		for i := 0; i < 4; i++ {
			if !yield(makePullItem(i)) {
				return
			}
		}
	})
	defer stop()
	for i := 0; i < 4; i++ {
		it, ok := next()
		if !ok || !verifyPullItem(it, i) {
			t.Fatalf("post-abandon iter.Pull item %d mismatch: ok=%v it=%+v", i, ok, it)
		}
	}
}
