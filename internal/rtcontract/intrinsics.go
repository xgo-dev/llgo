package rtcontract

import (
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/target"
)

// IntrinsicKind classifies target availability for symbols lowered directly to
// hardware or LLVM intrinsics in internal/lower.
type IntrinsicKind uint8

const (
	IntrinsicNone IntrinsicKind = iota
	IntrinsicPortable
	IntrinsicBaselineRoundFP
	IntrinsicARM64
	IntrinsicAMD64
	IntrinsicAMD64Or32Bit
	IntrinsicNativeAtomic
	IntrinsicNativeAtomic64
	IntrinsicNativeAtomicPtr
	IntrinsicNativeProcPause
	IntrinsicLinux64
	IntrinsicLinuxAMD64
	IntrinsicWasm
)

var intrinsicTable = map[string]IntrinsicKind{
	// Portable IEEE-754, bitcast, bit-manipulation, and runtime memory intrinsics.
	"math.Sqrt":                            IntrinsicPortable,
	"math.Abs":                             IntrinsicPortable,
	"math.Float64bits":                     IntrinsicPortable,
	"math.Float64frombits":                 IntrinsicPortable,
	"math.Float32bits":                     IntrinsicPortable,
	"math.Float32frombits":                 IntrinsicPortable,
	"math/bits.TrailingZeros":              IntrinsicPortable,
	"math/bits.TrailingZeros64":            IntrinsicPortable,
	"math/bits.TrailingZeros32":            IntrinsicPortable,
	"math/bits.TrailingZeros16":            IntrinsicPortable,
	"math/bits.TrailingZeros8":             IntrinsicPortable,
	"math/bits.LeadingZeros":               IntrinsicPortable,
	"math/bits.LeadingZeros64":             IntrinsicPortable,
	"math/bits.LeadingZeros32":             IntrinsicPortable,
	"math/bits.LeadingZeros16":             IntrinsicPortable,
	"math/bits.LeadingZeros8":              IntrinsicPortable,
	"math/bits.Len":                        IntrinsicPortable,
	"math/bits.Len64":                      IntrinsicPortable,
	"math/bits.Len32":                      IntrinsicPortable,
	"math/bits.Len16":                      IntrinsicPortable,
	"math/bits.Len8":                       IntrinsicPortable,
	"math/bits.OnesCount":                  IntrinsicPortable,
	"math/bits.OnesCount64":                IntrinsicPortable,
	"math/bits.OnesCount32":                IntrinsicPortable,
	"math/bits.OnesCount16":                IntrinsicPortable,
	"math/bits.OnesCount8":                 IntrinsicPortable,
	"math/bits.ReverseBytes":               IntrinsicPortable,
	"math/bits.ReverseBytes64":             IntrinsicPortable,
	"math/bits.ReverseBytes32":             IntrinsicPortable,
	"math/bits.ReverseBytes16":             IntrinsicPortable,
	"math/bits.Reverse":                    IntrinsicPortable,
	"math/bits.Reverse64":                  IntrinsicPortable,
	"math/bits.Reverse32":                  IntrinsicPortable,
	"math/bits.Reverse16":                  IntrinsicPortable,
	"math/bits.Reverse8":                   IntrinsicPortable,
	"math/bits.RotateLeft":                 IntrinsicPortable,
	"math/bits.RotateLeft64":               IntrinsicPortable,
	"math/bits.RotateLeft32":               IntrinsicPortable,
	"math/bits.RotateLeft16":               IntrinsicPortable,
	"math/bits.RotateLeft8":                IntrinsicPortable,
	"math/bits.Mul":                        IntrinsicPortable,
	"math/bits.Mul64":                      IntrinsicPortable,
	"math/bits.Mul32":                      IntrinsicPortable,
	"math/bits.Add":                        IntrinsicPortable,
	"math/bits.Add64":                      IntrinsicPortable,
	"math/bits.Add32":                      IntrinsicPortable,
	"math/bits.Sub":                        IntrinsicPortable,
	"math/bits.Sub64":                      IntrinsicPortable,
	"math/bits.Sub32":                      IntrinsicPortable,
	"math/bits.Div":                        IntrinsicAMD64Or32Bit,
	"math/bits.Div64":                      IntrinsicAMD64,
	"math/bits.Div32":                      IntrinsicPortable,
	"math/bits.Rem":                        IntrinsicAMD64Or32Bit,
	"math/bits.Rem64":                      IntrinsicAMD64,
	"math/bits.Rem32":                      IntrinsicPortable,
	"internal/runtime/sys.TrailingZeros64": IntrinsicPortable,
	"internal/runtime/sys.TrailingZeros32": IntrinsicPortable,
	"internal/runtime/sys.TrailingZeros8":  IntrinsicPortable,
	"internal/runtime/sys.LeadingZeros64":  IntrinsicPortable,
	"internal/runtime/sys.LeadingZeros32":  IntrinsicPortable,
	"internal/runtime/sys.LeadingZeros8":   IntrinsicPortable,
	"internal/runtime/sys.OnesCount64":     IntrinsicPortable,
	"internal/runtime/sys.OnesCount32":     IntrinsicPortable,
	"internal/runtime/sys.OnesCount8":      IntrinsicPortable,
	"internal/runtime/sys.Bswap64":         IntrinsicPortable,
	"internal/runtime/sys.Bswap32":         IntrinsicPortable,
	"runtime.gcTrailingZeros64":            IntrinsicPortable,
	"runtime.memclrNoHeapPointers":         IntrinsicPortable,
	"runtime.memmove":                      IntrinsicPortable,

	// Baseline FP rounding (ARM64 FRINT*, Wasm f64.{floor,ceil,trunc}).
	"math.Floor": IntrinsicBaselineRoundFP,
	"math.Ceil":  IntrinsicBaselineRoundFP,
	"math.Trunc": IntrinsicBaselineRoundFP,

	// ARM64-baseline rounding and fused multiply-add (FRINTA/FRINTN/FMADD).
	"math.Round":       IntrinsicARM64,
	"math.RoundToEven": IntrinsicARM64,
	"math.FMA":         IntrinsicARM64,

	// Native (non-freestanding, non-Wasm) runtime atomic, fence, and frame intrinsics.
	"runtime.rtAtomicLoad32":          IntrinsicNativeAtomic,
	"runtime.rtAtomicLoadSeq32":       IntrinsicNativeAtomic,
	"runtime.rtAtomicLoadRelaxed32":   IntrinsicNativeAtomic,
	"runtime.rtAtomicStore32":         IntrinsicNativeAtomic,
	"runtime.rtAtomicStoreSeq32":      IntrinsicNativeAtomic,
	"runtime.rtAtomicStoreRelaxed32":  IntrinsicNativeAtomic,
	"runtime.rtAtomicCas32":           IntrinsicNativeAtomic,
	"runtime.rtAtomicXadd32":          IntrinsicNativeAtomic,
	"runtime.rtAtomicXchg32":          IntrinsicNativeAtomic,
	"runtime.rtAtomicLoad64":          IntrinsicNativeAtomic,
	"runtime.rtAtomicLoadSeq64":       IntrinsicNativeAtomic,
	"runtime.rtAtomicLoadRelaxed64":   IntrinsicNativeAtomic,
	"runtime.rtAtomicStore64":         IntrinsicNativeAtomic,
	"runtime.rtAtomicStoreSeq64":      IntrinsicNativeAtomic,
	"runtime.rtAtomicStoreRelaxed64":  IntrinsicNativeAtomic,
	"runtime.rtAtomicCas64":           IntrinsicNativeAtomic,
	"runtime.rtAtomicXadd64":          IntrinsicNativeAtomic,
	"runtime.rtAtomicXchg64":          IntrinsicNativeAtomic,
	"runtime.rtAtomicLoadPtr":         IntrinsicNativeAtomic,
	"runtime.rtAtomicLoadRelaxedPtr":  IntrinsicNativeAtomic,
	"runtime.rtAtomicStorePtr":        IntrinsicNativeAtomic,
	"runtime.rtAtomicStoreRelaxedPtr": IntrinsicNativeAtomic,
	"runtime.rtAtomicCasPtr":          IntrinsicNativeAtomic,
	"runtime.rtAtomicXchgPtr":         IntrinsicNativeAtomic,
	"runtime.rtAtomicFence":           IntrinsicNativeAtomic,
	"runtime.rtFrameAddress":          IntrinsicNativeAtomic,
	"runtime.rtProcPause":             IntrinsicNativeProcPause,

	// Stdlib 32-bit hardware atomics (sync/atomic and internal/runtime/atomic).
	"sync/atomic.LoadInt32":              IntrinsicNativeAtomic,
	"sync/atomic.LoadUint32":             IntrinsicNativeAtomic,
	"internal/runtime/atomic.Load":       IntrinsicNativeAtomic,
	"internal/runtime/atomic.Loadint32":  IntrinsicNativeAtomic,
	"internal/runtime/atomic.LoadAcq":    IntrinsicNativeAtomic,
	"sync/atomic.StoreInt32":             IntrinsicNativeAtomic,
	"sync/atomic.StoreUint32":            IntrinsicNativeAtomic,
	"internal/runtime/atomic.Store":      IntrinsicNativeAtomic,
	"internal/runtime/atomic.Storeint32": IntrinsicNativeAtomic,
	"internal/runtime/atomic.StoreRel":   IntrinsicNativeAtomic,
	"sync/atomic.AddInt32":               IntrinsicNativeAtomic,
	"sync/atomic.AddUint32":              IntrinsicNativeAtomic,
	"internal/runtime/atomic.Xadd":       IntrinsicNativeAtomic,
	"internal/runtime/atomic.Xaddint32":  IntrinsicNativeAtomic,
	"sync/atomic.SwapInt32":              IntrinsicNativeAtomic,
	"sync/atomic.SwapUint32":             IntrinsicNativeAtomic,
	"internal/runtime/atomic.Xchg":       IntrinsicNativeAtomic,
	"internal/runtime/atomic.Xchgint32":  IntrinsicNativeAtomic,
	"sync/atomic.CompareAndSwapInt32":    IntrinsicNativeAtomic,
	"sync/atomic.CompareAndSwapUint32":   IntrinsicNativeAtomic,
	"internal/runtime/atomic.Cas":        IntrinsicNativeAtomic,
	"internal/runtime/atomic.Casint32":   IntrinsicNativeAtomic,
	"internal/runtime/atomic.CasRel":     IntrinsicNativeAtomic,

	// Stdlib 64-bit hardware atomics (require 64-bit word size so 32-bit targets
	// preserve out-of-line 8-byte alignment checks).
	"sync/atomic.LoadInt64":              IntrinsicNativeAtomic64,
	"sync/atomic.LoadUint64":             IntrinsicNativeAtomic64,
	"internal/runtime/atomic.Load64":     IntrinsicNativeAtomic64,
	"internal/runtime/atomic.Loadint64":  IntrinsicNativeAtomic64,
	"internal/runtime/atomic.LoadAcq64":  IntrinsicNativeAtomic64,
	"sync/atomic.StoreInt64":             IntrinsicNativeAtomic64,
	"sync/atomic.StoreUint64":            IntrinsicNativeAtomic64,
	"internal/runtime/atomic.Store64":    IntrinsicNativeAtomic64,
	"internal/runtime/atomic.Storeint64": IntrinsicNativeAtomic64,
	"internal/runtime/atomic.StoreRel64": IntrinsicNativeAtomic64,
	"sync/atomic.AddInt64":               IntrinsicNativeAtomic64,
	"sync/atomic.AddUint64":              IntrinsicNativeAtomic64,
	"internal/runtime/atomic.Xadd64":     IntrinsicNativeAtomic64,
	"internal/runtime/atomic.Xaddint64":  IntrinsicNativeAtomic64,
	"sync/atomic.SwapInt64":              IntrinsicNativeAtomic64,
	"sync/atomic.SwapUint64":             IntrinsicNativeAtomic64,
	"internal/runtime/atomic.Xchg64":     IntrinsicNativeAtomic64,
	"internal/runtime/atomic.Xchgint64":  IntrinsicNativeAtomic64,
	"sync/atomic.CompareAndSwapInt64":    IntrinsicNativeAtomic64,
	"sync/atomic.CompareAndSwapUint64":   IntrinsicNativeAtomic64,
	"internal/runtime/atomic.Cas64":      IntrinsicNativeAtomic64,
	"internal/runtime/atomic.Casint64":   IntrinsicNativeAtomic64,

	// Stdlib uintptr/uint hardware atomics.
	"sync/atomic.LoadUintptr":                 IntrinsicNativeAtomic,
	"internal/runtime/atomic.Loaduintptr":     IntrinsicNativeAtomic,
	"internal/runtime/atomic.Loaduint":        IntrinsicNativeAtomic,
	"internal/runtime/atomic.LoadAcquintptr":  IntrinsicNativeAtomic,
	"sync/atomic.StoreUintptr":                IntrinsicNativeAtomic,
	"internal/runtime/atomic.Storeuintptr":    IntrinsicNativeAtomic,
	"internal/runtime/atomic.StoreReluintptr": IntrinsicNativeAtomic,
	"sync/atomic.AddUintptr":                  IntrinsicNativeAtomic,
	"internal/runtime/atomic.Xadduintptr":     IntrinsicNativeAtomic,
	"sync/atomic.SwapUintptr":                 IntrinsicNativeAtomic,
	"internal/runtime/atomic.Xchguintptr":     IntrinsicNativeAtomic,
	"sync/atomic.CompareAndSwapUintptr":       IntrinsicNativeAtomic,
	"internal/runtime/atomic.Casuintptr":      IntrinsicNativeAtomic,

	// Read-only pointer atomic loads (no write barrier required; gated on PtrSize == WordSize).
	"sync/atomic.LoadPointer":       IntrinsicNativeAtomicPtr,
	"internal/runtime/atomic.Loadp": IntrinsicNativeAtomicPtr,

	// Linux inline-asm syscall/signal trampolines and Wasm memory intrinsics.
	"runtime.linuxCloneThread":  IntrinsicLinux64,
	"runtime.linuxSigreturnPtr": IntrinsicLinuxAMD64,
	"runtime.rtWasmMemoryGrow":  IntrinsicWasm,
}

var hardwareIntrinsicSymsSorted = func() []string {
	out := make([]string, 0, len(intrinsicTable))
	for sym := range intrinsicTable {
		out = append(out, sym)
	}
	slices.Sort(out)
	return out
}()

// HardwareIntrinsicSyms returns a sorted copy of every symbol registered as a
// compiler-lowered hardware/LLVM intrinsic.
func HardwareIntrinsicSyms() []string {
	return slices.Clone(hardwareIntrinsicSymsSorted)
}

// IsARM64 reports whether spec targets AArch64 (arm64).
func IsARM64(spec *target.Spec) bool {
	return spec != nil && spec.GOARCH == "arm64"
}

// IsAMD64 reports whether spec targets x86-64 (amd64).
func IsAMD64(spec *target.Spec) bool {
	return spec != nil && spec.GOARCH == "amd64"
}

// HasBaselineRoundFP reports whether the target baseline ISA provides hardware
// floating-point floor/ceil/trunc instructions without requiring optional CPU
// feature flags (ARM64 FRINT* and WebAssembly f64.{floor,ceil,trunc}).
func HasBaselineRoundFP(spec *target.Spec) bool {
	return IsARM64(spec) || spec.IsWasm()
}

func isWordSize64(spec *target.Spec) bool {
	if spec == nil {
		return true
	}
	if ws := spec.WordSize(); ws != 0 {
		return ws == 8
	}
	switch spec.GOARCH {
	case "amd64", "arm64", "riscv64", "loong64", "ppc64", "ppc64le", "s390x", "mips64", "mips64le":
		return true
	}
	return false
}

// IsLoweredBuiltin reports whether sym is lowered directly during LIR lowering
// (hardware intrinsic, bitcast, or compiler builtin such as internal/abi.NoEscape)
// so inlining preserves the semantic call site.
func IsLoweredBuiltin(sym string, spec *target.Spec) bool {
	return sym == "internal/abi.NoEscape" || HasHardwareIntrinsic(sym, spec)
}

// HasHardwareIntrinsic reports whether sym is lowered directly to a hardware
// LLVM intrinsic, atomic op, or bitcast in internal/lower/target for spec.
// When spec is nil (target-agnostic unit tests), target-conditional intrinsics
// conservatively return true except Linux-only syscall trampolines.
func HasHardwareIntrinsic(sym string, spec *target.Spec) bool {
	kind, ok := intrinsicTable[sym]
	if !ok {
		return false
	}
	switch kind {
	case IntrinsicPortable:
		return true
	case IntrinsicBaselineRoundFP:
		return spec == nil || HasBaselineRoundFP(spec)
	case IntrinsicARM64:
		return spec == nil || IsARM64(spec)
	case IntrinsicAMD64:
		// Matches IntrinsicARM64: target-agnostic callers (spec == nil) treat
		// arch-specific intrinsics as available; target-aware lowering gates on IsAMD64.
		return spec == nil || IsAMD64(spec)
	case IntrinsicAMD64Or32Bit:
		return spec == nil || !isWordSize64(spec) || IsAMD64(spec)
	case IntrinsicNativeAtomic:
		return spec == nil || !spec.IsFreestanding()
	case IntrinsicNativeAtomic64:
		return spec == nil || (!spec.IsFreestanding() && isWordSize64(spec))
	case IntrinsicNativeAtomicPtr:
		return spec == nil || (!spec.IsFreestanding() && spec.PtrSize() == spec.WordSize())
	case IntrinsicNativeProcPause:
		if spec == nil {
			return true
		}
		if spec.IsFreestanding() {
			return false
		}
		return spec.GOARCH == "arm64" || spec.GOARCH == "amd64" || spec.GOARCH == "386"
	case IntrinsicLinux64:
		return spec != nil && spec.GOOS == "linux" && (spec.GOARCH == "amd64" || spec.GOARCH == "arm64")
	case IntrinsicLinuxAMD64:
		return spec != nil && spec.GOOS == "linux" && spec.GOARCH == "amd64"
	case IntrinsicWasm:
		return spec != nil && spec.IsWasm()
	}
	return false
}

// IntrinsicMayPanic reports whether a compiler-lowered hardware intrinsic sym
// can raise a Go runtime panic (divide-by-zero or integer overflow) and must
// therefore keep MayPanic and unwind edges while remaining non-suspending.
func IntrinsicMayPanic(sym string) bool {
	switch sym {
	case "math/bits.Div", "math/bits.Div64", "math/bits.Div32",
		"math/bits.Rem", "math/bits.Rem64", "math/bits.Rem32":
		return true
	}
	return false
}

// IsNoPanicDecl reports whether a bodyless Go declaration sym is proven
// non-panicking on a target with the given Go word size (4 or 8).
// Covers AttrNoPanic runtime helpers, AttrReadOnly assembly/runtime helpers,
// and non-panicking hardware intrinsics (gating 64-bit stdlib atomics on
// wordSize == 8 because 32-bit targets perform 8-byte alignment checks that
// may call panicUnaligned).
func IsNoPanicDecl(sym string, wordSize int64) bool {
	if Lookup(sym).HasAny(AttrNoPanic | AttrReadOnly) {
		return true
	}
	if IntrinsicMayPanic(sym) {
		return false
	}
	if c, ok := LookupRuntimeContract(sym); ok && c.ExternDecl && strings.HasPrefix(sym, "wasi_snapshot_preview1.") {
		return true
	}
	kind, ok := intrinsicTable[sym]
	if !ok {
		return false
	}
	if kind == IntrinsicNativeAtomic64 {
		return wordSize == 8
	}
	return true
}
