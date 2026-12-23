// Package liveness computes safepoint pointer liveness, interior-pointer base
// deduplication, shrink-wrapped shadow-stack slot coloring, and compact GC
// stack maps strictly on Layer-2 LIR (mirroring cmd/compile/internal/liveness).
package liveness

import (
	"github.com/xgo-dev/llgo/internal/bitvec"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// StackMap records the live GC pointer bitvector at one safepoint instruction.
type StackMap struct {
	LivePtrs bitvec.BitVec
	NumSlots int32
}

// Plan holds the shadow-stack slot count and per-safepoint GC stack maps for one LIR Func.
type Plan struct {
	ShadowSlots int32
	Maps        map[ssa.ValueID]StackMap
}

// Analyze computes a GC root plan for f honoring caps (skipping shadow roots
// when !caps.NeedsShadowRoots).
func Analyze(f *lir.Func, caps gc.GCModeCaps) (*Plan, error) {
	panic("not implemented")
}
