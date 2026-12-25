// Package sys defines the Go-first, zero-libc-preferred OS/arch runtime
// substrate for LLGo NewGen (Proposal 05):
//   - Canonical TLSState, C-call state word, and 2-symbol coroutine status ABI
//     layouts shared across Stage 5 (coro), Stage 6 (lower), and runtime/overlay.
//   - Per-call-site CFence 4-byte saturating epoch state machine matching
//     verify/lean/CFenceEpoch.lean.
//   - Zero-libc platform syscall tables and minimal target assembly stubs
//     (llgo_setjmp/llgo_longjmp, Linux direct syscall6).
//   - Deadlock-free BeforeFork vs. GC STW lock coordinator and host-testable
//     OS page-allocation / monotonic-clock primitives.
package sys

import (
	"sync/atomic"
	"unsafe"
)

// CState encodes the single atomic per-M execution state word shared between
// mutators, Stage 6 C-call wrappers, cooperative GC STW, and sysmon retake
// (Proposal 04 / Formal Verification Group 4).
type CState uint32

const (
	CStateGo       CState = 0 // Executing Go code with an attached P
	CStateInC      CState = 1 // Executing foreign C/syscall code; P still owned unless retaken
	CStateDetached CState = 2 // P was retaken by sysmon / STW; must call runtime.exitsyscall
)

// CoroStatus is the return code of private 2-symbol resume bodies (pkg.F$resume)
// per Proposal 03 (zero cross-package $coro bridge).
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
// Canonical hot prefix shared across Stage 5 (internal/coro), Stage 6
// (internal/lower/cabi.go), and runtime/overlay (_files/runtime/sched.go):
//
//	GCFrame    @ 0
//	SuspFrame  @ 1 * goWordSize
//	CurM       @ 2 * goWordSize  (*mState, with atomic CState at offset 0)
//	CurG       @ 3 * goWordSize
//	ClosureCtx @ 4 * goWordSize
type TLSLayout struct {
	WordSize         int64
	AddrSize         int64
	GCFrameOffset    int64 // *gc.ShadowFrame (precise shadow stack top)
	SuspFrameOffset  int64 // unsafe.Pointer (temporary 2-symbol coro suspend frame)
	CurMOffset       int64 // *mState (current OS thread M; m.cState lives at offset 0)
	CurGOffset       int64 // unsafe.Pointer (current *g)
	ClosureCtxOffset int64 // unsafe.Pointer (fallback closure env slot)
	MCStateOffset    int64 // uint32 offset of atomic CState word inside *mState (0)
	Size             int64
	Align            int64
}

// TLSLayoutForTarget computes the canonical runtime.tlsState layout for a target.
func TLSLayoutForTarget(goWordSize, physAddrSize int64) TLSLayout {
	if goWordSize != 4 && goWordSize != 8 {
		panic("sys: unsupported Go word size (expected 4 or 8)")
	}
	if (physAddrSize != 4 && physAddrSize != 8) || physAddrSize > goWordSize {
		panic("sys: unsupported physical address size")
	}
	return TLSLayout{
		WordSize:         goWordSize,
		AddrSize:         physAddrSize,
		GCFrameOffset:    0,
		SuspFrameOffset:  goWordSize,
		CurMOffset:       2 * goWordSize,
		CurGOffset:       3 * goWordSize,
		ClosureCtxOffset: 4 * goWordSize,
		MCStateOffset:    0,
		Size:             5 * goWordSize,
		Align:            goWordSize,
	}
}

// HostMState mirrors runtime.mState on the host architecture, placing the
// atomic CState word at byte offset 0 matching internal/lower/cabi.go.
type HostMState struct {
	CState atomic.Uint32
}

// HostTLSState mirrors the exact memory layout of runtime.tlsState on the host
// Go architecture (both 32-bit and 64-bit, verified via unsafe.Offsetof in sys_test.go).
type HostTLSState struct {
	GCFrame    unsafe.Pointer
	SuspFrame  unsafe.Pointer
	CurM       *HostMState
	CurG       unsafe.Pointer
	ClosureCtx unsafe.Pointer
}

// Per-call-site CFence 4-byte epoch constants (verify/lean/CFenceEpoch.lean).
const (
	CFenceEpochUninit    uint32 = 0           // Call site not yet probed
	CFenceEpochInitial   uint32 = 1           // First active odd epoch
	CFenceEpochStep      uint32 = 2           // Active odd epochs advance by +2
	CFenceEpochMaxActive uint32 = 0xFFFF_FFFD // Last active odd epoch before saturation
	CFenceEpochSaturated uint32 = 0xFFFF_FFFF // Permanent saturated state: always fenced
)

// CFenceDecision classifies the execution path chosen for one C call site.
type CFenceDecision uint8

const (
	CFenceProbe      CFenceDecision = iota // Slow path: probe target DSO unwind metadata
	CFenceDirectSafe                       // Fast path: direct C call, zero setjmp overhead
	CFenceFenced                           // Cold wrapper: push llgo_setjmp unwind fence
)

// CFenceNextEpoch advances an odd global CFence epoch by +2, saturating
// permanently at CFenceEpochSaturated (never wrapping back to 1).
func CFenceNextEpoch(cur uint32) uint32 {
	if cur >= CFenceEpochMaxActive {
		return CFenceEpochSaturated
	}
	if cur == CFenceEpochUninit {
		return CFenceEpochInitial
	}
	if cur%2 == 0 {
		// Defensive normalization: odd epochs only.
		return cur + 1
	}
	return cur + CFenceEpochStep
}

// CFenceClassifySite evaluates the inline fast-path check for a single call site.
//   - globalTok == CFenceEpochSaturated => always CFenceFenced.
//   - siteTok == globalTok              => CFenceDirectSafe.
//   - siteTok == globalTok + 1          => CFenceFenced (always even in [2..0xFFFF_FFFE]).
//   - otherwise (0 or stale epoch)      => CFenceProbe.
func CFenceClassifySite(siteTok, globalTok uint32) CFenceDecision {
	if globalTok == CFenceEpochSaturated {
		return CFenceFenced
	}
	if siteTok == globalTok && globalTok != CFenceEpochUninit {
		return CFenceDirectSafe
	}
	if globalTok != CFenceEpochUninit && siteTok == globalTok+1 {
		return CFenceFenced
	}
	return CFenceProbe
}

// CFenceController manages the process-wide CFence epoch counter with the
// mandatory synchronization ordering proved in verify/lean/CFenceEpoch.lean:
//   - Loaders MUST publish unsafe DSO metadata BEFORE calling AdvanceUnsafe.
//   - Callers MUST read t0 = Epoch() BEFORE probing DSO unwind tables, and
//     publish t0 (or t0+1) rather than a post-probe epoch.
type CFenceController struct {
	globalEpoch atomic.Uint32
}

// NewCFenceController creates a controller initialized to CFenceEpochInitial (1).
func NewCFenceController() *CFenceController {
	c := &CFenceController{}
	c.globalEpoch.Store(CFenceEpochInitial)
	return c
}

// Epoch returns the current global CFence epoch token.
func (c *CFenceController) Epoch() uint32 {
	return c.globalEpoch.Load()
}

// AdvanceUnsafe atomically advances the global epoch after an unsafe DSO/archive
// has been published, saturating permanently at CFenceEpochSaturated.
func (c *CFenceController) AdvanceUnsafe() uint32 {
	for {
		cur := c.globalEpoch.Load()
		next := CFenceNextEpoch(cur)
		if next == cur {
			return cur
		}
		if c.globalEpoch.CompareAndSwap(cur, next) {
			return next
		}
	}
}

// Decide evaluates a call site's cached token and, on probe miss, executes
// probeSafe using the strict read-epoch-before-probe ordering.
func (c *CFenceController) Decide(site *atomic.Uint32, probeSafe func() bool) CFenceDecision {
	t0 := c.globalEpoch.Load()
	if dec := CFenceClassifySite(site.Load(), t0); dec != CFenceProbe {
		return dec
	}
	if t0 == CFenceEpochSaturated {
		return CFenceFenced
	}
	safe := probeSafe != nil && probeSafe()
	if safe {
		site.Store(t0)
		return CFenceDirectSafe
	}
	site.Store(t0 + 1)
	return CFenceFenced
}
