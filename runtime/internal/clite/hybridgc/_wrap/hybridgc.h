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

#ifndef LLGO_RUNTIME_HYBRIDGC_H
#define LLGO_RUNTIME_HYBRIDGC_H

#include <pthread.h>
#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>

#ifdef __cplusplus
extern "C" {
#endif

typedef struct HGCThread HGCThread;
typedef struct HGCWeakHandle HGCWeakHandle;

typedef void (*HGCFinalizerFn)(void *obj, void *arg);
typedef void (*HGCCleanupFn)(void *arg);
typedef void *(*HGCBlockingFn)(void *arg);

#if defined(__GNUC__) || defined(__clang__)
#define HGC_NOINLINE __attribute__((noinline))
#else
#define HGC_NOINLINE
#endif

#if defined(__clang__) && ( \
    (defined(__APPLE__) && defined(__aarch64__)) || \
    (defined(__linux__) && (defined(__aarch64__) || defined(__x86_64__))) \
)
#define HGC_PRESERVE_MOST __attribute__((preserve_most))
#else
#define HGC_PRESERVE_MOST
#endif

typedef struct HGCConfig {
    int gogc;
    int mark_workers;
    size_t min_heap_bytes;
    int disable_alloc_cache;
    int disable_heap_bits;
    int record_pauses;
} HGCConfig;

typedef struct HGCStats {
    uint64_t total_alloc_bytes;
    uint64_t total_mallocs;
    uint64_t total_frees;
    uint64_t live_bytes;
    uint64_t heap_inuse_bytes;
    uint64_t heap_released_bytes;
    uint64_t heap_sys_bytes;
    uint32_t num_gc;

    uint64_t stw_pause_count;
    uint64_t stw_pause_total_ns;
    uint64_t stw_pause_max_ns;
    uint64_t stw_pause_p50_ns;
    uint64_t stw_pause_p99_ns;

    uint64_t stw1_p50_ns;
    uint64_t stw1_max_ns;
    uint64_t stw2_p50_ns;
    uint64_t stw2_max_ns;
    uint64_t cycle_stw_p50_ns;
    uint64_t cycle_stw_p99_ns;
    uint64_t cycle_stw_max_ns;

    uint64_t sig_preemptions;
    uint64_t conc_mark_total_ns;
    uint64_t sweep_reclaimed_bytes;
    uint64_t wb_shaded_ptrs;
    uint64_t assist_mark_steps;
} HGCStats;

/* Global write-barrier active flag checked inline by compiler-lowered stores. */
extern uint32_t hgc_wb_enabled;

/* Per-thread inline write-barrier preemption guard accessed directly by
 * compiler-lowered stores and runtime helpers to keep [check -> barrier -> store]
 * atomic with respect to async SIGURG preemption. */
typedef struct HGCInlineTLS {
    volatile uint32_t crit_depth;
    volatile uint32_t sig_pending;
} HGCInlineTLS;
extern __thread HGCInlineTLS hgc_tls_state;

/* Core collector lifecycle & primitives */
void hgc_init(const HGCConfig *cfg);
void hgc_shutdown(void);
HGCThread *hgc_register_thread(void *stack_top_hint);
void hgc_unregister_thread(HGCThread *th);
HGCThread *hgc_current_thread(void);
void hgc_safepoint(HGCThread *th);
void *hgc_do_blocking(HGCThread *th, HGCBlockingFn fn, void *arg);

void *hgc_alloc(HGCThread *th, size_t size);
void *hgc_alloc_typed(HGCThread *th, size_t size, size_t ptr_bytes);
void *hgc_alloc_bitmap(HGCThread *th, size_t size, const uint8_t *gcdata, size_t ptr_bytes);
void *hgc_alloc_atomic(HGCThread *th, size_t size);
void *hgc_alloc_atomic_z(HGCThread *th, size_t size);

void *hgc_alloc_root(size_t size);
void hgc_free_root(void *ptr);
void hgc_add_static_root(void *start, void *end);
void hgc_remove_static_root(void *start, void *end);
void hgc_register_process_static_roots(void);
uint64_t hgc_pin(void *ptr);
void hgc_unpin(uint64_t pin_id);

void *hgc_base(const void *ptr);
size_t hgc_usable_size(const void *ptr);

void hgc_wb_slow(HGCThread *th, void **slot, void *new_val);
void hgc_bulk_barrier(HGCThread *th, void *dst, const void *src, size_t size);
void hgc_bulk_barrier_clear(HGCThread *th, void *dst, size_t size);
void hgc_wb_park(void);
void hgc_wb_crit_enter(void);
void hgc_wb_crit_exit(void);
void hgc_memmove_ptr(HGCThread *th, void *dst, const void *src, size_t size);
void hgc_memclr_ptr(HGCThread *th, void *dst, size_t size);
int hgc_atomic_cas_ptr(HGCThread *th, void **slot, void *old_val, void *new_val);

void hgc_set_finalizer(void *ptr, HGCFinalizerFn fn, void *arg);
uint64_t hgc_add_cleanup(void *ptr, HGCCleanupFn fn, void *arg);
void hgc_stop_cleanup(uint64_t cleanup_id);
HGCWeakHandle *hgc_register_weak(void *ptr);
void *hgc_weak_value(HGCThread *th, HGCWeakHandle *h);

void hgc_collect(HGCThread *th);
void hgc_drain_finalizers(void);
void hgc_reset_pause_stats(void);
void hgc_get_stats(HGCStats *out);

/* LLGo runtime ABI entry points (auto-initializing, thread-safe). */
void llgo_hgc_init(void);
int32_t llgo_hgc_set_gc_percent(int32_t percent);
int64_t llgo_hgc_set_memory_limit(int64_t limit);
void llgo_hgc_free_os_memory(void);

void *llgo_hgc_malloc(size_t size);
void *llgo_hgc_malloc_typed(size_t size, size_t ptr_bytes);
void *llgo_hgc_malloc_bitmap(size_t size, size_t ptr_bytes, const uint8_t *gcdata);
void *llgo_hgc_malloc_atomic(size_t size);
void *llgo_hgc_malloc_atomic_z(size_t size);
void *llgo_hgc_memalign(size_t alignment, size_t size);
void *llgo_hgc_malloc_uncollectable(size_t size);
void llgo_hgc_free_root(void *ptr);
void *llgo_hgc_base(const void *ptr);
void *llgo_hgc_span_start(const void *ptr);
size_t llgo_hgc_usable_size(const void *ptr);
void llgo_hgc_zero_atomic_large(void *ptr, size_t size);

int llgo_hgc_pthread_create(pthread_t *thread, const pthread_attr_t *attr,
                            void *(*start_routine)(void *), void *arg);
void *llgo_hgc_do_blocking(HGCBlockingFn fn, void *arg);
int llgo_hgc_cond_wait(void *cond, void *mutex);
int llgo_hgc_register_foreign_thread(void);
void llgo_hgc_unregister_foreign_thread(void);
int llgo_hgc_thread_is_registered(void);

HGC_PRESERVE_MOST void llgo_hgc_wb_ptr(void **slot, void *new_val);
void llgo_hgc_wb_ptr_checked(void **slot, void *new_val);
HGC_PRESERVE_MOST void llgo_hgc_wb_clear_ptr(void **slot);
void llgo_hgc_wb_clear_ptr_checked(void **slot);
void llgo_hgc_wb_struct(void *dst, const void *src, size_t size);
HGC_PRESERVE_MOST void llgo_hgc_wb_struct_bitmap(void *dst, const void *src, const uint8_t *gcdata, size_t ptr_bytes);
void llgo_hgc_bulk_barrier(void *dst, const void *src, size_t size);
void llgo_hgc_write_barrier_ptr(void **slot, void *new_val);
void llgo_hgc_wb_clear(void *dst, size_t size);
void llgo_hgc_wb_shade(void *ptr);
HGC_PRESERVE_MOST void llgo_hgc_wb_shade_ptr(void *ptr);
HGC_PRESERVE_MOST void llgo_hgc_wb_park(void);
void llgo_hgc_wb_crit_enter(void);
void llgo_hgc_wb_crit_exit(void);
HGC_PRESERVE_MOST void llgo_hgc_store_ptr(void **slot, void *new_val);
HGC_PRESERVE_MOST void llgo_hgc_store_ptr_const(void **slot, void *new_val);
HGC_PRESERVE_MOST void llgo_hgc_store_ptr_fresh(void **slot, void *new_val);
HGC_PRESERVE_MOST void llgo_hgc_store_ptr_atomic(void **slot, void *new_val);
HGC_PRESERVE_MOST void llgo_hgc_store_struct_bitmap(void *dst, const void *src, const uint8_t *gcdata, size_t ptr_bytes, size_t total_bytes);
HGC_PRESERVE_MOST void llgo_hgc_store_struct(void *dst, const void *src, size_t size);
HGC_PRESERVE_MOST void llgo_hgc_store_memmove(void *dst, const void *src, size_t size);
int llgo_hgc_wb_sig_pending(void);
void llgo_hgc_recover_fault_crit(void);
void llgo_hgc_copy_to_fresh(void *dst, const void *src, size_t size);
void llgo_hgc_write_typed(void *dst, const void *src, size_t size, size_t elem_size,
                          size_t ptr_bytes, const uint8_t *bitmap);
void llgo_hgc_memmove_ptr(void *dst, const void *src, size_t size);
void llgo_hgc_memclr_ptr(void *dst, size_t size);
void llgo_hgc_atomic_store_ptr(void **slot, void *new_val);
int llgo_hgc_atomic_cas_ptr(void **slot, void *old_val, void *new_val);
int llgo_hgc_using_shared_sigurg(void);

void llgo_hgc_set_finalizer(void *ptr, HGCFinalizerFn fn, void *arg);
uint64_t llgo_hgc_add_cleanup(void *ptr, HGCCleanupFn fn, void *arg);
void llgo_hgc_stop_cleanup(uint64_t cleanup_id);
void *llgo_hgc_register_weak(void *ptr);
void *llgo_hgc_weak_value(void *handle);

void llgo_hgc_collect(void);
void llgo_hgc_drain_finalizers(void);
void llgo_hgc_get_memstats(uint64_t *heap_alloc, uint64_t *total_alloc, uint64_t *heap_sys,
                           uint64_t *heap_inuse, uint64_t *heap_released, uint64_t *mallocs,
                           uint64_t *frees, uint32_t *num_gc, uint64_t *pause_total_ns);

#ifdef __cplusplus
}
#endif

#endif /* LLGO_RUNTIME_HYBRIDGC_H */
