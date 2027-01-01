package gc

// CState encodes the single atomic per-M execution state word shared between
// mutators, Stage 6 C-call wrappers, cooperative GC STW, and sysmon retake.
type CState uint32

const (
	CStateGo       CState = 0 // Executing Go code with an attached P
	CStateInC      CState = 1 // Executing foreign C/syscall code; P still owned unless retaken
	CStateDetached CState = 2 // P was retaken by sysmon / STW; must call runtime.exitsyscall
)

// CoroStatus is the return code of private 2-symbol resume bodies (pkg.F$resume).
type CoroStatus uint8

const (
	CoroDone      CoroStatus = 0 // Frame completed normally (retOut populated if non-nil)
	CoroSuspended CoroStatus = 1 // Frame suspended again; holder retains frame
	CoroUnwind    CoroStatus = 2 // Frame exited via panic or runtime.Goexit
)

// TLSLayout describes the exact byte offsets of runtime.tlsState fields for a
// target with Go pointer-storage width goWordSize (4 or 8) and physical C
// address width physAddrSize (4 or 8).
//
// Canonical single-cache-line layout shared across Stage 5 (internal/coro),
// Stage 6 (internal/lower), and runtime/overlay (_files/runtime/sched.go):
//
//	GCFrame     @ 0
//	SuspFrame   @ 1 * goWordSize
//	CurM        @ 2 * goWordSize  (*mState, with atomic CState at offset 0)
//	CurG        @ 3 * goWordSize
//	ClosureCtx  @ 4 * goWordSize
//	CurP        @ 5 * goWordSize  (*pState, cached active P)
//	MCache      @ 6 * goWordSize  (&mp.tlab[0], cached per-M TLAB table)
//	PreemptFlag @ 7 * goWordSize  (uint32, per-M atomic preemption flag)
//	EHPending   @ 7 * goWordSize + 4 (uint32, Return-Flag EH unwind pending word)
type TLSLayout struct {
	WordSize           int64
	AddrSize           int64
	GCFrameOffset      int64 // *ShadowFrame (precise shadow stack top)
	SuspFrameOffset    int64 // unsafe.Pointer (temporary 2-symbol coro suspend frame)
	CurMOffset         int64 // *mState (current OS thread M; m.cState lives at offset 0)
	CurGOffset         int64 // unsafe.Pointer (current *g)
	ClosureCtxOffset   int64 // unsafe.Pointer (closure env slot)
	CurPOffset         int64 // unsafe.Pointer (cached active *pState)
	MCacheOffset       int64 // unsafe.Pointer (cached &mp.tlab[0])
	PreemptFlagOffset  int64 // uint32 (per-M atomic preemption flag)
	EHPendingOffset    int64 // uint32 (Return-Flag EH unwind pending flag, replaces _pad)
	MCStateOffset      int64 // uint32 offset of atomic CState word inside *mState (0)
	MCSlowOffset       int64 // uint32 offset of asymmetric slow-path bitmask inside *mState (12)
	MEHCallDepthOffset int64 // uint32 offset of direct-defer recover call depth inside *mState (16)
	Size               int64
	Align              int64
}

// TLSLayoutForTarget computes the canonical runtime.tlsState layout for a target.
func TLSLayoutForTarget(goWordSize, physAddrSize int64) TLSLayout {
	if goWordSize != 4 && goWordSize != 8 {
		panic("gc: unsupported Go word size (expected 4 or 8)")
	}
	if (physAddrSize != 2 && physAddrSize != 4 && physAddrSize != 8) || physAddrSize > goWordSize {
		panic("gc: unsupported physical address size")
	}
	return TLSLayout{
		WordSize:           goWordSize,
		AddrSize:           physAddrSize,
		GCFrameOffset:      0,
		SuspFrameOffset:    goWordSize,
		CurMOffset:         2 * goWordSize,
		CurGOffset:         3 * goWordSize,
		ClosureCtxOffset:   4 * goWordSize,
		CurPOffset:         5 * goWordSize,
		MCacheOffset:       6 * goWordSize,
		PreemptFlagOffset:  7 * goWordSize,
		EHPendingOffset:    7*goWordSize + 4,
		MCStateOffset:      0,
		MCSlowOffset:       12,
		MEHCallDepthOffset: 16,
		Size:               7*goWordSize + 8,
		Align:              goWordSize,
	}
}

// ShadowFrameLayout describes byte offsets for gc.ShadowFrame's header
// ({Prev *ShadowFrame, NSlots uint32, NRanges uint32}) and pointer slot array.
type ShadowFrameLayout struct {
	WordSize      int64
	PrevOffset    int64
	NSlotsOffset  int64
	NRangesOffset int64
	HeaderSize    int64
}

// ShadowFrameLayoutForTarget computes the canonical ShadowFrame layout for a
// target with Go word width goWordSize (4 or 8).
func ShadowFrameLayoutForTarget(goWordSize int64) ShadowFrameLayout {
	if goWordSize != 4 && goWordSize != 8 {
		panic("gc: unsupported Go word size (expected 4 or 8)")
	}
	return ShadowFrameLayout{
		WordSize:      goWordSize,
		PrevOffset:    0,
		NSlotsOffset:  goWordSize,
		NRangesOffset: goWordSize + 4,
		HeaderSize:    goWordSize + 8,
	}
}

// SlotOffset returns the byte offset of pointer slot index s inside a ShadowFrame.
func (l ShadowFrameLayout) SlotOffset(slot int32) int64 {
	return l.HeaderSize + int64(slot)*l.WordSize
}

// Per-call-site CFence 4-byte epoch constants (verify/lean/CFenceEpoch.lean).
const (
	CFenceEpochUninit    uint32 = 0           // Call site not yet probed
	CFenceEpochInitial   uint32 = 1           // First active odd epoch
	CFenceEpochStep      uint32 = 2           // Active odd epochs advance by +2
	CFenceEpochMaxActive uint32 = 0xFFFF_FFFD // Last active odd epoch before saturation
	CFenceEpochSaturated uint32 = 0xFFFF_FFFF // Permanent saturated state: always fenced
)
