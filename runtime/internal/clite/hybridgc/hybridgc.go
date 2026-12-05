//go:build (darwin || linux) && (amd64 || arm64) && !baremetal && !nogc && hybridgc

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

package hybridgc

import (
	"unsafe"

	c "github.com/xgo-dev/llgo/runtime/internal/clite"
)

const (
	LLGoPackage = "link"
	LLGoFiles   = "_wrap/hybridgc.c"
)

//llgo:cdecl
type BlockingFunc func(c.Pointer) c.Pointer

//llgo:cdecl
type FinalizerFunc func(c.Pointer, c.Pointer)

//llgo:cdecl
type CleanupFunc func(c.Pointer)

//go:linkname Init C.llgo_hgc_init
func Init()

//go:linkname SetGCPercent C.llgo_hgc_set_gc_percent
func SetGCPercent(percent int32) int32

//go:linkname SetMemoryLimit C.llgo_hgc_set_memory_limit
func SetMemoryLimit(limit int64) int64

//go:linkname FreeOSMemory C.llgo_hgc_free_os_memory
func FreeOSMemory()

//go:linkname Malloc C.llgo_hgc_malloc
func Malloc(size uintptr) c.Pointer

//go:linkname MallocTyped C.llgo_hgc_malloc_typed
func MallocTyped(size, ptrBytes uintptr) c.Pointer

//go:linkname MallocBitmap C.llgo_hgc_malloc_bitmap
func MallocBitmap(size, ptrBytes uintptr, gcdata *byte) c.Pointer

//go:linkname MallocAtomic C.llgo_hgc_malloc_atomic
func MallocAtomic(size uintptr) c.Pointer

//go:linkname MallocAtomicZ C.llgo_hgc_malloc_atomic_z
func MallocAtomicZ(size uintptr) c.Pointer

//go:linkname Memalign C.llgo_hgc_memalign
func Memalign(alignment, size uintptr) c.Pointer

//go:linkname MallocUncollectable C.llgo_hgc_malloc_uncollectable
func MallocUncollectable(size uintptr) c.Pointer

//go:linkname FreeRoot C.llgo_hgc_free_root
func FreeRoot(ptr c.Pointer)

//go:linkname Base C.llgo_hgc_base
func Base(ptr c.Pointer) c.Pointer

//go:linkname UsableSize C.llgo_hgc_usable_size
func UsableSize(ptr c.Pointer) uintptr

//go:linkname ZeroAtomicLarge C.llgo_hgc_zero_atomic_large
func ZeroAtomicLarge(ptr c.Pointer, size uintptr)

//go:linkname DoBlocking C.llgo_hgc_do_blocking
func DoBlocking(fn BlockingFunc, arg c.Pointer) c.Pointer

//go:linkname CondWait C.llgo_hgc_cond_wait
func CondWait(cond, mutex unsafe.Pointer) c.Int

//go:linkname RegisterForeignThread C.llgo_hgc_register_foreign_thread
func RegisterForeignThread() c.Int

//go:linkname UnregisterForeignThread C.llgo_hgc_unregister_foreign_thread
func UnregisterForeignThread()

//go:linkname ThreadIsRegistered C.llgo_hgc_thread_is_registered
func ThreadIsRegistered() c.Int

//go:linkname BulkBarrier C.llgo_hgc_bulk_barrier
func BulkBarrier(dst, src unsafe.Pointer, size uintptr)

//go:linkname BulkBarrierClear C.llgo_hgc_wb_clear
func BulkBarrierClear(dst unsafe.Pointer, size uintptr)

//go:linkname CopyToFresh C.llgo_hgc_copy_to_fresh
func CopyToFresh(dst, src unsafe.Pointer, size uintptr)

//go:linkname WriteTyped C.llgo_hgc_write_typed
func WriteTyped(dst, src unsafe.Pointer, size, elemSize, ptrBytes uintptr, bitmap *byte)

//go:linkname MemmovePtr C.llgo_hgc_memmove_ptr
func MemmovePtr(dst, src unsafe.Pointer, size uintptr)

//go:linkname MemclrPtr C.llgo_hgc_memclr_ptr
func MemclrPtr(dst unsafe.Pointer, size uintptr)

//go:linkname RecoverFaultCrit C.llgo_hgc_recover_fault_crit
func RecoverFaultCrit()

//go:linkname UsingSharedSIGURG C.llgo_hgc_using_shared_sigurg
func UsingSharedSIGURG() c.Int

//go:linkname WriteBarrierPtr C.llgo_hgc_write_barrier_ptr
func WriteBarrierPtr(slot *unsafe.Pointer, newVal unsafe.Pointer)

//go:linkname ShadePtr C.llgo_hgc_wb_shade
func ShadePtr(ptr unsafe.Pointer)

//go:linkname AtomicStorePtr C.llgo_hgc_atomic_store_ptr
func AtomicStorePtr(slot *unsafe.Pointer, newVal unsafe.Pointer)

//go:linkname AtomicCASPtr C.llgo_hgc_atomic_cas_ptr
func AtomicCASPtr(slot *unsafe.Pointer, oldVal, newVal unsafe.Pointer) c.Int

//go:linkname SetFinalizer C.llgo_hgc_set_finalizer
func SetFinalizer(ptr c.Pointer, fn FinalizerFunc, arg c.Pointer)

//go:linkname AddCleanup C.llgo_hgc_add_cleanup
func AddCleanup(ptr c.Pointer, fn CleanupFunc, arg c.Pointer) uint64

//go:linkname StopCleanup C.llgo_hgc_stop_cleanup
func StopCleanup(id uint64)

//go:linkname RegisterWeak C.llgo_hgc_register_weak
func RegisterWeak(ptr c.Pointer) c.Pointer

//go:linkname WeakValue C.llgo_hgc_weak_value
func WeakValue(handle c.Pointer) c.Pointer

//go:linkname Collect C.llgo_hgc_collect
func Collect()

//go:linkname DrainFinalizers C.llgo_hgc_drain_finalizers
func DrainFinalizers()

//go:noescape
//go:linkname GetMemStats C.llgo_hgc_get_memstats
func GetMemStats(heapAlloc, totalAlloc, heapSys, heapInuse, heapReleased, mallocs, frees *uint64, numGC *uint32, pauseTotalNs *uint64)
