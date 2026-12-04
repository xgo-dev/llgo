//go:build (darwin || linux) && (amd64 || arm64) && !nogc && !baremetal && hybridgc

/*
 * Copyright (c) 2026 The XGo Authors (xgo.dev). All rights reserved.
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

	c "github.com/xgo-dev/llgo/runtime/internal/clite"
	"github.com/xgo-dev/llgo/runtime/internal/clite/hybridgc"
	psync "github.com/xgo-dev/llgo/runtime/internal/sync"
	"github.com/xgo-dev/llgo/runtime/internal/sync/atomic"
)

// AllocU allocates zeroed GC-scanned memory and returns a non-nil pointer or panics.
func AllocU(size uintptr) unsafe.Pointer {
	if size == 0 {
		return unsafe.Pointer(&zerobase)
	}
	ret := hybridgc.Malloc(size)
	if ret == nil {
		panic("out of memory")
	}
	recordMemProfileAlloc(size)
	return ret
}

// AllocTypedZ allocates zeroed GC-scanned memory with a known pointer prefix [0, ptrBytes).
func AllocTypedZ(size, ptrBytes uintptr) unsafe.Pointer {
	if size == 0 {
		return unsafe.Pointer(&zerobase)
	}
	ret := hybridgc.MallocTyped(size, ptrBytes)
	if ret == nil {
		panic("out of memory")
	}
	recordMemProfileAlloc(size)
	return ret
}

// AllocBitmapZ allocates zeroed GC-scanned memory with a compiler-emitted sparse
// 1-bit-per-word pointer bitmap covering [0, ptrBytes).
func AllocBitmapZ(size, ptrBytes uintptr, gcdata *byte) unsafe.Pointer {
	if size == 0 {
		return unsafe.Pointer(&zerobase)
	}
	ret := hybridgc.MallocBitmap(size, ptrBytes, gcdata)
	if ret == nil {
		panic("out of memory")
	}
	recordMemProfileAlloc(size)
	return ret
}

// AllocAtomicU allocates uninitialized pointer-free memory.
func AllocAtomicU(size uintptr) unsafe.Pointer {
	if size == 0 {
		return unsafe.Pointer(&zerobase)
	}
	ret := hybridgc.MallocAtomic(size)
	if ret == nil {
		panic("out of memory")
	}
	recordMemProfileAlloc(size)
	return ret
}

// AllocAtomicZ allocates zero-initialized pointer-free memory.
func AllocAtomicZ(size uintptr) unsafe.Pointer {
	if size == 0 {
		return unsafe.Pointer(&zerobase)
	}
	if size < hybridLazyAtomicZeroMinSize {
		ret := hybridgc.MallocAtomicZ(size)
		if ret == nil {
			panic("out of memory")
		}
		recordMemProfileAlloc(size)
		return ret
	}
	p := AllocAtomicU(size)
	zeroAtomicStorage(p, size)
	return p
}

func allocUAligned(size, alignment uintptr) unsafe.Pointer {
	ret := hybridgc.Memalign(alignment, size)
	if ret == nil {
		return allocUAlignedFallback(size, alignment)
	}
	recordMemProfileAlloc(size)
	return ret
}

// AllocZ allocates zero-initialized GC-scanned memory.
func AllocZ(size uintptr) unsafe.Pointer {
	return AllocU(size)
}

func AllocRoot(size uintptr) unsafe.Pointer {
	if size == 0 {
		return unsafe.Pointer(&zerobase)
	}
	ret := hybridgc.MallocUncollectable(size)
	if ret == nil {
		panic("out of memory")
	}
	return ret
}

func FreeRoot(ptr unsafe.Pointer) {
	if ptr == nil || ptr == unsafe.Pointer(&zerobase) {
		return
	}
	hybridgc.FreeRoot(ptr)
}

type cleanupEntry struct {
	fn    func()
	slot  *cleanupSlot
	id    uint64
	hgcID uint64
	state int32
	next  *cleanupEntry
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

var cleanupSlots struct {
	once psync.Once
	mu   psync.Mutex
	all  []*cleanupSlot
	free unsafe.Pointer
}

var cleanupQueue struct {
	mu    psync.Mutex
	ready psync.Cond
	head  *cleanupEntry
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

func queueCleanup(e *cleanupEntry) {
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
			runCleanup(e)
		}
	}
}

func runCleanup(e *cleanupEntry) {
	_, run := atomic.CompareAndExchange(&e.state, cleanupActive, cleanupRunning)
	if run {
		MarkUserGoroutine()
		e.fn()
		MarkSystemGoroutine()
	}
	atomic.Store(&e.state, cleanupDone)
	if e.slot != nil {
		freeCleanupSlot(e)
	}
}

func freeCleanupSlot(e *cleanupEntry) {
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

func newCancelableCleanup(cleanup func()) *cleanupEntry {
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
	e := &cleanupEntry{fn: cleanup, slot: slot, id: id}
	atomic.Store(&slot.entry, unsafe.Pointer(e))
	cleanupSlots.mu.Unlock()
	return e
}

//llgo:cdecl
func hybridCleanupCallback(cb c.Pointer) {
	e := (*cleanupEntry)(cb)
	if e == nil {
		return
	}
	if atomic.Load(&e.state) == cleanupStopped {
		return
	}
	queueCleanup(e)
}

// AddCleanupPtr attaches a cleanup function to ptr.
func AddCleanupPtr(ptr unsafe.Pointer, cleanup func()) (cancel func()) {
	cleanupSlots.once.Do(initCleanupSlots)
	e := &cleanupEntry{fn: cleanup}
	e.hgcID = hybridgc.AddCleanup(c.Pointer(ptr), hybridCleanupCallback, c.Pointer(e))
	return func() {
		atomic.Store(&e.state, cleanupStopped)
		if e.hgcID != 0 {
			hybridgc.StopCleanup(e.hgcID)
		}
	}
}

// AddCancelableCleanupPtr registers a cancelable cleanup and returns a stable ID.
func AddCancelableCleanupPtr(ptr unsafe.Pointer, cleanup func()) uint64 {
	e := newCancelableCleanup(cleanup)
	e.hgcID = hybridgc.AddCleanup(c.Pointer(ptr), hybridCleanupCallback, c.Pointer(e))
	if e.hgcID == 0 {
		StopCleanupPtr(e.id)
		return 0
	}
	return e.id
}

// StopCleanupPtr cancels a pending cleanup.
func StopCleanupPtr(id uint64) {
	if id == 0 {
		return
	}
	cleanupSlots.once.Do(initCleanupSlots)
	index := uint64(uint32(id) - 1)
	var hgcID uint64
	cleanupSlots.mu.Lock()
	if index < uint64(len(cleanupSlots.all)) {
		slot := cleanupSlots.all[index]
		if e := (*cleanupEntry)(atomic.Load(&slot.entry)); e != nil && e.id == id {
			if _, ok := atomic.CompareAndExchange(&e.state, cleanupActive, cleanupStopped); ok {
				hgcID = e.hgcID
				freeCleanupSlot(e)
			}
		}
	}
	cleanupSlots.mu.Unlock()
	if hgcID != 0 {
		hybridgc.StopCleanup(hgcID)
	}
}
