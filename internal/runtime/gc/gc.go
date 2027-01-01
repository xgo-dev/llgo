// Package gc defines the shared compiler-to-runtime GC & ABI contract
// descriptors (Profile, GCModeCaps, CoroFrameABI, ShadowFrame, TLSLayout)
// consumed by Stage 5 (coro), Stage 6 (lower/liveness), and runtime/overlay.
package gc

import "unsafe"

// Profile selects the compile-time GC / memory-management backend.
type Profile uint8

const (
	ProfilePrecise Profile = iota // Default Native concurrent tri-color hybrid-WB
	ProfileLinear                 // Wasm linear-memory precise GC
	ProfileTiny                   // Embedded MCU 16B bitmap GC
	ProfileNoGC                   // Zero-overhead monotonic bump allocator
	ProfileBDWGC                  // Optional conservative Boehm-Demers-Weiser adapter
	ProfileArena                  // Optional global/scoped region allocator
)

// GCModeCaps drives Stage 6.4 lowering so the compiler never hardcodes profile names.
type GCModeCaps struct {
	NeedsShadowRoots  bool // true: precise, linear;   false: bdwgc, tiny(stack-scan), nogc, arena
	NeedsWriteBarrier bool // true: precise (conc.);   false: bdwgc, stw, tiny, nogc, arena
	NeedsTypeBitmap   bool // true: precise, linear, tiny; false: bdwgc (scan vs noscan only), nogc
	NeedsThreadReg    bool // true: bdwgc (GC_register_my_thread / GC_pthread_create)
	SupportsWeak      bool
	SupportsFinalizer bool
}

func (p Profile) Caps() GCModeCaps {
	switch p {
	case ProfilePrecise:
		return GCModeCaps{
			NeedsShadowRoots:  true,
			NeedsWriteBarrier: true,
			NeedsTypeBitmap:   true,
			SupportsWeak:      true,
			SupportsFinalizer: true,
		}
	case ProfileLinear:
		return GCModeCaps{
			NeedsShadowRoots:  true,
			NeedsTypeBitmap:   true,
			SupportsWeak:      true,
			SupportsFinalizer: true,
		}
	case ProfileTiny:
		// The bare-metal runtime executes the precise GC overlay for this
		// profile, so its compiler contract must emit the same stack and
		// package-global root metadata as precise mode. Without shadow roots
		// the collector cannot see live locals or globals and sweeps their
		// backing storage.
		return GCModeCaps{
			NeedsShadowRoots: true,
			NeedsTypeBitmap:  true,
		}
	case ProfileBDWGC:
		return GCModeCaps{
			NeedsThreadReg:    true,
			SupportsFinalizer: true,
		}
	default: // ProfileNoGC, ProfileArena
		return GCModeCaps{}
	}
}

// Coroutine Frame ABI Contract (shared and cross-tested with internal/coro).
// Coroutine frames are Go-managed structs whose pointer-storage word stride is
// the target's Go word size (target.Info.WordSize == sizeof(unsafe.Pointer)),
// NOT the C physical address width (target.Info.PtrSize):
//   - 64-bit native & J64 (WordSize=8, AddrSize=8): 24B {Child @0, Resume @8, State @16, Flags @20, Align=8}
//   - Wasm32 W32/J32     (WordSize=8, AddrSize=4): 24B {Child @0, Resume @8, State @16, Flags @20, Align=8}
//   - 32-bit ILP32 native/MCU (386, Cortex-M, riscv32; WordSize=4, AddrSize=4):
//     16B {Child @0, Resume @4, State @8, Flags @12, Align=4}
type CoroFrameABI struct {
	WordSize     int64 // Go pointer/word storage stride (4 or 8; equals sizeof(unsafe.Pointer))
	AddrSize     int64 // Physical machine/C address width (4 on 386/MCU/Wasm32, 8 on 64-bit/Wasm64)
	HeaderSize   int64
	ChildOffset  int64
	ResumeOffset int64
	StateOffset  int64
	FlagsOffset  int64
	Align        int64
}

// CoroFrameABIForTarget returns the canonical coroutine frame header layout for
// a target with the given Go pointer/word storage width (goWordSize: 4 or 8) and
// physical address width (physAddrSize: 2, 4, or 8).
func CoroFrameABIForTarget(goWordSize, physAddrSize int64) CoroFrameABI {
	if goWordSize != 4 && goWordSize != 8 {
		panic("gc: unsupported Go word size (expected 4 or 8)")
	}
	if (physAddrSize != 2 && physAddrSize != 4 && physAddrSize != 8) || physAddrSize > goWordSize {
		panic("gc: unsupported physical address size")
	}
	return CoroFrameABI{
		WordSize:     goWordSize,
		AddrSize:     physAddrSize,
		HeaderSize:   2*goWordSize + 8, // Child(WordSize) + Resume(WordSize) + State(4) + Flags(4)
		ChildOffset:  0,
		ResumeOffset: goWordSize,
		StateOffset:  2 * goWordSize,
		FlagsOffset:  2*goWordSize + 4,
		Align:        goWordSize,
	}
}

// HostCoroFrameABI returns the CoroFrameABI matching the currently compiling Go target:
//   - amd64/arm64 native and J64 (wasm + -tags=llgo.wasm.emscripten.memory64): WordSize=8, AddrSize=8 -> 24B
//   - Wasm32 W32/J32 (wasip1/wasm, js/wasm without memory64):                  WordSize=8, AddrSize=4 -> 24B
//   - 32-bit ILP32 native/MCU (386, arm, riscv32):                             WordSize=4, AddrSize=4 -> 16B
func HostCoroFrameABI() CoroFrameABI {
	ws := int64(unsafe.Sizeof(unsafe.Pointer(nil)))
	return CoroFrameABIForTarget(ws, hostPhysAddrSize)
}

// CoroFrameHeader mirrors the exact memory layout at the start of every stackless
// coroutine frame scanned on the host target.
type CoroFrameHeader struct {
	Child  unsafe.Pointer
	Resume uintptr
	State  int32
	Flags  uint32
}

// RootRange describes one inline typed value range appended after the pointer
// slots of a ShadowFrame (used for stack-allocated structs/arrays containing
// GC pointers). A nil Base marks the range dead at the current safepoint.
// Setting bit 0 of the aligned Type pointer (uintptr(Type) | 1) tags an
// address-taken stack object for demand-only scanning when reached from live
// roots; bit 0 clear requests unconditional strong scanning.
type RootRange struct {
	Base unsafe.Pointer
	Type *TypeDesc
}

// ShadowFrame is the compiler-lowered shrink-wrapped precise root header on the OS stack.
type ShadowFrame struct {
	Prev    *ShadowFrame
	NSlots  uint32
	NRanges uint32
	// Followed inline by [NSlots]unsafe.Pointer and [NRanges]RootRange.
}

// TypeDesc supplies exact pointer-bitmap metadata for heap and coroutine-frame objects.
type TypeDesc struct {
	Size    uintptr
	PtrData uintptr
	Bitmap  []byte
}
