// Package rtcontract centralizes compiler-to-runtime symbol contracts and
// target-aware Stage 6 hardware intrinsic availability so Stage 2 (goir),
// Stage 4 (opt/inline), and Stage 6 (lower, lower/target) share a single source
// of truth without drifting across stages.
package rtcontract

import (
	"strings"

	"github.com/xgo-dev/llgo/target"
)

// IsWasm reports whether spec targets WebAssembly (wasip1, js, or wasm32/64).
func IsWasm(spec *target.Spec) bool {
	if spec == nil {
		return false
	}
	if spec.IsWasm() {
		return true
	}
	return spec.GOARCH == "wasm" || spec.GOARCH == "wasm32" || spec.GOARCH == "wasm64" ||
		spec.GOOS == "wasip1" || spec.GOOS == "js" ||
		strings.HasPrefix(strings.ToLower(spec.Triple), "wasm")
}

// IsARM64 reports whether spec targets AArch64 (arm64).
func IsARM64(spec *target.Spec) bool {
	return spec != nil && spec.GOARCH == "arm64"
}

// HasBaselineRoundFP reports whether the target baseline ISA provides hardware
// floating-point floor/ceil/trunc instructions without requiring optional CPU
// feature flags (ARM64 FRINT* and WebAssembly f64.{floor,ceil,trunc}).
func HasBaselineRoundFP(spec *target.Spec) bool {
	return IsARM64(spec) || IsWasm(spec)
}

// IsStage6LoweredBuiltin reports whether sym is lowered directly in Stage 6
// (hardware intrinsic, bitcast, or compiler builtin such as internal/abi.NoEscape)
// so Stage 4 inlining preserves the semantic call site.
func IsStage6LoweredBuiltin(sym string, spec *target.Spec) bool {
	return sym == "internal/abi.NoEscape" || HasStage6HardwareIntrinsic(sym, spec)
}

// HasStage6HardwareIntrinsic reports whether sym is lowered directly to a
// hardware LLVM intrinsic or bitcast in Stage 6 (internal/lower/target) for the
// given target spec. When spec is nil (target-agnostic unit tests), target-
// conditional intrinsics conservatively return true.
func HasStage6HardwareIntrinsic(sym string, spec *target.Spec) bool {
	switch sym {
	// Portable IEEE-754 / bitcast / bit-manipulation / runtime memory intrinsics.
	case "math.Sqrt", "math.Abs",
		"math.Float64bits", "math.Float64frombits", "math.Float32bits", "math.Float32frombits",
		"math/bits.TrailingZeros", "math/bits.TrailingZeros64", "math/bits.TrailingZeros32",
		"math/bits.TrailingZeros16", "math/bits.TrailingZeros8",
		"math/bits.LeadingZeros", "math/bits.LeadingZeros64", "math/bits.LeadingZeros32",
		"math/bits.LeadingZeros16", "math/bits.LeadingZeros8",
		"math/bits.OnesCount", "math/bits.OnesCount64", "math/bits.OnesCount32",
		"math/bits.OnesCount16", "math/bits.OnesCount8",
		"math/bits.ReverseBytes", "math/bits.ReverseBytes64", "math/bits.ReverseBytes32", "math/bits.ReverseBytes16",
		"math/bits.Reverse", "math/bits.Reverse64", "math/bits.Reverse32", "math/bits.Reverse16", "math/bits.Reverse8",
		"math/bits.RotateLeft", "math/bits.RotateLeft64", "math/bits.RotateLeft32",
		"math/bits.RotateLeft16", "math/bits.RotateLeft8",
		"math/bits.Mul", "math/bits.Mul64", "math/bits.Mul32",
		"internal/runtime/sys.TrailingZeros64", "internal/runtime/sys.TrailingZeros32", "internal/runtime/sys.TrailingZeros8",
		"internal/runtime/sys.LeadingZeros64", "internal/runtime/sys.LeadingZeros32", "internal/runtime/sys.LeadingZeros8",
		"internal/runtime/sys.OnesCount64", "internal/runtime/sys.OnesCount32", "internal/runtime/sys.OnesCount8",
		"internal/runtime/sys.Bswap64", "internal/runtime/sys.Bswap32",
		"runtime.gcTrailingZeros64", "runtime.memclrNoHeapPointers", "runtime.memmove":
		return true

	// Baseline FP rounding (ARM64 FRINT*, Wasm f64.{floor,ceil,trunc}).
	case "math.Floor", "math.Ceil", "math.Trunc":
		return spec == nil || HasBaselineRoundFP(spec)

	// ARM64-baseline rounding and fused multiply-add (FRINTA/FRINTN/FMADD).
	case "math.Round", "math.RoundToEven", "math.FMA":
		return spec == nil || IsARM64(spec)

	// Non-Wasm hardware atomic and pause intrinsics for pure-Go M:N runtime.
	case "runtime.rtAtomicLoad32", "runtime.rtAtomicLoadSeq32", "runtime.rtAtomicLoadRelaxed32",
		"runtime.rtAtomicStore32", "runtime.rtAtomicStoreSeq32", "runtime.rtAtomicStoreRelaxed32",
		"runtime.rtAtomicCas32", "runtime.rtAtomicXadd32", "runtime.rtAtomicXchg32",
		"runtime.rtAtomicLoad64", "runtime.rtAtomicLoadSeq64", "runtime.rtAtomicLoadRelaxed64",
		"runtime.rtAtomicStore64", "runtime.rtAtomicStoreSeq64", "runtime.rtAtomicStoreRelaxed64",
		"runtime.rtAtomicCas64", "runtime.rtAtomicXadd64", "runtime.rtAtomicXchg64",
		"runtime.rtAtomicLoadPtr", "runtime.rtAtomicStorePtr", "runtime.rtAtomicStoreRelaxedPtr",
		"runtime.rtAtomicCasPtr", "runtime.rtAtomicXchgPtr",
		"runtime.rtAtomicFence", "runtime.rtProcPause", "runtime.rtFrameAddress":
		return spec == nil || !IsWasm(spec)

	// Zero-libc Linux 64-bit clone syscall trampoline.
	case "runtime.linuxCloneThread":
		return spec != nil && spec.GOOS == "linux" && (spec.GOARCH == "amd64" || spec.GOARCH == "arm64")
	}
	return false
}

// IsNonSuspendingRuntimeIndirect identifies runtime-internal functions whose
// OpCallIndirect sites only invoke non-suspending compiler/runtime hooks
// (synthesized map hash/equal helpers or OS syscall trampolines). Their
// OpCallIndirect sites still count as GC safepoints while avoiding false
// MaySuspend propagation across allocators, map ops, and interface equality.
func IsNonSuspendingRuntimeIndirect(pkgPath, sym string) bool {
	if pkgPath == "internal/runtime/maps" {
		return true
	}
	switch sym {
	case "runtime.gcCollect",
		"runtime.gcCollectImpl",
		"runtime.ifaceEq",
		"runtime.rtTypeHash",
		"runtime.ifaceHashValue",
		"runtime.fsKeyEqual",
		"runtime.godebugNotify",
		"runtime.rtReadGodebugMetric",
		"runtime.rtCallRawFn0",
		"runtime.rtCallRawFn1",
		"runtime.rtCallFuncVal0",
		"runtime.rtCallResume",
		"runtime.rtCallCoroFn",
		"runtime.rtCallTimerFunc",
		"runtime.rtTimersPoll",
		"runtime.darwinRawCall9",
		"runtime.mapaccess1",
		"runtime.mapaccess2",
		"runtime.mapassign",
		"runtime.mapdelete",
		"runtime.mapclear",
		"runtime.mapaccess1_faststr",
		"runtime.mapaccess2_faststr",
		"runtime.mapassign_faststr",
		"runtime.mapdelete_faststr",
		"runtime.mapaccess1_fast64",
		"runtime.mapaccess2_fast64",
		"runtime.mapassign_fast64",
		"runtime.mapdelete_fast64",
		"runtime.mapaccess1_fast32",
		"runtime.mapaccess2_fast32",
		"runtime.mapassign_fast32",
		"runtime.mapdelete_fast32",
		"crypto/x509/internal/macos.syscall":
		return true
	}
	return false
}

// IsNoAllocMapsLookupSym identifies read-only SwissMap fast lookup helpers
// that skip GC shadow-stack setup when proven allocation-free.
func IsNoAllocMapsLookupSym(sym string) bool {
	switch sym {
	case "runtime.mapaccess1_faststr", "runtime.mapaccess2_faststr",
		"runtime.mapaccess1_fast64", "runtime.mapaccess2_fast64",
		"runtime.mapaccess1_fast32", "runtime.mapaccess2_fast32",
		"(*internal/runtime/maps.Map).getWithoutKeySmallFastStr",
		"internal/runtime/maps.longStringQuickEqualityTest":
		return true
	}
	return false
}

// IsAllocRuntimeSym reports whether sym is a runtime heap allocation entrypoint.
func IsAllocRuntimeSym(sym string) bool {
	switch sym {
	case "runtime.gcAlloc", "runtime.gcAllocNoScan",
		"runtime.growslice", "runtime.growsliceNoScan",
		"runtime.makemap", "runtime.makeClosure",
		"internal/runtime/maps.newobject", "internal/runtime/maps.newarray":
		return true
	}
	return false
}
