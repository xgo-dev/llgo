// Package coro implements Stage 5 compile-time pluggable concurrency lowering
// (stackless default, stackful, or pthread) as a single forward pass over Opt goir.
package coro

import (
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// Mode selects the compile-time goroutine execution model.
type Mode uint8

const (
	ModeStackless Mode = iota // Default Native, Wasm, Embedded
	ModeStackful              // Pooled goroutine stacks on shared G/M/P
	ModePthread               // 1:1 OS thread per goroutine
)

func (m Mode) NeedsSplitting() bool  { return m == ModeStackless }
func (m Mode) UsesNativeStack() bool { return m == ModeStackless }

func (m Mode) String() string {
	switch m {
	case ModeStackless:
		return "stackless"
	case ModeStackful:
		return "stackful"
	case ModePthread:
		return "pthread"
	default:
		return "unknown"
	}
}

// SuspendSite describes one potential suspension point inside a stackless function.
type SuspendSite struct {
	StateID     int32       // 1-based state index stored in frame header
	CallValue   ssa.ValueID // Suspending OpCall / OpChan* / OpPreemptCheck
	Block       ssa.BlockID
	inLoop      bool
	LiveAcross  []ssa.ValueID // SSA values live across this suspend site (post-remat)
	DeadPtrSlot []int32       // Pointer slot indices to zero-clear prior to suspending
}

func (s *SuspendSite) NeedsLoopSplit() bool { return s.inLoop }

// FrameSlot is one colored, interference-merged slot in a stackless coroutine frame.
// All GC pointer slots are packed first to minimize PtrData and PtrBitmap size.
type FrameSlot struct {
	Offset    int64
	Size      int64
	Align     int64
	Type      *goir.Type
	hasPtr    bool
	Values    []ssa.ValueID // Non-overlapping SSA values colored into this slot
	DWARFName string        // Original Go local variable name (for DW_OP_plus_uconst)
}

func (s *FrameSlot) HasPointers() bool { return s.hasPtr }

// FrameLayout defines the exact heap or Per-G cframe layout for one stackless function.
type FrameLayout struct {
	HeaderBytes int64 // Fixed 24B uniform header: {child ptr, resume u64, state i32, flags u32}
	Size        int64
	Align       int64
	PtrData     int64  // Prefix byte length containing GC pointers
	PtrBitmap   []byte // Exact GC pointer bitmap for precise root scanning
	useCFrame   bool
	Slots       []FrameSlot
	Sites       []SuspendSite
}

func (fl *FrameLayout) UsesCFrame() bool  { return fl.useCFrame }
func (fl *FrameLayout) HasPointers() bool { return fl.PtrData > 0 }

func (fl *FrameLayout) HasLoopSuspend() bool {
	for i := range fl.Sites {
		if fl.Sites[i].NeedsLoopSplit() {
			return true
		}
	}
	return false
}

func (fl *FrameLayout) PtrSlots() []FrameSlot {
	n := 0
	for n < len(fl.Slots) && fl.Slots[n].HasPointers() {
		n++
	}
	return fl.Slots[:n]
}

// Lower transforms a frozen Stage 4 Opt goir.Package according to mode.
func Lower(pkg *goir.Package, facts *ipa.ProgramFacts, mode Mode) (*goir.Package, error) {
	panic("not implemented")
}
