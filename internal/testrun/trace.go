package testrun

import (
	"context"
	"runtime"

	"github.com/xgo-dev/llgo/build"
)

// TestTraceSession collects unified Chrome/Perfetto build, link, and test_exec
// trace spans across sequential or parallel package test runs.
type TestTraceSession interface {
	WithTrace(ctx context.Context, pkgPath string) context.Context
	StartTestExec(pkgPath string) func(passed bool, err error)
	WriteFile(path string) error
}

// TraceHost is an optional Host extension implemented by drivers that support
// unified multi-package Chrome/Perfetto tracing in parallel test mode.
type TraceHost interface {
	StartTestTrace(maxWorkers int) TestTraceSession
}

// PoolHost is an optional Host extension implemented by drivers that coordinate
// a shared concurrency pool across concurrent BuildWithGraph calls so parallel
// test packages saturate all cores without oversubscription or tail starvation.
type PoolHost interface {
	WithConcurrencyPool(ctx context.Context, maxWorkers int) context.Context
}

// BudgetHost is an optional Host extension exposing the driver's shared
// in-flight work memory budget so parallel test runs bound concurrent build
// sessions relative to that budget without reducing per-build core utilization.
type BudgetHost interface {
	WorkBudgetBytes() int64
}

// ExecSlotHost is an optional Host extension allowing test binary execution to
// share the unified CPU concurrency budget with builds and links.
type ExecSlotHost interface {
	AcquireExecSlot(ctx context.Context) (func(), error)
}

// AffinityHost is an optional Host extension allowing parallel testrun to pass
// per-package completion-affinity priority ranks into the shared Driver pool.
type AffinityHost interface {
	WithPkgAffinity(ctx context.Context, rank int) context.Context
}

func attachConcurrencyPool(ctx context.Context, host Host, maxWorkers int) context.Context {
	if ph, ok := host.(PoolHost); ok {
		return ph.WithConcurrencyPool(ctx, maxWorkers)
	}
	return ctx
}

func attachPkgAffinity(ctx context.Context, host Host, rank int) context.Context {
	if ah, ok := host.(AffinityHost); ok {
		return ah.WithPkgAffinity(ctx, rank)
	}
	return ctx
}

func acquireTestExecSlot(ctx context.Context, host Host) (func(), error) {
	if eh, ok := host.(ExecSlotHost); ok {
		return eh.AcquireExecSlot(ctx)
	}
	return func() {}, nil
}

type testTraceCtxKey struct{}

func beginTestTrace(ctx context.Context, host Host, cfg *build.Config) (context.Context, func(*error)) {
	if cfg == nil || cfg.DebugTrace == "" {
		return ctx, func(*error) {}
	}
	th, ok := host.(TraceHost)
	if !ok {
		return ctx, func(*error) {}
	}
	tracePath := cfg.DebugTrace
	sess := th.StartTestTrace(effectiveTestTraceWorkers(*cfg))
	cfg.DebugTrace = ""
	return context.WithValue(ctx, testTraceCtxKey{}, sess), func(retErr *error) {
		if werr := sess.WriteFile(tracePath); werr != nil && retErr != nil && *retErr == nil {
			*retErr = werr
		}
	}
}

func testTraceSessionFrom(ctx context.Context) TestTraceSession {
	if ctx == nil {
		return nil
	}
	sess, _ := ctx.Value(testTraceCtxKey{}).(TestTraceSession)
	return sess
}

func traceBuildContext(ctx context.Context, pkgPath string) context.Context {
	if sess := testTraceSessionFrom(ctx); sess != nil {
		return sess.WithTrace(ctx, pkgPath)
	}
	return ctx
}

func startTraceExec(ctx context.Context, pkgPath string) func(passed bool, err error) {
	if sess := testTraceSessionFrom(ctx); sess != nil {
		return sess.StartTestExec(pkgPath)
	}
	return func(bool, error) {}
}

func effectiveTestTraceWorkers(cfg build.Config) int {
	if cfg.Jobs > 0 {
		return cfg.Jobs
	}
	return max(runtime.GOMAXPROCS(0), 1)
}
