package dag

import (
	"context"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestSchedulerSharedWorkBudgetCoordinator(t *testing.T) {
	const limit int64 = 100
	coord := newWorkBudgetCoordinator(limit)

	var (
		inFlight atomic.Int64
		maxSeen  atomic.Int64
		exceeded atomic.Bool
		wg       sync.WaitGroup
	)
	record := func(cur int64) {
		if cur > limit {
			exceeded.Store(true)
		}
		for {
			prev := maxSeen.Load()
			if cur <= prev || maxSeen.CompareAndSwap(prev, cur) {
				break
			}
		}
	}

	const sessions = 6
	errs := make(chan error, sessions)
	for s := range sessions {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			sched := newSchedulerWithCoordinator(MemoryBudget{WorkBytes: limit}, 4, coord)
			actions := make([]Action, 4)
			for i := range actions {
				w := int64(30)
				actions[i] = Action{
					ID:       "a-" + string(rune('0'+id)) + "-" + string(rune('0'+i)),
					Stage:    "codegen",
					Priority: PriorityCodegen,
					EstBytes: w,
					Run: func(ctx context.Context) error {
						cur := inFlight.Add(w)
						record(cur)
						time.Sleep(5 * time.Millisecond)
						inFlight.Add(-w)
						return nil
					},
				}
			}
			_, err := sched.Run(context.Background(), actions)
			errs <- err
		}(s)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent shared-budget Scheduler.Run failed: %v", err)
		}
	}
	if exceeded.Load() {
		t.Fatalf("concurrent sessions exceeded shared WorkBytes=%d (peak=%d)", limit, maxSeen.Load())
	}
	if maxSeen.Load() < 60 {
		t.Fatalf("expected concurrent progress across sessions, peak=%d", maxSeen.Load())
	}
}

func TestSchedulerSharedBudgetSoloIsolationAndCancelUnblock(t *testing.T) {
	const limit int64 = 100
	coord := newWorkBudgetCoordinator(limit)

	var (
		active      atomic.Int32
		soloOverlap atomic.Bool
	)
	started := make(chan struct{})
	release := make(chan struct{})

	// Session 1 holds 40 bytes while Session 2 queues a solo oversized action (200 bytes).
	s1 := newSchedulerWithCoordinator(MemoryBudget{WorkBytes: limit}, 2, coord)
	s2 := newSchedulerWithCoordinator(MemoryBudget{WorkBytes: limit}, 2, coord)
	s3 := newSchedulerWithCoordinator(MemoryBudget{WorkBytes: limit}, 2, coord)

	s1Done := make(chan error, 1)
	go func() {
		_, err := s1.Run(context.Background(), []Action{{
			ID: "hold", EstBytes: 40,
			Run: func(ctx context.Context) error {
				active.Add(1)
				close(started)
				<-release
				active.Add(-1)
				return nil
			},
		}})
		s1Done <- err
	}()
	<-started

	// Cancel Session 2 while its solo action is queued; verify Session 3 is not starved.
	s2Ctx, s2Cancel := context.WithCancel(context.Background())
	s2Done := make(chan error, 1)
	go func() {
		_, err := s2.Run(s2Ctx, []Action{{
			ID: "solo-cancel", EstBytes: 200,
			Run: func(ctx context.Context) error {
				if active.Add(1) != 1 {
					soloOverlap.Store(true)
				}
				active.Add(-1)
				return nil
			},
		}})
		s2Done <- err
	}()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		coord.mu.Lock()
		sw := coord.soloWaiters
		coord.mu.Unlock()
		if sw == 1 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	s2Cancel()
	if err := <-s2Done; err == nil {
		t.Fatal("expected cancelled solo session to return error")
	}

	// Session 3 should now be admitted alongside Session 1 (40 + 40 <= 100).
	s3Done := make(chan error, 1)
	go func() {
		_, err := s3.Run(context.Background(), []Action{{
			ID: "peer", EstBytes: 40,
			Run: func(ctx context.Context) error {
				active.Add(1)
				active.Add(-1)
				return nil
			},
		}})
		s3Done <- err
	}()
	select {
	case err := <-s3Done:
		if err != nil {
			t.Fatalf("peer session failed after solo cancel: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("peer session starved after cancelled solo waiter")
	}

	close(release)
	if err := <-s1Done; err != nil {
		t.Fatalf("holding session failed: %v", err)
	}
	if soloOverlap.Load() {
		t.Fatal("solo action overlapped with sibling session")
	}
}

func TestTestRunHostSharesDriverWorkBudget(t *testing.T) {
	drv, err := NewDriver(DriverConfig{
		Backend:  &stubUnitBackend{},
		CacheDir: filepath.Join(t.TempDir(), "cache"),
		Memory:   MemoryBudget{WorkBytes: 96 << 20},
	})
	if err != nil {
		t.Fatalf("NewDriver: %v", err)
	}
	defer drv.Close()

	h := &testRunHost{d: drv}
	if got := h.WorkBudgetBytes(); got != 96<<20 {
		t.Fatalf("WorkBudgetBytes() = %d, want %d", got, int64(96<<20))
	}
	s1 := drv.newSessionScheduler(8)
	s2 := drv.newSessionScheduler(4)
	if s1.coord != drv.workBudget || s2.coord != drv.workBudget {
		t.Fatalf("concurrent sessions did not share driver's workBudgetCoordinator")
	}

	defDrv, err := NewDriver(DriverConfig{
		Backend:  &stubUnitBackend{},
		CacheDir: filepath.Join(t.TempDir(), "cache2"),
	})
	if err != nil {
		t.Fatalf("NewDriver(default): %v", err)
	}
	defer defDrv.Close()
	if defDrv.workBudget != processWorkBudget {
		t.Fatalf("default-budget driver did not share processWorkBudget")
	}
}
