//go:build baremetal && !nogc

package tinygogc

import (
	"unsafe"
	_ "unsafe"
)

// LLGoPackage instructs the LLGo linker to wrap C standard library memory allocation
// functions (malloc, realloc, calloc, free) so they use the tinygogc allocator
// instead. This ensures all memory allocations go through the GC, including C
// library calls. free belongs to the set: a buffer allocated through
// __wrap_malloc lives in the GC heap, so releasing it through the platform's
// free would hand a GC address to an allocator that never owns it (on ESP-IDF
// that corrupts TLSF metadata; tinygogc itself reports "freeing pointer outside
// heap"). The wrapped pair is what keeps C-requested buffers reachable: the
// collector scans the GC heap, not the platform heap.
const LLGoPackage = "link: --wrap=malloc --wrap=realloc --wrap=calloc --wrap=free"

// C-allocator hooks. Targets whose C blobs keep pointers inside hardware DMA
// descriptors and fixed RAM slots the collector cannot scan (BT/WiFi firmware)
// divert the wrapped malloc family onto a static SRAM allocator by installing
// C function pointers through llgo_gc_set_alloc_hooks. A nil pointer = the
// plain GC allocator. The hooked paths dispatch through the raw pointers (a
// func value on this runtime is a single code pointer, so the pointer-to-func
// reinterpretation is exact).
var (
	cMallocPtr  unsafe.Pointer
	cCallocPtr  unsafe.Pointer
	cReallocPtr unsafe.Pointer
	cFreePtr    unsafe.Pointer
)

// C-interrupt world hooks. Goroutine-level stop-the-world does not stop
// hardware interrupts: a radio ISR that runs Go code (OSAL queue/sem
// primitives) can interleave with the mark/sweep state writes and trip the
// setState consistency check. Targets with radio ISRs install a pair of C
// hooks that mask/unmask their interrupt lines around the collector's
// critical section. Nil pointers = no masking.
var (
	cWorldSuspendPtr unsafe.Pointer
	cWorldResumePtr  unsafe.Pointer
)

//export llgo_gc_set_world_hooks
func llgo_gc_set_world_hooks(suspendFn, resumeFn unsafe.Pointer) {
	cWorldSuspendPtr = suspendFn
	cWorldResumePtr = resumeFn
}

func gcWorldSuspend() {
	// DISABLED, empirically: masking MTIE + the external CLIC lines around
	// the collection cycle corrupted the runtime timer table on the S31 -
	// live panics ("time: Stop called on uninitialized Timer", "channel
	// operation from outside synctest bubble") with the BT callout period
	// active, both gone the moment the hooks return no-ops. The deferred
	// machine ticks race the runtime timer list. The mark/ssetState race
	// this hook was built for needs a different cure (alloc-free blob
	// bridges), not wider masking.
}

func gcWorldResume() {
}

// gcDeferred disables collection cycles. On ESP32-S31 the CLIC fault-resume
// machinery silently skips PSRAM load faults that the radio opens during BT
// scan windows; a fault inside the mark phase drops pointer loads, live
// objects go unreached and the sweep zeroes them. The baremetal BT app's
// heap outlasts a soak without any collection, so deferring the collector
// for the radio-on lifetime is the safe posture.
var gcDeferred bool

//export llgo_gc_set_deferred
func llgo_gc_set_deferred(deferred bool) {
	gcDeferred = deferred
}

//export llgo_gc_set_alloc_hooks
func llgo_gc_set_alloc_hooks(mallocFn, callocFn, reallocFn, freeFn unsafe.Pointer) {
	cMallocPtr = mallocFn
	cCallocPtr = callocFn
	cReallocPtr = reallocFn
	cFreePtr = freeFn
}

//export __wrap_malloc
func __wrap_malloc(size uintptr) unsafe.Pointer {
	if cMallocPtr != nil {
		return (*(*func(uintptr) unsafe.Pointer)(unsafe.Pointer(&cMallocPtr)))(size)
	}
	return Alloc(size)
}

//export __wrap_calloc
func __wrap_calloc(nmemb, size uintptr) unsafe.Pointer {
	if cCallocPtr != nil {
		return (*(*func(uintptr, uintptr) unsafe.Pointer)(unsafe.Pointer(&cCallocPtr)))(nmemb, size)
	}
	totalSize := nmemb * size
	// Check for multiplication overflow
	if nmemb != 0 && totalSize/nmemb != size {
		return nil // Overflow
	}
	return Alloc(totalSize)
}

//export __wrap_realloc
func __wrap_realloc(ptr unsafe.Pointer, size uintptr) unsafe.Pointer {
	if cReallocPtr != nil {
		return (*(*func(unsafe.Pointer, uintptr) unsafe.Pointer)(unsafe.Pointer(&cReallocPtr)))(ptr, size)
	}
	return Realloc(ptr, size)
}

//export __wrap_free
func __wrap_free(ptr unsafe.Pointer) {
	if cFreePtr != nil {
		(*(*func(unsafe.Pointer))(unsafe.Pointer(&cFreePtr)))(ptr)
		return
	}
	Free(ptr)
}

// Unhooked collector entry points. Hooked free/realloc shims call these for
// pointers that were allocated before the hooks went live (or that came from
// another allocator) - calling the hooked symbols from there would recurse.
//
//export llgo_gc_free_unhooked
func llgo_gc_free_unhooked(ptr unsafe.Pointer) {
	Free(ptr)
}

//export llgo_gc_realloc_unhooked
func llgo_gc_realloc_unhooked(ptr unsafe.Pointer, size uintptr) unsafe.Pointer {
	return Realloc(ptr, size)
}

//go:linkname _heapStart C._heapStart
var _heapStart [0]byte

//go:linkname _heapEnd C._heapEnd
var _heapEnd [0]byte

//go:linkname _stackStart C._stack_top
var _stackStart [0]byte

//go:linkname _stackEnd C._stack_end
var _stackEnd [0]byte

//go:linkname _globals_start C._globals_start
var _globals_start [0]byte

//go:linkname _globals_end C._globals_end
var _globals_end [0]byte

// Baremetal heap bases come from the target linker script; do not assume
// stronger alignment than the machine word.
const allocationAlignment = unsafe.Sizeof(uintptr(0))

func gcMemoryLayout() (heapStart, heapEnd, globalsStart, globalsEnd, stackTop uintptr) {
	// Reserve 2 KiB for libc internal allocation that cannot be wrapped.
	// Keep a guard gap below the bootstrap stack: the linker places _heapEnd
	// and _stack_end at the same address, so any off-by-one write at the top
	// of the heap would land on the scheduler stack's floor word.
	return uintptr(unsafe.Pointer(&_heapStart)) + 2048,
		uintptr(unsafe.Pointer(&_heapEnd)) - 64,
		uintptr(unsafe.Pointer(&_globals_start)),
		uintptr(unsafe.Pointer(&_globals_end)),
		uintptr(unsafe.Pointer(&_stackStart))
}

func gcGrowMemory(oldHeapEnd uintptr) uintptr {
	return oldHeapEnd
}

// StackRootsHook is installed by scheduler backends that own additional
// execution stacks (the baremetal fiber scheduler). When set, it replaces the
// default single-context stack scan and reports every mapped stack range
// through the mark callback.
var StackRootsHook func(mark func(start, end uintptr))

// ExtraRootsHook reports additional conservative root ranges: memory outside
// the globals window that holds live pointers to the heap. Targets whose
// linker scripts pin dispatch tables through absolute symbols need this -
// the table pointer never sits inside [globalsStart, globalsEnd), so without
// the hook the collector treats the table as garbage and reuses it.
var ExtraRootsHook func(mark func(start, end uintptr))

func gcMarkReachable() {
	if globalsStart < globalsEnd {
		markRoots(globalsStart, globalsEnd)
	}
	if ExtraRootsHook != nil {
		ExtraRootsHook(markRoots)
	}
	if StackRootsHook != nil {
		StackRootsHook(markRoots)
		return
	}
	sp := uintptr(getsp())
	if sp < stackTop {
		markRoots(sp, stackTop)
	}
}

func gcStackStats() (inuse, sys uintptr) {
	sp := uintptr(getsp())
	if sp < stackTop {
		inuse = stackTop - sp
	}
	stackEnd := uintptr(unsafe.Pointer(&_stackEnd))
	if stackEnd < stackTop {
		sys = stackTop - stackEnd
	}
	return
}
