package dag

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/compiler"
	"github.com/xgo-dev/llgo/target"
)

func TestDAGErrLatchPrecedence(t *testing.T) {
	realErr := errors.New("cannot take the address")
	otherErr := errors.New("second real error")
	wrappedCancel := fmt.Errorf("dag: %w", context.Canceled)

	t.Run("real_before_derived_cancel", func(t *testing.T) {
		parent := context.Background()
		derived, cancel := context.WithCancel(parent)
		defer cancel()
		latch := newDAGErrLatch(parent, cancel)

		latch.Record(realErr)
		if derived.Err() == nil {
			t.Fatal("expected first error to cancel derived context")
		}
		latch.Record(context.Canceled)
		latch.Record(wrappedCancel)
		latch.Record(otherErr)
		if got := latch.Err(); !errors.Is(got, realErr) {
			t.Fatalf("latch.Err() = %v, want %v", got, realErr)
		}
	})

	t.Run("derived_cancel_upgraded_by_real", func(t *testing.T) {
		parent := context.Background()
		derived, cancel := context.WithCancel(parent)
		defer cancel()
		latch := newDAGErrLatch(parent, cancel)

		latch.Record(wrappedCancel)
		if derived.Err() == nil {
			t.Fatal("expected derived cancel to trigger cancel")
		}
		latch.Record(realErr)
		latch.Record(otherErr)
		if got := latch.Err(); !errors.Is(got, realErr) {
			t.Fatalf("latch.Err() = %v, want upgraded %v", got, realErr)
		}
	})

	t.Run("derived_cancel_only_preserved", func(t *testing.T) {
		parent := context.Background()
		_, cancel := context.WithCancel(parent)
		defer cancel()
		latch := newDAGErrLatch(parent, cancel)

		latch.Record(wrappedCancel)
		if got := latch.Err(); !errors.Is(got, context.Canceled) {
			t.Fatalf("latch.Err() = %v, want context.Canceled", got)
		}
	})

	t.Run("caller_cancel_preserved", func(t *testing.T) {
		parent, parentCancel := context.WithCancel(context.Background())
		_, cancel := context.WithCancel(parent)
		defer cancel()
		parentCancel()

		latch := newDAGErrLatch(parent, cancel)
		latch.Record(context.Canceled)
		latch.Record(realErr)
		if got := latch.Err(); !errors.Is(got, context.Canceled) {
			t.Fatalf("latch.Err() = %v, want caller context.Canceled", got)
		}
	})

	t.Run("deadline_exceeded_not_masked", func(t *testing.T) {
		parent := context.Background()
		_, cancel := context.WithCancel(parent)
		defer cancel()
		latch := newDAGErrLatch(parent, cancel)

		latch.Record(context.Canceled)
		latch.Record(context.DeadlineExceeded)
		if got := latch.Err(); !errors.Is(got, context.DeadlineExceeded) {
			t.Fatalf("latch.Err() = %v, want context.DeadlineExceeded", got)
		}
	})
}

func TestSchedulerErrorPrecedenceOverDerivedCancel(t *testing.T) {
	realErr := errors.New("root action failure")

	t.Run("sibling_derived_cancel_before_real_error", func(t *testing.T) {
		started := make(chan struct{})
		releaseReal := make(chan struct{})
		sched := NewScheduler(MemoryBudget{WorkBytes: 1 << 20}, 2)
		_, err := sched.Run(context.Background(), []Action{
			{
				ID:       "cancel-first",
				Priority: PriorityFront,
				EstBytes: 1,
				Run: func(ctx context.Context) error {
					<-started
					return fmt.Errorf("dag: %w", context.Canceled)
				},
			},
			{
				ID:       "real-second",
				Priority: PriorityFront,
				EstBytes: 1,
				Run: func(ctx context.Context) error {
					close(started)
					select {
					case <-ctx.Done():
					case <-releaseReal:
					}
					return realErr
				},
			},
		})
		close(releaseReal)
		if !errors.Is(err, realErr) {
			t.Fatalf("Scheduler.Run() err = %v, want %v", err, realErr)
		}
	})

	t.Run("runBoundedTasks_preserves_real_error", func(t *testing.T) {
		started := make(chan struct{})
		err := runBoundedTasks(context.Background(), 2, []func(context.Context) error{
			func(ctx context.Context) error {
				<-started
				return fmt.Errorf("dag: %w", context.Canceled)
			},
			func(ctx context.Context) error {
				close(started)
				<-ctx.Done()
				return realErr
			},
		})
		if !errors.Is(err, realErr) {
			t.Fatalf("runBoundedTasks() err = %v, want %v", err, realErr)
		}
	})
}

type cancelRaceFrontCompiler struct {
	compiler.Local
	depGoIRCanceled chan struct{}
	onceCanceled    sync.Once
}

func (c *cancelRaceFrontCompiler) CompilePackage(ctx context.Context, req *compiler.CompileRequest) (*compiler.CompileResult, error) {
	if req.PkgPath != "example.com/cancelrace/dep" {
		return c.Local.CompilePackage(ctx, req)
	}
	res, err := c.Local.CompilePackage(ctx, req)
	if err != nil {
		if errors.Is(err, context.Canceled) || ctx.Err() != nil {
			c.onceCanceled.Do(func() { close(c.depGoIRCanceled) })
		}
		return res, err
	}
	// After L1 export has unblocked main, stay busy in GoIR until frontCtx
	// cancels so the decoupled worker always returns context.Canceled.
	select {
	case <-ctx.Done():
		c.onceCanceled.Do(func() { close(c.depGoIRCanceled) })
		return nil, ctx.Err()
	case <-time.After(10 * time.Second):
		return nil, context.DeadlineExceeded
	}
}

func TestFrontendDecoupledPreservesDiagnosticOverDerivedCancel(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}
	modDir := t.TempDir()
	writeUnitFile(t, modDir, "go.mod", "module example.com/cancelrace\n\ngo 1.24\n")
	writeUnitFile(t, modDir, "dep/dep.go", "package dep\n\nconst Answer = 42\n")
	writeUnitFile(t, modDir, "main.go", "package main\n\nimport \"example.com/cancelrace/dep\"\n\nfunc main() { _ = &dep.Answer }\n")

	for iter := range 5 {
		cc := &cancelRaceFrontCompiler{
			Local:           compiler.Local{Backend: &stubUnitBackend{}},
			depGoIRCanceled: make(chan struct{}),
		}
		drv, err := NewDriver(DriverConfig{
			Backend:  &stubUnitBackend{},
			Compiler: cc,
			CacheDir: filepath.Join(t.TempDir(), "cache"),
		})
		if err != nil {
			t.Fatalf("iter %d: NewDriver: %v", iter, err)
		}
		cfg := build.Config{Dir: modDir, Target: spec, OptLevel: build.OptO0, Jobs: 4}
		sched := drv.newSessionScheduler(4)
		_, buildErr := drv.prepareFrontendAndIPA(context.Background(), cfg, []string{"."}, drv.diskCache, sched, &BuildMetrics{}, nil)
		drv.Close()

		if buildErr == nil {
			t.Fatalf("iter %d: expected typecheck error, got nil", iter)
		}
		if errors.Is(buildErr, context.Canceled) {
			t.Fatalf("iter %d: root diagnostic masked by derived cancellation: %v", iter, buildErr)
		}
		if !strings.Contains(buildErr.Error(), "cannot take address of dep.Answer") {
			t.Fatalf("iter %d: err = %q, want substring %q", iter, buildErr.Error(), "cannot take address of dep.Answer")
		}
		select {
		case <-cc.depGoIRCanceled:
		default:
			t.Fatalf("iter %d: expected upstream dep GoIR worker to observe derived frontCtx cancellation", iter)
		}
	}
}
