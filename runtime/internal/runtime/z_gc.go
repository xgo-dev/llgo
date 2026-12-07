//go:build !nogc && !baremetal && !wasm

/*
 * Copyright (c) 2024 The XGo Authors (xgo.dev). All rights reserved.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package runtime

import (
	"unsafe"

	"github.com/xgo-dev/llgo/runtime/internal/clite/bdwgc"
	psync "github.com/xgo-dev/llgo/runtime/internal/sync"
	"github.com/xgo-dev/llgo/runtime/internal/sync/atomic"
)

// AllocU allocates uninitialized memory and returns a non-nil pointer or panics.
// Zero-byte requests return the shared zerobase without allocating.
func AllocU(size uintptr) unsafe.Pointer {
	if size == 0 {
		return unsafe.Pointer(&zerobase)
	}
	ret := allocNormalMedium(size)
	if ret == nil {
		ret = bdwgc.Malloc(size)
		if ret == nil {
			panic("out of memory")
		}
	}
	// Profiles count requested bytes. The medium cache rounds requests up to
	// its size classes, so collector usage can be higher.
	recordMemProfileAlloc(size)
	return ret
}

// AllocAtomicU allocates uninitialized memory that must never contain pointers.
// It returns a non-nil pointer or panics, sharing AllocU's zero-size sentinel.
func AllocAtomicU(size uintptr) unsafe.Pointer {
	return allocAtomicStorage(size)
}

// The unannotated implementation also serves callers that use BDWGC's
// actual block size. AllocAtomicU can carry an exact-size LLVM attribute.
func allocAtomicStorage(size uintptr) unsafe.Pointer {
	if size == 0 {
		return unsafe.Pointer(&zerobase)
	}
	ret := bdwgc.MallocAtomic(size)
	if ret == nil {
		panic("out of memory")
	}
	recordMemProfileAlloc(size)
	return ret
}

// AllocAtomicZ allocates zero-initialized memory that must never contain pointers.
func AllocAtomicZ(size uintptr) unsafe.Pointer {
	p := AllocAtomicU(size)
	if size == 0 {
		return p
	}
	// Atomic allocations are not guaranteed to be cleared by the collector.
	zeroAtomicStorage(p, size)
	return p
}

func allocUAligned(size, alignment uintptr) unsafe.Pointer {
	ret := bdwgc.Memalign(alignment, size)
	if ret == nil {
		// GC_memalign rejects alignments above the collector's heap-block
		// size. Preserve support for those requests using scanned storage.
		return allocUAlignedFallback(size, alignment)
	}
	recordMemProfileAlloc(size)
	return ret
}

// AllocZ allocates zero-initialized memory.
func AllocZ(size uintptr) unsafe.Pointer {
	// GC_malloc and GC_malloc_many both return cleared scanned objects.
	// The medium cache clears each object's freelist link before returning it.
	return AllocU(size)
}

func AllocRoot(size uintptr) unsafe.Pointer {
	if size == 0 {
		return unsafe.Pointer(&zerobase)
	}
	if ret := allocRootCached(size); ret != nil {
		return ret
	}
	ret := bdwgc.MallocUncollectable(size)
	if ret == nil {
		panic("out of memory")
	}
	return ret
}

func FreeRoot(ptr unsafe.Pointer) {
	if ptr == nil || ptr == unsafe.Pointer(&zerobase) {
		return
	}
	if freeRootCached(ptr) {
		return
	}
	bdwgc.Free(ptr)
}

type entry struct {
	fn    func()         // cleanup func
	prev  unsafe.Pointer // prev cleanup func ptr
	slot  *cleanupSlot
	id    uint64 // non-zero for a Cleanup handle
	state int32
	next  *entry // pending user cleanup; protected by cleanupQueue.mu
}

const (
	cleanupActive int32 = iota
	cleanupStopped
	cleanupRunning
	cleanupDone
)

type cleanupSlot struct {
	entry      unsafe.Pointer
	nextFree   unsafe.Pointer
	index      uint32
	generation uint32
}

// cleanupSlots keeps callback entries reachable without storing an object
// pointer in runtime.Cleanup. Slots are reused only after the cleanup worker
// completes, and the generation in each id makes stale Cleanup values harmless.
var cleanupSlots struct {
	once psync.Once
	mu   psync.Mutex
	all  []*cleanupSlot
	free unsafe.Pointer
}

func initCleanupSlots() {
	cleanupSlots.mu.Init(nil)
	cleanupQueue.mu.Init(nil)
	cleanupQueue.ready.Init(nil)
	SynctestOutside(func() {
		started := make(chan struct{})
		go runCleanups(started)
		<-started
	})
}

// BDWGC may invoke finalizers synchronously from any allocation, including
// allocations made with application locks held. Never run user callbacks there.
// This intrusive queue needs no allocation. Nothing holding its native mutex
// allocates or calls Go/user code that could reenter a BDWGC finalizer.
var cleanupQueue struct {
	mu    psync.Mutex
	ready psync.Cond
	head  *entry
}

func queueCleanup(e *entry) {
	cleanupQueue.mu.Lock()
	e.next = cleanupQueue.head
	cleanupQueue.head = e
	cleanupQueue.ready.Signal()
	cleanupQueue.mu.Unlock()
}

func runCleanups(started chan struct{}) {
	MarkSystemGoroutine()
	close(started)
	for {
		cleanupQueue.mu.Lock()
		for cleanupQueue.head == nil {
			cleanupQueue.ready.Wait(&cleanupQueue.mu)
		}
		head := cleanupQueue.head
		cleanupQueue.head = nil
		cleanupQueue.mu.Unlock()
		for head != nil {
			e := head
			head = e.next
			e.next = nil
			// Execute outside the queue lock so allocations made by a callback
			// can enqueue more cleanups without reentering user code. Hosted
			// goroutines each own an OS thread: reuse this worker rather than
			// creating a thread for every cleanup. A long-running callback
			// delays subsequent callbacks, as with a serial finalizer worker.
			runCleanup(e)
		}
	}
}

func runCleanup(e *entry) {
	_, run := atomic.CompareAndExchange(&e.state, cleanupActive, cleanupRunning)
	if run {
		MarkUserGoroutine()
		e.fn()
		MarkSystemGoroutine()
	}
	atomic.Store(&e.state, cleanupDone)
	freeCleanupSlot(e)
}

// freeCleanupSlot publishes completed slots without allocating or locking.
func freeCleanupSlot(e *entry) {
	slot := e.slot
	if _, ok := atomic.CompareAndExchange(&slot.entry, unsafe.Pointer(e), nil); !ok {
		return
	}
	for {
		head := atomic.Load(&cleanupSlots.free)
		atomic.Store(&slot.nextFree, head)
		if _, ok := atomic.CompareAndExchange(&cleanupSlots.free, head, unsafe.Pointer(slot)); ok {
			return
		}
	}
}

// popCleanupSlot runs with cleanupSlots.mu held. Workers publish freed slots
// concurrently, so the free-list head still requires atomic operations.
func popCleanupSlot() *cleanupSlot {
	for {
		head := atomic.Load(&cleanupSlots.free)
		if head == nil {
			return nil
		}
		slot := (*cleanupSlot)(head)
		next := atomic.Load(&slot.nextFree)
		if _, ok := atomic.CompareAndExchange(&cleanupSlots.free, head, next); ok {
			atomic.Store(&slot.nextFree, nil)
			return slot
		}
	}
}

func newCancelableCleanup(cleanup func()) *entry {
	cleanupSlots.once.Do(initCleanupSlots)
	cleanupSlots.mu.Lock()
	slot := popCleanupSlot()
	if slot == nil {
		if uint64(len(cleanupSlots.all)) >= uint64(^uint32(0)) {
			cleanupSlots.mu.Unlock()
			panic("runtime: too many pending cleanups")
		}
		slot = &cleanupSlot{index: uint32(len(cleanupSlots.all))}
		cleanupSlots.all = append(cleanupSlots.all, slot)
	}
	slot.generation++
	if slot.generation == 0 {
		slot.generation++
	}
	id := uint64(slot.generation)<<32 | uint64(slot.index+1)
	e := &entry{fn: cleanup, slot: slot, id: id}
	atomic.Store(&slot.entry, unsafe.Pointer(e))
	cleanupSlots.mu.Unlock()
	return e
}

func finalizer(ptr unsafe.Pointer, cb unsafe.Pointer) {
	e := (*entry)(cb)
	if ptr := atomic.Load(&e.prev); ptr != nil {
		(*(*func())(ptr))()
	}
	if e.id == 0 {
		if atomic.Load(&e.state) != cleanupStopped {
			e.fn()
		}
		return
	}
	queueCleanup(e)
}

func registerCleanupPtr(ptr unsafe.Pointer, e *entry) {
	// The callback carries no object argument, so only the registration
	// (including the previous-finalizer chain) needs the collector base.
	if base := bdwgc.Base(ptr); base != nil {
		ptr = base
	}
	var oldFn bdwgc.FinalizerFunc
	var oldCb unsafe.Pointer
	bdwgc.RegisterFinalizer(ptr, finalizer, unsafe.Pointer(e), &oldFn, &oldCb)
	if oldCb != nil {
		n := uintptr(ptr) ^ 0xffff // hides the pointer from escape analysis
		fn := func() {
			oldFn((unsafe.Pointer)(n^0xffff), oldCb)
		}
		atomic.Store(&e.prev, unsafe.Pointer(&fn))
	}
}

// AddCleanupPtr attaches a cleanup function to ptr. Some time after ptr is no longer
// reachable, the runtime will call cleanup().
func AddCleanupPtr(ptr unsafe.Pointer, cleanup func()) (cancel func()) {
	e := &entry{fn: cleanup}
	registerCleanupPtr(ptr, e)
	return func() {
		atomic.Store(&e.state, cleanupStopped)
	}
}

// AddCancelableCleanupPtr registers a cleanup and returns a stable, pointer-free
// identifier suitable for runtime.Cleanup's Go-compatible representation.
func AddCancelableCleanupPtr(ptr unsafe.Pointer, cleanup func()) uint64 {
	e := newCancelableCleanup(cleanup)
	registerCleanupPtr(ptr, e)
	return e.id
}

// StopCleanupPtr cancels a pending cleanup, including a queued one. If a worker
// has already claimed the entry, Stop has no effect.
func StopCleanupPtr(id uint64) {
	if id == 0 {
		return
	}
	cleanupSlots.once.Do(initCleanupSlots)
	index := uint64(uint32(id) - 1)
	cleanupSlots.mu.Lock()
	if index < uint64(len(cleanupSlots.all)) {
		slot := cleanupSlots.all[index]
		if e := (*entry)(atomic.Load(&slot.entry)); e != nil && e.id == id {
			atomic.CompareAndExchange(&e.state, cleanupActive, cleanupStopped)
		}
	}
	cleanupSlots.mu.Unlock()
}
