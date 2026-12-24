// Package gc defines the standalone, host-testable pure-Go garbage collector
// contract and compile-time profile capability descriptors (precise, linear,
// tiny, nogc, plus optional bdwgc and arena).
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

func (c GCModeCaps) IsConservative() bool { return !c.NeedsShadowRoots && !c.NeedsTypeBitmap }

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
		return GCModeCaps{
			NeedsTypeBitmap: true,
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
//     (official Go WebAssembly 64-bit word model: Go pointers/uintptr occupy 8-byte slots; valid Memory32 addresses use low 32 bits)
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
// physical address width (physAddrSize: 4 or 8).
func CoroFrameABIForTarget(goWordSize, physAddrSize int64) CoroFrameABI {
	if goWordSize != 4 && goWordSize != 8 {
		panic("gc: unsupported Go word size (expected 4 or 8)")
	}
	if physAddrSize != 4 && physAddrSize != 8 || physAddrSize > goWordSize {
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
// coroutine frame scanned by RootProvider.ForEachGRoot on the host target.
type CoroFrameHeader struct {
	Child  unsafe.Pointer
	Resume uintptr
	State  int32
	Flags  uint32
}

// RootRange describes one inline typed value range appended after the pointer
// slots of a ShadowFrame (used for stack-allocated structs/arrays containing
// GC pointers).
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

// MemStats mirrors runtime.MemStats counters tracked by the collector.
type MemStats struct {
	Alloc        uint64
	TotalAlloc   uint64
	Sys          uint64
	HeapAlloc    uint64
	HeapInuse    uint64
	HeapIdle     uint64
	HeapReleased uint64
	NumGC        uint32
}

// MemProfileRecord captures one Poisson heap allocation sampling bucket.
type MemProfileRecord struct {
	AllocBytes   int64
	FreeBytes    int64
	AllocObjects int64
	FreeObjects  int64
	Stack0       [32]uintptr
}

// WeakHandle deduplicates weak references to a single GC-managed target object.
type WeakHandle struct {
	ptr unsafe.Pointer
}

func (w *WeakHandle) Value() unsafe.Pointer { return w.ptr }

// PageSource provides OS/Wasm/SRAM virtual memory pages (zero libc malloc inside STW/mark workers).
type PageSource interface {
	AllocPages(bytes, align uintptr) (unsafe.Pointer, error)
	FreePages(ptr unsafe.Pointer, bytes uintptr)
	AdviseUnused(ptr unsafe.Pointer, bytes uintptr) // MADV_FREE / MADV_DONTNEED / MEM_RESET
}

// RootProvider enumerates live roots during STW1/STW2 and coordinates cooperative STW.
type RootProvider interface {
	StopTheWorld()
	StartTheWorld()
	ForEachGlobalRoot(fn func(base unsafe.Pointer, ptrData uintptr, bitmap []byte))
	ForEachGRoot(fn func(gcFrame *ShadowFrame, coroFrame unsafe.Pointer, coroType *TypeDesc))
	FlushWriteBarrierBuffers(fn func(ptr unsafe.Pointer))
}

// Heap is an injectable, host-testable GC heap instance.
type Heap struct {
	profile Profile
	pages   PageSource
	roots   RootProvider

	// Active GC-managed spans with O(1) append / swap-remove via span.activeIdx.
	activeSpans []*span
	// O(1) page lookup table mapping (addr >> minPageShift) -> owning active *span.
	pageSpans map[uintptr]*span
	// Active small spans with at least one free slot, indexed by [class][noscanIdx].
	smallPartial [numSizeClasses][2][]*span
	// Bounded cache of empty small spans retained for reuse.
	idleSmall []*span
	// Bounded exact-size recycled cache of empty large spans.
	idleLarge      []*span
	idleLargeBytes uintptr

	// Monotonic bump-allocator chunks for ProfileNoGC and ProfileArena.
	arenaChunks []arenaChunk

	// Mark-phase state.
	wbActive bool
	inGC     bool
	gray     []grayItem

	// Pacing and statistics.
	stats        MemStats
	gcPercent    int
	memLimit     int64
	lastLive     uint64
	lastRetained uint64
	gogcTrigger  uint64
	limitTrigger uint64
	nextTrigger  uint64

	// Lifecycle hooks (weak handles, cleanups, finalizers) and callback queue.
	weaks             map[uintptr]weakEntry
	cleanups          []cleanupEntry
	finalizers        []finalizerEntry
	finalizerIndex    map[uintptr]int
	activeCallbacks   []pendingCallback
	activeCbHead      int
	drainingCallbacks bool

	// On-demand heap allocation profiler.
	memProfileRate int
	profNextSample int64
	profSeed       uint64
	profBuckets    []memProfBucket
	profBucketMap  map[profileKey]int
}

func NewHeap(profile Profile, pages PageSource, roots RootProvider) *Heap {
	h := &Heap{
		profile:   profile,
		pages:     pages,
		roots:     roots,
		gcPercent: 100,
		memLimit:  maxInt64,
		profSeed:  0x9e3779b97f4a7c15,
	}
	h.recomputeTrigger(0, 0)
	return h
}

func (h *Heap) Profile() Profile { return h.profile }
func (h *Heap) Caps() GCModeCaps { return h.profile.Caps() }
