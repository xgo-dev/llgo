// Package coro implements Stage 5 compile-time pluggable concurrency lowering
// (stackless default, stackful, or pthread) as a single forward pass over Opt goir.
package coro

import (
	"fmt"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// Mode selects the compile-time goroutine execution model.
type Mode uint8

const (
	ModeStackless Mode = iota // Default Native & Wasm (bare-metal defaults to ModeNone)
	ModeStackful              // Pooled goroutine stacks on shared G/M/P
	ModePthread               // 1:1 OS thread per goroutine
	ModeNone                  // Single-goroutine bare-metal pass-through (zero splitting)
)

func (m Mode) NeedsSplitting() bool { return m == ModeStackless }

func (m Mode) String() string {
	switch m {
	case ModeStackless:
		return "stackless"
	case ModeStackful:
		return "stackful"
	case ModePthread:
		return "pthread"
	case ModeNone:
		return "none"
	default:
		return "unknown"
	}
}

// ResumeOpt classifies the optimization policy for a package-private
// pkg.F$resume(tls, frame, retOut) -> int32 state machine (Proposal 03, section 3.1).
// Because goir.FuncPolicy does not yet carry Cold/MinSize bits, Stage 5 applies
// goir.PolicyNoInline on GoIR pkg.F$resume when classified ResumeOptColdMinSize
// and records the exact ResumeOpt on FrameLayout for Stage 6 LIR attribute
// lowering (lir.AttrCold | lir.AttrOptSize).
type ResumeOpt uint8

const (
	// ResumeOptHot compiles pkg.F$resume at normal hot optimization level
	// (neither Cold nor MinSize): always used whenever HasLoopSuspend() holds
	// (even under -Oz), and used when !Options.OptimizeSize and acyclic
	// post-suspend code contains loops or exceeds SmallBodyThreshold.
	ResumeOptHot ResumeOpt = iota
	// ResumeOptColdMinSize classifies pkg.F$resume for Cold + MinSize lowering
	// (setting goir.PolicyNoInline in GoIR and recording ResumeOptColdMinSize
	// on FrameLayout for Stage 6 lir.AttrCold | lir.AttrOptSize): used for
	// small straight-line acyclic post-suspend continuations, or when explicit
	// Options.OptimizeSize (-Oz) is enabled on a non-loop-suspending function.
	ResumeOptColdMinSize
)

func (r ResumeOpt) String() string {
	switch r {
	case ResumeOptHot:
		return "hot"
	case ResumeOptColdMinSize:
		return "cold+minsize"
	default:
		return "unknown"
	}
}

const (
	// Uniform int32 status codes returned by every pkg.F$resume(tls, frame, retOut).
	CoroDone      int32 = 0
	CoroSuspended int32 = 1

	// Per-G cframe small-frame arena eligibility limits (Proposal 03, section 3.4).
	CFrameMaxSize    int64 = 512
	CFrameMaxPtrData int64 = 512
	CFrameMaxAlign   int64 = 16

	// CoroFrameHeader.Flags bit layout (shared with runtime/overlay/sched.go):
	//   bit 0:    FrameHeaderFlagCFrame   - eligible for small cframe pool
	//   bit 1:    FrameHeaderFlagHasDefer - $resume registers $resumeUnwind defer
	//   bit 2:    FrameHeaderFlagCursorOK - eligible for O(1) activeFrame cursor (retSize <= 64B)
	//   bit 3:    FrameHeaderFlagLeaf        - runtime leaf suspend frame
	//   bit 12:   FrameHeaderFlagDeferUnwind - $deferUnwind / .$deferChain frame
	//   bits 16..31: return payload byte size (0..65535) for completion/zero-recover handoff.
	FrameHeaderFlagCFrame      uint32 = 1 << 0
	FrameHeaderFlagHasDefer    uint32 = 1 << 1
	FrameHeaderFlagCursorOK    uint32 = 1 << 2
	FrameHeaderFlagLeaf        uint32 = 1 << 3
	FrameHeaderFlagDeferUnwind uint32 = 1 << 12
	FrameHeaderFlagHasDStack   uint32 = 1 << 13
	FrameHeaderDStackOffShift         = 5
	FrameHeaderRetSizeShift           = 16
	FrameHeaderRetSizeMask     uint32 = 0xFFFF << FrameHeaderRetSizeShift
	CoroCursorMaxRetBytes      int64  = 64
	CoroMaxEncodedRetBytes     int64  = goir.CoroMaxEncodedRetBytes

	// DefaultSmallBodyThreshold is the maximum number of post-suspend non-plumbing
	// instructions allowed for an acyclic pkg.F$resume to be classified as
	// Cold + MinSize (Proposal 03, section 3.1).
	DefaultSmallBodyThreshold = 16

	// DefaultMaxInterferenceValues bounds quadratic interference-graph slot
	// coloring before falling back to O(N) linear slot assignment (Proposal 03, section 3.5).
	DefaultMaxInterferenceValues = 512

	// ResumeSymSuffix is appended to a suspending function symbol to name its
	// package-private resume function. SingleBodyResumeSymSuffix names a
	// single-body resume trampoline so PCLN and unstripped -pclntab=none Callers
	// distinguish trampolines from recursive dual-body $resume continuations.
	ResumeSymSuffix           = "$resume"
	SingleBodyResumeSymSuffix = "$sb$resume"

	// DeferUnwindSymSuffix and ResumeUnwindSymSuffix name the package-private
	// unwind-drain helpers synthesized when a suspending function has defers.
	DeferUnwindSymSuffix  = "$deferUnwind"
	ResumeUnwindSymSuffix = "$resumeUnwind"

	// Canonical runtime symbols referenced by Stage 5 lowered GoIR.
	SymRuntimeTLSPtr                     = "runtime.tlsPtr"
	SymRuntimeCoroFreeFrame              = "runtime.coroFreeFrame"
	SymRuntimeFreeCoroChain              = "runtime.rtFreeCoroChain"
	SymRuntimeEHSupersedePanicDeferChild = "runtime.ehSupersedePanicDeferChild"
)

// Options configures Stage 5 concurrency lowering.
type Options struct {
	Mode                  Mode
	Cache                 *ssa.Cache
	OptimizeSize          bool // -Os/-Oz: single-body large loop-suspending funcs and Cold+MinSize acyclic $resume
	DisableDStack         bool // Disable Per-G LIFO dstack lowering (e.g., freestanding, wasm, 32-bit, runtime)
	SmallBodyThreshold    int  // Post-suspend instruction ceiling for Cold+MinSize (0 -> DefaultSmallBodyThreshold)
	MaxInterferenceValues int  // Spill-set cap before linear slot fallback (0 -> DefaultMaxInterferenceValues)

	// Layouts, when non-nil, is populated with origSym -> *FrameLayout for every
	// lowered stackless function.
	Layouts map[string]*FrameLayout
	// RecordLayout, when non-nil, is invoked for every lowered stackless function.
	RecordLayout func(sym string, layout *FrameLayout)
}

// SuspendSite describes one potential suspension point inside a stackless function.
type SuspendSite struct {
	StateID     int32       // 1-based state index stored in frame header
	CallValue   ssa.ValueID // Suspending OpCall / OpIfaceCall / OpCallIndirect / OpChan* / OpDeferRun / OpPreemptCheck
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
	DWARFName string        // Debug slot label (currently deterministic SSA placeholder paramN/vN of Values[0] until GoIR carries source local names)
}

func (s *FrameSlot) HasPointers() bool { return s.hasPtr }

// FrameLayout defines the exact heap or Per-G cframe layout for one stackless function.
// Layout uses the target's Go pointer-storage word width (ABI.WordSize == target.Info.WordSize):
//   - 24B header on 64-bit targets AND Wasm32 W32/J32 (WordSize=8, AddrSize=4);
//   - 16B header on true 32-bit Go word targets (386, Cortex-M, riscv32; WordSize=4, AddrSize=4).
//
// PtrBitmap indexes words of size ABI.WordSize, with bit 0 always set for Child @0.
type FrameLayout struct {
	ABI          gc.CoroFrameABI
	HeaderBytes  int64 // Matches ABI.HeaderSize (16B when WordSize=4, 24B when WordSize=8)
	Size         int64
	Align        int64
	PtrData      int64  // Prefix byte length containing GC pointers (includes Child ptr @0)
	PtrBitmap    []byte // Exact GC pointer bitmap (1 bit per ABI.WordSize word; bit 0 = Child)
	useCFrame    bool
	isSingleBody bool
	Slots        []FrameSlot
	Sites        []SuspendSite

	resumeSym          string
	frameTypeID        goir.TypeID
	resultSlotOffsets  []int64
	resumeOpt          ResumeOpt
	postSuspendHasLoop bool
	postSuspendInsts   int
	promotedAllocs     []ssa.ValueID
	linearSlotFallback bool
	hasDStackAnchor    bool
	dstackAnchorOffset int64
	dstackOwnsFrame    bool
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

// isResultSlot reports whether slotIdx holds a tracked named-result pointer
// referenced by resultSlotOffsets (loaded from the frame by
// emitResumeRecoverReturn after panic+recover).
func (fl *FrameLayout) isResultSlot(slotIdx int) bool {
	if fl == nil || len(fl.resultSlotOffsets) == 0 || slotIdx < 0 || slotIdx >= len(fl.Slots) {
		return false
	}
	off := fl.Slots[slotIdx].Offset
	for _, rOff := range fl.resultSlotOffsets {
		if rOff == off {
			return true
		}
	}
	return false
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

// ResumeSym returns the package-private symbol name of the lowered resume function.
func (fl *FrameLayout) ResumeSym() string { return fl.resumeSym }

// IsSingleBody reports whether this function uses single-body lowering.
func (fl *FrameLayout) IsSingleBody() bool { return fl.isSingleBody }

// FrameTypeID returns the GoIR struct TypeID generated for this frame inside the lowered Package.
func (fl *FrameLayout) FrameTypeID() goir.TypeID { return fl.frameTypeID }

// ResumeOpt returns the hot vs Cold+MinSize optimization classification for pkg.F$resume.
func (fl *FrameLayout) ResumeOpt() ResumeOpt { return fl.resumeOpt }

// ResumeCold reports whether pkg.F$resume is classified for Cold lowering
// (Stage 5 sets goir.PolicyNoInline; Stage 6 consumes this for lir.AttrCold).
func (fl *FrameLayout) ResumeCold() bool { return fl.resumeOpt == ResumeOptColdMinSize }

// ResumeMinSize reports whether pkg.F$resume is classified for MinSize lowering
// (Stage 6 consumes this for lir.AttrOptSize).
func (fl *FrameLayout) ResumeMinSize() bool { return fl.resumeOpt == ResumeOptColdMinSize }

// PostSuspendHasLoop reports whether any natural loop is reachable after a suspend site.
func (fl *FrameLayout) PostSuspendHasLoop() bool { return fl.postSuspendHasLoop }

// PostSuspendInsts reports the count of post-suspend instructions used for hot/cold policy.
func (fl *FrameLayout) PostSuspendInsts() int { return fl.postSuspendInsts }

// PromotedAllocs returns original OpAlloc ValueIDs promoted to heap before splitting.
func (fl *FrameLayout) PromotedAllocs() []ssa.ValueID { return fl.promotedAllocs }

// UsedLinearSlotFallback reports whether spill coloring fell back to linear assignment.
func (fl *FrameLayout) UsedLinearSlotFallback() bool { return fl.linearSlotFallback }

func (fl *FrameLayout) toGoIRMeta(origSym string) goir.CoroFrameMeta {
	return goir.CoroFrameMeta{
		OrigSym:            origSym,
		ResumeSym:          fl.resumeSym,
		FrameTypeID:        fl.frameTypeID,
		HeaderBytes:        fl.HeaderBytes,
		Size:               fl.Size,
		Align:              fl.Align,
		PtrData:            fl.PtrData,
		PtrBitmap:          fl.PtrBitmap,
		ResultSlotOffsets:  fl.resultSlotOffsets,
		UseCFrame:          fl.useCFrame,
		IsSingleBody:       fl.isSingleBody,
		ResumeCold:         fl.ResumeCold(),
		ResumeMinSize:      fl.ResumeMinSize(),
		HasLoopSuspend:     fl.HasLoopSuspend(),
		PostSuspendHasLoop: fl.postSuspendHasLoop,
		PostSuspendInsts:   fl.postSuspendInsts,
		NumSites:           len(fl.Sites),
		HasDStackAnchor:    fl.hasDStackAnchor,
		DStackAnchorOffset: fl.dstackAnchorOffset,
		DStackOwnsFrame:    fl.dstackOwnsFrame,
	}
}

// LowerInto executes Stage 5 coroutine lowering directly in-place on a mutable
// working *goir.Package (for the planned shared Stage 4 -> Stage 5 mutable
// workspace pipeline). Functions proven non-suspending by facts are skipped
// with zero cloning.
func LowerInto(work *goir.Package, facts *ipa.ProgramFacts, opts Options) error {
	return lowerIntoImpl(work, facts, opts)
}

// Lower consumes a FROZEN, READ-ONLY Stage 4 Opt goir.Package and returns a
// newly frozen Stage 5 goir.Package. It NEVER mutates the input Package or its
// functions in place (deriving a target Package via pkg.Derive() which freezes
// pkg and retains unmodified functions, cloning only transformed functions into
// single-owner *goir.FuncBuilders, committing them with ReplaceFunc / AddFunc,
// and calling VerifyAndFreeze()) so upstream cached packages remain safe for
// concurrent readers across build targets.
func Lower(pkg *goir.Package, facts *ipa.ProgramFacts, opts Options) (*goir.Package, error) {
	if pkg == nil {
		return nil, fmt.Errorf("coro: nil input package")
	}
	work := pkg.Derive()
	if err := LowerInto(work, facts, opts); err != nil {
		return nil, err
	}
	if err := work.VerifyAndFreeze(); err != nil {
		return nil, fmt.Errorf("coro: final verify: %w", err)
	}
	return work, nil
}
