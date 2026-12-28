package rtcontract

import (
	"fmt"
	"slices"
	"strings"
)

// SuspendClass classifies dimension 1 (MaySuspend) for a package runtime function.
type SuspendClass uint8

const (
	// SuspendNone asserts MaySuspend == false across all targets (upper-bound).
	SuspendNone SuspendClass = iota

	// SuspendLeafInitiator marks an audited //go:nosplit runtime function that
	// directly publishes a leaf suspend frame (rtPublishLeafFrame or direct caller).
	// Asserts MaySuspend == true when the scheduler is active (lower-bound).
	SuspendLeafInitiator

	// SuspendNoSplitWrapper marks an audited //go:nosplit runtime or stdlib-linkname
	// wrapper around a leaf suspend initiator.
	// Asserts MaySuspend == true when the scheduler is active (lower-bound).
	SuspendNoSplitWrapper

	// SuspendRawCallback marks an audited //go:nosplit raw ABI trampoline that
	// invokes an arbitrary user Go callback.
	SuspendRawCallback

	// SuspendCoroutine marks a non-nosplit coroutine-split runtime function.
	// Asserts MaySuspend == true when the scheduler is active (lower-bound).
	SuspendCoroutine

	// SuspendNonSuspendingIndirect marks a runtime function whose indirect calls
	// target only non-suspending compiler/runtime hooks (AttrNonSuspendingIndirect).
	// Enforces MaySuspend == false across all targets (upper-bound & anti-regression).
	SuspendNonSuspendingIndirect
)

func (c SuspendClass) String() string {
	switch c {
	case SuspendNone:
		return "NoSuspend"
	case SuspendLeafInitiator:
		return "LeafSuspendInitiator"
	case SuspendNoSplitWrapper:
		return "NoSplitSuspendWrapper"
	case SuspendRawCallback:
		return "RawCallbackSuspend"
	case SuspendCoroutine:
		return "CoroutineSuspend"
	case SuspendNonSuspendingIndirect:
		return "NonSuspendingIndirect"
	default:
		return fmt.Sprintf("SuspendClass(%d)", c)
	}
}

// AllocClass classifies dimension 2 (Alloc) for a package runtime function.
type AllocClass uint8

const (
	// AllocNone asserts MayAlloc == false across all targets (upper-bound).
	AllocNone AllocClass = iota

	// AllocRoot marks a direct runtime heap allocation entrypoint (AttrAlloc).
	// Asserts MaySafepoint == true when GC is active (lower-bound).
	AllocRoot

	// AllocMay marks a function that may directly or transitively allocate Go heap memory.
	AllocMay
)

func (c AllocClass) String() string {
	switch c {
	case AllocNone:
		return "NoAlloc"
	case AllocRoot:
		return "AllocRoot"
	case AllocMay:
		return "MayAlloc"
	default:
		return fmt.Sprintf("AllocClass(%d)", c)
	}
}

// SafepointClass classifies dimension 3 (Safepoint) for a package runtime function.
type SafepointClass uint8

const (
	// SafepointNone asserts MaySafepoint == false across all targets (upper-bound).
	SafepointNone SafepointClass = iota

	// SafepointAuditedNoGC marks a helper carrying AttrNoSafepoint that never
	// allocates or triggers GC even if a target-specific slow path acquires a lock.
	SafepointAuditedNoGC

	// SafepointLocal marks an explicit local GC safepoint (AttrLocalSafepoint).
	// Asserts MaySafepoint == true when GC is active (lower-bound).
	SafepointLocal

	// SafepointMay marks a function that may reach a GC safepoint transitively.
	SafepointMay
)

func (c SafepointClass) String() string {
	switch c {
	case SafepointNone:
		return "NoSafepoint"
	case SafepointAuditedNoGC:
		return "AuditedNoGC"
	case SafepointLocal:
		return "LocalSafepoint"
	case SafepointMay:
		return "MaySafepoint"
	default:
		return fmt.Sprintf("SafepointClass(%d)", c)
	}
}

// EscapeClass classifies dimension 4 (Escape/ReadOnly/RetAlias) for a runtime function.
type EscapeClass uint8

const (
	EscapeDefault EscapeClass = iota
	EscapeNoEscape
	EscapeReadOnly
	EscapeNoHeapArgTrap
)

func (c EscapeClass) String() string {
	switch c {
	case EscapeDefault:
		return "Default"
	case EscapeNoEscape:
		return "NoEscape"
	case EscapeReadOnly:
		return "ReadOnly"
	case EscapeNoHeapArgTrap:
		return "NoHeapArgTrap"
	default:
		return fmt.Sprintf("EscapeClass(%d)", c)
	}
}

// PanicClass classifies dimension 5 (Panic/NoReturn) for a package runtime function.
type PanicClass uint8

const (
	// PanicNone asserts IPA MayPanic == false across all targets (upper-bound).
	PanicNone PanicClass = iota

	// PanicAuditedNoUnwind marks a helper carrying AttrNoPanic verified never to
	// unwind via DWARF exception handling.
	PanicAuditedNoUnwind

	// PanicMay marks a function that may transitively panic or raise runtime faults.
	PanicMay

	// PanicDirect marks a direct panic, Goexit, or DWARF unwind initiator.
	PanicDirect

	// PanicNoReturn marks a non-returning panic/fatal entrypoint.
	PanicNoReturn

	// PanicPrePopTrap marks a non-returning trap/panic supporting shadow-frame pre-pop.
	PanicPrePopTrap
)

func (c PanicClass) String() string {
	switch c {
	case PanicNone:
		return "NoPanic"
	case PanicAuditedNoUnwind:
		return "AuditedNoUnwind"
	case PanicMay:
		return "MayPanic"
	case PanicDirect:
		return "DirectPanic"
	case PanicNoReturn:
		return "NoReturn"
	case PanicPrePopTrap:
		return "PrePopTrap"
	default:
		return fmt.Sprintf("PanicClass(%d)", c)
	}
}

// MemEffectClass classifies dimension 6 (MemEffect/WB) for a package runtime function.
type MemEffectClass uint8

const (
	MemDefault MemEffectClass = iota
	MemPure
	MemReadOnly
	// MemNoWB asserts zero direct write barriers emitted during lowering.
	MemNoWB
	// MemMutatorWB marks a mutator-side heap manipulator emitting hybrid write barriers.
	MemMutatorWB
	// MemWBHelper marks a write-barrier implementation entrypoint itself.
	MemWBHelper
)

func (c MemEffectClass) String() string {
	switch c {
	case MemDefault:
		return "Default"
	case MemPure:
		return "Pure"
	case MemReadOnly:
		return "ReadOnly"
	case MemNoWB:
		return "NoWB"
	case MemMutatorWB:
		return "MutatorWB"
	case MemWBHelper:
		return "WBHelper"
	default:
		return fmt.Sprintf("MemEffectClass(%d)", c)
	}
}

// InlineClass classifies dimension 7 (Cold/Inline) for a package runtime function.
type InlineClass uint8

const (
	InlineDefault InlineClass = iota
	InlineCrossPkg
	InlineNever
	InlineCold
	InlineColdNever
)

func (c InlineClass) String() string {
	switch c {
	case InlineDefault:
		return "Default"
	case InlineCrossPkg:
		return "CrossPkgInline"
	case InlineNever:
		return "NoInline"
	case InlineCold:
		return "Cold"
	case InlineColdNever:
		return "ColdNoInline"
	default:
		return fmt.Sprintf("InlineClass(%d)", c)
	}
}

// IntrinsicClass classifies dimension 8 (LowerIntrinsic/PureLeaf) for a runtime function.
type IntrinsicClass uint8

const (
	IntrinsicClassNone IntrinsicClass = iota
	IntrinsicClassHardware
	IntrinsicClassNoAllocMapsLookup
	// IntrinsicClassPureLeaf asserts NoSuspend, NoAlloc, NoSafepoint, and PureLeaf.
	IntrinsicClassPureLeaf
)

func (c IntrinsicClass) String() string {
	switch c {
	case IntrinsicClassNone:
		return "None"
	case IntrinsicClassHardware:
		return "HardwareIntrinsic"
	case IntrinsicClassNoAllocMapsLookup:
		return "NoAllocMapsLookup"
	case IntrinsicClassPureLeaf:
		return "PureLeaf"
	default:
		return fmt.Sprintf("IntrinsicClass(%d)", c)
	}
}

// BoundaryFlags classifies dimension 9 (Boundary/NoTLS/HasAtomic) for a runtime function.
type BoundaryFlags uint16

const (
	BoundaryNone BoundaryFlags = 0

	BoundaryNoSplit            BoundaryFlags = 1 << iota
	BoundaryNoWriteBarrier                   // //go:nowritebarrier
	BoundaryNoWriteBarrierRec                // //go:nowritebarrierrec
	BoundaryYesWriteBarrierRec               // audited boundary stopping nowritebarrierrec walk
	BoundaryExternC                          // external C / stdcall / WASI / LLVM decl
	BoundaryNonBlocking                      // //llgo:nonblocking external decl
	BoundaryNonBlockingExempt                // audited runtime exemption for blocking/callback OS symbol
	BoundaryHasAtomic                        // executes atomic instructions
	BoundaryNeedsUnwindTable                 // stack walker / unwinder needing unwind tables
	BoundaryNoTLS                            // safe without initialized Go TLS / active M/G
)

// Has reports whether f contains every flag in mask.
func (f BoundaryFlags) Has(mask BoundaryFlags) bool { return f&mask == mask }

// ContractProfile groups the 9 compiler contract dimensions for a runtime function.
type ContractProfile struct {
	Suspend   SuspendClass
	Alloc     AllocClass
	Safepoint SafepointClass
	Escape    EscapeClass
	Panic     PanicClass
	MemEffect MemEffectClass
	Inline    InlineClass
	Intrinsic IntrinsicClass
	Boundary  BoundaryFlags
}

// RuntimeFuncContract records the full 9-dimension compiler contract for a
// single function defined or declared in package runtime.
type RuntimeFuncContract struct {
	Sym string
	ContractProfile
}

// IsNoSuspend reports whether the contract forbids goroutine suspension.
func (c RuntimeFuncContract) IsNoSuspend() bool {
	return c.Suspend == SuspendNone || c.Suspend == SuspendNonSuspendingIndirect
}

// ExpectsSuspendWhenSchedActive reports whether the contract asserts a
// lower-bound MaySuspend == true when the runtime scheduler is active.
func (c RuntimeFuncContract) ExpectsSuspendWhenSchedActive() bool {
	return c.Suspend == SuspendLeafInitiator ||
		c.Suspend == SuspendNoSplitWrapper ||
		c.Suspend == SuspendCoroutine
}

// ExpectsSafepointWhenGCActive reports whether the contract asserts a
// lower-bound MaySafepoint == true when GC is active.
func (c RuntimeFuncContract) ExpectsSafepointWhenGCActive() bool {
	return c.Alloc == AllocRoot || c.Safepoint == SafepointLocal
}

// AllowsNoSplitSuspend reports whether the function is permitted to suspend
// while carrying //go:nosplit.
func (c RuntimeFuncContract) AllowsNoSplitSuspend() bool {
	return c.Suspend == SuspendLeafInitiator ||
		c.Suspend == SuspendNoSplitWrapper ||
		c.Suspend == SuspendRawCallback
}

var (
	runtimeRegistry    = make(map[string]RuntimeFuncContract, 2200)
	nonBlockingExemptC = make(map[string]struct{}, 16)
	yesWBRecBoundaries = make(map[string]struct{}, 32)
)

func registerRuntimeGroup(p ContractProfile, syms ...string) {
	for _, sym := range syms {
		if _, dup := runtimeRegistry[sym]; dup {
			panic("rtcontract: duplicate runtime contract registration for " + sym)
		}
		c := RuntimeFuncContract{Sym: sym, ContractProfile: p}
		runtimeRegistry[sym] = c
		if p.Suspend == SuspendLeafInitiator {
			mergedSymTable[sym] |= AttrLeafSuspendInitiator
		}
		if p.Boundary.Has(BoundaryNonBlockingExempt) {
			nonBlockingExemptC[sym] = struct{}{}
		}
		if p.Boundary.Has(BoundaryYesWriteBarrierRec) {
			yesWBRecBoundaries[sym] = struct{}{}
		}
	}
}

func registerRuntimeContracts(entries ...RuntimeFuncContract) {
	for _, c := range entries {
		if _, dup := runtimeRegistry[c.Sym]; dup {
			panic("rtcontract: duplicate runtime contract registration for " + c.Sym)
		}
		runtimeRegistry[c.Sym] = c
		if c.Suspend == SuspendLeafInitiator {
			mergedSymTable[c.Sym] |= AttrLeafSuspendInitiator
		}
		if c.Boundary.Has(BoundaryNonBlockingExempt) {
			nonBlockingExemptC[c.Sym] = struct{}{}
		}
		if c.Boundary.Has(BoundaryYesWriteBarrierRec) {
			yesWBRecBoundaries[c.Sym] = struct{}{}
		}
	}
}

// LookupRuntimeContract returns the closed-world 9-dimension contract for a
// package runtime function (resolving generic instantiations to their base
// declaration name when needed).
func LookupRuntimeContract(sym string) (RuntimeFuncContract, bool) {
	if c, ok := runtimeRegistry[sym]; ok {
		return c, true
	}
	base := CanonicalRuntimeBaseSym(sym)
	if base != sym {
		if c, ok := runtimeRegistry[base]; ok {
			return c, true
		}
	}
	return RuntimeFuncContract{}, false
}

// IsKnownRuntimeFunc reports whether sym is registered in the closed-world
// package runtime contract registry.
func IsKnownRuntimeFunc(sym string) bool {
	_, ok := LookupRuntimeContract(sym)
	return ok
}

// AllRuntimeContracts returns every registered package runtime contract sorted
// lexicographically by symbol name.
func AllRuntimeContracts() []RuntimeFuncContract {
	out := make([]RuntimeFuncContract, 0, len(runtimeRegistry))
	for _, c := range runtimeRegistry {
		out = append(out, c)
	}
	slices.SortFunc(out, func(a, b RuntimeFuncContract) int {
		return strings.Compare(a.Sym, b.Sym)
	})
	return out
}

// RuntimeContractCount returns the total number of registered package runtime
// contracts.
func RuntimeContractCount() int {
	return len(runtimeRegistry)
}

// IsRuntimeNonBlockingExempt reports whether targetSym is an explicitly audited
// package runtime OS substrate symbol exempted from the blocking/callback
// //llgo:nonblocking diagnostic.
func IsRuntimeNonBlockingExempt(targetSym string) bool {
	if _, ok := nonBlockingExemptC[targetSym]; ok {
		return true
	}
	if idx := strings.IndexByte(targetSym, '$'); idx > 0 {
		_, ok := nonBlockingExemptC[targetSym[:idx]]
		return ok
	}
	return false
}

// IsRuntimeLeafSuspendInitiator reports whether sym is an audited //go:nosplit
// runtime leaf suspend initiator permitted to directly call rtPublishLeafFrame.
func IsRuntimeLeafSuspendInitiator(sym string) bool {
	c, ok := LookupRuntimeContract(sym)
	return ok && c.Suspend == SuspendLeafInitiator
}

// AllowsRuntimeNoSplitSuspend reports whether sym is an audited //go:nosplit
// runtime function permitted to have MaySuspend == true.
func AllowsRuntimeNoSplitSuspend(sym string) bool {
	c, ok := LookupRuntimeContract(sym)
	return ok && c.AllowsNoSplitSuspend()
}

// IsYesWriteBarrierRecBoundary reports whether sym is an audited boundary that
// intentionally terminates //go:nowritebarrierrec transitive write-barrier walks
// inside package runtime (such as post-STW wakeups, panics, or callbacks).
func IsYesWriteBarrierRecBoundary(sym string) bool {
	if _, ok := yesWBRecBoundaries[sym]; ok {
		return true
	}
	base := CanonicalRuntimeBaseSym(sym)
	if base != sym {
		_, ok := yesWBRecBoundaries[base]
		return ok
	}
	return false
}

// IsSyntheticRuntimeSym reports whether sym is a compiler-synthesized function
// generated inside package runtime (closures, coroutine resumes, method thunks,
// package init wrappers, or lowering inline hooks) excluded from the hand-owned
// closed-world runtime symbol registry.
func IsSyntheticRuntimeSym(sym string) bool {
	if sym == "" || sym == "runtime.init" || strings.HasPrefix(sym, "runtime.init#") {
		return true
	}
	if strings.HasPrefix(sym, "__llgo.inline.") || strings.HasPrefix(sym, "__llgo.coro.") {
		return true
	}
	for _, marker := range []string{
		"$resume", "$func", "$thunk", "$gowrap", "$ctram",
		"$defer", "$spec", "$fmv", "$mval", "$mexpr", "$bound",
	} {
		if strings.Contains(sym, marker) {
			return true
		}
	}
	return false
}

// CanonicalRuntimeBaseSym strips generic type argument lists "[...]" from a
// symbol name while preserving receiver syntax, e.g.:
//   - "runtime.AddCleanup[int, string]" -> "runtime.AddCleanup"
//   - "(*runtime.atomicPointer[runtime.m]).Load" -> "(*runtime.atomicPointer).Load"
func CanonicalRuntimeBaseSym(sym string) string {
	idx := strings.IndexByte(sym, '[')
	if idx < 0 {
		return sym
	}
	var b strings.Builder
	b.Grow(len(sym))
	depth := 0
	for i := 0; i < len(sym); i++ {
		switch sym[i] {
		case '[':
			depth++
		case ']':
			if depth > 0 {
				depth--
			}
		default:
			if depth == 0 {
				b.WriteByte(sym[i])
			}
		}
	}
	return b.String()
}
