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
// Both coro frame generation and GC root scanning MUST agree on this
// target-pointer-size-parameterized uniform header and pointer-first slot layout:
//   - 64-bit (ptrSize=8): 24 bytes {Child @0, Resume @8, State @16, Flags @20, Align=8}
//   - 32-bit (ptrSize=4): 16 bytes {Child @0, Resume @4, State @8,  Flags @12, Align=4}
type CoroFrameABI struct {
	PtrSize      int64
	HeaderSize   int64
	ChildOffset  int64
	ResumeOffset int64
	StateOffset  int64
	FlagsOffset  int64
	Align        int64
}

// CoroFrameABIForPtrSize returns the canonical coroutine frame header layout for
// a target with the given pointer width (4 for 32-bit targets, 8 for 64-bit targets).
func CoroFrameABIForPtrSize(ptrSize int64) CoroFrameABI {
	if ptrSize != 4 && ptrSize != 8 {
		panic("gc: unsupported coroutine pointer size (expected 4 or 8)")
	}
	return CoroFrameABI{
		PtrSize:      ptrSize,
		HeaderSize:   2*ptrSize + 8, // Child(ptrSize) + Resume(ptrSize) + State(4) + Flags(4)
		ChildOffset:  0,
		ResumeOffset: ptrSize,
		StateOffset:  2 * ptrSize,
		FlagsOffset:  2*ptrSize + 4,
		Align:        ptrSize,
	}
}

// HostCoroFrameABI returns the CoroFrameABI for the currently compiling target architecture.
func HostCoroFrameABI() CoroFrameABI {
	return CoroFrameABIForPtrSize(int64(unsafe.Sizeof(uintptr(0))))
}

// CoroFrameHeader mirrors the exact memory layout at the start of every stackless
// coroutine frame scanned by RootProvider.ForEachGRoot on the host target.
type CoroFrameHeader struct {
	Child  unsafe.Pointer
	Resume uintptr
	State  int32
	Flags  uint32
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
}

func NewHeap(profile Profile, pages PageSource, roots RootProvider) *Heap {
	return &Heap{profile: profile, pages: pages, roots: roots}
}

func (h *Heap) Profile() Profile { return h.profile }
func (h *Heap) Caps() GCModeCaps { return h.profile.Caps() }

func (h *Heap) Alloc(size uintptr, typ *TypeDesc, zero bool) unsafe.Pointer {
	panic("not implemented")
}

func (h *Heap) AllocNoScan(size uintptr, zero bool) unsafe.Pointer {
	panic("not implemented")
}

func (h *Heap) WriteBarrier(slot *unsafe.Pointer, newVal unsafe.Pointer) {
	panic("not implemented")
}

func (h *Heap) WriteBarrierRange(base unsafe.Pointer, bytes uintptr) {
	panic("not implemented")
}

func (h *Heap) TriggerGC(sync bool) {
	panic("not implemented")
}

func (h *Heap) SetGCPercent(pct int) int {
	panic("not implemented")
}

func (h *Heap) SetMemoryLimit(limit int64) int64 {
	panic("not implemented")
}

func (h *Heap) ReadMemStats(m *MemStats) {
	panic("not implemented")
}

func (h *Heap) FreeOSMemory() {
	panic("not implemented")
}

func (h *Heap) NewWeakHandle(ptr unsafe.Pointer) *WeakHandle {
	panic("not implemented")
}

func (h *Heap) AddCleanup(ptr unsafe.Pointer, fn, arg unsafe.Pointer) {
	panic("not implemented")
}

func (h *Heap) SetFinalizer(ptr unsafe.Pointer, fn unsafe.Pointer) {
	panic("not implemented")
}

func (h *Heap) SetMemProfileRate(rate int) {
	panic("not implemented")
}

func (h *Heap) ReadMemProfile(dst []MemProfileRecord, inuseZero bool) (int, bool) {
	panic("not implemented")
}
