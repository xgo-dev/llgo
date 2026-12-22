// Package coro implements Stage 5 compile-time pluggable concurrency lowering
// (stackless default, stackful, or pthread) as a single forward pass over Opt goir.
package coro

import (
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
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
	Type      goir.Type
	hasPtr    bool
	Values    []ssa.ValueID // Non-overlapping SSA values colored into this slot
	DWARFName string        // Original Go local variable name (for DW_OP_plus_uconst)
}

func (s *FrameSlot) HasPointers() bool { return s.hasPtr }

// FrameLayout defines the exact heap or Per-G cframe layout for one stackless function.
// Layout uses the target's Go pointer-storage word width (ABI.WordSize == target.Info.WordSize):
//   - 24B header on 64-bit targets AND Wasm32 W32/J32 (WordSize=8, AddrSize=4);
//   - 16B header on true 32-bit Go word targets (386, Cortex-M, riscv32; WordSize=4, AddrSize=4).
//
// PtrBitmap indexes words of size ABI.WordSize, with bit 0 always set for Child @0.
type FrameLayout struct {
	ABI         gc.CoroFrameABI
	HeaderBytes int64 // Matches ABI.HeaderSize (16B when WordSize=4, 24B when WordSize=8)
	Size        int64
	Align       int64
	PtrData     int64  // Prefix byte length containing GC pointers (includes Child ptr @0)
	PtrBitmap   []byte // Exact GC pointer bitmap (1 bit per ABI.WordSize word; bit 0 = Child)
	useCFrame   bool
	Slots       []FrameSlot
	Sites       []SuspendSite
}

// NewFrameLayout initializes a FrameLayout anchored to the target's Go word storage
// size (goWordSize) and physical address size (physAddrSize), with PtrBitmap bit 0
// set for the Child pointer at word 0.
func NewFrameLayout(goWordSize, physAddrSize int64) *FrameLayout {
	abi := gc.CoroFrameABIForTarget(goWordSize, physAddrSize)
	return &FrameLayout{
		ABI:         abi,
		HeaderBytes: abi.HeaderSize,
		Size:        abi.HeaderSize,
		Align:       abi.Align,
		PtrData:     abi.WordSize,
		PtrBitmap:   []byte{0x01}, // Word 0 (offset 0, width ABI.WordSize) is Child unsafe.Pointer
	}
}

// HasPtrAtWord reports whether wordIdx (offset = wordIdx * ABI.WordSize) is marked
// as a live GC pointer in PtrBitmap.
func (fl *FrameLayout) HasPtrAtWord(wordIdx int) bool {
	if wordIdx < 0 {
		return false
	}
	byteIdx := wordIdx / 8
	if byteIdx >= len(fl.PtrBitmap) {
		return false
	}
	return fl.PtrBitmap[byteIdx]&(1<<(wordIdx%8)) != 0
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

// Lower consumes a FROZEN, READ-ONLY Stage 4 Opt goir.Package and returns a
// newly frozen Stage 5 goir.Package. It NEVER mutates the input Package or its
// functions in place (deriving a target Package via pkg.Derive() which freezes
// pkg and retains unmodified functions, cloning only transformed functions into
// single-owner *goir.FuncBuilders via fn.CloneInto(dst) / CloneVariantInto,
// committing them with dst.ReplaceFunc / dst.AddFunc, and calling dst.Freeze())
// so upstream cached packages remain safe for concurrent readers across build targets.
func Lower(pkg *goir.Package, facts *ipa.ProgramFacts, mode Mode) (*goir.Package, error) {
	panic("not implemented")
}
