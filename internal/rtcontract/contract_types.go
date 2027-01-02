package rtcontract

import (
	"fmt"
	"slices"
	"strings"
)

// SuspendClass classifies goroutine suspension behavior for a package runtime
// function. Zero value (SuspendNone) enforces MaySuspend == false by default.
type SuspendClass uint8

const (
	SuspendNone                  SuspendClass = iota // MaySuspend == false (upper-bound)
	SuspendLeafInitiator                             // audited //go:nosplit direct rtPublishLeafFrame caller (lower-bound)
	SuspendNoSplitWrapper                            // audited //go:nosplit wrapper around leaf suspend initiator (lower-bound)
	SuspendRawCallback                               // audited //go:nosplit raw ABI trampoline invoking arbitrary Go callback
	SuspendCoroutine                                 // non-nosplit coroutine-split runtime function (lower-bound)
	SuspendNonSuspendingIndirect                     // synthesized from AttrNonSuspendingIndirect; MaySuspend == false
)

var suspendNames = [...]string{
	SuspendNone:                  "NoSuspend",
	SuspendLeafInitiator:         "LeafSuspendInitiator",
	SuspendNoSplitWrapper:        "NoSplitSuspendWrapper",
	SuspendRawCallback:           "RawCallbackSuspend",
	SuspendCoroutine:             "CoroutineSuspend",
	SuspendNonSuspendingIndirect: "NonSuspendingIndirect",
}

func (c SuspendClass) String() string {
	if int(c) < len(suspendNames) {
		return suspendNames[c]
	}
	return fmt.Sprintf("SuspendClass(%d)", c)
}

// AllocClass classifies opt-in allocation assertions; zero value is unchecked.
type AllocClass uint8

const (
	AllocDefault AllocClass = iota // unchecked
	AllocNone                      // MayAlloc == false (upper-bound)
	AllocRoot                      // synthesized from AttrAlloc; MayAlloc && MaySafepoint when GC active
)

var allocNames = [...]string{
	AllocDefault: "Default",
	AllocNone:    "NoAlloc",
	AllocRoot:    "AllocRoot",
}

func (c AllocClass) String() string {
	if int(c) < len(allocNames) {
		return allocNames[c]
	}
	return fmt.Sprintf("AllocClass(%d)", c)
}

// SafepointClass classifies opt-in GC safepoint assertions; zero value is unchecked.
type SafepointClass uint8

const (
	SafepointDefault SafepointClass = iota // unchecked
	SafepointNone                          // MaySafepoint == false (upper-bound)
	SafepointLocal                         // synthesized from AttrLocalSafepoint; MaySafepoint when GC active
)

var safepointNames = [...]string{
	SafepointDefault: "Default",
	SafepointNone:    "NoSafepoint",
	SafepointLocal:   "LocalSafepoint",
}

func (c SafepointClass) String() string {
	if int(c) < len(safepointNames) {
		return safepointNames[c]
	}
	return fmt.Sprintf("SafepointClass(%d)", c)
}

// PanicClass classifies opt-in panic assertions; zero value is unchecked.
type PanicClass uint8

const (
	PanicDefault PanicClass = iota // unchecked
	PanicNone                      // IPA MayPanic == false (upper-bound)
)

func (c PanicClass) String() string {
	switch c {
	case PanicDefault:
		return "Default"
	case PanicNone:
		return "NoPanic"
	default:
		return fmt.Sprintf("PanicClass(%d)", c)
	}
}

// ContractProfile holds explicit semantic overrides for a package runtime
// function. Zero values for Alloc, Safepoint, and Panic are unchecked (*Default),
// while Suspend defaults to SuspendNone.
type ContractProfile struct {
	Suspend           SuspendClass
	Alloc             AllocClass
	Safepoint         SafepointClass
	Panic             PanicClass
	NoEscape          bool
	PureLeaf          bool
	WBHelper          bool
	YesWBRecBoundary  bool
	NonBlockingExempt bool
	ExternDecl        bool
}

// RuntimeFuncContract pairs a canonical runtime symbol with its effective contract.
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

// AllowsNoSplitSuspend reports whether the function may suspend under //go:nosplit.
func (c RuntimeFuncContract) AllowsNoSplitSuspend() bool {
	return c.Suspend == SuspendLeafInitiator ||
		c.Suspend == SuspendNoSplitWrapper ||
		c.Suspend == SuspendRawCallback
}

var runtimeRegistry = make(map[string]RuntimeFuncContract, 256)

func registerRuntimeGroup(p ContractProfile, syms ...string) {
	for _, sym := range syms {
		if _, dup := runtimeRegistry[sym]; dup {
			panic("rtcontract: duplicate runtime contract registration for " + sym)
		}
		runtimeRegistry[sym] = RuntimeFuncContract{Sym: sym, ContractProfile: p}
		if p.Suspend == SuspendLeafInitiator {
			mergedSymTable[sym] |= AttrLeafSuspendInitiator
		}
	}
}

func lookupExplicit(sym string) (RuntimeFuncContract, bool) {
	if c, ok := runtimeRegistry[sym]; ok {
		return c, true
	}
	if base := CanonicalRuntimeBaseSym(sym); base != sym {
		c, ok := runtimeRegistry[base]
		return c, ok
	}
	return RuntimeFuncContract{}, false
}

// LookupRuntimeContract returns the effective compiler contract for sym,
// combining explicit overrides with symTable-owned AttrAlloc, AttrLocalSafepoint,
// and AttrNonSuspendingIndirect. It intentionally does NOT derive SafepointNone
// or PanicNone from AttrNoSafepoint/AttrNoPanic.
func LookupRuntimeContract(sym string) (RuntimeFuncContract, bool) {
	c, hasReg := lookupExplicit(sym)
	key := sym
	if hasReg {
		key = c.Sym
	}
	attr := Lookup(key)
	if attr == 0 {
		if base := CanonicalRuntimeBaseSym(key); base != key {
			if baseAttr := Lookup(base); baseAttr != 0 {
				attr = baseAttr
				key = base
			}
		}
	}
	synthesized := false
	if attr.Has(AttrAlloc) && c.Alloc == AllocDefault {
		c.Alloc = AllocRoot
		synthesized = true
	}
	if attr.Has(AttrLocalSafepoint) && c.Safepoint == SafepointDefault {
		c.Safepoint = SafepointLocal
		synthesized = true
	}
	if attr.Has(AttrNonSuspendingIndirect) && c.Suspend == SuspendNone {
		c.Suspend = SuspendNonSuspendingIndirect
		synthesized = true
	}
	if !hasReg && !synthesized {
		return RuntimeFuncContract{}, false
	}
	if c.Sym == "" {
		c.Sym = key
	}
	return c, true
}

// IsKnownRuntimeDecl reports whether sym is an audited bodyless declaration in
// package runtime (explicit ExternDecl or known in symTable/intrinsicTable).
func IsKnownRuntimeDecl(sym string) bool {
	if Lookup(sym) != 0 {
		return true
	}
	if c, ok := lookupExplicit(sym); ok && c.ExternDecl {
		return true
	}
	if base := CanonicalRuntimeBaseSym(sym); base != sym {
		return Lookup(base) != 0
	}
	return false
}

// IsWriteBarrierHelper reports whether sym is a runtime write-barrier entrypoint.
func IsWriteBarrierHelper(sym string) bool {
	c, ok := lookupExplicit(sym)
	return ok && c.WBHelper
}

// AllRuntimeContracts returns every effective package runtime contract (explicit
// overrides plus symTable-synthesized contracts) sorted lexicographically.
func AllRuntimeContracts() []RuntimeFuncContract {
	seen := make(map[string]struct{}, len(runtimeRegistry)+64)
	out := make([]RuntimeFuncContract, 0, len(runtimeRegistry)+64)
	for sym := range runtimeRegistry {
		seen[sym] = struct{}{}
		if c, ok := LookupRuntimeContract(sym); ok {
			out = append(out, c)
		}
	}
	for sym, attr := range symTable {
		if _, done := seen[sym]; done {
			continue
		}
		if attr.HasAny(AttrAlloc | AttrLocalSafepoint | AttrNonSuspendingIndirect) {
			if c, ok := LookupRuntimeContract(sym); ok {
				out = append(out, c)
			}
		}
	}
	slices.SortFunc(out, func(a, b RuntimeFuncContract) int {
		return strings.Compare(a.Sym, b.Sym)
	})
	return out
}

// RuntimeContractCount returns the total number of effective runtime contracts.
func RuntimeContractCount() int { return len(AllRuntimeContracts()) }

// IsRuntimeNonBlockingExempt reports whether targetSym is an audited runtime
// OS substrate symbol exempted from blocking/callback //llgo:nonblocking checks.
func IsRuntimeNonBlockingExempt(targetSym string) bool {
	if c, ok := runtimeRegistry[targetSym]; ok && c.NonBlockingExempt {
		return true
	}
	if idx := strings.IndexByte(targetSym, '$'); idx > 0 {
		c, ok := runtimeRegistry[targetSym[:idx]]
		return ok && c.NonBlockingExempt
	}
	return false
}

// IsRuntimeLeafParkBoundary reports whether sym is one of the centralized
// runtime leaf suspend/park boundary functions (rtPublishLeafFrame or
// rtParkCurrent*) that directly establish LocalSuspend=true on themselves
// and their direct callers.
func IsRuntimeLeafParkBoundary(sym string) bool {
	switch sym {
	case "runtime.rtPublishLeafFrame",
		"runtime.rtParkCurrent",
		"runtime.rtParkCurrentPoll",
		"runtime.rtParkCurrentForever",
		"runtime.rtParkCurrentYield":
		return true
	}
	return false
}

// IsRuntimeLeafSuspendInitiator reports whether sym is an audited //go:nosplit
// runtime leaf suspend initiator permitted to directly call rtPublishLeafFrame
// or rtParkCurrent*.
func IsRuntimeLeafSuspendInitiator(sym string) bool {
	c, ok := LookupRuntimeContract(sym)
	return ok && c.Suspend == SuspendLeafInitiator
}

// AllowsRuntimeNoSplitSuspend reports whether sym may suspend under //go:nosplit.
func AllowsRuntimeNoSplitSuspend(sym string) bool {
	c, ok := LookupRuntimeContract(sym)
	return ok && c.AllowsNoSplitSuspend()
}

// IsYesWriteBarrierRecBoundary reports whether sym terminates transitive
// //go:nowritebarrierrec walks inside package runtime.
func IsYesWriteBarrierRecBoundary(sym string) bool {
	c, ok := lookupExplicit(sym)
	return ok && c.YesWBRecBoundary
}

// IsSyntheticRuntimeSym reports whether sym is compiler-synthesized in runtime.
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

// CanonicalRuntimeBaseSym strips generic type argument lists "[...]" from sym.
func CanonicalRuntimeBaseSym(sym string) string {
	if strings.IndexByte(sym, '[') < 0 {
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
