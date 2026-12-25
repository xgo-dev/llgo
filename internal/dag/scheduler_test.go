package dag

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestSchedulerDependenciesPriorityAndCriticalPath(t *testing.T) {
	sched := NewScheduler(MemoryBudget{WorkBytes: 100}, 4)

	var (
		doneFront atomic.Bool
		fastDur   atomic.Int64
	)
	fastDone := make(chan struct{})
	actions := []Action{
		{
			ID: "front-fast", Stage: "front", Priority: PriorityFront, EstBytes: 10,
			Run: func(ctx context.Context) error {
				start := time.Now()
				time.Sleep(5 * time.Millisecond)
				fastDur.Store(int64(time.Since(start)))
				close(fastDone)
				return nil
			},
		},
		{
			ID: "front-slow", Stage: "front", Priority: PriorityFront, EstBytes: 10,
			Run: func(ctx context.Context) error {
				<-fastDone
				wait := max(40*time.Millisecond, time.Duration(fastDur.Load())+40*time.Millisecond)
				time.Sleep(wait)
				doneFront.Store(true)
				return nil
			},
		},
		{
			ID: "codegen", Stage: "codegen", Priority: PriorityCodegen, EstBytes: 20,
			Deps: []string{"front-fast", "front-slow"},
			Run: func(ctx context.Context) error {
				if !doneFront.Load() {
					return errors.New("codegen ran before front-slow completed")
				}
				time.Sleep(20 * time.Millisecond)
				return nil
			},
		},
		{
			ID: "link", Stage: "link", Priority: PriorityLink, EstBytes: 20,
			Deps: []string{"codegen"},
			Run: func(ctx context.Context) error {
				time.Sleep(20 * time.Millisecond)
				return nil
			},
		},
	}

	rep, err := sched.Run(context.Background(), actions)
	if err != nil {
		t.Fatalf("Scheduler.Run: %v", err)
	}
	wantCrit := []string{"front-slow", "codegen", "link"}
	if !slices.Equal(rep.CriticalPath, wantCrit) {
		t.Fatalf("CriticalPath = %v, want %v", rep.CriticalPath, wantCrit)
	}
	if rep.MaxInFlightBytes > 100 {
		t.Fatalf("MaxInFlightBytes = %d > WorkBytes 100", rep.MaxInFlightBytes)
	}
	if rep.StageWall["front"] <= 0 || rep.StageWall["codegen"] <= 0 || rep.StageWall["link"] <= 0 {
		t.Fatalf("expected non-zero per-stage wall timings: %+v", rep.StageWall)
	}
}

func TestSchedulerMemoryBudgetAndSoloOversizedAdmission(t *testing.T) {
	sched := NewScheduler(MemoryBudget{WorkBytes: 100}, 8)

	var active atomic.Int32
	var oversizedOverlap atomic.Bool
	var inFlightBytes atomic.Int64
	var budgetExceeded atomic.Bool

	makeSmall := func(id string, est int64) Action {
		return Action{
			ID: id, Stage: "codegen", Priority: PriorityCodegen, EstBytes: est,
			Run: func(ctx context.Context) error {
				active.Add(1)
				cur := inFlightBytes.Add(est)
				if cur > 100 {
					budgetExceeded.Store(true)
				}
				time.Sleep(10 * time.Millisecond)
				inFlightBytes.Add(-est)
				active.Add(-1)
				return nil
			},
		}
	}

	makeSolo := func(id string, est int64) Action {
		return Action{
			ID: id, Stage: "codegen", Priority: PriorityLink, EstBytes: est,
			Run: func(ctx context.Context) error {
				if active.Add(1) != 1 {
					oversizedOverlap.Store(true)
				}
				time.Sleep(10 * time.Millisecond)
				if active.Add(-1) != 0 {
					oversizedOverlap.Store(true)
				}
				return nil
			},
		}
	}

	actions := []Action{
		makeSmall("s1", 40),
		makeSmall("s2", 40),
		makeSmall("s3", 40),
		makeSolo("huge", 500),
		makeSolo("unestimated", 0),
		makeSmall("s4", 60),
	}

	rep, err := sched.Run(context.Background(), actions)
	if err != nil {
		t.Fatalf("Scheduler.Run: %v", err)
	}
	if budgetExceeded.Load() {
		t.Fatal("in-flight small actions exceeded WorkBytes")
	}
	if oversizedOverlap.Load() {
		t.Fatal("oversized or unestimated action overlapped with another concurrent action")
	}
	if rep.MaxInFlightBytes > 100 {
		t.Fatalf("reported MaxInFlightBytes = %d, want <= 100", rep.MaxInFlightBytes)
	}
}

func TestSchedulerValidationCyclesCancellationAndPanicRecovery(t *testing.T) {
	sched := NewScheduler(MemoryBudget{WorkBytes: 100}, 4)

	var ran atomic.Bool
	cycleActions := []Action{
		{ID: "a", Deps: []string{"b"}, Run: func(ctx context.Context) error { ran.Store(true); return nil }},
		{ID: "b", Deps: []string{"a"}, Run: func(ctx context.Context) error { ran.Store(true); return nil }},
	}
	if _, err := sched.Run(context.Background(), cycleActions); err == nil {
		t.Fatal("expected cycle error")
	}
	if ran.Load() {
		t.Fatal("cyclic graph must not start any action")
	}

	if _, err := sched.Run(context.Background(), []Action{
		{ID: "a", Deps: []string{"missing"}, Run: func(ctx context.Context) error { return nil }},
	}); err == nil {
		t.Fatal("expected unknown dependency error")
	}

	boom := errors.New("compile failed")
	var depRan atomic.Bool
	var peerSawCancel atomic.Bool
	peerStarted := make(chan struct{})
	errActions := []Action{
		{
			ID: "fail", EstBytes: 10,
			Run: func(ctx context.Context) error {
				<-peerStarted
				return boom
			},
		},
		{
			ID: "peer", EstBytes: 10,
			Run: func(ctx context.Context) error {
				close(peerStarted)
				<-ctx.Done()
				peerSawCancel.Store(true)
				return ctx.Err()
			},
		},
		{
			ID: "downstream", Deps: []string{"fail"}, EstBytes: 10,
			Run: func(ctx context.Context) error {
				depRan.Store(true)
				return nil
			},
		},
	}
	_, err := sched.Run(context.Background(), errActions)
	if !errors.Is(err, boom) {
		t.Fatalf("Run error = %v, want boom", err)
	}
	if !peerSawCancel.Load() {
		t.Fatal("peer action did not observe cancellation")
	}
	if depRan.Load() {
		t.Fatal("downstream action ran despite failed dependency")
	}

	// Panicking action (value panic and panic(nil) under GODEBUG=panicnil=1)
	// must be recovered as an error and cleanly cancel sibling actions.
	t.Run("action_panic_recovered", func(t *testing.T) {
		var siblingCanceled atomic.Bool
		ready := make(chan struct{})
		_, err := sched.Run(context.Background(), []Action{
			{
				ID: "panicker", EstBytes: 10,
				Run: func(ctx context.Context) error {
					<-ready
					panic("unexpected compiler ICE")
				},
			},
			{
				ID: "sibling", EstBytes: 10,
				Run: func(ctx context.Context) error {
					close(ready)
					<-ctx.Done()
					siblingCanceled.Store(true)
					return ctx.Err()
				},
			},
		})
		if err == nil || !strings.Contains(err.Error(), "unexpected compiler ICE") {
			t.Fatalf("panic Run error = %v, want panic message", err)
		}
		if !siblingCanceled.Load() {
			t.Fatal("sibling action did not observe cancellation after panic")
		}
	})

	t.Run("action_panic_nil_recovered", func(t *testing.T) {
		t.Setenv("GODEBUG", "panicnil=1")
		_, err := sched.Run(context.Background(), []Action{
			{
				ID: "nil-panicker", EstBytes: 10,
				Run: func(ctx context.Context) error { panic(nil) },
			},
		})
		if err == nil || !strings.Contains(err.Error(), "aborted") {
			t.Fatalf("panic(nil) Run error = %v, want aborted error", err)
		}
	})
}
