package overlay_test

import (
	"testing"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// TestCgoCallbackStepDoesNotPublishSuspFrame verifies that the synchronous
// C-to-Go callback helpers never allocate a coroutine frame or publish a
// suspFrame. A C caller cannot resume a stackless continuation after the Go
// callback returns, so publishing a frame there strands the frame and its
// caller's coroutine chain.
func TestCgoCallbackStepDoesNotPublishSuspFrame(t *testing.T) {
	t.Parallel()
	pipe := getSharedRuntimePipeline(t, hostTarget(), freestandingOpenWorldConfig(backend.OptO2))

	for _, sym := range []string{"runtime.rtCgoCallbackStep", "runtime.rtCgoCallbackSleep"} {
		goFn := pipe.coroPkg.Func(sym)
		if !goFn.Valid() {
			t.Fatalf("missing %s in GoIR", sym)
		}
		lirFn := pipe.cgu.Func(sym)
		if lirFn == nil {
			t.Fatalf("missing %s in lowered LIR", sym)
		}
		for bi := range goFn.NumBlocks() {
			b := goFn.Block(ssa.BlockID(bi))
			for vi := range b.NumValues() {
				v := goFn.Value(b.ValueID(vi))
				if v.Op() == goir.OpCoroAllocFrame || v.Op() == goir.OpCoroSuspend {
					t.Fatalf("%s must not use %s in GoIR (b%d): %s", sym, v.Op(), bi, v)
				}
			}
		}
		for bi := range lirFn.NumBlocks() {
			b := lirFn.Block(ssa.BlockID(bi))
			for vi := range b.NumValues() {
				v := b.Value(vi)
				if v.Op != lir.OpCall {
					continue
				}
				for _, forbidden := range []string{
					"runtime.coroAllocFrame",
					"runtime.coroPoolAlloc",
					"runtime.rtPublishLeafFrame",
					"runtime.coroSuspend",
				} {
					if v.AuxSym == forbidden {
						t.Fatalf("%s must not call %s in LIR (b%d)", sym, forbidden, bi)
					}
				}
			}
		}
	}
}
