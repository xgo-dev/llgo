package overlay_test

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// TestRuntimeStepGResumeZeroHeapAlloc compiles the real pure-Go runtime overlay
// and verifies that runtime.rtStepGResume performs ZERO Go-heap allocations
// (no OpHeapAlloc in GoIR and no gcAlloc*/gcAllocObject/rtAllocZeroed calls in
// lowered LIR).
func TestRuntimeStepGResumeZeroHeapAlloc(t *testing.T) {
	t.Parallel()
	pipe := getSharedRuntimePipeline(t, hostTarget(), freestandingOpenWorldConfig(backend.OptO2))

	goFn := pipe.coroPkg.Func("runtime.rtStepGResume")
	if !goFn.Valid() {
		t.Fatal("missing runtime.rtStepGResume in GoIR")
	}
	for bi := range goFn.NumBlocks() {
		b := goFn.Block(ssa.BlockID(bi))
		for vi := range b.NumValues() {
			v := goFn.Value(b.ValueID(vi))
			if v.Op() == goir.OpHeapAlloc {
				t.Fatalf("runtime.rtStepGResume must have 0 GoIR OpHeapAlloc, found %s in b%d:\n%s",
					v, bi, goFn.String())
			}
		}
	}

	lirFn := pipe.cgu.Func("runtime.rtStepGResume")
	if lirFn == nil {
		t.Fatal("missing runtime.rtStepGResume in lowered LIR")
	}
	for bi := range lirFn.NumBlocks() {
		b := lirFn.Block(ssa.BlockID(bi))
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op != lir.OpCall {
				continue
			}
			if strings.HasPrefix(v.AuxSym, "runtime.gcAlloc") || v.AuxSym == "runtime.rtAllocZeroed" {
				t.Fatalf("runtime.rtStepGResume must NOT call %s in LIR (b%d)",
					v.AuxSym, bi)
			}
		}
	}
}
