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

/*
 * LLGo Stage 2 Prototype: Non-Moving Concurrent Hybrid Garbage Collector
 *
 * Implements:
 *   1. Async signal preemption over shared SIGURG transport + critical-section
 *      deferral (gc_crit_depth & inline TLS hgc_tls_state) + zero-malloc STW.
 *   2. Exact OS thread stack bounds [stack_low, stack_high] with unbounded
 *      stack scanning (no 16 MiB cap) + full ucontext_t register scanning.
 *   3. Go-style 64-bit allocCache fast path + per-thread large-span PageCache.
 *   4. Per-object 1-bit-per-word heapBits (ptr_bits) — race-free under TSan,
 *      supports arbitrary mixed Go types in the same size class, and matches
 *      LLGo's abi.Type.GCData layout.
 *   5. Unified STOPWORLD_BEGIN -> STARTWORLD_END pause metrics (STW #1, STW #2,
 *      and per-cycle STW).
 */

#if defined(__APPLE__) && !defined(_DARWIN_C_SOURCE)
#define _DARWIN_C_SOURCE 1
#endif
#if defined(__linux__) && !defined(_GNU_SOURCE)
#define _GNU_SOURCE 1
#endif

#include "hybridgc.h"

#include <assert.h>
#include <errno.h>
#include <pthread.h>
#include <sched.h>
#include <setjmp.h>
#include <signal.h>
#include <stdatomic.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/mman.h>
#include <time.h>
#include <unistd.h>

#include "hybridgc_pacer.h"

#if defined(__APPLE__)
#include <mach-o/dyld.h>
#include <mach-o/getsect.h>
#include <sys/ucontext.h>
/* Direct kernel signal trap (libsystem_kernel) avoids libsystem_pthread's
 * internal __pthread_list_lock, preventing STW deadlocks if a mutator is
 * preempted while inside pthread_kill / pthread_create / pthread_join. */
extern int __pthread_kill(mach_port_t thread_port, int sig);
#elif defined(__linux__)
#include <link.h>
#include <sys/syscall.h>
#include <ucontext.h>
#endif

/* --------------------------------------------------------------------------
 * Constants & Size Classes
 * -------------------------------------------------------------------------- */

#undef PAGE_SHIFT
#undef PAGE_SIZE
#undef PAGE_MASK
#define PAGE_SHIFT 13u /* 8 KiB logical GC page */
#define PAGE_SIZE  (1u << PAGE_SHIFT)
#define PAGE_MASK  (PAGE_SIZE - 1u)

#define ARENA_SHIFT     26u /* 64 MiB virtual arena chunk */
#define ARENA_SIZE      (1ULL << ARENA_SHIFT)
#define PAGES_PER_ARENA (1u << (ARENA_SHIFT - PAGE_SHIFT)) /* 8192 */

/* 48-bit VA radix map: bits [47:36] -> L1 (4096), bits [35:26] -> L2 (1024) */
#define L1_BITS 12u
#define L2_BITS 10u
#define L1_SIZE (1u << L1_BITS)
#define L2_SIZE (1u << L2_BITS)

#define NUM_SIZE_CLASSES 68u /* 0 = large, 1..67 = small 8B..32KiB */
#define NUM_SPAN_CLASSES (NUM_SIZE_CLASSES * 2u) /* even=scan, odd=noscan */
#define MAX_SMALL_SIZE   32768u

#define WB_BUF_CAP          256u
#define WORK_BUF_CAP        1024u
#define OBLET_BYTES         (256u << 10)
#define ASSIST_THRESH_BYTES (16u << 10)
#define ASSIST_STEP_BYTES   (32u << 10)
#define ASSIST_DEBT_CAP     (256u << 10)
#define MAX_PAUSES          4096u

#define SIG_HGC_SUSPEND SIGURG

/* Combined fast-path state flags: 1 relaxed load on alloc fast path */
#define FAST_FLAG_STW         1u
#define FAST_FLAG_ALLOC_BLACK 2u

static const uint32_t kSizeClassBytes[NUM_SIZE_CLASSES] = {
    0,     8,     16,    24,    32,    48,    64,    80,    96,    112,
    128,   144,   160,   176,   192,   208,   224,   240,   256,   288,
    320,   352,   384,   416,   448,   480,   512,   576,   640,   704,
    768,   896,   1024,  1152,  1280,  1408,  1536,  1792,  2048,  2304,
    2688,  3072,  3200,  3456,  4096,  4864,  5376,  6144,  6528,  6784,
    6912,  8192,  9472,  9728,  10240, 10880, 12288, 13568, 14336, 16384,
    18432, 19072, 20480, 21760, 24576, 27264, 28672, 32768
};

static const uint16_t kSizeClassPages[NUM_SIZE_CLASSES] = {
    0, 1, 1, 1, 1, 1, 1, 1, 1, 1,
    1, 1, 1, 1, 1, 1, 1, 1, 1, 1,
    1, 1, 1, 1, 1, 1, 1, 1, 1, 1,
    1, 1, 1, 1, 1, 2, 1, 2, 1, 2,
    1, 3, 2, 3, 4, 3, 2, 3, 4, 5,
    6, 6, 7, 6, 5, 4, 3, 5, 7, 8,
    9, 7, 5, 8, 9, 10, 7, 8
};

static uint8_t kSmallSizeToClass[1025];
static uint8_t kLargeSizeToClass[257];
static uint32_t kDivMagic[NUM_SIZE_CLASSES];

static void init_size_tables(void) {
    uint32_t sc = 1;
    for (uint32_t sz = 0; sz <= 1024; sz++) {
        while (sc < NUM_SIZE_CLASSES - 1 && kSizeClassBytes[sc] < sz) {
            sc++;
        }
        kSmallSizeToClass[sz] = (uint8_t)sc;
    }
    sc = 1;
    for (uint32_t idx = 0; idx <= 256; idx++) {
        uint32_t sz = 1024u + idx * 128u;
        while (sc < NUM_SIZE_CLASSES - 1 && kSizeClassBytes[sc] < sz) {
            sc++;
        }
        kLargeSizeToClass[idx] = (uint8_t)sc;
    }
    for (uint32_t c = 1; c < NUM_SIZE_CLASSES; c++) {
        uint32_t d = kSizeClassBytes[c];
        kDivMagic[c] = (uint32_t)((((uint64_t)1 << 32) + d - 1) / d);
    }
}

static inline uint32_t size_to_class(size_t size) {
    if (size <= 1024u) {
        return kSmallSizeToClass[size];
    }
    if (size <= MAX_SMALL_SIZE) {
        return kLargeSizeToClass[(size - 1024u + 127u) >> 7];
    }
    return 0;
}

static inline uint64_t now_ns(void) {
    struct timespec ts;
    clock_gettime(CLOCK_MONOTONIC, &ts);
    return (uint64_t)ts.tv_sec * 1000000000ULL + (uint64_t)ts.tv_nsec;
}

static inline uint64_t thread_cpu_ns(void) {
    struct timespec ts;
    if (clock_gettime(CLOCK_THREAD_CPUTIME_ID, &ts) != 0) {
        return 0;
    }
    return (uint64_t)ts.tv_sec * 1000000000ULL + (uint64_t)ts.tv_nsec;
}

/* --------------------------------------------------------------------------
 * Data Structures: Spans, Per-Object HeapBits, Specials, Arenas, Threads
 * -------------------------------------------------------------------------- */

typedef enum {
    SPECIAL_FINALIZER = 1,
    SPECIAL_CLEANUP   = 2,
    SPECIAL_WEAK      = 3
} SpecialKind;

struct HGCWeakHandle {
    uintptr_t encoded_ptr; /* ~ptr so conservative scans ignore it */
    _Atomic uint32_t live;
};

/* Special embeds its ready-queue link & retained obj pointer directly so
 * STW #2 NEVER calls libc malloc/calloc/free (deadlock-proof under SIGURG). */
typedef struct Special {
    struct Special *next;
    struct Special *ready_next;
    void *ready_obj; /* non-NULL only for queued FINALIZER */
    uint32_t offset;
    uint8_t kind;
    union {
        struct {
            HGCFinalizerFn fn;
            void *arg;
            uintptr_t orig_offset;
        } fin;
        struct {
            HGCCleanupFn fn;
            void *arg;
            uint64_t id;
            _Atomic uint32_t state; /* 0=active, 1=stopped, 2=queued, 3=done */
        } cln;
        struct {
            HGCWeakHandle *handle;
        } weak;
    } u;
} Special;

typedef enum {
    SPAN_FREE  = 0,
    SPAN_INUSE = 1
} SpanState;

typedef struct Span {
    uintptr_t start;
    uint32_t npages;
    size_t elem_size;
    uint32_t nelems;
    uint32_t alloc_count;
    uint32_t free_index;
    uint64_t alloc_cache; /* Go-style 64-bit free-slot shift cache (1 = free) */
    uint32_t div_magic;
    uint32_t free_gen;
    uint8_t span_class; /* (size_class << 1) | noscan */
    uint8_t state;
    uint8_t in_special_list;
    uint8_t scavenged;
    _Atomic uint8_t has_specials;
    _Atomic uint32_t sweep_gen;
    uint64_t scavenged_bytes;

    /* Two slot bitmaps swapped lazily at sweep time (max 1024 objs/span = 16 u64s) */
    uint64_t bitmap_a[16];
    uint64_t bitmap_b[16];
    uint64_t *alloc_bits;
    _Atomic uint64_t *mark_bits;

    /* Per-object 1-bit-per-8B-word pointer bitmap (heapBits):
     *   - 1-page spans (8 KiB = 1024 words) use ptr_bits_inline[16] (0 extra malloc!)
     *   - multi-page scanned spans allocate ptr_bits_ext (npages * 16 u64s)
     *   - noscan spans leave ptr_bits = NULL (0 overhead!)
     * Single-writer (mcache owner) writes via relaxed atomic store before
     * release-storing alloc_bits; concurrent markers acquire-load alloc_bits
     * then relaxed-atomic-load ptr_bits -> 100% TSan race-free! */
    uint64_t ptr_bits_inline[16];
    uint64_t *ptr_bits_ext;
    uint64_t *ptr_bits;
    size_t ptr_bits_words; /* capacity of ptr_bits_ext in uint64_t words */

    /* Intrusive links */
    struct Span *next;
    struct Span *prev;
    struct Span *all_next;
    struct Span *special_next;

    pthread_mutex_t special_mu;
    Special *specials;
} Span;

typedef struct Arena {
    struct Arena *next;
    Span *spans[PAGES_PER_ARENA];
} Arena;

typedef struct L2Table {
    Arena *arenas[L2_SIZE];
} L2Table;

typedef struct SpanList {
    Span *head;
    Span *tail;
} SpanList;

typedef struct MCentral {
    pthread_mutex_t mu;
    SpanList partial[2];
    SpanList full[2];
    uint8_t pad[64];
} MCentral;

#define PAGE_CACHE_SLOTS 32u
typedef struct PageCache {
    Span *large_cache[PAGE_CACHE_SLOTS];
    uint32_t large_count;
} PageCache;

typedef struct WorkBuf {
    struct WorkBuf *next;
    uint32_t n;
    void *objs[WORK_BUF_CAP];
} WorkBuf;

typedef struct WorkBufSlab {
    struct WorkBufSlab *next;
    size_t len;
} WorkBufSlab;

typedef struct StaticRoot {
    uintptr_t start;
    uintptr_t end;
    struct StaticRoot *next;
} StaticRoot;

#if defined(__APPLE__)
#ifndef MH_DYLIB_IN_CACHE
#define MH_DYLIB_IN_CACHE 0x80000000u
#endif

typedef struct DyldImageRoot {
    const struct mach_header *mh;
    uintptr_t start;
    uintptr_t end;
    struct DyldImageRoot *next;
} DyldImageRoot;

/* Process-lifetime Mach-O image root list synchronized with dyld add/remove
 * callbacks. Stored outside g_gc so pthread_once-registered hooks remain valid
 * across hgc_shutdown/hgc_init cycles and process teardown. */
static pthread_once_t g_hgc_dyld_hooks_once = PTHREAD_ONCE_INIT;
static pthread_mutex_t g_hgc_dyld_mu = PTHREAD_MUTEX_INITIALIZER;
static DyldImageRoot *g_hgc_dyld_roots = NULL;
#endif

typedef struct AllocRootNode {
    struct AllocRootNode *next;
    struct AllocRootNode *prev;
    size_t size;
} AllocRootNode;

typedef struct PinEntry {
    uint64_t id;
    void *ptr;
    struct PinEntry *next;
} PinEntry;

typedef struct ImmortalWeak {
    uintptr_t encoded_ptr;
    HGCWeakHandle *handle;
    struct ImmortalWeak *next;
} ImmortalWeak;

typedef enum {
    TH_RUNNING           = 0,
    TH_BLOCKING          = 1,
    TH_BLOCKING_SCANNING = 2,
    TH_STOPPED           = 3,
    TH_SIG_STOPPED       = 4,
    TH_DEAD              = 5
} ThreadState;

/* Buffer large enough to hold platform mcontext_t for async signal register scan */
#define SAVED_MCONTEXT_MAX 1024u

struct HGCThread {
    struct HGCThread *next;
    struct HGCThread *prev;

    pthread_t pthread_id;
#if defined(__APPLE__)
    mach_port_t mach_port;
#elif defined(__linux__)
    pid_t os_tid;
#endif
    _Atomic int state;
    _Atomic uint32_t sig_stopped_ready;
    _Atomic uint32_t gc_sig_pending;
    _Atomic uint32_t sig_resume_sent;
    _Atomic uint64_t stack_scanned_epoch;

    /* Non-preemptible critical section depth (like Go mp.locks):
     * SIGURG defers suspension when gc_crit_depth > 0 so no thread is ever
     * asynchronously suspended holding an internal GC lock or mid-mcache edit. */
    volatile uint32_t gc_crit_depth;
    volatile uint32_t sig_pending_stop;

    /* Exact OS thread stack bounds [stack_low, stack_high] (no 16 MiB cap!) */
    uintptr_t stack_low;
    uintptr_t stack_high;
    uintptr_t saved_sp;
    jmp_buf saved_regs;
    uint32_t saved_mcontext_len;
    _Alignas(16) uint8_t saved_mcontext[SAVED_MCONTEXT_MAX];

    /* Lock-free fast-path allocation cache */
    Span *mcache[NUM_SPAN_CLASSES];
    PageCache page_cache;

    /* Thread-local write-barrier buffer */
    void *wb_buf[WB_BUF_CAP];
    uint32_t wb_n;

    /* Thread-local grey workbuf */
    WorkBuf *gcw;

    /* Thread-local allocation, black-alloc, assist-debt & write-barrier accounting */
    uint64_t local_alloc_bytes;
    uint64_t local_scan_alloc_bytes;
    uint64_t local_black_alloc_bytes;
    uint64_t black_alloc_epoch;
    uint64_t local_mallocs;
    uint64_t local_wb_shaded;
    uint64_t assist_debt_bytes;
    uint64_t assist_epoch;
};

typedef enum {
    GC_OFF   = 0,
    GC_MARK  = 1,
    GC_SWEEP = 2
} GCPhase;

/* --------------------------------------------------------------------------
 * Global Collector State
 * -------------------------------------------------------------------------- */

uint32_t hgc_wb_enabled = 0;
__thread HGCInlineTLS hgc_tls_state = {0, 0};

static struct {
    _Atomic int initialized;
    HGCConfig cfg;
    bool use_alloc_cache;
    bool use_heap_bits;

    /* Combined fast-path check flags (bit0=STW, bit1=alloc_black) */
    _Atomic uint32_t fast_flags;

    /* 48-bit sparse 2-level radix arena directory */
    _Atomic(L2Table *) l1[L1_SIZE];
    pthread_mutex_t arena_mu;
    Arena *arenas;
    uintptr_t bump_cur;
    uintptr_t bump_end;

    /* 134 independent size-class shards */
    MCentral centrals[NUM_SPAN_CLASSES];

    /* Page heap */
    pthread_mutex_t heap_mu;
    SpanList free_spans[16];
    SpanList scavenged_spans[16];
    Span *all_spans;
    Span *large_inuse;
    Span *special_spans;
    uint64_t heap_sys_bytes;
    uint64_t heap_inuse_bytes;
    uint64_t free_unscavenged_bytes;
    _Atomic uint64_t sweep_reclaimed_bytes;

    /* Threads & STW coordination */
    pthread_mutex_t thread_mu;
    HGCThread *threads;
    _Atomic uint32_t stw_requested;
    _Atomic uint32_t in_stw;
    pthread_mutex_t stw_mu;
    pthread_cond_t stw_cond;
    pthread_cond_t stw_ack_cond;
    _Atomic uint64_t stw_ack_seq;
    int using_shared_sigurg;
    _Atomic uint64_t sig_preemptions;

    /* GC Cycle State */
    pthread_mutex_t gc_mu;
    pthread_cond_t gc_done_cond;
    _Atomic uint32_t gc_phase;
    _Atomic uint32_t alloc_black;
    _Atomic uint32_t sweep_gen;
    _Atomic uint64_t mark_epoch;
    _Atomic uint64_t stack_scan_epoch;
    _Atomic uint32_t gc_running;
    _Atomic uint32_t gc_requested;
    _Atomic uint32_t gc_explicit;
    uint64_t free_os_mem_req_seq;
    uint64_t free_os_mem_done_seq;
    uint32_t scavenge_requested;
    uint64_t scavenge_target_keep;
    _Atomic uint32_t coord_shutdown;
    _Atomic uint32_t gc_shutdown;

    /* Parallel mark work queue */
    pthread_mutex_t work_mu;
    pthread_cond_t work_cond;
    pthread_cond_t work_done_cond;
    WorkBuf *work_full;
    WorkBuf *work_large;
    WorkBuf *work_empty;
    WorkBufSlab *workbuf_slabs;
    _Atomic uint32_t work_full_count;
    uint32_t work_empty_count;
    uint32_t active_markers;
    uint32_t mark_workers_n;
    pthread_t mark_threads[8];
    pthread_t gc_coord_thread;
    pthread_cond_t gc_wake_cond;

    /* C roots & Pinning */
    pthread_mutex_t root_mu;
    StaticRoot *static_roots;
    StaticRoot *main_exe_roots;
    AllocRootNode *alloc_roots;
    PinEntry *pins;
    ImmortalWeak *immortal_weaks;
    uint64_t next_pin_id;
    uint64_t next_cleanup_id;
    uint64_t preempt_grace_ns;
    _Atomic int process_roots_registered;
#if defined(__linux__)
    /* Off-coordinator dynamic ELF root scanner + re-entrant hgc_collect helper
     * protocol: prevents deadlock when a caller already holding glibc's
     * recursive dl_load_lock (e.g. inside a dl_iterate_phdr callback or .so
     * constructor) synchronously triggers GC. */
    pthread_t dl_scan_thread;
    pthread_mutex_t dl_scan_mu;
    pthread_cond_t dl_scan_req_cond;
    pthread_cond_t dl_scan_done_cond;
    uint64_t dl_scan_req_seq;
    uint64_t dl_scan_done_seq;
    _Atomic uint64_t dl_scan_claimed_seq;
    _Atomic uint64_t dl_scan_help_seq;
    _Atomic uint32_t dl_scan_busy;
    _Atomic uint32_t dl_scan_shutdown;
    _Atomic uint32_t collect_waiters;
#endif

    /* Async Finalizer & Cleanup Worker (intrusive Special queue, 0 malloc in STW!) */
    pthread_mutex_t fin_mu;
    pthread_cond_t fin_cond;
    pthread_cond_t fin_drained_cond;
    Special *fin_head;
    Special *fin_tail;
    uint32_t fin_running;
    pthread_t fin_thread;

    /* Pacing & Stats */
    pthread_mutex_t pacer_mu;
    HGCPacer pacer;
    int pacer_procs;
    /* Per-cycle pacer snapshot published in STW #1 before gc_phase = GC_MARK.
     * gc_percent and heap_goal may be refreshed mid-cycle by llgo_hgc_set_gc_percent
     * under pacer_cycle_seq so mutator assists immediately observe updated goals. */
    _Atomic uint64_t pacer_cycle_seq;
    _Atomic int32_t pacer_cycle_gc_percent;
    _Atomic uint64_t pacer_cycle_heap_goal;
    uint64_t pacer_cycle_heap_marked;
    uint64_t pacer_cycle_triggered;
    uint64_t pacer_cycle_scan_expected;
    uint64_t pacer_cycle_max_stack_scan;
    uint64_t pacer_cycle_globals_scan;
    uint64_t pacer_cycle_heap_scan_start;

    _Atomic uint64_t total_alloc_bytes;
    _Atomic uint64_t total_mallocs;
    _Atomic uint64_t total_frees;
    _Atomic uint64_t bytes_since_gc;
    _Atomic uint64_t scannable_bytes_since_gc;
    _Atomic uint64_t black_alloc_bytes;
    _Atomic uint64_t live_bytes;
    _Atomic uint64_t marked_bytes;
    _Atomic uint64_t scanned_bytes;
    _Atomic uint64_t stack_scanned_bytes;
    _Atomic uint64_t last_scan_bytes;
    _Atomic uint64_t next_gc_bytes;
    _Atomic uint64_t trigger_gc_bytes;
    _Atomic uint64_t mark_runway_bytes;
    _Atomic uint64_t est_scan_bytes;
    _Atomic uint64_t alloc_during_mark;
    _Atomic int64_t bg_scan_credit;
    _Atomic uint64_t bg_marked_bytes;
    _Atomic uint64_t bg_scanned_bytes;
    _Atomic uint64_t bg_mark_wall_ns;
    _Atomic uint64_t bg_mark_cpu_ns;
    _Atomic uint64_t assist_marked_bytes;
    _Atomic uint64_t assist_scanned_bytes;
    _Atomic uint64_t assist_wall_ns;
    _Atomic uint64_t assist_max_ns;
    _Atomic uint64_t wb_shaded_ptrs;
    _Atomic uint64_t assist_mark_steps;
    _Atomic uint32_t num_gc;
    _Atomic uint64_t conc_mark_total_ns;
    _Atomic uint64_t scavenged_bytes;

    /* Per-phase STW & cycle-pacing telemetry */
    uint64_t live_at_mark_start_sum;
    uint64_t alloc_during_mark_sum;
    uint64_t alloc_during_mark_max;
    uint64_t pre_stw_sweep_total_ns;
    uint64_t pre_stw_sweep_max_ns;
    uint64_t bg_sweep_total_ns;
    uint64_t stw1_stop_max_ns;
    uint64_t stw1_scan_max_ns;
    uint64_t stw2_stop_max_ns;
    uint64_t stw2_wait_markers_max_ns;
    uint64_t stw2_drain_max_ns;
    uint64_t stw2_specials_max_ns;
    uint64_t stw2_flush_max_ns;

    pthread_mutex_t pause_mu;
    /* Allocated on demand (4 * MAX_PAUSES entries) only when record_pauses != 0;
     * cumulative counts, totals, and maxima are always tracked below. */
    uint64_t *pause_hist;
    uint64_t pause_count;
    uint64_t stw1_count;
    uint64_t stw2_count;
    uint64_t cycle_count;
    uint64_t pause_total_ns;
    uint64_t pause_max_ns;
    uint64_t stw1_max_ns;
    uint64_t stw2_max_ns;
    uint64_t cycle_max_ns;
} g_gc;

static __thread HGCThread *tls_thread = NULL;

/* Forward declarations */
static void enter_stw_park(HGCThread *th);

/* --------------------------------------------------------------------------
 * Critical-Section Preemption Guard (Zero-Cost Signal Deferral)
 * -------------------------------------------------------------------------- */

static inline void crit_enter(HGCThread *th) {
    if (th) {
        th->gc_crit_depth++;
        atomic_signal_fence(memory_order_seq_cst);
    }
}

static inline void crit_exit(HGCThread *th) {
    if (th) {
        atomic_signal_fence(memory_order_seq_cst);
        uint32_t d = --th->gc_crit_depth;
        if (d == 0 && __builtin_expect(th->sig_pending_stop, 0)) {
            if (hgc_tls_state.crit_depth == 0) {
                th->sig_pending_stop = 0;
                hgc_tls_state.sig_pending = 0;
                if (atomic_load_explicit(&g_gc.stw_requested, memory_order_acquire)) {
                    enter_stw_park(th);
                }
            }
        }
    }
}

static inline void update_fast_flags(void) {
    uint32_t f = 0;
    if (atomic_load_explicit(&g_gc.stw_requested, memory_order_acquire)) {
        f |= FAST_FLAG_STW;
    }
    if (atomic_load_explicit(&g_gc.alloc_black, memory_order_acquire)) {
        f |= FAST_FLAG_ALLOC_BLACK;
    }
    atomic_store_explicit(&g_gc.fast_flags, f, memory_order_release);
}

/* --------------------------------------------------------------------------
 * Async Signal Preemption over Shared SIGURG Transport (Zero SIGUSR2!)
 * 100% async-signal-safe: zero locks, zero malloc, full ucontext_t capture.
 * -------------------------------------------------------------------------- */

typedef int (*hgc_urgent_gc_fn)(int sig, void *info, void *raw);

/* Weak standalone fallback: when linked into LLGo binaries alongside
 * runtime/internal/stacktrace/_wrap/traceback_unix.c, the strong symbol in
 * traceback_unix.c overrides this and multiplexes SIGURG cleanly across
 * all-threads syscalls, runtime.Stack(buf, true), HybridGC, and os/signal. */
__attribute__((weak))
int llgo_traceback_set_gc_urgent_handler(hgc_urgent_gc_fn fn) {
    (void)fn;
    return 0;
}

static struct sigaction g_standalone_prev_urg;

static uintptr_t extract_ucontext_sp(const ucontext_t *uc, uintptr_t fallback_sp) {
#if defined(__APPLE__) && defined(__aarch64__)
    if (uc && uc->uc_mcontext) {
        return (uintptr_t)uc->uc_mcontext->__ss.__sp;
    }
#elif defined(__APPLE__) && defined(__x86_64__)
    if (uc && uc->uc_mcontext) {
        return (uintptr_t)uc->uc_mcontext->__ss.__rsp;
    }
#elif defined(__linux__) && defined(__x86_64__)
    if (uc) {
        return (uintptr_t)uc->uc_mcontext.gregs[REG_RSP];
    }
#elif defined(__linux__) && defined(__aarch64__)
    if (uc) {
        return (uintptr_t)uc->uc_mcontext.sp;
    }
#else
    (void)uc;
#endif
    return fallback_sp;
}

static inline bool hgc_siginfo_is_external_or_user(const siginfo_t *info) {
    if (!info) {
        return false;
    }
    /* External-process kill(pid, SIGURG) always carries si_pid != getpid(). */
    if (info->si_pid != 0 && info->si_pid != getpid()) {
        return true;
    }
#if defined(__linux__) && defined(SI_TKILL)
    /* On Linux, HybridGC signals threads exclusively via SYS_tgkill (SI_TKILL).
     * Process-directed kill(pid, SIGURG) (SI_USER), sigqueue (SI_QUEUE), and
     * kernel OOB socket SIGURG carry si_code != SI_TKILL and live in the
     * process shared_pending queue (separate from per-thread tgkill). */
    if (info->si_code != SI_TKILL) {
        return true;
    }
#endif
    return false;
}

/* Returns 1 if the SIGURG belonged to HybridGC (suspend, resume, or stale
 * in-flight GC signal), or 0 so the shared dispatcher forwards genuine user
 * and external SIGURG deliveries to os/signal — even during an active STW! */
static int hgc_urgent_hook(int sig, void *raw_info, void *uctx) {
    (void)sig;
    int saved_errno = errno;
    const siginfo_t *info = (const siginfo_t *)raw_info;

    /* Never swallow demonstrably non-GC signals, even during STW. */
    if (hgc_siginfo_is_external_or_user(info)) {
        errno = saved_errno;
        return 0;
    }

    HGCThread *th = tls_thread;
    if (!th) {
        errno = saved_errno;
        return 0;
    }

    /* Only consume SIGURG when HybridGC actually sent a suspend or resume
     * signal to this thread; otherwise forward user SIGURG to os/signal even
     * while stw_requested != 0 or while parked in TH_SIG_STOPPED/TH_STOPPED. */
    if (atomic_exchange_explicit(&th->gc_sig_pending, 0, memory_order_acq_rel) == 0) {
        errno = saved_errno;
        return 0;
    }

    /* Nested wakeup SIGURG sent by start_the_world() while parked in sigsuspend */
    if (atomic_load_explicit(&th->state, memory_order_acquire) == TH_SIG_STOPPED) {
        errno = saved_errno;
        return 1;
    }

    if (atomic_load_explicit(&g_gc.stw_requested, memory_order_acquire) != 0) {
        if (th->gc_crit_depth > 0 || hgc_tls_state.crit_depth > 0) {
            th->sig_pending_stop = 1;
            hgc_tls_state.sig_pending = 1;
            atomic_signal_fence(memory_order_seq_cst);
            errno = saved_errno;
            return 1;
        }
        int expected = TH_RUNNING;
        if (!atomic_compare_exchange_strong_explicit(&th->state, &expected, TH_SIG_STOPPED,
                                                     memory_order_acq_rel, memory_order_relaxed)) {
            errno = saved_errno;
            return 1;
        }

        /* Capture exact interrupted stack pointer and full CPU register state */
        volatile uintptr_t handler_sp = 0;
        const ucontext_t *uc = (const ucontext_t *)uctx;
        uintptr_t orig_sp = extract_ucontext_sp(uc, (uintptr_t)&handler_sp);
        if (orig_sp >= th->stack_low && orig_sp <= th->stack_high) {
            th->saved_sp = orig_sp;
        } else {
            th->saved_sp = (uintptr_t)&handler_sp;
        }
        (void)_setjmp(th->saved_regs);

        th->saved_mcontext_len = 0;
#if defined(__APPLE__)
        if (uc && uc->uc_mcontext) {
            size_t sz = sizeof(*uc->uc_mcontext);
            if (sz > SAVED_MCONTEXT_MAX) {
                sz = SAVED_MCONTEXT_MAX;
            }
            memcpy(th->saved_mcontext, uc->uc_mcontext, sz);
            th->saved_mcontext_len = (uint32_t)sz;
        }
#elif defined(__linux__)
        if (uc) {
            size_t sz = sizeof(uc->uc_mcontext);
            if (sz > SAVED_MCONTEXT_MAX) {
                sz = SAVED_MCONTEXT_MAX;
            }
            memcpy(th->saved_mcontext, &uc->uc_mcontext, sz);
            th->saved_mcontext_len = (uint32_t)sz;
        }
#endif

        atomic_store_explicit(&th->sig_resume_sent, 0, memory_order_relaxed);
        /* Publish that saved_sp + saved_regs + saved_mcontext are completely written */
        atomic_store_explicit(&th->sig_stopped_ready, 1, memory_order_release);
        atomic_fetch_add_explicit(&g_gc.stw_ack_seq, 1u, memory_order_release);

        /* Preserve all currently blocked signals (including SIGPROF and user masks)
         * while unblocking ONLY SIGURG so start_the_world(), concurrent
         * runtime.Stack(buf, true) captures, and user SIGURG deliveries all run
         * cleanly while suspended. */
        sigset_t wait_mask;
        pthread_sigmask(SIG_BLOCK, NULL, &wait_mask);
        sigdelset(&wait_mask, SIG_HGC_SUSPEND);
        while (atomic_load_explicit(&g_gc.stw_requested, memory_order_acquire) != 0) {
            sigsuspend(&wait_mask);
        }

        th->saved_mcontext_len = 0;
        atomic_store_explicit(&th->sig_stopped_ready, 0, memory_order_relaxed);
        atomic_store_explicit(&th->state, TH_RUNNING, memory_order_release);

        /* If sigsuspend returned via a non-GC nested signal after start_the_world()
         * already completed hgc_send_signal (sig_resume_sent == 2) and no second
         * SIGURG remains queued in the kernel, clear gc_sig_pending so a future
         * user SIGURG cannot be eaten. */
        if (atomic_load_explicit(&th->sig_resume_sent, memory_order_acquire) == 2) {
            sigset_t pend;
            if (sigpending(&pend) == 0 && !sigismember(&pend, SIG_HGC_SUSPEND)) {
                atomic_store_explicit(&th->gc_sig_pending, 0, memory_order_release);
            }
        }
        errno = saved_errno;
        return 1;
    }

    /* Delayed stale GC SIGURG after cooperative park/resume: absorb it. */
    errno = saved_errno;
    return 1;
}

static void standalone_sigurg_handler(int sig, siginfo_t *info, void *uctx) {
    if (hgc_urgent_hook(sig, info, uctx)) {
        return;
    }
    if (g_standalone_prev_urg.sa_handler != SIG_IGN &&
        g_standalone_prev_urg.sa_handler != SIG_DFL) {
        if (g_standalone_prev_urg.sa_flags & SA_SIGINFO) {
            g_standalone_prev_urg.sa_sigaction(sig, info, uctx);
        } else {
            g_standalone_prev_urg.sa_handler(sig);
        }
    }
}

static void install_signal_handlers(void) {
    if (llgo_traceback_set_gc_urgent_handler(hgc_urgent_hook)) {
        g_gc.using_shared_sigurg = 1;
        return;
    }
    g_gc.using_shared_sigurg = 0;
    struct sigaction sa_sus;
    memset(&sa_sus, 0, sizeof(sa_sus));
    sa_sus.sa_sigaction = standalone_sigurg_handler;
    sa_sus.sa_flags = SA_SIGINFO | SA_RESTART;
    sigemptyset(&sa_sus.sa_mask);
    sigaction(SIG_HGC_SUSPEND, &sa_sus, &g_standalone_prev_urg);
}

/* --------------------------------------------------------------------------
 * SpanList Helpers
 * -------------------------------------------------------------------------- */

static inline void span_list_push_front(SpanList *l, Span *s) {
    s->prev = NULL;
    s->next = l->head;
    if (l->head) {
        l->head->prev = s;
    } else {
        l->tail = s;
    }
    l->head = s;
}

static inline void span_list_push_back(SpanList *l, Span *s) {
    s->next = NULL;
    s->prev = l->tail;
    if (l->tail) {
        l->tail->next = s;
    } else {
        l->head = s;
    }
    l->tail = s;
}

static inline void span_list_remove(SpanList *l, Span *s) {
    if (s->prev) {
        s->prev->next = s->next;
    } else {
        l->head = s->next;
    }
    if (s->next) {
        s->next->prev = s->prev;
    } else {
        l->tail = s->prev;
    }
    s->prev = NULL;
    s->next = NULL;
}

static inline Span *span_list_pop(SpanList *l) {
    Span *s = l->head;
    if (s) {
        span_list_remove(l, s);
    }
    return s;
}

/* --------------------------------------------------------------------------
 * 64-bit Sparse 2-Level Radix Arena Lookup (O(1), Lock-Free)
 * -------------------------------------------------------------------------- */

static inline Span *span_of_addr(uintptr_t addr) {
    if (addr < 0x10000ULL) {
        return NULL;
    }
    uintptr_t arena_idx = addr >> ARENA_SHIFT;
    uintptr_t i1 = arena_idx >> L2_BITS;
    if (i1 >= L1_SIZE) {
        return NULL;
    }
    L2Table *l2 = atomic_load_explicit(&g_gc.l1[i1], memory_order_acquire);
    if (!l2) {
        return NULL;
    }
    Arena *a = __atomic_load_n(&l2->arenas[arena_idx & (L2_SIZE - 1u)], __ATOMIC_ACQUIRE);
    if (!a) {
        return NULL;
    }
    /* Arenas are aligned to ARENA_SIZE by grow_arena_locked. */
    uintptr_t page_idx = (addr & (ARENA_SIZE - 1u)) >> PAGE_SHIFT;
    return __atomic_load_n(&a->spans[page_idx], __ATOMIC_ACQUIRE);
}

static void register_span_in_arena(Span *s) {
    for (uint32_t i = 0; i < s->npages; i++) {
        uintptr_t addr = s->start + (uintptr_t)i * PAGE_SIZE;
        uintptr_t arena_idx = addr >> ARENA_SHIFT;
        uintptr_t i1 = arena_idx >> L2_BITS;
        L2Table *l2 = atomic_load_explicit(&g_gc.l1[i1], memory_order_relaxed);
        assert(l2 != NULL);
        Arena *a = __atomic_load_n(&l2->arenas[arena_idx & (L2_SIZE - 1u)], __ATOMIC_RELAXED);
        assert(a != NULL);
        uintptr_t page_idx = (addr & (ARENA_SIZE - 1u)) >> PAGE_SHIFT;
        __atomic_store_n(&a->spans[page_idx], s, __ATOMIC_RELEASE);
    }
}

static bool grow_arena_locked(size_t min_bytes) {
    size_t req = ARENA_SIZE;
    while (req < min_bytes) {
        req += ARENA_SIZE;
    }
    size_t map_sz = req + ARENA_SIZE;
    void *raw = mmap(NULL, map_sz, PROT_READ | PROT_WRITE, MAP_PRIVATE | MAP_ANON, -1, 0);
    if (raw == MAP_FAILED) {
        return false;
    }
    uintptr_t raw_u = (uintptr_t)raw;
    uintptr_t aligned = (raw_u + ARENA_SIZE - 1u) & ~(uintptr_t)(ARENA_SIZE - 1u);
    if (aligned > raw_u) {
        munmap(raw, aligned - raw_u);
    }
    uintptr_t tail_start = aligned + req;
    uintptr_t raw_end = raw_u + map_sz;
    if (raw_end > tail_start) {
        munmap((void *)tail_start, raw_end - tail_start);
    }

    for (size_t off = 0; off < req; off += ARENA_SIZE) {
        uintptr_t abase = aligned + off;
        Arena *a = (Arena *)calloc(1, sizeof(Arena));
        if (!a) {
            return false;
        }
        a->next = g_gc.arenas;
        g_gc.arenas = a;

        uintptr_t arena_idx = abase >> ARENA_SHIFT;
        uintptr_t i1 = arena_idx >> L2_BITS;
        assert(i1 < L1_SIZE);
        L2Table *l2 = atomic_load_explicit(&g_gc.l1[i1], memory_order_relaxed);
        if (!l2) {
            l2 = (L2Table *)calloc(1, sizeof(L2Table));
            if (!l2) {
                return false;
            }
            atomic_store_explicit(&g_gc.l1[i1], l2, memory_order_release);
        }
        __atomic_store_n(&l2->arenas[arena_idx & (L2_SIZE - 1u)], a, __ATOMIC_RELEASE);
    }

    g_gc.bump_cur = aligned;
    g_gc.bump_end = aligned + req;
    g_gc.heap_sys_bytes += req;
    return true;
}

static uintptr_t alloc_pages_from_arena(uint32_t npages) {
    size_t bytes = (size_t)npages * PAGE_SIZE;
    pthread_mutex_lock(&g_gc.arena_mu);
    if (g_gc.bump_end - g_gc.bump_cur < bytes) {
        if (!grow_arena_locked(bytes)) {
            pthread_mutex_unlock(&g_gc.arena_mu);
            return 0;
        }
    }
    uintptr_t addr = g_gc.bump_cur;
    g_gc.bump_cur += bytes;
    pthread_mutex_unlock(&g_gc.arena_mu);
    return addr;
}

/* --------------------------------------------------------------------------
 * Bitmap Helpers (Alloc, Mark, and Per-Object HeapBits)
 * -------------------------------------------------------------------------- */

static inline bool span_is_allocated(const Span *s, uint32_t idx) {
    uint64_t w = __atomic_load_n(&s->alloc_bits[idx >> 6], __ATOMIC_ACQUIRE);
    return (w & (1ULL << (idx & 63u))) != 0;
}

static inline void span_set_allocated(Span *s, uint32_t idx, bool concurrent_mark) {
    uint64_t bit = 1ULL << (idx & 63u);
    if (__builtin_expect(concurrent_mark, 0)) {
        uint64_t w = s->alloc_bits[idx >> 6] | bit;
        __atomic_store_n(&s->alloc_bits[idx >> 6], w, __ATOMIC_RELEASE);
    } else {
        s->alloc_bits[idx >> 6] |= bit;
    }
}

static inline bool span_is_marked(const Span *s, uint32_t idx) {
    uint64_t w = atomic_load_explicit(&s->mark_bits[idx >> 6], memory_order_acquire);
    return (w & (1ULL << (idx & 63u))) != 0;
}

static inline bool span_try_mark(Span *s, uint32_t idx) {
    uint64_t bit = 1ULL << (idx & 63u);
    uint64_t old = atomic_load_explicit(&s->mark_bits[idx >> 6], memory_order_relaxed);
    if (old & bit) {
        return false;
    }
    old = atomic_fetch_or_explicit(&s->mark_bits[idx >> 6], bit, memory_order_acq_rel);
    return (old & bit) == 0;
}

/* Refill 64-bit allocCache starting at free_index (1-bit = free slot) */
static inline void span_refill_alloc_cache(Span *s) {
    uint32_t nelems = s->nelems;
    uint32_t fi = s->free_index;
    uint32_t words = (nelems + 63u) >> 6;
    uint32_t w = fi >> 6;
    uint32_t bit = fi & 63u;
    while (w < words) {
        uint64_t free_mask = ~s->alloc_bits[w];
        /* Mask off slots >= nelems in the final word */
        uint32_t word_base = w << 6;
        if (word_base + 64u > nelems) {
            uint32_t rem = nelems - word_base;
            free_mask &= (1ULL << rem) - 1ULL;
        }
        if (bit > 0) {
            free_mask >>= bit;
        }
        if (free_mask != 0) {
            s->free_index = word_base + bit;
            s->alloc_cache = free_mask;
            return;
        }
        w++;
        bit = 0;
    }
    s->free_index = nelems;
    s->alloc_cache = 0;
}

/* Write per-object 1-bit-per-word pointer bitmap into span->ptr_bits BEFORE
 * release-publishing alloc_bits. Only the owning mcache thread writes ptr_bits
 * for an unallocated slot; concurrent markers only read after acquire-loading
 * alloc_bits -> 100% TSan clean! */
static inline void span_set_object_ptr_bits(Span *s, uint32_t idx, const uint8_t *gcdata, size_t ptr_bytes) {
    uint64_t *pb = s->ptr_bits;
    if (!pb) {
        return;
    }
    size_t w0 = (idx * s->elem_size) >> 3;
    size_t nw = s->elem_size >> 3;
    size_t ptr_words = (ptr_bytes == 0 && gcdata == NULL)
                             ? nw
                             : ((ptr_bytes + 7u) >> 3);
    if (ptr_words > nw) {
        ptr_words = nw;
    }

    /* Fast path: object fits inside a single 64-word ptr_bits entry (covers
     * nearly all small Go structs <= 512 B in ~5 instructions, 0 loops). */
    uint32_t gbit0 = w0 & 63u;
    if (__builtin_expect(nw <= 64u && gbit0 + nw <= 64u, 1)) {
        size_t gword0 = w0 >> 6;
        uint64_t clear_mask = (nw == 64u) ? ~0ULL : (((1ULL << nw) - 1ULL) << gbit0);
        uint64_t set_mask = 0ULL;
        if (gcdata == NULL) {
            if (ptr_words > 0) {
                set_mask = (ptr_words == 64u) ? ~0ULL : (((1ULL << ptr_words) - 1ULL) << gbit0);
            }
        } else if (ptr_words > 0) {
            uint64_t raw = 0ULL;
            uint32_t nb = (ptr_words + 7u) >> 3;
            memcpy(&raw, gcdata, nb);
            if (ptr_words < 64u) {
                raw &= (1ULL << ptr_words) - 1ULL;
            }
            set_mask = raw << gbit0;
        }
        uint64_t cur = __atomic_load_n(&pb[gword0], __ATOMIC_RELAXED);
        uint64_t next = (cur & ~clear_mask) | set_mask;
        if (next != cur) {
            __atomic_store_n(&pb[gword0], next, __ATOMIC_RELAXED);
        }
        return;
    }

    if (gcdata == NULL) {
        /* Prefix mode: [0, ptr_words) = 1, [ptr_words, nw) = 0 */
        size_t pos = 0;
        while (pos < nw) {
            size_t gword = (w0 + pos) >> 6;
            uint32_t gbit = (w0 + pos) & 63u;
            uint32_t take = 64u - gbit;
            if (take > nw - pos) {
                take = nw - pos;
            }
            uint64_t clear_mask = (take == 64u) ? ~0ULL : (((1ULL << take) - 1ULL) << gbit);
            uint64_t set_mask = 0ULL;
            if (pos < ptr_words) {
                size_t ones = ptr_words - pos;
                if (ones > take) {
                    ones = take;
                }
                set_mask = (ones == 64u) ? ~0ULL : (((1ULL << ones) - 1ULL) << gbit);
            }
            uint64_t cur = __atomic_load_n(&pb[gword], __ATOMIC_RELAXED);
            uint64_t next = (cur & ~clear_mask) | set_mask;
            if (next != cur) {
                __atomic_store_n(&pb[gword], next, __ATOMIC_RELAXED);
            }
            pos += take;
        }
        return;
    }

    /* Exact Go abi.Type.GCData 1-bit-per-word bitmap (word-at-a-time copy) */
    size_t gcdata_bytes = (ptr_words + 7u) >> 3;
    size_t pos = 0;
    while (pos < nw) {
        size_t gword = (w0 + pos) >> 6;
        uint32_t gbit = (w0 + pos) & 63u;
        uint32_t take = 64u - gbit;
        if (take > nw - pos) {
            take = nw - pos;
        }
        uint64_t clear_mask = (take == 64u) ? ~0ULL : (((1ULL << take) - 1ULL) << gbit);
        uint64_t set_mask = 0ULL;
        if (pos < ptr_words) {
            size_t avail = ptr_words - pos;
            if (avail > take) {
                avail = take;
            }
            size_t byte_off = pos >> 3;
            uint32_t bit_off = pos & 7u;
            uint64_t raw = 0ULL;
            if (byte_off < gcdata_bytes) {
                uint32_t need_bytes = (bit_off + avail + 7u) >> 3;
                size_t copy_bytes = gcdata_bytes - byte_off;
                if (copy_bytes > need_bytes) {
                    copy_bytes = need_bytes;
                }
                if (copy_bytes > 8u) {
                    copy_bytes = 8u;
                }
                memcpy(&raw, gcdata + byte_off, copy_bytes);
                raw >>= bit_off;
                if (bit_off > 0 && bit_off + avail > 64u && byte_off + 8u < gcdata_bytes) {
                    raw |= ((uint64_t)gcdata[byte_off + 8u]) << (64u - bit_off);
                }
            }
            if (avail < 64u) {
                raw &= (1ULL << avail) - 1ULL;
            }
            set_mask = raw << gbit;
        }
        uint64_t cur = __atomic_load_n(&pb[gword], __ATOMIC_RELAXED);
        uint64_t next = (cur & ~clear_mask) | set_mask;
        if (next != cur) {
            __atomic_store_n(&pb[gword], next, __ATOMIC_RELAXED);
        }
        pos += take;
    }
}

/* Resolve interior pointer -> (span, obj_idx, obj_base) in O(1) */
static inline bool resolve_interior(uintptr_t addr, Span **out_span, uint32_t *out_idx, uintptr_t *out_base) {
    Span *s = span_of_addr(addr);
    if (!s || __atomic_load_n(&s->state, __ATOMIC_ACQUIRE) != SPAN_INUSE) {
        return false;
    }
    if (addr < s->start) {
        return false;
    }
    uint32_t npages = __atomic_load_n(&s->npages, __ATOMIC_RELAXED);
    uintptr_t span_end = s->start + (uintptr_t)npages * PAGE_SIZE;
    if (addr >= span_end) {
        return false;
    }
    uint32_t idx = 0;
    if (s->nelems > 1) {
        uintptr_t off = addr - s->start;
        idx = (uint32_t)(((uint64_t)off * (uint64_t)s->div_magic) >> 32);
        if (idx >= s->nelems) {
            return false;
        }
    }
    if (!span_is_allocated(s, idx)) {
        return false;
    }
    *out_span = s;
    *out_idx = idx;
    *out_base = s->start + (uintptr_t)idx * s->elem_size;
    return true;
}

/* --------------------------------------------------------------------------
 * WorkBuf Management (OS mmap Slabs -> Zero libc malloc, Never Exhausts in STW!)
 * -------------------------------------------------------------------------- */

static WorkBuf *alloc_workbuf_slab(bool take_first) {
    const size_t slab_bytes = 256u * 1024u;
    const size_t hdr_bytes = (sizeof(WorkBufSlab) + 63u) & ~(size_t)63u;
    const size_t slot_stride = (sizeof(WorkBuf) + 63u) & ~(size_t)63u;
    void *mem = mmap(NULL, slab_bytes, PROT_READ | PROT_WRITE, MAP_PRIVATE | MAP_ANON, -1, 0);
    if (mem == MAP_FAILED) {
        return NULL;
    }
    WorkBufSlab *slab = (WorkBufSlab *)mem;
    slab->len = slab_bytes;

    size_t count = (slab_bytes - hdr_bytes) / slot_stride;
    if (count == 0) {
        munmap(mem, slab_bytes);
        return NULL;
    }
    WorkBuf *first = (WorkBuf *)((uintptr_t)mem + hdr_bytes);
    size_t start_idx = take_first ? 1u : 0u;
    WorkBuf *head = NULL;
    WorkBuf *tail = NULL;
    for (size_t i = start_idx; i < count; i++) {
        WorkBuf *wb = (WorkBuf *)((uintptr_t)mem + hdr_bytes + i * slot_stride);
        wb->n = 0;
        wb->next = head;
        if (!tail) {
            tail = wb;
        }
        head = wb;
    }
    if (take_first) {
        first->n = 0;
        first->next = NULL;
    }

    pthread_mutex_lock(&g_gc.work_mu);
    slab->next = g_gc.workbuf_slabs;
    g_gc.workbuf_slabs = slab;
    if (head) {
        tail->next = g_gc.work_empty;
        g_gc.work_empty = head;
        g_gc.work_empty_count += (uint32_t)(count - start_idx);
    }
    pthread_mutex_unlock(&g_gc.work_mu);
    return take_first ? first : head;
}

static void prewarm_workbufs(uint32_t min_empty) {
    for (;;) {
        pthread_mutex_lock(&g_gc.work_mu);
        uint32_t cnt = g_gc.work_empty_count;
        pthread_mutex_unlock(&g_gc.work_mu);
        if (cnt >= min_empty) {
            return;
        }
        if (!alloc_workbuf_slab(false)) {
            return;
        }
    }
}

static WorkBuf *get_empty_workbuf(void) {
    pthread_mutex_lock(&g_gc.work_mu);
    WorkBuf *wb = g_gc.work_empty;
    if (wb) {
        g_gc.work_empty = wb->next;
        g_gc.work_empty_count--;
    }
    pthread_mutex_unlock(&g_gc.work_mu);
    if (!wb) {
        /* Grow directly via lock-free OS mmap slab: never touches libc malloc,
         * so even massive pointer graphs or finalizer resurrections inside STW
         * cannot deadlock or exhaust the WorkBuf pool. */
        wb = alloc_workbuf_slab(true);
        if (!wb) {
            abort();
        }
    }
    wb->next = NULL;
    wb->n = 0;
    return wb;
}

static void put_full_workbuf(WorkBuf *wb) {
    if (!wb || wb->n == 0) {
        return;
    }
    pthread_mutex_lock(&g_gc.work_mu);
    wb->next = g_gc.work_full;
    g_gc.work_full = wb;
    atomic_fetch_add_explicit(&g_gc.work_full_count, 1u, memory_order_relaxed);
    if (!atomic_load_explicit(&g_gc.in_stw, memory_order_relaxed)) {
        pthread_cond_signal(&g_gc.work_cond);
    }
    pthread_mutex_unlock(&g_gc.work_mu);
}

static void put_empty_workbuf(WorkBuf *wb) {
    if (!wb) {
        return;
    }
    wb->n = 0;
    pthread_mutex_lock(&g_gc.work_mu);
    wb->next = g_gc.work_empty;
    g_gc.work_empty = wb;
    g_gc.work_empty_count++;
    pthread_mutex_unlock(&g_gc.work_mu);
}

static inline void gcw_push(WorkBuf **gcw, void *obj) {
    WorkBuf *wb = *gcw;
    if (!wb) {
        wb = get_empty_workbuf();
        *gcw = wb;
    }
    wb->objs[wb->n++] = obj;
    if (wb->n == WORK_BUF_CAP) {
        put_full_workbuf(wb);
        *gcw = NULL;
    }
}

static void gcw_flush(WorkBuf **gcw) {
    WorkBuf *wb = *gcw;
    if (!wb) {
        return;
    }
    *gcw = NULL;
    if (wb->n > 0) {
        put_full_workbuf(wb);
    } else {
        put_empty_workbuf(wb);
    }
}

/* --------------------------------------------------------------------------
 * Object Shading, Per-Object Bitmap Scanning & Unbounded Stack Scanning
 * -------------------------------------------------------------------------- */

static void put_large_work_obj(void *obj) {
    pthread_mutex_lock(&g_gc.work_mu);
    WorkBuf *wb = g_gc.work_large;
    if (!wb || wb->n == WORK_BUF_CAP) {
        WorkBuf *nb = g_gc.work_empty;
        if (nb) {
            g_gc.work_empty = nb->next;
            g_gc.work_empty_count--;
        } else {
            pthread_mutex_unlock(&g_gc.work_mu);
            nb = alloc_workbuf_slab(true);
            if (!nb) {
                abort();
            }
            pthread_mutex_lock(&g_gc.work_mu);
        }
        nb->n = 0;
        nb->objs[nb->n++] = obj;
        nb->next = g_gc.work_large;
        g_gc.work_large = nb;
    } else {
        wb->objs[wb->n++] = obj;
    }
    if (!atomic_load_explicit(&g_gc.in_stw, memory_order_relaxed)) {
        pthread_cond_signal(&g_gc.work_cond);
    }
    pthread_mutex_unlock(&g_gc.work_mu);
}

static inline void shade_addr_cnt(WorkBuf **gcw, uintptr_t addr, uint64_t *local_marked) {
    Span *s;
    uint32_t idx;
    uintptr_t base;
    if (!resolve_interior(addr, &s, &idx, &base)) {
        return;
    }
    if (!span_try_mark(s, idx)) {
        return;
    }
    *local_marked += s->elem_size;
    if ((s->span_class & 1u) != 0) {
        return;
    }
    if (__builtin_expect(s->nelems == 1 && s->elem_size > OBLET_BYTES, 0)) {
        put_large_work_obj((void *)base);
        return;
    }
    gcw_push(gcw, (void *)base);
}

static inline void shade_addr(WorkBuf **gcw, uintptr_t addr) {
    uint64_t lm = 0;
    shade_addr_cnt(gcw, addr, &lm);
    if (lm > 0) {
        atomic_fetch_add_explicit(&g_gc.marked_bytes, lm, memory_order_relaxed);
    }
}

static void scan_memory_range_cnt(WorkBuf **gcw, uintptr_t start, uintptr_t end, uint64_t *local_marked) {
    uintptr_t p = (start + sizeof(uintptr_t) - 1u) & ~(uintptr_t)(sizeof(uintptr_t) - 1u);
    end &= ~(uintptr_t)(sizeof(uintptr_t) - 1u);
    /* 4-word unrolled zero/small-int skip fast path (cuts stack & static scan cost ~4x) */
    while (p + 4u * sizeof(uintptr_t) <= end) {
        uintptr_t w0 = __atomic_load_n((const uintptr_t *)(p + 0u * sizeof(uintptr_t)), __ATOMIC_RELAXED);
        uintptr_t w1 = __atomic_load_n((const uintptr_t *)(p + 1u * sizeof(uintptr_t)), __ATOMIC_RELAXED);
        uintptr_t w2 = __atomic_load_n((const uintptr_t *)(p + 2u * sizeof(uintptr_t)), __ATOMIC_RELAXED);
        uintptr_t w3 = __atomic_load_n((const uintptr_t *)(p + 3u * sizeof(uintptr_t)), __ATOMIC_RELAXED);
        if (__builtin_expect((w0 | w1 | w2 | w3) >= 0x10000ULL, 0)) {
            if (w0 >= 0x10000ULL) shade_addr_cnt(gcw, w0, local_marked);
            if (w1 >= 0x10000ULL) shade_addr_cnt(gcw, w1, local_marked);
            if (w2 >= 0x10000ULL) shade_addr_cnt(gcw, w2, local_marked);
            if (w3 >= 0x10000ULL) shade_addr_cnt(gcw, w3, local_marked);
        }
        p += 4u * sizeof(uintptr_t);
    }
    while (p < end) {
        uintptr_t word = __atomic_load_n((const uintptr_t *)p, __ATOMIC_RELAXED);
        if (__builtin_expect(word >= 0x10000ULL, 0)) {
            shade_addr_cnt(gcw, word, local_marked);
        }
        p += sizeof(uintptr_t);
    }
}

static void scan_memory_range(WorkBuf **gcw, uintptr_t start, uintptr_t end) {
    uint64_t lm = 0;
    scan_memory_range_cnt(gcw, start, end, &lm);
    if (lm > 0) {
        atomic_fetch_add_explicit(&g_gc.marked_bytes, lm, memory_order_relaxed);
    }
}

static void publish_large_work_chunks(Span *s) {
    size_t total_chunks = (s->elem_size - 1u) / OBLET_BYTES; /* excluding offset 0 */
    if (total_chunks == 0) {
        return;
    }
    uint32_t workers = g_gc.mark_workers_n ? g_gc.mark_workers_n : 1u;
    uint32_t shards = (total_chunks >= workers) ? workers : (uint32_t)total_chunks;
    size_t per_shard = (total_chunks + shards - 1u) / shards;
    if (per_shard > WORK_BUF_CAP) {
        per_shard = WORK_BUF_CAP;
    }
    WorkBuf *wb = NULL;
    size_t in_cur = 0;
    for (uintptr_t off = OBLET_BYTES; off < s->elem_size; off += OBLET_BYTES) {
        if (!wb) {
            wb = get_empty_workbuf();
            in_cur = 0;
        }
        wb->objs[wb->n++] = (void *)(s->start + off);
        in_cur++;
        if (wb->n == WORK_BUF_CAP || in_cur >= per_shard) {
            pthread_mutex_lock(&g_gc.work_mu);
            wb->next = g_gc.work_large;
            g_gc.work_large = wb;
            pthread_mutex_unlock(&g_gc.work_mu);
            wb = NULL;
        }
    }
    if (wb) {
        pthread_mutex_lock(&g_gc.work_mu);
        wb->next = g_gc.work_large;
        g_gc.work_large = wb;
        pthread_mutex_unlock(&g_gc.work_mu);
    }
    if (!atomic_load_explicit(&g_gc.in_stw, memory_order_relaxed)) {
        pthread_mutex_lock(&g_gc.work_mu);
        pthread_cond_broadcast(&g_gc.work_cond);
        pthread_mutex_unlock(&g_gc.work_mu);
    }
}

static void scan_object_cnt(WorkBuf **gcw, void *obj, uint64_t *local_marked,
                            uint64_t *local_scanned, bool allow_split) {
    Span *s = span_of_addr((uintptr_t)obj);
    if (!s || (s->span_class & 1u) != 0) {
        return;
    }
    uintptr_t start = (uintptr_t)obj;
    uintptr_t end = start + s->elem_size;
    if (__builtin_expect(s->nelems == 1 && s->elem_size > OBLET_BYTES, 0)) {
        uintptr_t obj_end = s->start + s->elem_size;
        if (start == s->start) {
            if (allow_split) {
                publish_large_work_chunks(s);
                end = s->start + OBLET_BYTES;
            } else {
                end = obj_end;
            }
        } else {
            end = (obj_end - start > OBLET_BYTES) ? (start + OBLET_BYTES) : obj_end;
        }
    }
    if (local_scanned) {
        *local_scanned += (uint64_t)(end - start);
    }
    const uint64_t *pb = s->ptr_bits;
    if (!g_gc.use_heap_bits || !pb) {
        scan_memory_range_cnt(gcw, start, end, local_marked);
        return;
    }

    /* Precise per-object heapBits scan: visit ONLY words with ptr_bits == 1! */
    size_t w0 = ((start - s->start) >> 3);
    size_t nw = (end - start) >> 3;
    size_t pos = 0;
    while (pos < nw) {
        size_t gword = (w0 + pos) >> 6;
        uint32_t gbit = (w0 + pos) & 63u;
        uint32_t take = 64u - gbit;
        if (take > nw - pos) {
            take = nw - pos;
        }
        uint64_t bits = __atomic_load_n(&pb[gword], __ATOMIC_RELAXED) >> gbit;
        if (take < 64u) {
            bits &= (1ULL << take) - 1ULL;
        }
        uintptr_t base_p = start + (uintptr_t)pos * sizeof(uintptr_t);
        while (bits != 0) {
            uint32_t b = (uint32_t)__builtin_ctzll(bits);
            bits &= bits - 1ULL;
            uintptr_t word = __atomic_load_n((const uintptr_t *)(base_p + (uintptr_t)b * sizeof(uintptr_t)),
                                             __ATOMIC_RELAXED);
            if (__builtin_expect(word >= 0x10000ULL, 1)) {
                shade_addr_cnt(gcw, word, local_marked);
            }
        }
        pos += take;
    }
}

static void scan_object(WorkBuf **gcw, void *obj) {
    uint64_t lm = 0;
    uint64_t ls = 0;
    scan_object_cnt(gcw, obj, &lm, &ls, false);
    if (lm > 0) {
        atomic_fetch_add_explicit(&g_gc.marked_bytes, lm, memory_order_relaxed);
    }
    if (ls > 0) {
        atomic_fetch_add_explicit(&g_gc.scanned_bytes, ls, memory_order_relaxed);
    }
}

/* Scan the FULL active native stack [saved_sp, stack_high] without any
 * arbitrary 16 MiB cap, plus spilled jmp_buf and async ucontext registers! */
static void scan_thread_stack(WorkBuf **gcw, HGCThread *th) {
    uint64_t scanned = 0;
    uintptr_t lo = th->saved_sp;
    uintptr_t hi = th->stack_high;
    if (lo > hi) {
        uintptr_t tmp = lo;
        lo = hi;
        hi = tmp;
    }
    if (lo != 0 && hi > lo) {
        scan_memory_range(gcw, lo, hi);
        scanned += (uint64_t)(hi - lo);
    }
    scan_memory_range(gcw, (uintptr_t)&th->saved_regs,
                      (uintptr_t)&th->saved_regs + sizeof(th->saved_regs));
    scanned += (uint64_t)sizeof(th->saved_regs);
    if (th->saved_mcontext_len > 0) {
        scan_memory_range(gcw, (uintptr_t)th->saved_mcontext,
                          (uintptr_t)th->saved_mcontext + th->saved_mcontext_len);
        scanned += (uint64_t)th->saved_mcontext_len;
    }
    if (scanned > 0) {
        atomic_fetch_add_explicit(&g_gc.stack_scanned_bytes, scanned, memory_order_relaxed);
    }
}

/* --------------------------------------------------------------------------
 * Write Barrier (Hybrid Yuasa/Dijkstra + Bulk Copy & Clear)
 * -------------------------------------------------------------------------- */

static void flush_wb_buf(HGCThread *th) {
    uint32_t n = th->wb_n;
    if (th->local_wb_shaded > 0) {
        atomic_fetch_add_explicit(&g_gc.wb_shaded_ptrs, th->local_wb_shaded, memory_order_relaxed);
        th->local_wb_shaded = 0;
    }
    if (n == 0) {
        return;
    }
    th->wb_n = 0;
    if (atomic_load_explicit(&g_gc.gc_phase, memory_order_acquire) != GC_MARK) {
        return;
    }
    uint64_t local_marked = 0;
    for (uint32_t i = 0; i < n; i++) {
        shade_addr_cnt(&th->gcw, (uintptr_t)th->wb_buf[i], &local_marked);
    }
    if (local_marked > 0) {
        atomic_fetch_add_explicit(&g_gc.marked_bytes, local_marked, memory_order_relaxed);
    }
    if (th->gcw && th->gcw->n > 0) {
        gcw_flush(&th->gcw);
    }
}

static inline void wb_buffer_ptr(HGCThread *th, void *ptr) {
    /* Filter NULL and small integer scalars (< 64 KiB) before touching wb_buf! */
    if (__builtin_expect((uintptr_t)ptr < 0x10000ULL, 0)) {
        return;
    }
    th->local_wb_shaded++;
    th->wb_buf[th->wb_n++] = ptr;
    if (__builtin_expect(th->wb_n == WB_BUF_CAP, 0)) {
        flush_wb_buf(th);
    }
}

void hgc_wb_slow(HGCThread *th, void **slot, void *new_val) {
    if (!th) {
        th = tls_thread;
        if (!th) {
            return;
        }
    }
    crit_enter(th);
    if (__builtin_expect(!__atomic_load_n(&hgc_wb_enabled, __ATOMIC_ACQUIRE), 0)) {
        crit_exit(th);
        return;
    }
    void *old_val = __atomic_load_n(slot, __ATOMIC_RELAXED);
    if ((uintptr_t)old_val >= 0x10000ULL) {
        wb_buffer_ptr(th, old_val);
    }
    if ((uintptr_t)new_val >= 0x10000ULL && new_val != old_val) {
        wb_buffer_ptr(th, new_val);
    }
    crit_exit(th);
}

static inline void hgc_bulk_barrier_locked(HGCThread *th, void *dst, const void *src, size_t size) {
    uintptr_t d = (uintptr_t)dst;
    uintptr_t s = (uintptr_t)src;
    for (size_t off = 0; off + sizeof(void *) <= size; off += sizeof(void *)) {
        void *old_p = __atomic_load_n((void *const *)(d + off), __ATOMIC_RELAXED);
        void *new_p = __atomic_load_n((void *const *)(s + off), __ATOMIC_RELAXED);
        if ((uintptr_t)old_p >= 0x10000ULL) {
            wb_buffer_ptr(th, old_p);
        }
        if ((uintptr_t)new_p >= 0x10000ULL && new_p != old_p) {
            wb_buffer_ptr(th, new_p);
        }
    }
}

static inline void hgc_bulk_barrier_clear_locked(HGCThread *th, void *dst, size_t size) {
    uintptr_t d = (uintptr_t)dst;
    for (size_t off = 0; off + sizeof(void *) <= size; off += sizeof(void *)) {
        void *old_p = __atomic_load_n((void *const *)(d + off), __ATOMIC_RELAXED);
        if ((uintptr_t)old_p >= 0x10000ULL) {
            wb_buffer_ptr(th, old_p);
        }
    }
}

static inline void hgc_bulk_barrier_bitmap_locked(HGCThread *th, void *dst, const void *src,
                                                  const uint8_t *gcdata, size_t ptr_bytes) {
    if (!gcdata || ptr_bytes == 0) {
        return;
    }
    uintptr_t d = (uintptr_t)dst;
    uintptr_t s = (uintptr_t)src;
    size_t ptr_words = (ptr_bytes + sizeof(void *) - 1u) / sizeof(void *);
    size_t nbytes = (ptr_words + 7u) >> 3;
    for (size_t bi = 0; bi < nbytes; bi++) {
        uint8_t mask = gcdata[bi];
        if (!mask) {
            continue;
        }
        size_t base_word = bi << 3;
        while (mask != 0) {
            uint32_t bit = (uint32_t)__builtin_ctz((unsigned int)mask);
            mask &= (uint8_t)(mask - 1u);
            size_t w = base_word + bit;
            if (w >= ptr_words) {
                break;
            }
            size_t off = w * sizeof(void *);
            void *old_p = __atomic_load_n((void *const *)(d + off), __ATOMIC_RELAXED);
            if ((uintptr_t)old_p >= 0x10000ULL) {
                wb_buffer_ptr(th, old_p);
            }
            if (src) {
                void *new_p = __atomic_load_n((void *const *)(s + off), __ATOMIC_RELAXED);
                if ((uintptr_t)new_p >= 0x10000ULL && new_p != old_p) {
                    wb_buffer_ptr(th, new_p);
                }
            }
        }
    }
}

static void hgc_wb_clear_ptr_slow(HGCThread *th, void **slot) {
    if (!th) {
        th = tls_thread;
        if (!th) {
            return;
        }
    }
    crit_enter(th);
    if (__builtin_expect(!__atomic_load_n(&hgc_wb_enabled, __ATOMIC_ACQUIRE), 0)) {
        crit_exit(th);
        return;
    }
    void *old_val = __atomic_load_n(slot, __ATOMIC_RELAXED);
    if ((uintptr_t)old_val >= 0x10000ULL) {
        wb_buffer_ptr(th, old_val);
    }
    crit_exit(th);
}

void hgc_bulk_barrier(HGCThread *th, void *dst, const void *src, size_t size) {
    if (!__atomic_load_n(&hgc_wb_enabled, __ATOMIC_RELAXED)) {
        return;
    }
    if (!th) {
        th = tls_thread;
        if (!th) {
            return;
        }
    }
    crit_enter(th);
    if (__builtin_expect(!__atomic_load_n(&hgc_wb_enabled, __ATOMIC_ACQUIRE), 0)) {
        crit_exit(th);
        return;
    }
    hgc_bulk_barrier_locked(th, dst, src, size);
    crit_exit(th);
}

void hgc_bulk_barrier_clear(HGCThread *th, void *dst, size_t size) {
    if (!__atomic_load_n(&hgc_wb_enabled, __ATOMIC_RELAXED)) {
        return;
    }
    if (!th) {
        th = tls_thread;
        if (!th) {
            return;
        }
    }
    crit_enter(th);
    if (__builtin_expect(!__atomic_load_n(&hgc_wb_enabled, __ATOMIC_ACQUIRE), 0)) {
        crit_exit(th);
        return;
    }
    hgc_bulk_barrier_clear_locked(th, dst, size);
    crit_exit(th);
}

void hgc_wb_park(void) {
    if (hgc_tls_state.crit_depth != 0) {
        return;
    }
    HGCThread *th = tls_thread;
    if (!th || th->gc_crit_depth != 0) {
        return;
    }
    hgc_tls_state.sig_pending = 0;
    th->sig_pending_stop = 0;
    atomic_signal_fence(memory_order_seq_cst);
    if (atomic_load_explicit(&g_gc.stw_requested, memory_order_acquire)) {
        enter_stw_park(th);
    }
}

void hgc_wb_crit_enter(void) {
    hgc_tls_state.crit_depth++;
    atomic_signal_fence(memory_order_seq_cst);
}

void hgc_wb_crit_exit(void) {
    atomic_signal_fence(memory_order_seq_cst);
    uint32_t d = --hgc_tls_state.crit_depth;
    atomic_signal_fence(memory_order_seq_cst);
    if (d == 0 && __builtin_expect(hgc_tls_state.sig_pending, 0)) {
        hgc_wb_park();
    }
}

static inline HGCThread *ensure_thread_wb(void);

/* Finish both shading and writing a chunk before honoring a pending stop.
 * Walk backward for overlapping right shifts, exactly as memmove does. */
typedef struct {
    size_t elem_size;
    size_t ptr_bytes;
    const uint8_t *bitmap;
} BulkLayout;

static void shade_typed_chunk(HGCThread *th, const BulkLayout *layout, size_t offset,
                              void *dst, const void *src, size_t n) {
    size_t field = offset % layout->elem_size;
    for (size_t i = 0; i + sizeof(void *) <= n; i += sizeof(void *)) {
        size_t word = field / sizeof(void *);
        if (field < layout->ptr_bytes &&
            (!layout->bitmap || (layout->bitmap[word / 8] & (1u << (word % 8))))) {
            void *old = __atomic_load_n((void **)((char *)dst + i), __ATOMIC_RELAXED);
            if ((uintptr_t)old >= 0x10000u) wb_buffer_ptr(th, old);
            if (src) {
                void *value = __atomic_load_n((void *const *)((const char *)src + i), __ATOMIC_RELAXED);
                if ((uintptr_t)value >= 0x10000u && value != old) wb_buffer_ptr(th, value);
            }
        }
        field += sizeof(void *);
        if (field == layout->elem_size) field = 0;
    }
}

static void bulk_pointer_write(HGCThread *th, void *dst, const void *src, size_t size,
                               bool register_thread, bool fresh, const BulkLayout *layout) {
    const size_t chunk_size = 16u << 10;
    uintptr_t d = (uintptr_t)dst, s = (uintptr_t)src;
    if (!dst || dst == src) return;
    bool backward = src && d > s && d - s < size;
    size_t remaining = size;
    while (remaining) {
        size_t offset = backward ? (remaining - 1) & ~(chunk_size - 1) : size - remaining;
        size_t n = backward ? remaining - offset : (remaining < chunk_size ? remaining : chunk_size);
        void *to = (char *)dst + offset;
        const void *from = src ? (const char *)src + offset : NULL;
        hgc_wb_crit_enter();
        if (__builtin_expect(__atomic_load_n(&hgc_wb_enabled, __ATOMIC_ACQUIRE) != 0, 0)
                && n >= sizeof(void *)) {
            if (!th) th = register_thread ? ensure_thread_wb() : tls_thread;
            if (th) {
                if (layout) shade_typed_chunk(th, layout, offset, to, from, n);
                else if (fresh) hgc_bulk_barrier_clear_locked(th, (void *)from, n);
                else if (from) hgc_bulk_barrier_locked(th, to, from, n);
                else hgc_bulk_barrier_clear_locked(th, to, n);
            }
        }
        if (from) memmove(to, from, n);
        else memset(to, 0, n);
        hgc_wb_crit_exit();
        remaining -= n;
    }
}

void hgc_memmove_ptr(HGCThread *th, void *dst, const void *src, size_t size) {
    if (src) bulk_pointer_write(th, dst, src, size, false, false, NULL);
}

void hgc_memclr_ptr(HGCThread *th, void *dst, size_t size) {
    bulk_pointer_write(th, dst, NULL, size, false, false, NULL);
}

int hgc_atomic_cas_ptr(HGCThread *th, void **slot, void *old_val, void *new_val) {
    hgc_tls_state.crit_depth++;
    atomic_signal_fence(memory_order_seq_cst);
    if (__builtin_expect(__atomic_load_n(&hgc_wb_enabled, __ATOMIC_ACQUIRE) != 0, 0)) {
        hgc_wb_slow(th, slot, new_val);
    }
    void *expected = old_val;
    int ok = __atomic_compare_exchange_n(slot, &expected, new_val, false,
                                         __ATOMIC_SEQ_CST, __ATOMIC_SEQ_CST) ? 1 : 0;
    atomic_signal_fence(memory_order_seq_cst);
    uint32_t d = --hgc_tls_state.crit_depth;
    atomic_signal_fence(memory_order_seq_cst);
    if (d == 0 && __builtin_expect(hgc_tls_state.sig_pending, 0)) {
        hgc_wb_park();
    }
    return ok;
}

/* --------------------------------------------------------------------------
 * Span Allocation, Sweeping, and Page Heap
 * -------------------------------------------------------------------------- */

static uint32_t free_bucket(uint32_t npages) {
    return npages < 16u ? npages : 0u;
}

static inline uint64_t span_inuse_bytes(const Span *s) {
    return (s->nelems == 1 && s->elem_size > 0)
               ? (uint64_t)s->elem_size
               : (uint64_t)s->npages * PAGE_SIZE;
}

static size_t hgc_os_page_size(void) {
    static _Atomic size_t cached_ps;
    size_t ps = atomic_load_explicit(&cached_ps, memory_order_relaxed);
    if (ps == 0) {
        long v = sysconf(_SC_PAGESIZE);
        ps = v > 0 ? (size_t)v : 4096u;
        atomic_store_explicit(&cached_ps, ps, memory_order_relaxed);
    }
    return ps;
}

static void init_span_ptr_bits(Span *s, bool noscan) {
    if (noscan || !g_gc.use_heap_bits) {
        s->ptr_bits = NULL;
        return;
    }
    size_t need_words = (size_t)s->npages * 16u; /* 1024 words/page / 64 = 16 u64s/page */
    if (need_words <= 16u) {
        s->ptr_bits = s->ptr_bits_inline;
        memset(s->ptr_bits_inline, 0, sizeof(s->ptr_bits_inline));
    } else {
        if (!s->ptr_bits_ext || s->ptr_bits_words < need_words) {
            free(s->ptr_bits_ext);
            s->ptr_bits_ext = (uint64_t *)calloc(need_words, sizeof(uint64_t));
            s->ptr_bits_words = s->ptr_bits_ext ? need_words : 0u;
        } else {
            memset(s->ptr_bits_ext, 0, (size_t)need_words * sizeof(uint64_t));
        }
        s->ptr_bits = s->ptr_bits_ext;
    }
}

static inline uint64_t span_os_scavenge_range(uintptr_t start, uint32_t npages, size_t os_ps,
                                              uintptr_t *out_lo, uintptr_t *out_hi) {
    uintptr_t lo = (start + os_ps - 1u) & ~(os_ps - 1u);
    uintptr_t hi = (start + (uintptr_t)npages * PAGE_SIZE) & ~(os_ps - 1u);
    if (out_lo) {
        *out_lo = lo;
    }
    if (out_hi) {
        *out_hi = hi;
    }
    return (hi > lo) ? (uint64_t)(hi - lo) : 0ULL;
}

static inline uint64_t span_unscavenged_bytes(const Span *s) {
    uint64_t total = (uint64_t)s->npages * PAGE_SIZE;
    return (total > s->scavenged_bytes) ? (total - s->scavenged_bytes) : 0ULL;
}

static inline void unscavenge_span_os(uintptr_t start, uint32_t npages) {
#if defined(__APPLE__) && defined(MADV_FREE_REUSE)
    size_t os_ps = hgc_os_page_size();
    /* Round outward to OS page boundaries so straddling OS pages (e.g., an 8 KiB
     * span split from a scavenged 16 KiB OS page) are marked reusable->in-use. */
    uintptr_t lo = start & ~(os_ps - 1u);
    uintptr_t hi = (start + (uintptr_t)npages * PAGE_SIZE + os_ps - 1u) & ~(os_ps - 1u);
    if (hi > lo) {
        (void)madvise((void *)lo, hi - lo, MADV_FREE_REUSE);
    }
#else
    (void)start;
    (void)npages;
#endif
}

static Span *split_free_span_locked(SpanList lists[16], Span *big, uint32_t npages,
                                    bool is_unscavenged) {
    Span *tail = (Span *)calloc(1, sizeof(Span));
    if (!tail) {
        span_list_push_front(&lists[free_bucket(big->npages)], big);
        return NULL;
    }
    pthread_mutex_init(&tail->special_mu, NULL);
    uint64_t old_unscav = span_unscavenged_bytes(big);
    uint32_t rem = big->npages - npages;
    tail->start = big->start + (uintptr_t)rem * PAGE_SIZE;
    tail->npages = npages;
    tail->scavenged = is_unscavenged ? 0 : 1;
    tail->scavenged_bytes = 0;
    tail->alloc_bits = tail->bitmap_a;
    tail->mark_bits = (_Atomic uint64_t *)tail->bitmap_b;
    __atomic_store_n(&tail->state, SPAN_FREE, __ATOMIC_RELEASE);
    tail->all_next = g_gc.all_spans;
    g_gc.all_spans = tail;
    register_span_in_arena(tail);

    __atomic_store_n(&big->npages, rem, __ATOMIC_RELEASE);
    if (is_unscavenged) {
        big->scavenged = 0;
        big->scavenged_bytes = 0;
        span_list_push_front(&g_gc.free_spans[free_bucket(rem)], big);
    } else {
        size_t os_ps = hgc_os_page_size();
        uint64_t new_scav = span_os_scavenge_range(big->start, rem, os_ps, NULL, NULL);
        if (new_scav > big->scavenged_bytes) {
            new_scav = big->scavenged_bytes;
        }
        big->scavenged_bytes = new_scav;
        if (new_scav > 0) {
            big->scavenged = 1;
            span_list_push_front(&g_gc.scavenged_spans[free_bucket(rem)], big);
        } else {
            big->scavenged = 0;
            span_list_push_front(&g_gc.free_spans[free_bucket(rem)], big);
        }
    }
    uint64_t new_unscav = span_unscavenged_bytes(big);
    if (g_gc.free_unscavenged_bytes >= old_unscav) {
        g_gc.free_unscavenged_bytes = g_gc.free_unscavenged_bytes - old_unscav + new_unscav;
    } else {
        g_gc.free_unscavenged_bytes = new_unscav;
    }
    return tail;
}

static Span *pop_from_span_lists_locked(SpanList lists[16], uint32_t npages, bool is_unscavenged) {
    uint32_t b = free_bucket(npages);
    if (b != 0) {
        Span *s = span_list_pop(&lists[b]);
        if (s) {
            uint64_t take = span_unscavenged_bytes(s);
            g_gc.free_unscavenged_bytes =
                (g_gc.free_unscavenged_bytes >= take) ? (g_gc.free_unscavenged_bytes - take) : 0;
            return s;
        }
    } else {
        for (Span *cur = lists[0].head; cur; cur = cur->next) {
            if (cur->npages == npages) {
                span_list_remove(&lists[0], cur);
                uint64_t take = span_unscavenged_bytes(cur);
                g_gc.free_unscavenged_bytes =
                    (g_gc.free_unscavenged_bytes >= take) ? (g_gc.free_unscavenged_bytes - take) : 0;
                return cur;
            }
        }
    }

    /* Split a larger free span so cross-size-class reuse recycles freed arena
     * memory instead of growing new virtual/physical pages. */
    if (b != 0) {
        for (uint32_t cand_b = b + 1u; cand_b < 16u; cand_b++) {
            Span *big = span_list_pop(&lists[cand_b]);
            if (big) {
                return split_free_span_locked(lists, big, npages, is_unscavenged);
            }
        }
    }
    for (Span *cur = lists[0].head; cur; cur = cur->next) {
        if (cur->npages > npages) {
            span_list_remove(&lists[0], cur);
            return split_free_span_locked(lists, cur, npages, is_unscavenged);
        }
    }
    return NULL;
}

static Span *pop_free_span_locked(uint32_t npages) {
    Span *s = pop_from_span_lists_locked(g_gc.free_spans, npages, true);
    if (s) {
        return s;
    }
    return pop_from_span_lists_locked(g_gc.scavenged_spans, npages, false);
}

static Span *alloc_large_span_unlinked(uint32_t npages, uint8_t span_class, size_t elem_size) {
    Span *s = NULL;
    pthread_mutex_lock(&g_gc.heap_mu);
    s = pop_free_span_locked(npages);
    if (!s) {
        pthread_mutex_unlock(&g_gc.heap_mu);
        uintptr_t base = alloc_pages_from_arena(npages);
        if (!base) {
            return NULL;
        }
        s = (Span *)calloc(1, sizeof(Span));
        if (!s) {
            return NULL;
        }
        pthread_mutex_init(&s->special_mu, NULL);
        s->start = base;
        s->npages = npages;
        s->alloc_bits = s->bitmap_a;
        s->mark_bits = (_Atomic uint64_t *)s->bitmap_b;
        pthread_mutex_lock(&g_gc.heap_mu);
        s->all_next = g_gc.all_spans;
        g_gc.all_spans = s;
        register_span_in_arena(s);
    }

    bool was_scavenged = (s->scavenged != 0);
    s->scavenged = 0;
    s->scavenged_bytes = 0;
    s->span_class = span_class;
    s->elem_size = elem_size;
    s->nelems = 1u;
    s->div_magic = 0u;
    s->alloc_count = 0;
    s->free_index = 0;
    memset(s->bitmap_a, 0, sizeof(s->bitmap_a));
    memset(s->bitmap_b, 0, sizeof(s->bitmap_b));
    s->alloc_bits = s->bitmap_a;
    s->mark_bits = (_Atomic uint64_t *)s->bitmap_b;
    init_span_ptr_bits(s, (span_class & 1u) != 0);
    __atomic_store_n(&s->state, SPAN_FREE, __ATOMIC_RELEASE);
    pthread_mutex_unlock(&g_gc.heap_mu);
    if (was_scavenged) {
        unscavenge_span_os(s->start, s->npages);
    }
    return s;
}

static Span *alloc_span_from_heap(uint32_t npages, uint8_t span_class, size_t elem_size) {
    Span *s = NULL;
    bool newly_created = false;
    pthread_mutex_lock(&g_gc.heap_mu);
    s = pop_free_span_locked(npages);
    if (!s) {
        pthread_mutex_unlock(&g_gc.heap_mu);
        uintptr_t base = alloc_pages_from_arena(npages);
        if (!base) {
            return NULL;
        }
        s = (Span *)calloc(1, sizeof(Span));
        if (!s) {
            return NULL;
        }
        pthread_mutex_init(&s->special_mu, NULL);
        s->start = base;
        s->npages = npages;
        s->alloc_bits = s->bitmap_a;
        s->mark_bits = (_Atomic uint64_t *)s->bitmap_b;
        newly_created = true;
        pthread_mutex_lock(&g_gc.heap_mu);
        s->all_next = g_gc.all_spans;
        g_gc.all_spans = s;
    }

    bool was_scavenged = (s->scavenged != 0);
    s->scavenged = 0;
    s->scavenged_bytes = 0;
    s->span_class = span_class;
    s->elem_size = elem_size;
    if ((span_class >> 1) == 0) {
        s->nelems = 1u;
    } else {
        s->nelems = (elem_size > 0) ? (uint32_t)(((size_t)npages * PAGE_SIZE) / elem_size) : 1u;
        if (s->nelems == 0) {
            s->nelems = 1u;
        }
        if (s->nelems > 1024u) {
            s->nelems = 1024u;
        }
    }
    s->div_magic = (span_class >> 1) ? kDivMagic[span_class >> 1] : 0u;
    s->alloc_count = 0;
    s->free_index = 0;
    memset(s->bitmap_a, 0, sizeof(s->bitmap_a));
    memset(s->bitmap_b, 0, sizeof(s->bitmap_b));
    s->alloc_bits = s->bitmap_a;
    s->mark_bits = (_Atomic uint64_t *)s->bitmap_b;
    init_span_ptr_bits(s, (span_class & 1u) != 0);
    span_refill_alloc_cache(s);
    atomic_store_explicit(&s->sweep_gen, atomic_load_explicit(&g_gc.sweep_gen, memory_order_acquire),
                          memory_order_release);
    __atomic_store_n(&s->state, SPAN_INUSE, __ATOMIC_RELEASE);

    if (newly_created) {
        register_span_in_arena(s);
    }
    g_gc.heap_inuse_bytes += span_inuse_bytes(s);

    if ((span_class >> 1) == 0) {
        s->prev = NULL;
        s->next = g_gc.large_inuse;
        if (g_gc.large_inuse) {
            g_gc.large_inuse->prev = s;
        }
        g_gc.large_inuse = s;
    }
    pthread_mutex_unlock(&g_gc.heap_mu);
    if (was_scavenged) {
        unscavenge_span_os(s->start, s->npages);
    }
    return s;
}

static void free_span_to_heap_locked(Span *s) {
    if (__atomic_load_n(&s->state, __ATOMIC_ACQUIRE) == SPAN_FREE) {
        return;
    }
    __atomic_store_n(&s->state, SPAN_FREE, __ATOMIC_RELEASE);
    g_gc.heap_inuse_bytes -= span_inuse_bytes(s);
    s->scavenged = 0;
    s->scavenged_bytes = 0;
    s->free_gen = atomic_load_explicit(&g_gc.num_gc, memory_order_relaxed);
    g_gc.free_unscavenged_bytes += (uint64_t)s->npages * PAGE_SIZE;
    span_list_push_front(&g_gc.free_spans[free_bucket(s->npages)], s);
}

static bool sweep_small_span_nofree(Span *s, uint32_t sg, uint64_t *out_freed, uint64_t *out_reclaimed) {
    uint32_t prev_sg = atomic_load_explicit(&s->sweep_gen, memory_order_acquire);
    if (prev_sg == sg) {
        return false;
    }
    uint32_t live = 0;
    uint32_t freed = 0;
    uint32_t words = (s->nelems + 63u) >> 6;
    for (uint32_t w = 0; w < words; w++) {
        uint64_t ab = s->alloc_bits[w];
        uint64_t mb = atomic_load_explicit(&s->mark_bits[w], memory_order_relaxed);
        uint64_t dead = ab & ~mb;
        freed += (uint32_t)__builtin_popcountll(dead);
        live += (uint32_t)__builtin_popcountll(mb);
    }
    if (freed > 0) {
        *out_freed += freed;
        *out_reclaimed += (uint64_t)freed * s->elem_size;
    }

    uint64_t *old_alloc = s->alloc_bits;
    s->alloc_bits = (uint64_t *)s->mark_bits;
    s->mark_bits = (_Atomic uint64_t *)old_alloc;
    memset(old_alloc, 0, sizeof(uint64_t) * words);

    s->alloc_count = live;
    if (live == s->nelems) {
        s->free_index = s->nelems;
        s->alloc_cache = 0;
    } else if (live == 0 && !atomic_load_explicit(&s->has_specials, memory_order_acquire)) {
        s->free_index = 0;
        s->alloc_cache = 0;
        atomic_store_explicit(&s->sweep_gen, sg, memory_order_release);
        return true;
    } else {
        s->free_index = 0;
        span_refill_alloc_cache(s);
    }
    atomic_store_explicit(&s->sweep_gen, sg, memory_order_release);
    return false;
}

static bool sweep_small_span(Span *s, uint32_t sg) {
    uint64_t freed = 0;
    uint64_t reclaimed = 0;
    bool empty = sweep_small_span_nofree(s, sg, &freed, &reclaimed);
    if (freed > 0) {
        atomic_fetch_add_explicit(&g_gc.total_frees, freed, memory_order_relaxed);
        atomic_fetch_add_explicit(&g_gc.sweep_reclaimed_bytes, reclaimed, memory_order_relaxed);
    }
    if (empty) {
        pthread_mutex_lock(&g_gc.heap_mu);
        free_span_to_heap_locked(s);
        pthread_mutex_unlock(&g_gc.heap_mu);
        return true;
    }
    return false;
}

static void sweep_all_remaining(void) {
    uint32_t sg = atomic_load_explicit(&g_gc.sweep_gen, memory_order_acquire);
    uint32_t unswept_idx = ((sg / 2u) + 1u) & 1u;
    uint32_t swept_idx = (sg / 2u) & 1u;

    for (uint32_t sc = 2; sc < NUM_SPAN_CLASSES; sc++) {
        MCentral *mc = &g_gc.centrals[sc];
        for (;;) {
            Span *batch[64];
            uint32_t nb = 0;
            pthread_mutex_lock(&mc->mu);
            while (nb < 64u) {
                Span *s = span_list_pop(&mc->partial[unswept_idx]);
                if (!s) {
                    s = span_list_pop(&mc->full[unswept_idx]);
                }
                if (!s) {
                    break;
                }
                batch[nb++] = s;
            }
            pthread_mutex_unlock(&mc->mu);
            if (nb == 0) {
                break;
            }

            Span *to_free[64];
            Span *to_partial[64];
            Span *to_full[64];
            uint32_t nf = 0, np = 0, nfull = 0;
            uint64_t batch_freed = 0, batch_reclaimed = 0;
            for (uint32_t i = 0; i < nb; i++) {
                Span *s = batch[i];
                if (sweep_small_span_nofree(s, sg, &batch_freed, &batch_reclaimed)) {
                    to_free[nf++] = s;
                } else if (s->alloc_count < s->nelems) {
                    to_partial[np++] = s;
                } else {
                    to_full[nfull++] = s;
                }
            }
            if (batch_freed > 0) {
                atomic_fetch_add_explicit(&g_gc.total_frees, batch_freed, memory_order_relaxed);
                atomic_fetch_add_explicit(&g_gc.sweep_reclaimed_bytes, batch_reclaimed, memory_order_relaxed);
            }
            if (np > 0 || nfull > 0) {
                pthread_mutex_lock(&mc->mu);
                for (uint32_t i = 0; i < np; i++) {
                    span_list_push_front(&mc->partial[swept_idx], to_partial[i]);
                }
                for (uint32_t i = 0; i < nfull; i++) {
                    span_list_push_front(&mc->full[swept_idx], to_full[i]);
                }
                pthread_mutex_unlock(&mc->mu);
            }
            if (nf > 0) {
                pthread_mutex_lock(&g_gc.heap_mu);
                for (uint32_t i = 0; i < nf; i++) {
                    free_span_to_heap_locked(to_free[i]);
                }
                pthread_mutex_unlock(&g_gc.heap_mu);
            }
        }
    }

    pthread_mutex_lock(&g_gc.heap_mu);
    Span *cur = g_gc.large_inuse;
    while (cur) {
        Span *next = cur->next;
        if (atomic_load_explicit(&cur->sweep_gen, memory_order_acquire) != sg) {
            bool marked = span_is_marked(cur, 0);
            atomic_store_explicit(&cur->mark_bits[0], 0, memory_order_relaxed);
            atomic_store_explicit(&cur->sweep_gen, sg, memory_order_release);
            if (!marked && !atomic_load_explicit(&cur->has_specials, memory_order_acquire)) {
                if (cur->prev) cur->prev->next = cur->next;
                else g_gc.large_inuse = cur->next;
                if (cur->next) cur->next->prev = cur->prev;
                cur->prev = cur->next = NULL;
                atomic_fetch_add_explicit(&g_gc.total_frees, 1, memory_order_relaxed);
                atomic_fetch_add_explicit(&g_gc.sweep_reclaimed_bytes, cur->elem_size,
                                          memory_order_relaxed);
                free_span_to_heap_locked(cur);
            }
        }
        cur = next;
    }
    pthread_mutex_unlock(&g_gc.heap_mu);
}

/* --------------------------------------------------------------------------
 * MCache Refill (134 Independent Size-Class Shards)
 * -------------------------------------------------------------------------- */

static void release_mcache_span(Span *s) {
    if (!s) {
        return;
    }
    MCentral *mc = &g_gc.centrals[s->span_class];
    uint32_t sg = atomic_load_explicit(&g_gc.sweep_gen, memory_order_acquire);
    uint32_t idx = (atomic_load_explicit(&s->sweep_gen, memory_order_acquire) == sg)
                       ? ((sg / 2u) & 1u)
                       : (((sg / 2u) + 1u) & 1u);
    pthread_mutex_lock(&mc->mu);
    if (s->alloc_count < s->nelems) {
        span_list_push_front(&mc->partial[idx], s);
    } else {
        span_list_push_front(&mc->full[idx], s);
    }
    pthread_mutex_unlock(&mc->mu);
}

static Span *refill_mcache(HGCThread *th, uint8_t span_class) {
    Span *old = th->mcache[span_class];
    if (old) {
        th->mcache[span_class] = NULL;
        release_mcache_span(old);
    }

    MCentral *mc = &g_gc.centrals[span_class];
    uint32_t sg = atomic_load_explicit(&g_gc.sweep_gen, memory_order_acquire);
    uint32_t swept_idx = (sg / 2u) & 1u;
    uint32_t unswept_idx = ((sg / 2u) + 1u) & 1u;

    pthread_mutex_lock(&mc->mu);
    Span *s = span_list_pop(&mc->partial[swept_idx]);
    if (s) {
        pthread_mutex_unlock(&mc->mu);
        span_refill_alloc_cache(s);
        th->mcache[span_class] = s;
        return s;
    }

    for (int tries = 0; tries < 8; tries++) {
        Span *u = span_list_pop(&mc->partial[unswept_idx]);
        if (!u) {
            u = span_list_pop(&mc->full[unswept_idx]);
        }
        if (!u) {
            break;
        }
        pthread_mutex_unlock(&mc->mu);
        bool freed = sweep_small_span(u, sg);
        if (!freed && u->alloc_count < u->nelems) {
            th->mcache[span_class] = u;
            return u;
        }
        pthread_mutex_lock(&mc->mu);
        if (!freed) {
            span_list_push_front(&mc->full[swept_idx], u);
        }
    }
    pthread_mutex_unlock(&mc->mu);

    uint32_t sc = span_class >> 1;
    s = alloc_span_from_heap(kSizeClassPages[sc], span_class, kSizeClassBytes[sc]);
    th->mcache[span_class] = s;
    return s;
}

/* --------------------------------------------------------------------------
 * Mutator Mark Assist & GC Triggering
 * -------------------------------------------------------------------------- */

/* Caller must hold g_gc.pacer_mu or be inside STW / hgc_init. */
static void publish_pacer_targets_locked(void) {
    uint64_t trigger = 0;
    uint64_t goal = 0;
    hgc_pacer_trigger(&g_gc.pacer, &trigger, &goal);

    int32_t gogc = g_gc.pacer.gc_percent;
    int64_t mem_limit = g_gc.pacer.memory_limit;
    if (gogc < 0 && mem_limit == INT64_MAX) {
        atomic_store_explicit(&g_gc.next_gc_bytes, UINT64_MAX, memory_order_release);
        atomic_store_explicit(&g_gc.trigger_gc_bytes, UINT64_MAX, memory_order_release);
        atomic_store_explicit(&g_gc.mark_runway_bytes, UINT64_MAX, memory_order_release);
        return;
    }

    uint64_t heap_marked = g_gc.pacer.heap_marked;
    uint64_t trigger_delta;
    if (gogc == 0) {
        trigger_delta = 1u;
    } else if (trigger > heap_marked) {
        trigger_delta = trigger - heap_marked;
    } else {
        trigger_delta = 1u;
    }

    uint64_t runway = (goal > trigger) ? (goal - trigger) : HGC_PACER_MIN_RUNWAY;
    if (runway == 0) {
        runway = 1u;
    }
    atomic_store_explicit(&g_gc.next_gc_bytes, goal, memory_order_release);
    atomic_store_explicit(&g_gc.trigger_gc_bytes, trigger_delta, memory_order_release);
    atomic_store_explicit(&g_gc.mark_runway_bytes, runway, memory_order_release);
}

static void trigger_gc_async(void) {
    if (atomic_load_explicit(&g_gc.trigger_gc_bytes, memory_order_relaxed) == UINT64_MAX) {
        return;
    }
    if (atomic_load_explicit(&g_gc.gc_running, memory_order_relaxed)) {
        return;
    }
    uint32_t expected = 0;
    if (atomic_compare_exchange_strong_explicit(&g_gc.gc_requested, &expected, 1,
                                                memory_order_acq_rel, memory_order_relaxed)) {
        pthread_mutex_lock(&g_gc.gc_mu);
        pthread_cond_signal(&g_gc.gc_wake_cond);
        pthread_mutex_unlock(&g_gc.gc_mu);
    }
}

static inline void publish_pacer_cycle_goal_locked(int32_t gc_percent, uint64_t heap_goal) {
    uint64_t seq = atomic_load_explicit(&g_gc.pacer_cycle_seq, memory_order_relaxed);
    atomic_store_explicit(&g_gc.pacer_cycle_seq, seq + 1u, memory_order_relaxed);
    /* Prevent the subsequent payload stores from reordering before the odd sequence
     * marker (C11 7.17.4: a release store alone does not block later stores hoisting). */
    atomic_thread_fence(memory_order_release);
    atomic_store_explicit(&g_gc.pacer_cycle_gc_percent, gc_percent, memory_order_relaxed);
    atomic_store_explicit(&g_gc.pacer_cycle_heap_goal, heap_goal, memory_order_relaxed);
    atomic_store_explicit(&g_gc.pacer_cycle_seq, seq + 2u, memory_order_release);
}

static inline void read_pacer_cycle_goal(int32_t *out_gc_percent, uint64_t *out_heap_goal) {
    for (;;) {
        uint64_t s1 = atomic_load_explicit(&g_gc.pacer_cycle_seq, memory_order_acquire);
        if (s1 & 1u) {
            continue;
        }
        int32_t gc_percent = atomic_load_explicit(&g_gc.pacer_cycle_gc_percent, memory_order_relaxed);
        uint64_t heap_goal = atomic_load_explicit(&g_gc.pacer_cycle_heap_goal, memory_order_relaxed);
        atomic_thread_fence(memory_order_acquire);
        uint64_t s2 = atomic_load_explicit(&g_gc.pacer_cycle_seq, memory_order_relaxed);
        if (s1 == s2) {
            *out_gc_percent = gc_percent;
            *out_heap_goal = heap_goal;
            return;
        }
    }
}

static inline void record_black_alloc(HGCThread *th, size_t billed) {
    uint64_t ep = atomic_load_explicit(&g_gc.mark_epoch, memory_order_relaxed);
    if (th->black_alloc_epoch != ep) {
        th->black_alloc_epoch = ep;
        th->local_black_alloc_bytes = 0;
    }
    th->local_black_alloc_bytes += (uint64_t)billed;
}

static double current_mutator_assist_ratio(void) {
    int32_t gc_percent = 100;
    uint64_t heap_goal = 0;
    read_pacer_cycle_goal(&gc_percent, &heap_goal);
    uint64_t since = atomic_load_explicit(&g_gc.bytes_since_gc, memory_order_relaxed);
    uint64_t heap_live = g_gc.pacer_cycle_heap_marked + since;
    int64_t scan_work = (int64_t)(atomic_load_explicit(&g_gc.scanned_bytes, memory_order_relaxed) +
                                  atomic_load_explicit(&g_gc.stack_scanned_bytes, memory_order_relaxed));
    double work_per_byte = 0.0;
    hgc_pacer_revise_from_values(gc_percent,
                                 g_gc.pacer_cycle_triggered,
                                 heap_goal,
                                 g_gc.pacer_cycle_scan_expected,
                                 g_gc.pacer_cycle_max_stack_scan,
                                 g_gc.pacer_cycle_globals_scan,
                                 heap_live,
                                 g_gc.pacer_cycle_heap_scan_start,
                                 scan_work,
                                 &work_per_byte,
                                 NULL);
    if (!isfinite(work_per_byte) || work_per_byte < 0.0) {
        work_per_byte = 0.0;
    } else if (work_per_byte > 6.0) {
        work_per_byte = 6.0;
    }
    return work_per_byte;
}

/* Bounded, byte-debt mutator mark assist.
 * Called OUTSIDE crit_enter. Enters crit_enter only while holding active_markers,
 * scans depth-first using local wb<->gcw swap to minimize global work_mu traffic,
 * and ALWAYS returns remaining WorkBufs and decrements active_markers in a single
 * work_mu acquisition BEFORE crit_exit so STW #2 (stop_the_world -> wait_active_markers_zero)
 * can never wait on a stopped mutator. */
static void mutator_assist_mark(HGCThread *th, size_t alloc_bytes) {
    if (!th || atomic_load_explicit(&g_gc.gc_phase, memory_order_acquire) != GC_MARK) {
        return;
    }
    uint64_t cur_epoch = atomic_load_explicit(&g_gc.mark_epoch, memory_order_relaxed);
    if (th->assist_epoch != cur_epoch) {
        th->assist_epoch = cur_epoch;
        th->assist_debt_bytes = 0;
    }

    double work_per_byte = current_mutator_assist_ratio();
    uint64_t debt = (uint64_t)((double)alloc_bytes * work_per_byte);

    /* Claim background mark-worker scan-byte credit first with a CAS retry loop so
     * concurrent mutators do not drop credit under contention and pay unnecessary assist. */
    if (debt > 0) {
        int64_t credit = atomic_load_explicit(&g_gc.bg_scan_credit, memory_order_relaxed);
        while (credit > 0 && debt > 0) {
            int64_t take = ((uint64_t)credit >= debt) ? (int64_t)debt : credit;
            if (atomic_compare_exchange_weak_explicit(&g_gc.bg_scan_credit, &credit, credit - take,
                                                      memory_order_relaxed, memory_order_relaxed)) {
                debt -= (uint64_t)take;
                break;
            }
        }
    }

    th->assist_debt_bytes += debt;
    if (th->assist_debt_bytes > ASSIST_DEBT_CAP) {
        th->assist_debt_bytes = ASSIST_DEBT_CAP;
    }
    if (th->assist_debt_bytes < ASSIST_THRESH_BYTES) {
        return;
    }

    if (atomic_load_explicit(&g_gc.gc_phase, memory_order_acquire) != GC_MARK ||
        atomic_load_explicit(&g_gc.stw_requested, memory_order_acquire) != 0) {
        return;
    }

    uint64_t step_budget = th->assist_debt_bytes;
    if (step_budget > ASSIST_STEP_BYTES) {
        step_budget = ASSIST_STEP_BYTES;
    }
    uint64_t q_marked = 0;
    uint64_t q_scanned = 0;
    uint32_t q_objs = 0;
    uint64_t t_assist = now_ns();

    crit_enter(th);
    if (atomic_load_explicit(&g_gc.gc_phase, memory_order_acquire) != GC_MARK ||
        atomic_load_explicit(&g_gc.in_stw, memory_order_acquire) != 0 ||
        atomic_load_explicit(&g_gc.stw_requested, memory_order_acquire) != 0) {
        crit_exit(th);
        return;
    }
    WorkBuf *wb = NULL;
    pthread_mutex_lock(&g_gc.work_mu);
    if (g_gc.work_full && !atomic_load_explicit(&g_gc.in_stw, memory_order_acquire)) {
        wb = g_gc.work_full;
        g_gc.work_full = wb->next;
        wb->next = NULL;
        atomic_fetch_sub_explicit(&g_gc.work_full_count, 1u, memory_order_relaxed);
        g_gc.active_markers++;
    }
    pthread_mutex_unlock(&g_gc.work_mu);
    if (!wb) {
        crit_exit(th);
        return;
    }

    for (;;) {
        while (wb->n > 0 && q_scanned < step_budget) {
            if ((q_objs & 31u) == 0 &&
                __builtin_expect(atomic_load_explicit(&g_gc.stw_requested, memory_order_relaxed) != 0, 0)) {
                goto assist_done;
            }
            void *obj = wb->objs[--wb->n];
            scan_object_cnt(&th->gcw, obj, &q_marked, &q_scanned, false);
            q_objs++;
        }
        if (q_scanned >= step_budget ||
            atomic_load_explicit(&g_gc.stw_requested, memory_order_relaxed) != 0) {
            break;
        }
        /* wb is empty: swap locally with th->gcw (DFS, zero work_mu locks!). */
        if (th->gcw && th->gcw->n > 0) {
            WorkBuf *tmp = wb;
            wb = th->gcw;
            th->gcw = tmp;
            continue;
        }
        break;
    }

assist_done:;
    /* Publish marked_bytes / scanned_bytes BEFORE releasing active_markers and
     * BEFORE crit_exit so STW #2 (wait_active_markers_zero -> read marked_bytes)
     * can never observe an undercounted live heap if this thread parks at crit_exit. */
    if (q_marked > 0) {
        atomic_fetch_add_explicit(&g_gc.marked_bytes, q_marked, memory_order_release);
        atomic_fetch_add_explicit(&g_gc.assist_marked_bytes, q_marked, memory_order_relaxed);
    }
    if (q_scanned > 0) {
        atomic_fetch_add_explicit(&g_gc.scanned_bytes, q_scanned, memory_order_release);
        atomic_fetch_add_explicit(&g_gc.assist_scanned_bytes, q_scanned, memory_order_relaxed);
    }
    if (q_objs > 0) {
        atomic_fetch_add_explicit(&g_gc.assist_mark_steps, q_objs, memory_order_relaxed);
    }

    /* Publish remaining wb + th->gcw and release active_markers in ONE work_mu lock
     * BEFORE crit_exit so STW #2 can never block on a stopped mutator. */
    WorkBuf *out_gcw = th->gcw;
    th->gcw = NULL;
    pthread_mutex_lock(&g_gc.work_mu);
    bool pushed_full = false;
    if (wb->n > 0) {
        wb->next = g_gc.work_full;
        g_gc.work_full = wb;
        atomic_fetch_add_explicit(&g_gc.work_full_count, 1u, memory_order_relaxed);
        pushed_full = true;
    } else {
        wb->next = g_gc.work_empty;
        g_gc.work_empty = wb;
        g_gc.work_empty_count++;
    }
    if (out_gcw) {
        if (out_gcw->n > 0) {
            out_gcw->next = g_gc.work_full;
            g_gc.work_full = out_gcw;
            atomic_fetch_add_explicit(&g_gc.work_full_count, 1u, memory_order_relaxed);
            pushed_full = true;
        } else {
            out_gcw->next = g_gc.work_empty;
            g_gc.work_empty = out_gcw;
            g_gc.work_empty_count++;
        }
    }
    if (pushed_full && !atomic_load_explicit(&g_gc.in_stw, memory_order_acquire)) {
        pthread_cond_signal(&g_gc.work_cond);
    }
    g_gc.active_markers--;
    if (g_gc.active_markers == 0 &&
        ((!g_gc.work_full && !g_gc.work_large) ||
         atomic_load_explicit(&g_gc.in_stw, memory_order_acquire) ||
         atomic_load_explicit(&g_gc.stw_requested, memory_order_acquire))) {
        pthread_cond_broadcast(&g_gc.work_done_cond);
    }
    pthread_mutex_unlock(&g_gc.work_mu);
    crit_exit(th);

    if (q_objs > 0) {
        uint64_t dt = now_ns() - t_assist;
        atomic_fetch_add_explicit(&g_gc.assist_wall_ns, dt, memory_order_relaxed);
        uint64_t prev_max = atomic_load_explicit(&g_gc.assist_max_ns, memory_order_relaxed);
        while (dt > prev_max &&
               !atomic_compare_exchange_weak_explicit(&g_gc.assist_max_ns, &prev_max, dt,
                                                      memory_order_relaxed, memory_order_relaxed)) {
        }
    }
    if (q_scanned >= th->assist_debt_bytes) {
        th->assist_debt_bytes = 0;
    } else {
        th->assist_debt_bytes -= q_scanned;
    }
}

/* --------------------------------------------------------------------------
 * Cooperative Safepoint & Blocking Region (DoBlocking)
 * -------------------------------------------------------------------------- */

__attribute__((noinline))
static void self_scan_stack_now(HGCThread *th) {
    crit_enter(th);
    if (atomic_load_explicit(&g_gc.stw_requested, memory_order_acquire) != 0 ||
        atomic_load_explicit(&g_gc.gc_phase, memory_order_acquire) != GC_MARK) {
        crit_exit(th);
        return;
    }
    uint64_t target_epoch = atomic_load_explicit(&g_gc.stack_scan_epoch, memory_order_acquire);
    if (target_epoch <= atomic_load_explicit(&th->stack_scanned_epoch, memory_order_relaxed)) {
        crit_exit(th);
        return;
    }
    volatile uintptr_t marker = 0;
    th->saved_sp = (uintptr_t)&marker;
    (void)_setjmp(th->saved_regs);
    th->saved_mcontext_len = 0;
    scan_thread_stack(&th->gcw, th);
    gcw_flush(&th->gcw);
    atomic_store_explicit(&th->stack_scanned_epoch, target_epoch, memory_order_release);
    crit_exit(th);
}

__attribute__((noinline))
static void enter_stw_park(HGCThread *th) {
    /* Mark non-preemptible before taking stw_mu so SIGURG cannot deadlock on stw_mu */
    th->gc_crit_depth++;
    atomic_signal_fence(memory_order_seq_cst);

    volatile uintptr_t marker = 0;
    th->saved_sp = (uintptr_t)&marker;
    (void)_setjmp(th->saved_regs);
    th->saved_mcontext_len = 0;

    pthread_mutex_lock(&g_gc.stw_mu);
    atomic_store_explicit(&th->state, TH_STOPPED, memory_order_release);
    atomic_fetch_add_explicit(&g_gc.stw_ack_seq, 1u, memory_order_release);
    pthread_cond_signal(&g_gc.stw_ack_cond);
    while (atomic_load_explicit(&g_gc.stw_requested, memory_order_acquire) != 0) {
        pthread_cond_wait(&g_gc.stw_cond, &g_gc.stw_mu);
    }
    atomic_store_explicit(&th->state, TH_RUNNING, memory_order_release);
    pthread_mutex_unlock(&g_gc.stw_mu);

    th->sig_pending_stop = 0;
    hgc_tls_state.sig_pending = 0;
    atomic_signal_fence(memory_order_seq_cst);
    th->gc_crit_depth--;
}

void hgc_safepoint(HGCThread *th) {
    if (!th) {
        th = tls_thread;
        if (!th) {
            return;
        }
    }
    if (__builtin_expect(atomic_load_explicit(&g_gc.stw_requested, memory_order_acquire), 0)) {
        enter_stw_park(th);
    }
    if (__builtin_expect(atomic_load_explicit(&g_gc.gc_phase, memory_order_acquire) == GC_MARK, 0)) {
        uint64_t target = atomic_load_explicit(&g_gc.stack_scan_epoch, memory_order_acquire);
        if (__builtin_expect(target > atomic_load_explicit(&th->stack_scanned_epoch, memory_order_relaxed), 0)) {
            self_scan_stack_now(th);
        }
    }
}

__attribute__((noinline))
static void *hgc_do_blocking_th(HGCThread *th, HGCBlockingFn fn, void *arg) {
    /* Already parked in an outer DoBlocking frame (for example an idle worker
     * entering condWait inside mPoolDoBlocking): keep the outer snapshot. */
    if (atomic_load_explicit(&th->state, memory_order_relaxed) == TH_BLOCKING) {
        return fn(arg);
    }
    crit_enter(th);
    volatile uintptr_t marker = 0;
    th->saved_sp = (uintptr_t)&marker;
    (void)_setjmp(th->saved_regs);
    th->saved_mcontext_len = 0;

    /* Transition TH_RUNNING -> TH_BLOCKING before releasing crit guard so SIGURG
     * never targets this thread while sleeping in blocking C/OS calls.
     * seq_cst Dekker check avoids locking stw_mu when no STW is in flight! */
    atomic_store_explicit(&th->state, TH_BLOCKING, memory_order_seq_cst);
    if (__builtin_expect(atomic_load_explicit(&g_gc.stw_requested, memory_order_seq_cst) != 0, 0)) {
        pthread_mutex_lock(&g_gc.stw_mu);
        atomic_fetch_add_explicit(&g_gc.stw_ack_seq, 1u, memory_order_release);
        pthread_cond_signal(&g_gc.stw_ack_cond);
        pthread_mutex_unlock(&g_gc.stw_mu);
    }
    th->sig_pending_stop = 0;
    th->gc_crit_depth--;
    atomic_signal_fence(memory_order_seq_cst);

    void *res = fn(arg);
    int saved_errno = errno;

    /* Fast lock-free wakeup when no STW and no concurrent stack scan are active. */
    th->gc_crit_depth++;
    atomic_signal_fence(memory_order_seq_cst);
    int expected = TH_BLOCKING;
    bool fast_ok = false;
    if (__builtin_expect(atomic_load_explicit(&g_gc.stw_requested, memory_order_acquire) == 0, 1)) {
        if (__builtin_expect(atomic_compare_exchange_strong_explicit(
                                 &th->state, &expected, TH_RUNNING,
                                 memory_order_seq_cst, memory_order_acquire),
                             1)) {
            if (__builtin_expect(atomic_load_explicit(&g_gc.stw_requested, memory_order_seq_cst) == 0, 1)) {
                fast_ok = true;
            }
        }
    }
    if (__builtin_expect(!fast_ok, 0)) {
        pthread_mutex_lock(&g_gc.stw_mu);
        for (;;) {
            int st = atomic_load_explicit(&th->state, memory_order_acquire);
            if (st == TH_BLOCKING_SCANNING) {
                pthread_cond_wait(&g_gc.stw_cond, &g_gc.stw_mu);
                continue;
            }
            if (atomic_load_explicit(&g_gc.stw_requested, memory_order_acquire) != 0) {
                atomic_store_explicit(&th->state, TH_STOPPED, memory_order_release);
                atomic_fetch_add_explicit(&g_gc.stw_ack_seq, 1u, memory_order_release);
                pthread_cond_signal(&g_gc.stw_ack_cond);
                pthread_cond_wait(&g_gc.stw_cond, &g_gc.stw_mu);
                continue;
            }
            if (st == TH_RUNNING ||
                atomic_compare_exchange_strong_explicit(&th->state, &st, TH_RUNNING,
                                                        memory_order_acq_rel, memory_order_acquire)) {
                break;
            }
        }
        pthread_mutex_unlock(&g_gc.stw_mu);
        th->sig_pending_stop = 0;
    }
    crit_exit(th);
    errno = saved_errno;
    return res;
}

void *hgc_do_blocking(HGCThread *th, HGCBlockingFn fn, void *arg) {
    if (!th) {
        th = tls_thread;
    }
    if (!th || atomic_load_explicit(&th->state, memory_order_relaxed) != TH_RUNNING) {
        return fn(arg);
    }
    return hgc_do_blocking_th(th, fn, arg);
}

/* --------------------------------------------------------------------------
 * Fast-Path Allocation (64-bit allocCache + Per-Object HeapBits + PageCache)
 * -------------------------------------------------------------------------- */

static Span *alloc_large_span_cached(HGCThread *th, uint32_t npages, size_t elem_size,
                                     uint8_t span_class) {
    bool noscan = (span_class & 1u) != 0;
    for (uint32_t i = 0; i < th->page_cache.large_count; i++) {
        Span *cand = th->page_cache.large_cache[i];
        if (cand->npages == npages && cand->elem_size == elem_size) {
            th->page_cache.large_cache[i] = th->page_cache.large_cache[--th->page_cache.large_count];
            cand->scavenged = 0;
            cand->span_class = span_class;
            cand->nelems = 1;
            cand->alloc_count = 0;
            cand->free_index = 0;
            cand->alloc_bits = cand->bitmap_a;
            cand->mark_bits = (_Atomic uint64_t *)cand->bitmap_b;
            cand->bitmap_a[0] = 0;
            cand->bitmap_b[0] = 0;
            init_span_ptr_bits(cand, noscan);
            atomic_store_explicit(&cand->sweep_gen,
                                  atomic_load_explicit(&g_gc.sweep_gen, memory_order_acquire),
                                  memory_order_release);
            __atomic_store_n(&cand->state, SPAN_INUSE, __ATOMIC_RELEASE);
            return cand;
        }
    }

    if (npages < 16u) {
        uint32_t sg = atomic_load_explicit(&g_gc.sweep_gen, memory_order_acquire);
        pthread_mutex_lock(&g_gc.heap_mu);
        Span *got = pop_free_span_locked(npages);
        if (!got && atomic_load_explicit(&g_gc.gc_phase, memory_order_acquire) != GC_MARK) {
            Span *cur = g_gc.large_inuse;
            uint32_t checked = 0;
            uint64_t freed_cnt = 0;
            uint64_t freed_bytes = 0;
            while (cur && checked < 64u) {
                Span *next = cur->next;
                checked++;
                if (__atomic_load_n(&cur->state, __ATOMIC_ACQUIRE) == SPAN_INUSE &&
                    atomic_load_explicit(&cur->sweep_gen, memory_order_acquire) != sg) {
                    bool marked = span_is_marked(cur, 0);
                    atomic_store_explicit(&cur->mark_bits[0], 0, memory_order_relaxed);
                    atomic_store_explicit(&cur->sweep_gen, sg, memory_order_release);
                    if (!marked && !atomic_load_explicit(&cur->has_specials, memory_order_acquire)) {
                        if (cur->prev) cur->prev->next = cur->next;
                        else g_gc.large_inuse = cur->next;
                        if (cur->next) cur->next->prev = cur->prev;
                        cur->prev = cur->next = NULL;
                        freed_cnt++;
                        freed_bytes += cur->elem_size;
                        free_span_to_heap_locked(cur);
                    }
                }
                cur = next;
            }
            if (freed_cnt > 0) {
                atomic_fetch_add_explicit(&g_gc.total_frees, freed_cnt, memory_order_relaxed);
                atomic_fetch_add_explicit(&g_gc.sweep_reclaimed_bytes, freed_bytes, memory_order_relaxed);
                got = pop_free_span_locked(npages);
            }
        }
        if (got) {
            Span *batch[8];
            bool was_scav[8];
            uint32_t bn = 0;
            batch[bn++] = got;
            while (bn < 8 && th->page_cache.large_count + bn - 1 < PAGE_CACHE_SLOTS) {
                Span *ex = pop_free_span_locked(npages);
                if (!ex) break;
                batch[bn++] = ex;
            }
            for (uint32_t k = 0; k < bn; k++) {
                Span *s = batch[k];
                was_scav[k] = (s->scavenged != 0);
                s->scavenged = 0;
                s->scavenged_bytes = 0;
                s->span_class = span_class;
                s->elem_size = elem_size;
                s->nelems = 1;
                s->alloc_count = 0;
                s->free_index = 0;
                s->bitmap_a[0] = 0;
                s->bitmap_b[0] = 0;
                s->alloc_bits = s->bitmap_a;
                s->mark_bits = (_Atomic uint64_t *)s->bitmap_b;
                if (k == 0) {
                    init_span_ptr_bits(s, noscan);
                }
                atomic_store_explicit(&s->sweep_gen, sg, memory_order_release);
                g_gc.heap_inuse_bytes += span_inuse_bytes(s);
                s->prev = NULL;
                s->next = g_gc.large_inuse;
                if (g_gc.large_inuse) g_gc.large_inuse->prev = s;
                g_gc.large_inuse = s;
                if (k == 0) {
                    __atomic_store_n(&s->state, SPAN_INUSE, __ATOMIC_RELEASE);
                } else {
                    __atomic_store_n(&s->state, SPAN_FREE, __ATOMIC_RELEASE);
                    th->page_cache.large_cache[th->page_cache.large_count++] = s;
                }
            }
            pthread_mutex_unlock(&g_gc.heap_mu);
            for (uint32_t k = 0; k < bn; k++) {
                if (was_scav[k]) {
                    unscavenge_span_os(batch[k]->start, batch[k]->npages);
                }
            }
            return got;
        }
        pthread_mutex_unlock(&g_gc.heap_mu);
    }

    return alloc_span_from_heap(npages, span_class, elem_size);
}

static inline uint32_t span_next_free_baseline(Span *s, bool *ok) {
    uint32_t words = (s->nelems + 63u) >> 6;
    uint32_t w = s->free_index >> 6;
    for (; w < words; w++) {
        uint64_t inv = ~s->alloc_bits[w];
        if (w == (s->free_index >> 6)) {
            inv &= (~0ULL << (s->free_index & 63u));
        }
        if (inv != 0) {
            uint32_t bit = (uint32_t)__builtin_ctzll(inv);
            uint32_t idx = (w << 6) | bit;
            if (idx < s->nelems) {
                *ok = true;
                return idx;
            }
        }
    }
    *ok = false;
    return 0;
}

static void *alloc_internal(HGCThread *th, size_t size, const uint8_t *gcdata, size_t ptr_bytes,
                            bool noscan, bool zero) {
    if (!th) {
        th = tls_thread;
        assert(th != NULL && "thread must be registered with hgc_register_thread");
    }

    /* Large objects (> MAX_SMALL_SIZE) and scanned small objects still reserve
     * +1 trailing byte. Small pointer-free (noscan) objects select their exact
     * size class (minimum 1 byte for size == 0) so power-of-two / class-boundary
     * buffers (4/8/16/24/32 KiB) do not bump into the next size class. */
    if (size / PAGE_SIZE >= UINT32_MAX || size > SIZE_MAX - PAGE_SIZE) {
        return NULL;
    }
    size_t req = (noscan && size <= MAX_SMALL_SIZE)
                     ? (size == 0 ? 1u : size)
                     : (size + 1u);
    void *ptr = NULL;
    size_t billed = 0;
    uint32_t fflags;

    if (__builtin_expect(req <= MAX_SMALL_SIZE, 1)) {
        /* Enter non-preemptible section BEFORE reading fast_flags and mcache so
         * neither STW #1 (alloc_black transition) nor STW #2 (mcache flush) can
         * race between reading fast_flags and committing the slot! */
        for (;;) {
            crit_enter(th);
            fflags = atomic_load_explicit(&g_gc.fast_flags, memory_order_acquire);
            if (__builtin_expect((fflags & FAST_FLAG_STW) == 0, 1)) {
                break;
            }
            crit_exit(th);
            enter_stw_park(th);
        }

        uint32_t sc = size_to_class(req);
        uint8_t span_class = (uint8_t)((sc << 1) | (noscan ? 1u : 0u));
        Span *s = th->mcache[span_class];
        uint32_t idx = 0;
        bool found = false;

        if (__builtin_expect(g_gc.use_alloc_cache, 1)) {
            /* Go-style 64-bit allocCache fast path (~3 instructions!) */
            if (__builtin_expect(s != NULL, 1)) {
                uint64_t cache = s->alloc_cache;
                if (__builtin_expect(cache != 0, 1)) {
                    uint32_t tz = (uint32_t)__builtin_ctzll(cache);
                    idx = s->free_index + tz;
                    s->alloc_cache = (tz < 63u) ? (cache >> (tz + 1u)) : 0ULL;
                    s->free_index = idx + 1u;
                    found = true;
                } else if (s->alloc_count < s->nelems) {
                    span_refill_alloc_cache(s);
                    cache = s->alloc_cache;
                    if (cache != 0) {
                        uint32_t tz = (uint32_t)__builtin_ctzll(cache);
                        idx = s->free_index + tz;
                        s->alloc_cache = (tz < 63u) ? (cache >> (tz + 1u)) : 0ULL;
                        s->free_index = idx + 1u;
                        found = true;
                    }
                }
            }
        } else {
            /* Baseline bitmap scan path (for Step 2 controlled ablation) */
            if (s != NULL && s->alloc_count < s->nelems) {
                idx = span_next_free_baseline(s, &found);
                if (found) {
                    s->free_index = idx + 1u;
                }
            }
        }

        if (__builtin_expect(!found, 0)) {
            /* Refill from sharded MCentral; check safepoint outside crit_depth */
            crit_exit(th);
            hgc_safepoint(th);
            for (;;) {
                crit_enter(th);
                fflags = atomic_load_explicit(&g_gc.fast_flags, memory_order_acquire);
                if (__builtin_expect((fflags & FAST_FLAG_STW) == 0, 1)) {
                    break;
                }
                crit_exit(th);
                enter_stw_park(th);
            }
            s = refill_mcache(th, span_class);
            if (!s) {
                crit_exit(th);
                return NULL;
            }
            if (g_gc.use_alloc_cache) {
                uint64_t cache = s->alloc_cache;
                assert(cache != 0);
                uint32_t tz = (uint32_t)__builtin_ctzll(cache);
                idx = s->free_index + tz;
                s->alloc_cache = (tz < 63u) ? (cache >> (tz + 1u)) : 0ULL;
                s->free_index = idx + 1u;
            } else {
                idx = span_next_free_baseline(s, &found);
                assert(found);
                s->free_index = idx + 1u;
            }
        }

        /* Zero the full slot and write per-object heapBits BEFORE publishing
         * alloc_bits so concurrent markers and slice expansion never observe
         * stale recycled pointers. */
        ptr = (void *)(s->start + (uintptr_t)idx * s->elem_size);
        if (!noscan && zero) {
            memset(ptr, 0, s->elem_size);
        }
        bool in_mark = (fflags & FAST_FLAG_ALLOC_BLACK) != 0;
        if (!noscan && g_gc.use_heap_bits) {
            span_set_object_ptr_bits(s, idx, gcdata, ptr_bytes);
        }
        span_set_allocated(s, idx, in_mark);
        s->alloc_count++;

        billed = s->elem_size;
        if (__builtin_expect(in_mark, 0)) {
            span_try_mark(s, idx);
            record_black_alloc(th, billed);
        }
    } else {
        /* Large object (> 32 KiB): reserve +1 trailing byte in virtual arena
         * pages for one-past-the-end liveness while billing, scanning, and
         * exposing only the physical pages required for size. */
        hgc_safepoint(th);
        uint32_t used_pages = (uint32_t)((size + PAGE_SIZE - 1u) >> PAGE_SHIFT);
        uint32_t npages = (uint32_t)((req + PAGE_SIZE - 1u) >> PAGE_SHIFT);
        size_t elem_size = (size_t)used_pages * PAGE_SIZE;
        uint8_t span_class = noscan ? 1u : 0u;
        if (!noscan && zero && size > (64u << 10)) {
            /* Zero large scanned objects (> 64 KiB) while private/unlinked
             * outside crit_enter so STW preemption is never delayed and
             * concurrent markers never see unzeroed recycled memory. */
            crit_enter(th);
            Span *s = alloc_large_span_unlinked(npages, span_class, elem_size);
            crit_exit(th);
            if (!s) {
                return NULL;
            }
            memset((void *)s->start, 0, elem_size);
            for (;;) {
                crit_enter(th);
                fflags = atomic_load_explicit(&g_gc.fast_flags, memory_order_acquire);
                if (__builtin_expect((fflags & FAST_FLAG_STW) == 0, 1)) {
                    break;
                }
                crit_exit(th);
                enter_stw_park(th);
            }
            bool in_mark = (fflags & FAST_FLAG_ALLOC_BLACK) != 0;
            if (g_gc.use_heap_bits) {
                span_set_object_ptr_bits(s, 0, gcdata, ptr_bytes);
            }
            span_set_allocated(s, 0, in_mark);
            s->alloc_count = 1;
            if (__builtin_expect(in_mark, 0)) {
                span_try_mark(s, 0);
                record_black_alloc(th, elem_size);
            }
            pthread_mutex_lock(&g_gc.heap_mu);
            atomic_store_explicit(&s->sweep_gen,
                                  atomic_load_explicit(&g_gc.sweep_gen, memory_order_acquire),
                                  memory_order_release);
            __atomic_store_n(&s->state, SPAN_INUSE, __ATOMIC_RELEASE);
            g_gc.heap_inuse_bytes += span_inuse_bytes(s);
            s->prev = NULL;
            s->next = g_gc.large_inuse;
            if (g_gc.large_inuse) {
                g_gc.large_inuse->prev = s;
            }
            g_gc.large_inuse = s;
            pthread_mutex_unlock(&g_gc.heap_mu);
            ptr = (void *)s->start;
            billed = (size_t)elem_size;
        } else {
            for (;;) {
                crit_enter(th);
                fflags = atomic_load_explicit(&g_gc.fast_flags, memory_order_acquire);
                if (__builtin_expect((fflags & FAST_FLAG_STW) == 0, 1)) {
                    break;
                }
                crit_exit(th);
                enter_stw_park(th);
            }
            bool in_mark = (fflags & FAST_FLAG_ALLOC_BLACK) != 0;
            Span *s = alloc_large_span_cached(th, npages, elem_size, span_class);
            if (!s) {
                crit_exit(th);
                return NULL;
            }
            ptr = (void *)s->start;
            if (!noscan && zero) {
                memset(ptr, 0, s->elem_size);
            }
            if (!noscan && g_gc.use_heap_bits) {
                span_set_object_ptr_bits(s, 0, gcdata, ptr_bytes);
            }
            span_set_allocated(s, 0, in_mark);
            s->alloc_count = 1;
            billed = (size_t)elem_size;
            if (__builtin_expect(in_mark, 0)) {
                span_try_mark(s, 0);
                record_black_alloc(th, billed);
            }
        }
    }

    crit_exit(th);

    if (noscan && zero) {
        memset(ptr, 0, size);
    }

    /* Batch accounting (outside crit_depth, 1 check per 32 KiB) */
    th->local_alloc_bytes += billed;
    if (!noscan) {
        th->local_scan_alloc_bytes += billed;
    }
    th->local_mallocs++;
    if (__builtin_expect(th->local_alloc_bytes >= 32768u, 0)) {
        uint64_t b = th->local_alloc_bytes;
        uint64_t sb = th->local_scan_alloc_bytes;
        uint64_t m = th->local_mallocs;
        th->local_alloc_bytes = 0;
        th->local_scan_alloc_bytes = 0;
        th->local_mallocs = 0;
        atomic_fetch_add_explicit(&g_gc.total_alloc_bytes, b, memory_order_relaxed);
        atomic_fetch_add_explicit(&g_gc.total_mallocs, m, memory_order_relaxed);
        if (sb > 0) {
            atomic_fetch_add_explicit(&g_gc.scannable_bytes_since_gc, sb, memory_order_relaxed);
        }
        uint64_t since = atomic_fetch_add_explicit(&g_gc.bytes_since_gc, b, memory_order_relaxed) + b;
        if (atomic_load_explicit(&g_gc.gc_phase, memory_order_relaxed) == GC_MARK) {
            mutator_assist_mark(th, (size_t)b);
        } else if (since >= atomic_load_explicit(&g_gc.trigger_gc_bytes, memory_order_relaxed)) {
            crit_enter(th);
            trigger_gc_async();
            crit_exit(th);
        }
    }
    return ptr;
}

static inline void hgc_fast_zero(void *ptr, size_t n) {
    if (__builtin_expect(n <= 64u, 1)) {
        uint64_t *p = (uint64_t *)ptr;
        switch (n) {
        case 8:  p[0] = 0; return;
        case 16: p[0] = 0; p[1] = 0; return;
        case 24: p[0] = 0; p[1] = 0; p[2] = 0; return;
        case 32: p[0] = 0; p[1] = 0; p[2] = 0; p[3] = 0; return;
        case 48: p[0] = 0; p[1] = 0; p[2] = 0; p[3] = 0; p[4] = 0; p[5] = 0; return;
        case 64: p[0] = 0; p[1] = 0; p[2] = 0; p[3] = 0; p[4] = 0; p[5] = 0; p[6] = 0; p[7] = 0; return;
        default: break;
        }
    }
    memset(ptr, 0, n);
}

static inline void hgc_fast_crit_exit(HGCThread *th) {
    uint32_t d = --th->gc_crit_depth;
    atomic_signal_fence(memory_order_seq_cst);
    if (d == 0 && __builtin_expect(th->sig_pending_stop, 0)) {
        if (hgc_tls_state.crit_depth == 0) {
            th->sig_pending_stop = 0;
            hgc_tls_state.sig_pending = 0;
            if (atomic_load_explicit(&g_gc.stw_requested, memory_order_acquire)) {
                enter_stw_park(th);
            }
        }
    }
}

static inline void hgc_fast_account_idle(HGCThread *th, uint32_t billed, bool scan) {
    th->local_alloc_bytes += billed;
    if (scan) {
        th->local_scan_alloc_bytes += billed;
    }
    th->local_mallocs++;
    if (__builtin_expect(th->local_alloc_bytes >= 32768u, 0)) {
        uint64_t b = th->local_alloc_bytes;
        uint64_t sb = th->local_scan_alloc_bytes;
        uint64_t m = th->local_mallocs;
        th->local_alloc_bytes = 0;
        th->local_scan_alloc_bytes = 0;
        th->local_mallocs = 0;
        atomic_fetch_add_explicit(&g_gc.total_alloc_bytes, b, memory_order_relaxed);
        atomic_fetch_add_explicit(&g_gc.total_mallocs, m, memory_order_relaxed);
        if (sb > 0) {
            atomic_fetch_add_explicit(&g_gc.scannable_bytes_since_gc, sb, memory_order_relaxed);
        }
        uint64_t since = atomic_fetch_add_explicit(&g_gc.bytes_since_gc, b, memory_order_relaxed) + b;
        if (atomic_load_explicit(&g_gc.gc_phase, memory_order_relaxed) == GC_MARK) {
            mutator_assist_mark(th, (size_t)b);
        } else if (since >= atomic_load_explicit(&g_gc.trigger_gc_bytes, memory_order_relaxed)) {
            crit_enter(th);
            trigger_gc_async();
            crit_exit(th);
        }
    }
}

static inline void *hgc_alloc_small_scanned_fast(HGCThread *th, size_t size,
                                                 const uint8_t *gcdata, size_t ptr_bytes) {
    if (__builtin_expect(th != NULL && g_gc.use_alloc_cache && size < MAX_SMALL_SIZE, 1)) {
        th->gc_crit_depth++;
        atomic_signal_fence(memory_order_seq_cst);
        uint32_t fflags = atomic_load_explicit(&g_gc.fast_flags, memory_order_relaxed);
        if (__builtin_expect(fflags == 0, 1)) {
            uint32_t sc = size_to_class(size + 1u);
            Span *s = th->mcache[sc << 1];
            if (__builtin_expect(s != NULL && s->alloc_cache != 0, 1)) {
                uint64_t cache = s->alloc_cache;
                uint32_t tz = (uint32_t)__builtin_ctzll(cache);
                uint32_t idx = s->free_index + tz;
                s->alloc_cache = (tz < 63u) ? (cache >> (tz + 1u)) : 0ULL;
                s->free_index = idx + 1u;
                void *ptr = (void *)(s->start + (uintptr_t)idx * s->elem_size);
                uint32_t billed = (uint32_t)s->elem_size;
                hgc_fast_zero(ptr, billed);
                if (__builtin_expect(g_gc.use_heap_bits, 1)) {
                    span_set_object_ptr_bits(s, idx, gcdata, ptr_bytes);
                }
                s->alloc_bits[idx >> 6] |= (1ULL << (idx & 63u));
                s->alloc_count++;
                hgc_fast_crit_exit(th);
                hgc_fast_account_idle(th, billed, true);
                return ptr;
            }
        }
        crit_exit(th);
    }
    return alloc_internal(th, size, gcdata, ptr_bytes, false, true);
}

void *hgc_alloc(HGCThread *th, size_t size) {
    return hgc_alloc_small_scanned_fast(th, size, NULL, 0);
}

void *hgc_alloc_typed(HGCThread *th, size_t size, size_t ptr_bytes) {
    return hgc_alloc_small_scanned_fast(th, size, NULL, ptr_bytes);
}

void *hgc_alloc_bitmap(HGCThread *th, size_t size, const uint8_t *gcdata, size_t ptr_bytes) {
    if (ptr_bytes == 0) {
        return hgc_alloc_atomic_z(th, size);
    }
    return hgc_alloc_small_scanned_fast(th, size, gcdata, ptr_bytes);
}

void *hgc_alloc_atomic(HGCThread *th, size_t size) {
    /* Ultra-fast specialized path for small noscan uninitialized allocations
     * when allocCache is enabled and GC is not in STW/mark: ~12 instructions,
     * 0 LDAR/STLR, 0 memset, 0 ptr_bits. Enter gc_crit_depth BEFORE reading
     * fast_flags and mcache so STW #1/#2 cannot race! */
    if (__builtin_expect(th != NULL && g_gc.use_alloc_cache && size <= MAX_SMALL_SIZE, 1)) {
        th->gc_crit_depth++;
        atomic_signal_fence(memory_order_seq_cst);
        uint32_t fflags = atomic_load_explicit(&g_gc.fast_flags, memory_order_relaxed);
        if (__builtin_expect(fflags == 0, 1)) {
            uint32_t sc = size_to_class(size == 0 ? 1u : size);
            Span *s = th->mcache[(sc << 1) | 1u];
            if (__builtin_expect(s != NULL && s->alloc_cache != 0, 1)) {
                uint64_t cache = s->alloc_cache;
                uint32_t tz = (uint32_t)__builtin_ctzll(cache);
                uint32_t idx = s->free_index + tz;
                s->alloc_cache = (tz < 63u) ? (cache >> (tz + 1u)) : 0ULL;
                s->free_index = idx + 1u;
                s->alloc_bits[idx >> 6] |= (1ULL << (idx & 63u));
                s->alloc_count++;
                void *ptr = (void *)(s->start + (uintptr_t)idx * s->elem_size);
                uint32_t billed = (uint32_t)s->elem_size;
                hgc_fast_crit_exit(th);
                hgc_fast_account_idle(th, billed, false);
                return ptr;
            }
        }
        crit_exit(th);
    }
    return alloc_internal(th, size, NULL, 0, true, false);
}

void *hgc_alloc_atomic_z(HGCThread *th, size_t size) {
    if (__builtin_expect(th != NULL && g_gc.use_alloc_cache && size <= MAX_SMALL_SIZE, 1)) {
        th->gc_crit_depth++;
        atomic_signal_fence(memory_order_seq_cst);
        uint32_t fflags = atomic_load_explicit(&g_gc.fast_flags, memory_order_relaxed);
        if (__builtin_expect(fflags == 0, 1)) {
            uint32_t sc = size_to_class(size == 0 ? 1u : size);
            Span *s = th->mcache[(sc << 1) | 1u];
            if (__builtin_expect(s != NULL && s->alloc_cache != 0, 1)) {
                uint64_t cache = s->alloc_cache;
                uint32_t tz = (uint32_t)__builtin_ctzll(cache);
                uint32_t idx = s->free_index + tz;
                s->alloc_cache = (tz < 63u) ? (cache >> (tz + 1u)) : 0ULL;
                s->free_index = idx + 1u;
                s->alloc_bits[idx >> 6] |= (1ULL << (idx & 63u));
                s->alloc_count++;
                void *ptr = (void *)(s->start + (uintptr_t)idx * s->elem_size);
                uint32_t billed = (uint32_t)s->elem_size;
                hgc_fast_crit_exit(th);
                hgc_fast_zero(ptr, size);
                hgc_fast_account_idle(th, billed, false);
                return ptr;
            }
        }
        crit_exit(th);
    }
    return alloc_internal(th, size, NULL, 0, true, true);
}

/* --------------------------------------------------------------------------
 * Interior-Pointer O(1) Query API
 * -------------------------------------------------------------------------- */

void *hgc_base(const void *ptr) {
    Span *s;
    uint32_t idx;
    uintptr_t base;
    if (!resolve_interior((uintptr_t)ptr, &s, &idx, &base)) {
        return NULL;
    }
    return (void *)base;
}

size_t hgc_usable_size(const void *ptr) {
    Span *s;
    uint32_t idx;
    uintptr_t base;
    if (!resolve_interior((uintptr_t)ptr, &s, &idx, &base)) {
        return 0;
    }
    if ((s->span_class >> 1) == 0) {
        size_t span_bytes = (size_t)s->npages * PAGE_SIZE;
        if (s->elem_size < span_bytes) {
            /* Virtual trailing guard page already covers one-past-the-end. */
            return s->elem_size;
        }
    } else if ((s->span_class & 1u) != 0) {
        /* Small noscan objects use exact size-class sizing without a +1 bump. */
        return s->elem_size;
    }
    return s->elem_size > 1u ? s->elem_size - 1u : 0u;
}

/* --------------------------------------------------------------------------
 * C-Interop Roots, Process Static .data/.bss Discovery, and Pinning
 * -------------------------------------------------------------------------- */

void *hgc_alloc_root(size_t size) {
    HGCThread *th = tls_thread;
    size_t hdr = (sizeof(AllocRootNode) + 15u) & ~(size_t)15u;
    if (size > SIZE_MAX - hdr) return NULL;
    crit_enter(th);
    AllocRootNode *n = (AllocRootNode *)calloc(1, hdr + size);
    if (!n) {
        crit_exit(th);
        return NULL;
    }
    n->size = size;
    pthread_mutex_lock(&g_gc.root_mu);
    n->next = g_gc.alloc_roots;
    if (g_gc.alloc_roots) {
        g_gc.alloc_roots->prev = n;
    }
    g_gc.alloc_roots = n;
    pthread_mutex_unlock(&g_gc.root_mu);
    crit_exit(th);
    return (void *)((uintptr_t)n + hdr);
}

void hgc_free_root(void *ptr) {
    if (!ptr) {
        return;
    }
    HGCThread *th = tls_thread;
    size_t hdr = (sizeof(AllocRootNode) + 15u) & ~(size_t)15u;
    crit_enter(th);
    AllocRootNode *n = (AllocRootNode *)((uintptr_t)ptr - hdr);
    pthread_mutex_lock(&g_gc.root_mu);
    if (n->prev) n->prev->next = n->next;
    else g_gc.alloc_roots = n->next;
    if (n->next) n->next->prev = n->prev;
    pthread_mutex_unlock(&g_gc.root_mu);
    free(n);
    crit_exit(th);
}

static void require_gc_metadata(const void *p) {
    if (!p) {
        static const char message[] = "HybridGC: out of memory allocating collector metadata\n";
        ssize_t written = write(STDERR_FILENO, message, sizeof(message) - 1);
        (void)written;
        abort();
    }
}

void hgc_add_static_root(void *start, void *end) {
    if (!start || !end || (uintptr_t)end <= (uintptr_t)start) {
        return;
    }
    HGCThread *th = tls_thread;
    crit_enter(th);
    StaticRoot *r = (StaticRoot *)malloc(sizeof(StaticRoot));
    require_gc_metadata(r);
    r->start = (uintptr_t)start;
    r->end = (uintptr_t)end;
    pthread_mutex_lock(&g_gc.root_mu);
    r->next = g_gc.static_roots;
    g_gc.static_roots = r;
    pthread_mutex_unlock(&g_gc.root_mu);
    crit_exit(th);
}

void hgc_remove_static_root(void *start, void *end) {
    HGCThread *th = tls_thread;
    crit_enter(th);
    pthread_mutex_lock(&g_gc.root_mu);
    StaticRoot **pp = &g_gc.static_roots;
    while (*pp) {
        if ((*pp)->start == (uintptr_t)start && (*pp)->end == (uintptr_t)end) {
            StaticRoot *del = *pp;
            *pp = del->next;
            free(del);
            break;
        }
        pp = &(*pp)->next;
    }
    pthread_mutex_unlock(&g_gc.root_mu);
    crit_exit(th);
}

#if defined(__APPLE__)
static void append_dyld_root_node(DyldImageRoot **head, const struct mach_header *mh,
                                  uintptr_t lo, uintptr_t hi) {
    if (hi <= lo) {
        return;
    }
    DyldImageRoot *node = (DyldImageRoot *)malloc(sizeof(DyldImageRoot));
    if (!node) {
        return;
    }
    node->mh = mh;
    node->start = lo;
    node->end = hi;
    node->next = *head;
    *head = node;
}

static void append_dyld_range_excluding_gc(DyldImageRoot **head, const struct mach_header *mh,
                                           uintptr_t lo, uintptr_t hi) {
    if (hi <= lo) {
        return;
    }
    /* Exclude g_gc itself so our own metadata arrays aren't scanned as roots */
    uintptr_t gc_lo = (uintptr_t)&g_gc;
    uintptr_t gc_hi = gc_lo + sizeof(g_gc);
    if (gc_lo >= lo && gc_hi <= hi) {
        if (gc_lo > lo) append_dyld_root_node(head, mh, lo, gc_lo);
        if (hi > gc_hi) append_dyld_root_node(head, mh, gc_hi, hi);
    } else {
        append_dyld_root_node(head, mh, lo, hi);
    }
}

static void hgc_dyld_add_image_cb(const struct mach_header *mh, intptr_t slide) {
    if (!mh || mh->magic != MH_MAGIC_64) {
        return;
    }
    if (mh->filetype != MH_EXECUTE && mh->filetype != MH_DYLIB && mh->filetype != MH_BUNDLE) {
        return;
    }
    /* Skip Apple system frameworks/dylibs in the dyld shared cache in O(1)
     * without re-entering dyld APIs (they hold no Go package globals). */
    if (mh->filetype != MH_EXECUTE && (mh->flags & MH_DYLIB_IN_CACHE) != 0) {
        return;
    }

    DyldImageRoot *local_head = NULL;
    const struct mach_header_64 *mh64 = (const struct mach_header_64 *)mh;
    const uint8_t *cmd_ptr = (const uint8_t *)(mh64 + 1);
    for (uint32_t i = 0; i < mh64->ncmds; i++) {
        const struct load_command *lc = (const struct load_command *)cmd_ptr;
        if (lc->cmd == LC_SEGMENT_64) {
            const struct segment_command_64 *seg = (const struct segment_command_64 *)lc;
            if ((strncmp(seg->segname, "__DATA", 16) == 0 ||
                 strncmp(seg->segname, "__DATA_DIRTY", 16) == 0) &&
                seg->vmsize > 0) {
                /* Scan only pointer-bearing writable sections (__data, __bss, __common),
                 * skipping compiler-segregated pointer-free sections (__hgc_noptr,
                 * __hgc_noptrbss), __llgo_pcl, TLS templates, and dynamic linker stubs. */
                const struct section_64 *secs = (const struct section_64 *)(seg + 1);
                for (uint32_t j = 0; j < seg->nsects; j++) {
                    const struct section_64 *sec = &secs[j];
                    if (sec->size == 0) {
                        continue;
                    }
                    if (strncmp(sec->sectname, "__data", 16) == 0 ||
                        strncmp(sec->sectname, "__bss", 16) == 0 ||
                        strncmp(sec->sectname, "__common", 16) == 0) {
                        uintptr_t lo = (uintptr_t)(sec->addr + (uint64_t)slide);
                        uintptr_t hi = lo + (uintptr_t)sec->size;
                        append_dyld_range_excluding_gc(&local_head, mh, lo, hi);
                    }
                }
            }
        }
        cmd_ptr += lc->cmdsize;
    }

    if (!local_head) {
        return;
    }

    HGCThread *th = atomic_load_explicit(&g_gc.initialized, memory_order_acquire) ? tls_thread : NULL;
    crit_enter(th);
    pthread_mutex_lock(&g_hgc_dyld_mu);
    bool exists = false;
    for (DyldImageRoot *cur = g_hgc_dyld_roots; cur; cur = cur->next) {
        if (cur->mh == mh) {
            exists = true;
            break;
        }
    }
    if (!exists) {
        DyldImageRoot *tail = local_head;
        while (tail->next) {
            tail = tail->next;
        }
        tail->next = g_hgc_dyld_roots;
        g_hgc_dyld_roots = local_head;
        local_head = NULL;
    }
    pthread_mutex_unlock(&g_hgc_dyld_mu);
    crit_exit(th);

    while (local_head) {
        DyldImageRoot *next = local_head->next;
        free(local_head);
        local_head = next;
    }
}

static void hgc_dyld_remove_image_cb(const struct mach_header *mh, intptr_t slide) {
    (void)slide;
    if (!mh) {
        return;
    }
    /* dyld invokes this callback BEFORE unmapping mh's segments. Holding
     * g_hgc_dyld_mu here synchronizes with concurrent/STW root scanning so no
     * scanner ever dereferences an unmapped library segment. */
    DyldImageRoot *removed = NULL;
    HGCThread *th = atomic_load_explicit(&g_gc.initialized, memory_order_acquire) ? tls_thread : NULL;
    crit_enter(th);
    pthread_mutex_lock(&g_hgc_dyld_mu);
    DyldImageRoot **pp = &g_hgc_dyld_roots;
    while (*pp) {
        if ((*pp)->mh == mh) {
            DyldImageRoot *del = *pp;
            *pp = del->next;
            del->next = removed;
            removed = del;
        } else {
            pp = &(*pp)->next;
        }
    }
    pthread_mutex_unlock(&g_hgc_dyld_mu);
    crit_exit(th);

    while (removed) {
        DyldImageRoot *next = removed->next;
        free(removed);
        removed = next;
    }
}

static void register_dyld_hooks_once(void) {
    /* Register remove hook first so no image recorded by the add hook can be
     * unloaded without triggering removal. */
    _dyld_register_func_for_remove_image(hgc_dyld_remove_image_cb);
    _dyld_register_func_for_add_image(hgc_dyld_add_image_cb);
}

static void scan_process_dynamic_roots(WorkBuf **gcw) {
    if (!atomic_load_explicit(&g_gc.process_roots_registered, memory_order_acquire)) {
        return;
    }
    pthread_mutex_lock(&g_hgc_dyld_mu);
    for (DyldImageRoot *r = g_hgc_dyld_roots; r; r = r->next) {
        scan_memory_range(gcw, r->start, r->end);
    }
    pthread_mutex_unlock(&g_hgc_dyld_mu);
}
#elif defined(__linux__)
static void add_main_exe_root_node(uintptr_t lo, uintptr_t hi) {
    if (hi <= lo) {
        return;
    }
    StaticRoot *r = (StaticRoot *)malloc(sizeof(StaticRoot));
    if (!r) {
        return;
    }
    r->start = lo;
    r->end = hi;
    pthread_mutex_lock(&g_gc.root_mu);
    r->next = g_gc.main_exe_roots;
    g_gc.main_exe_roots = r;
    pthread_mutex_unlock(&g_gc.root_mu);
}

static void add_main_exe_range_excluding_gc(uintptr_t lo, uintptr_t hi) {
    if (hi <= lo) {
        return;
    }
    uintptr_t gc_lo = (uintptr_t)&g_gc;
    uintptr_t gc_hi = gc_lo + sizeof(g_gc);
    if (gc_lo >= lo && gc_hi <= hi) {
        if (gc_lo > lo) add_main_exe_root_node(lo, gc_lo);
        if (hi > gc_hi) add_main_exe_root_node(gc_hi, hi);
    } else {
        add_main_exe_root_node(lo, hi);
    }
}

static bool elf_image_contains_addr(const struct dl_phdr_info *info, uintptr_t addr) {
    for (int i = 0; i < info->dlpi_phnum; i++) {
        const ElfW(Phdr) *ph = &info->dlpi_phdr[i];
        if (ph->p_type == PT_LOAD && ph->p_memsz > 0) {
            uintptr_t lo = (uintptr_t)info->dlpi_addr + ph->p_vaddr;
            uintptr_t hi = lo + ph->p_memsz;
            if (addr >= lo && addr < hi) {
                return true;
            }
        }
    }
    return false;
}

static int register_linux_permanent_roots_cb(struct dl_phdr_info *info, size_t size, void *data) {
    (void)size;
    (void)data;
    /* Only record segments of the main executable and the image containing g_gc
     * (covering -buildmode=c-shared) for lock-free STW #2 rescanning. All other
     * shared libraries may be loaded/unloaded via dlopen/dlclose and are scanned
     * live under dl_iterate_phdr() outside STW. */
    bool is_main_exe = (info->dlpi_name == NULL || info->dlpi_name[0] == '\0');
    if (!is_main_exe && !elf_image_contains_addr(info, (uintptr_t)&g_gc)) {
        return 0;
    }
    for (int i = 0; i < info->dlpi_phnum; i++) {
        const ElfW(Phdr) *ph = &info->dlpi_phdr[i];
        if (ph->p_type == PT_LOAD && (ph->p_flags & PF_W) && ph->p_memsz > 0) {
            uintptr_t lo = (uintptr_t)info->dlpi_addr + ph->p_vaddr;
            uintptr_t hi = lo + ph->p_memsz;
            add_main_exe_range_excluding_gc(lo, hi);
        }
    }
    return 0;
}

typedef struct {
    uint64_t seq;
    WorkBuf *gcw;
    bool claimed;
} DLScanCtx;

static int scan_elf_phdr_cb(struct dl_phdr_info *info, size_t size, void *data) {
    (void)size;
    DLScanCtx *ctx = (DLScanCtx *)data;
    if (!ctx->claimed) {
        uint64_t cur = atomic_load_explicit(&g_gc.dl_scan_claimed_seq, memory_order_acquire);
        for (;;) {
            if (cur >= ctx->seq) {
                /* Already scanned by another thread (e.g. an hgc_collect caller
                 * holding glibc's recursive dl_load_lock). Abort immediately. */
                return 1;
            }
            if (atomic_compare_exchange_weak_explicit(
                    &g_gc.dl_scan_claimed_seq, &cur, ctx->seq,
                    memory_order_acq_rel, memory_order_acquire)) {
                ctx->claimed = true;
                break;
            }
        }
    }
    uintptr_t gc_lo = (uintptr_t)&g_gc;
    uintptr_t gc_hi = gc_lo + sizeof(g_gc);
    for (int i = 0; i < info->dlpi_phnum; i++) {
        const ElfW(Phdr) *ph = &info->dlpi_phdr[i];
        if (ph->p_type == PT_LOAD && (ph->p_flags & PF_W) && ph->p_memsz > 0) {
            uintptr_t lo = (uintptr_t)info->dlpi_addr + ph->p_vaddr;
            uintptr_t hi = lo + ph->p_memsz;
            if (gc_lo >= lo && gc_hi <= hi) {
                if (gc_lo > lo) scan_memory_range(&ctx->gcw, lo, gc_lo);
                if (hi > gc_hi) scan_memory_range(&ctx->gcw, gc_hi, hi);
            } else {
                scan_memory_range(&ctx->gcw, lo, hi);
            }
        }
    }
    return 0;
}

static void run_dl_scan_seq(uint64_t seq) {
    if (atomic_load_explicit(&g_gc.dl_scan_claimed_seq, memory_order_acquire) >= seq) {
        return;
    }
    DLScanCtx ctx;
    ctx.seq = seq;
    ctx.gcw = NULL;
    ctx.claimed = false;
    dl_iterate_phdr(scan_elf_phdr_cb, &ctx);
    if (ctx.claimed) {
        gcw_flush(&ctx.gcw);
        pthread_mutex_lock(&g_gc.dl_scan_mu);
        if (g_gc.dl_scan_done_seq < seq) {
            g_gc.dl_scan_done_seq = seq;
        }
        pthread_cond_broadcast(&g_gc.dl_scan_done_cond);
        pthread_mutex_unlock(&g_gc.dl_scan_mu);
    }
}

static void *dl_scan_worker_main(void *unused) {
    (void)unused;
    uint64_t seen = 0;
    for (;;) {
        pthread_mutex_lock(&g_gc.dl_scan_mu);
        while ((g_gc.dl_scan_req_seq <= seen || g_gc.dl_scan_req_seq <= g_gc.dl_scan_done_seq) &&
               !atomic_load_explicit(&g_gc.dl_scan_shutdown, memory_order_acquire)) {
            if (g_gc.dl_scan_done_seq > seen) {
                seen = g_gc.dl_scan_done_seq;
            }
            pthread_cond_wait(&g_gc.dl_scan_req_cond, &g_gc.dl_scan_mu);
        }
        if (atomic_load_explicit(&g_gc.dl_scan_shutdown, memory_order_acquire)) {
            pthread_mutex_unlock(&g_gc.dl_scan_mu);
            break;
        }
        uint64_t target = g_gc.dl_scan_req_seq;
        seen = target;
        atomic_store_explicit(&g_gc.dl_scan_busy, 1, memory_order_release);
        pthread_mutex_unlock(&g_gc.dl_scan_mu);

        run_dl_scan_seq(target);

        atomic_store_explicit(&g_gc.dl_scan_busy, 0, memory_order_release);
    }
    return NULL;
}

static void scan_process_dynamic_roots(WorkBuf **gcw) {
    (void)gcw;
    if (!atomic_load_explicit(&g_gc.process_roots_registered, memory_order_acquire)) {
        return;
    }
    /* MUST be called outside STW: dl_iterate_phdr runs on dl_scan_thread (or
     * cooperatively on a blocked hgc_collect waiter that already holds glibc's
     * recursive dl_load_lock), so dlclose() cannot unmap libraries mid-scan and
     * synchronous GC from inside a loader callback never deadlocks. */
    pthread_mutex_lock(&g_gc.dl_scan_mu);
    uint64_t seq = ++g_gc.dl_scan_req_seq;
    bool help_requested = (atomic_load_explicit(&g_gc.dl_scan_busy, memory_order_acquire) != 0);
    pthread_cond_signal(&g_gc.dl_scan_req_cond);
    while (g_gc.dl_scan_done_seq < seq) {
        if (help_requested &&
            atomic_load_explicit(&g_gc.collect_waiters, memory_order_acquire) > 0) {
            pthread_mutex_unlock(&g_gc.dl_scan_mu);
            pthread_mutex_lock(&g_gc.gc_mu);
            if (atomic_load_explicit(&g_gc.dl_scan_help_seq, memory_order_acquire) < seq) {
                atomic_store_explicit(&g_gc.dl_scan_help_seq, seq, memory_order_release);
            }
            pthread_cond_broadcast(&g_gc.gc_done_cond);
            pthread_mutex_unlock(&g_gc.gc_mu);
            pthread_mutex_lock(&g_gc.dl_scan_mu);
            if (g_gc.dl_scan_done_seq >= seq) {
                break;
            }
        }
        struct timespec ts;
        clock_gettime(CLOCK_REALTIME, &ts);
        ts.tv_nsec += 1000000L; /* 1 ms */
        if (ts.tv_nsec >= 1000000000L) {
            ts.tv_sec += 1;
            ts.tv_nsec -= 1000000000L;
        }
        int rc = pthread_cond_timedwait(&g_gc.dl_scan_done_cond, &g_gc.dl_scan_mu, &ts);
        if (rc == ETIMEDOUT) {
            help_requested = true;
        }
    }
    pthread_mutex_unlock(&g_gc.dl_scan_mu);
}

static void wait_gc_done_helping_dl_scan_locked(uint64_t *helped_seq) {
    uint64_t hseq = atomic_load_explicit(&g_gc.dl_scan_help_seq, memory_order_acquire);
    if (hseq > *helped_seq &&
        atomic_load_explicit(&g_gc.dl_scan_claimed_seq, memory_order_acquire) < hseq) {
        *helped_seq = hseq;
        pthread_mutex_unlock(&g_gc.gc_mu);
        run_dl_scan_seq(hseq);
        pthread_mutex_lock(&g_gc.gc_mu);
        return;
    }
    pthread_cond_wait(&g_gc.gc_done_cond, &g_gc.gc_mu);
}
#else
static void scan_process_dynamic_roots(WorkBuf **gcw) {
    (void)gcw;
}
#endif

#if !defined(__linux__)
static void wait_gc_done_helping_dl_scan_locked(uint64_t *helped_seq) {
    (void)helped_seq;
    pthread_cond_wait(&g_gc.gc_done_cond, &g_gc.gc_mu);
}
#endif

void hgc_register_process_static_roots(void) {
    if (atomic_exchange_explicit(&g_gc.process_roots_registered, 1, memory_order_acq_rel) != 0) {
        return;
    }
#if defined(__APPLE__)
    pthread_once(&g_hgc_dyld_hooks_once, register_dyld_hooks_once);
#elif defined(__linux__)
    dl_iterate_phdr(register_linux_permanent_roots_cb, NULL);
#endif
}

uint64_t hgc_pin(void *ptr) {
    if (!ptr) {
        return 0;
    }
    HGCThread *th = tls_thread;
    crit_enter(th);
    PinEntry *pe = (PinEntry *)malloc(sizeof(PinEntry));
    require_gc_metadata(pe);
    pthread_mutex_lock(&g_gc.root_mu);
    uint64_t id = ++g_gc.next_pin_id;
    pe->id = id;
    pe->ptr = ptr;
    pe->next = g_gc.pins;
    g_gc.pins = pe;
    pthread_mutex_unlock(&g_gc.root_mu);
    if (__atomic_load_n(&hgc_wb_enabled, __ATOMIC_ACQUIRE) && th) {
        wb_buffer_ptr(th, ptr);
    }
    crit_exit(th);
    return id;
}

void hgc_unpin(uint64_t pin_id) {
    if (pin_id == 0) {
        return;
    }
    HGCThread *th = tls_thread;
    crit_enter(th);
    pthread_mutex_lock(&g_gc.root_mu);
    PinEntry **pp = &g_gc.pins;
    while (*pp) {
        if ((*pp)->id == pin_id) {
            PinEntry *del = *pp;
            *pp = del->next;
            free(del);
            break;
        }
        pp = &(*pp)->next;
    }
    pthread_mutex_unlock(&g_gc.root_mu);
    crit_exit(th);
}

/* --------------------------------------------------------------------------
 * Specials: Finalizers, Cleanups, Weak Pointers
 * -------------------------------------------------------------------------- */

static void mark_span_has_specials(Span *s) {
    atomic_store_explicit(&s->has_specials, 1, memory_order_release);
    if (!s->in_special_list) {
        pthread_mutex_lock(&g_gc.heap_mu);
        if (!s->in_special_list) {
            s->in_special_list = 1;
            s->special_next = g_gc.special_spans;
            g_gc.special_spans = s;
        }
        pthread_mutex_unlock(&g_gc.heap_mu);
    }
}

void hgc_set_finalizer(void *ptr, HGCFinalizerFn fn, void *arg) {
    HGCThread *th = tls_thread;
    crit_enter(th);
    Span *s;
    uint32_t idx;
    uintptr_t base;
    if (!resolve_interior((uintptr_t)ptr, &s, &idx, &base)) {
        crit_exit(th);
        return;
    }
    uint32_t off = (uint32_t)(base - s->start);
    pthread_mutex_lock(&s->special_mu);
    Special **pp = &s->specials;
    while (*pp) {
        if ((*pp)->offset == off && (*pp)->kind == SPECIAL_FINALIZER) {
            Special *del = *pp;
            *pp = del->next;
            free(del);
            break;
        }
        pp = &(*pp)->next;
    }
    if (fn != NULL) {
        Special *sp = (Special *)calloc(1, sizeof(Special));
        require_gc_metadata(sp);
        sp->offset = off;
        sp->kind = SPECIAL_FINALIZER;
        sp->u.fin.fn = fn;
        sp->u.fin.arg = arg;
        sp->u.fin.orig_offset = (uintptr_t)ptr - base;
        sp->next = s->specials;
        s->specials = sp;
        mark_span_has_specials(s);
    }
    pthread_mutex_unlock(&s->special_mu);
    crit_exit(th);
}

uint64_t hgc_add_cleanup(void *ptr, HGCCleanupFn fn, void *arg) {
    if (!fn) {
        return 0;
    }
    HGCThread *th = tls_thread;
    crit_enter(th);
    Span *s;
    uint32_t idx;
    uintptr_t base;
    if (!resolve_interior((uintptr_t)ptr, &s, &idx, &base)) {
        crit_exit(th);
        return 0;
    }
    uint32_t off = (uint32_t)(base - s->start);
    pthread_mutex_lock(&g_gc.root_mu);
    uint64_t id = ++g_gc.next_cleanup_id;
    pthread_mutex_unlock(&g_gc.root_mu);

    Special *sp = (Special *)calloc(1, sizeof(Special));
    require_gc_metadata(sp);
    sp->offset = off;
    sp->kind = SPECIAL_CLEANUP;
    sp->u.cln.fn = fn;
    sp->u.cln.arg = arg;
    sp->u.cln.id = id;
    atomic_store_explicit(&sp->u.cln.state, 0, memory_order_relaxed);

    pthread_mutex_lock(&s->special_mu);
    sp->next = s->specials;
    s->specials = sp;
    mark_span_has_specials(s);
    pthread_mutex_unlock(&s->special_mu);
    crit_exit(th);
    return id;
}

void hgc_stop_cleanup(uint64_t cleanup_id) {
    if (cleanup_id == 0) {
        return;
    }
    HGCThread *th = tls_thread;
    crit_enter(th);
    pthread_mutex_lock(&g_gc.heap_mu);
    Span *s = g_gc.special_spans;
    pthread_mutex_unlock(&g_gc.heap_mu);
    while (s) {
        pthread_mutex_lock(&s->special_mu);
        Special **pp = &s->specials;
        while (*pp) {
            Special *cur = *pp;
            if (cur->kind == SPECIAL_CLEANUP && cur->u.cln.id == cleanup_id) {
                uint32_t expected = 0;
                atomic_compare_exchange_strong(&cur->u.cln.state, &expected, 1);
                *pp = cur->next;
                free(cur);
                pthread_mutex_unlock(&s->special_mu);
                crit_exit(th);
                return;
            }
            pp = &cur->next;
        }
        pthread_mutex_unlock(&s->special_mu);
        s = s->special_next;
    }
    pthread_mutex_lock(&g_gc.fin_mu);
    for (Special *sp = g_gc.fin_head; sp; sp = sp->ready_next) {
        if (sp->kind == SPECIAL_CLEANUP && sp->u.cln.id == cleanup_id) {
            uint32_t expected = 2;
            atomic_compare_exchange_strong(&sp->u.cln.state, &expected, 1);
        }
    }
    pthread_mutex_unlock(&g_gc.fin_mu);
    crit_exit(th);
}

HGCWeakHandle *hgc_register_weak(void *ptr) {
    if (!ptr) {
        return NULL;
    }
    HGCThread *th = tls_thread;
    uintptr_t encoded = ~(uintptr_t)ptr;

    Span *s;
    uint32_t idx;
    uintptr_t base;
    if (!resolve_interior((uintptr_t)ptr, &s, &idx, &base)) {
        /* Non-heap pointer (e.g., package global or zerobase): immortal weak handle. */
        crit_enter(th);
        pthread_mutex_lock(&g_gc.root_mu);
        for (ImmortalWeak *iw = g_gc.immortal_weaks; iw; iw = iw->next) {
            if (iw->encoded_ptr == encoded) {
                HGCWeakHandle *h = iw->handle;
                pthread_mutex_unlock(&g_gc.root_mu);
                crit_exit(th);
                return h;
            }
        }
        pthread_mutex_unlock(&g_gc.root_mu);
        crit_exit(th);

        HGCWeakHandle *fresh = (HGCWeakHandle *)hgc_alloc_atomic(th, sizeof(HGCWeakHandle));
        if (!fresh) {
            return NULL;
        }
        fresh->encoded_ptr = encoded;
        atomic_store_explicit(&fresh->live, 1, memory_order_release);

        crit_enter(th);
        pthread_mutex_lock(&g_gc.root_mu);
        for (ImmortalWeak *iw = g_gc.immortal_weaks; iw; iw = iw->next) {
            if (iw->encoded_ptr == encoded) {
                HGCWeakHandle *h = iw->handle;
                pthread_mutex_unlock(&g_gc.root_mu);
                crit_exit(th);
                return h;
            }
        }
        ImmortalWeak *iw = (ImmortalWeak *)calloc(1, sizeof(ImmortalWeak));
        require_gc_metadata(iw);
        iw->encoded_ptr = encoded;
        iw->handle = fresh;
        iw->next = g_gc.immortal_weaks;
        g_gc.immortal_weaks = iw;
        pthread_mutex_unlock(&g_gc.root_mu);
        if (__atomic_load_n(&hgc_wb_enabled, __ATOMIC_RELAXED) && th) {
            wb_buffer_ptr(th, fresh);
        }
        crit_exit(th);
        return fresh;
    }

    uint32_t off = (uint32_t)(base - s->start);
    crit_enter(th);
    pthread_mutex_lock(&s->special_mu);
    for (Special *sp = s->specials; sp; sp = sp->next) {
        if (sp->offset == off && sp->kind == SPECIAL_WEAK &&
            sp->u.weak.handle->encoded_ptr == encoded &&
            atomic_load_explicit(&sp->u.weak.handle->live, memory_order_acquire) != 0) {
            HGCWeakHandle *h = sp->u.weak.handle;
            pthread_mutex_unlock(&s->special_mu);
            crit_exit(th);
            return h;
        }
    }
    pthread_mutex_unlock(&s->special_mu);
    crit_exit(th);

    /* Allocate the weak handle from GC noscan storage (outside locks/crit_enter)
     * so dead handles are automatically reclaimed once users drop them. */
    HGCWeakHandle *fresh = (HGCWeakHandle *)hgc_alloc_atomic(th, sizeof(HGCWeakHandle));
    if (!fresh) {
        return NULL;
    }
    fresh->encoded_ptr = encoded;
    atomic_store_explicit(&fresh->live, 1, memory_order_release);

    crit_enter(th);
    pthread_mutex_lock(&s->special_mu);
    for (Special *sp = s->specials; sp; sp = sp->next) {
        if (sp->offset == off && sp->kind == SPECIAL_WEAK &&
            sp->u.weak.handle->encoded_ptr == encoded &&
            atomic_load_explicit(&sp->u.weak.handle->live, memory_order_acquire) != 0) {
            HGCWeakHandle *h = sp->u.weak.handle;
            pthread_mutex_unlock(&s->special_mu);
            crit_exit(th);
            return h;
        }
    }
    Special *sp = (Special *)calloc(1, sizeof(Special));
    require_gc_metadata(sp);
    sp->offset = off;
    sp->kind = SPECIAL_WEAK;
    sp->u.weak.handle = fresh;
    sp->next = s->specials;
    s->specials = sp;
    mark_span_has_specials(s);
    pthread_mutex_unlock(&s->special_mu);
    if (__atomic_load_n(&hgc_wb_enabled, __ATOMIC_ACQUIRE) && th) {
        wb_buffer_ptr(th, fresh);
    }
    crit_exit(th);
    return fresh;
}

void *hgc_weak_value(HGCThread *th, HGCWeakHandle *h) {
    if (!h) {
        return NULL;
    }
    if (!th) {
        th = tls_thread;
        if (!th) {
            if (!atomic_load_explicit(&h->live, memory_order_acquire)) {
                return NULL;
            }
            return (void *)(~h->encoded_ptr);
        }
    }
    /* Enter non-preemptible section BEFORE checking h->live and hgc_wb_enabled
     * so neither STW #1 (0->1 WB activation after stack scan) nor STW #2
     * (clearing h->live) can race with resurrecting the strong pointer. */
    crit_enter(th);
    if (!atomic_load_explicit(&h->live, memory_order_acquire)) {
        crit_exit(th);
        return NULL;
    }
    void *ptr = (void *)(~h->encoded_ptr);
    if (__builtin_expect(__atomic_load_n(&hgc_wb_enabled, __ATOMIC_ACQUIRE) != 0, 0)) {
        wb_buffer_ptr(th, ptr);
    }
    crit_exit(th);
    return ptr;
}

/* --------------------------------------------------------------------------
 * Async Finalizer & Cleanup Worker Thread
 * -------------------------------------------------------------------------- */

static void enqueue_ready_special_locked(Special *sp) {
    sp->ready_next = NULL;
    if (!g_gc.fin_tail) {
        g_gc.fin_head = g_gc.fin_tail = sp;
    } else {
        g_gc.fin_tail->ready_next = sp;
        g_gc.fin_tail = sp;
    }
}

static void *finalizer_worker_main(void *unused) {
    (void)unused;
    int stack_anchor = 0;
    HGCThread *th = hgc_register_thread(&stack_anchor);

    for (;;) {
        pthread_mutex_lock(&g_gc.fin_mu);
        while (!g_gc.fin_head && !atomic_load_explicit(&g_gc.gc_shutdown, memory_order_acquire)) {
            th->gc_crit_depth++;
            atomic_signal_fence(memory_order_seq_cst);
            atomic_store_explicit(&th->state, TH_BLOCKING, memory_order_release);
            pthread_mutex_lock(&g_gc.stw_mu);
            pthread_cond_signal(&g_gc.stw_ack_cond);
            pthread_mutex_unlock(&g_gc.stw_mu);
            th->sig_pending_stop = 0;
            th->gc_crit_depth--;

            pthread_cond_wait(&g_gc.fin_cond, &g_gc.fin_mu);

            pthread_mutex_unlock(&g_gc.fin_mu);
            th->gc_crit_depth++;
            atomic_signal_fence(memory_order_seq_cst);
            pthread_mutex_lock(&g_gc.stw_mu);
            for (;;) {
                int st = atomic_load_explicit(&th->state, memory_order_acquire);
                if (st == TH_BLOCKING_SCANNING) {
                    pthread_cond_wait(&g_gc.stw_cond, &g_gc.stw_mu);
                    continue;
                }
                if (atomic_load_explicit(&g_gc.stw_requested, memory_order_acquire) != 0) {
                    atomic_store_explicit(&th->state, TH_STOPPED, memory_order_release);
                    pthread_cond_signal(&g_gc.stw_ack_cond);
                    pthread_cond_wait(&g_gc.stw_cond, &g_gc.stw_mu);
                    continue;
                }
                if (atomic_compare_exchange_strong_explicit(&th->state, &st, TH_RUNNING,
                                                            memory_order_acq_rel, memory_order_acquire)) {
                    break;
                }
            }
            pthread_mutex_unlock(&g_gc.stw_mu);
            th->sig_pending_stop = 0;
            th->gc_crit_depth--;
            pthread_mutex_lock(&g_gc.fin_mu);
        }
        if (!g_gc.fin_head && atomic_load_explicit(&g_gc.gc_shutdown, memory_order_acquire)) {
            pthread_mutex_unlock(&g_gc.fin_mu);
            break;
        }
        Special *sp = g_gc.fin_head;
        g_gc.fin_head = sp->ready_next;
        if (!g_gc.fin_head) {
            g_gc.fin_tail = NULL;
        }
        sp->ready_next = NULL;
        g_gc.fin_running++;
        pthread_mutex_unlock(&g_gc.fin_mu);

        if (sp->kind == SPECIAL_FINALIZER) {
            void *volatile obj = sp->ready_obj;
            void *volatile arg = sp->u.fin.arg;
            sp->u.fin.fn(obj, arg);
            obj = NULL;
            arg = NULL;
            sp->ready_obj = NULL;
            sp->u.fin.arg = NULL;
        } else if (sp->kind == SPECIAL_CLEANUP) {
            uint32_t expected = 2;
            if (atomic_compare_exchange_strong(&sp->u.cln.state, &expected, 3)) {
                void *volatile arg = sp->u.cln.arg;
                sp->u.cln.fn(arg);
                arg = NULL;
            }
            sp->u.cln.arg = NULL;
        }
        free(sp);
        sp = NULL;

        pthread_mutex_lock(&g_gc.fin_mu);
        g_gc.fin_running--;
        if (!g_gc.fin_head && g_gc.fin_running == 0) {
            pthread_cond_broadcast(&g_gc.fin_drained_cond);
        }
        pthread_mutex_unlock(&g_gc.fin_mu);
    }

    hgc_unregister_thread(th);
    return NULL;
}

static void *drain_fin_blocking_cb(void *unused) {
    (void)unused;
    pthread_mutex_lock(&g_gc.fin_mu);
    while (g_gc.fin_head || g_gc.fin_running > 0) {
        pthread_cond_wait(&g_gc.fin_drained_cond, &g_gc.fin_mu);
    }
    pthread_mutex_unlock(&g_gc.fin_mu);
    return NULL;
}

void hgc_drain_finalizers(void) {
    HGCThread *th = tls_thread;
    if (th) {
        hgc_do_blocking(th, drain_fin_blocking_cb, NULL);
    } else {
        drain_fin_blocking_cb(NULL);
    }
}

/* --------------------------------------------------------------------------
 * Parallel Background Mark Workers
 * -------------------------------------------------------------------------- */

static void *mark_worker_main(void *unused) {
    (void)unused;
    WorkBuf *local_gcw = NULL;

    for (;;) {
        pthread_mutex_lock(&g_gc.work_mu);
        while (((!g_gc.work_full && !g_gc.work_large) ||
                atomic_load_explicit(&g_gc.in_stw, memory_order_acquire) ||
                atomic_load_explicit(&g_gc.stw_requested, memory_order_acquire)) &&
               !atomic_load_explicit(&g_gc.gc_shutdown, memory_order_acquire)) {
            pthread_cond_wait(&g_gc.work_cond, &g_gc.work_mu);
        }
        if (atomic_load_explicit(&g_gc.gc_shutdown, memory_order_acquire) &&
            ((!g_gc.work_full && !g_gc.work_large) ||
             atomic_load_explicit(&g_gc.in_stw, memory_order_acquire) ||
             atomic_load_explicit(&g_gc.stw_requested, memory_order_acquire))) {
            pthread_mutex_unlock(&g_gc.work_mu);
            break;
        }
        WorkBuf *wb = NULL;
        bool from_large = false;
        if (g_gc.work_large) {
            wb = g_gc.work_large;
            g_gc.work_large = wb->next;
            wb->next = NULL;
            from_large = true;
        } else {
            wb = g_gc.work_full;
            g_gc.work_full = wb->next;
            wb->next = NULL;
            atomic_fetch_sub_explicit(&g_gc.work_full_count, 1u, memory_order_relaxed);
        }
        g_gc.active_markers++;
        pthread_mutex_unlock(&g_gc.work_mu);

        for (;;) {
            uint64_t t_bg_start = now_ns();
            uint64_t t_bg_cpu_start = thread_cpu_ns();
            uint64_t local_marked = 0;
            uint64_t local_scanned = 0;
            uint32_t scanned_objs = 0;
            bool stop_early = false;
            for (;;) {
                while (wb->n > 0) {
                    if ((from_large || (scanned_objs & 63u) == 0) &&
                        __builtin_expect(atomic_load_explicit(&g_gc.stw_requested, memory_order_relaxed) != 0, 0)) {
                        stop_early = true;
                        break;
                    }
                    void *obj = wb->objs[--wb->n];
                    scan_object_cnt(&local_gcw, obj, &local_marked, &local_scanned, true);
                    scanned_objs++;
                    /* Flush scan credit promptly after each large-object chunk or 4 KiB
                     * of small-object scan work (mirroring Go's gcCreditSlack) so
                     * assisting mutators steal background credit immediately. */
                    if ((from_large || local_scanned >= 4096u) && local_scanned > 0) {
                        if (local_marked > 0) {
                            atomic_fetch_add_explicit(&g_gc.marked_bytes, local_marked, memory_order_release);
                            atomic_fetch_add_explicit(&g_gc.bg_marked_bytes, local_marked, memory_order_relaxed);
                            local_marked = 0;
                        }
                        atomic_fetch_add_explicit(&g_gc.scanned_bytes, local_scanned, memory_order_release);
                        atomic_fetch_add_explicit(&g_gc.bg_scanned_bytes, local_scanned, memory_order_relaxed);
                        atomic_fetch_add_explicit(&g_gc.bg_scan_credit, (int64_t)local_scanned, memory_order_relaxed);
                        local_scanned = 0;
                    }
                }
                if (stop_early ||
                    atomic_load_explicit(&g_gc.stw_requested, memory_order_relaxed) != 0 ||
                    atomic_load_explicit(&g_gc.in_stw, memory_order_relaxed) != 0) {
                    break;
                }
                from_large = false;
                if (local_gcw && local_gcw->n > 0) {
                    if (local_marked > 0) {
                        atomic_fetch_add_explicit(&g_gc.marked_bytes, local_marked, memory_order_release);
                        atomic_fetch_add_explicit(&g_gc.bg_marked_bytes, local_marked, memory_order_relaxed);
                        local_marked = 0;
                    }
                    if (local_scanned > 0) {
                        atomic_fetch_add_explicit(&g_gc.scanned_bytes, local_scanned, memory_order_release);
                        atomic_fetch_add_explicit(&g_gc.bg_scanned_bytes, local_scanned, memory_order_relaxed);
                        atomic_fetch_add_explicit(&g_gc.bg_scan_credit, (int64_t)local_scanned, memory_order_relaxed);
                        local_scanned = 0;
                    }
                    /* If global queue is empty and peers may be sleeping, share half of local_gcw. */
                    if (g_gc.mark_workers_n > 1 && local_gcw->n >= 32u &&
                        atomic_load_explicit(&g_gc.work_full_count, memory_order_relaxed) == 0) {
                        uint32_t keep = local_gcw->n >> 1;
                        uint32_t share = local_gcw->n - keep;
                        memcpy(wb->objs, local_gcw->objs + share, (size_t)keep * sizeof(void *));
                        wb->n = keep;
                        local_gcw->n = share;
                        WorkBuf *pub = local_gcw;
                        local_gcw = NULL;
                        put_full_workbuf(pub);
                        continue;
                    }
                    /* Otherwise swap locally with ZERO work_mu locks! */
                    WorkBuf *tmp = wb;
                    wb = local_gcw;
                    local_gcw = tmp;
                    continue;
                }
                break;
            }
            if (local_marked > 0) {
                atomic_fetch_add_explicit(&g_gc.marked_bytes, local_marked, memory_order_release);
                atomic_fetch_add_explicit(&g_gc.bg_marked_bytes, local_marked, memory_order_relaxed);
            }
            if (local_scanned > 0) {
                atomic_fetch_add_explicit(&g_gc.scanned_bytes, local_scanned, memory_order_release);
                atomic_fetch_add_explicit(&g_gc.bg_scanned_bytes, local_scanned, memory_order_relaxed);
                atomic_fetch_add_explicit(&g_gc.bg_scan_credit, (int64_t)local_scanned, memory_order_relaxed);
            }
            atomic_fetch_add_explicit(&g_gc.bg_mark_wall_ns, now_ns() - t_bg_start, memory_order_relaxed);
            uint64_t t_bg_cpu_end = thread_cpu_ns();
            if (t_bg_cpu_end > t_bg_cpu_start) {
                atomic_fetch_add_explicit(&g_gc.bg_mark_cpu_ns, t_bg_cpu_end - t_bg_cpu_start, memory_order_relaxed);
            }

            pthread_mutex_lock(&g_gc.work_mu);
            bool pushed_full = false;
            if (wb->n > 0) {
                if (from_large) {
                    wb->next = g_gc.work_large;
                    g_gc.work_large = wb;
                } else {
                    wb->next = g_gc.work_full;
                    g_gc.work_full = wb;
                    atomic_fetch_add_explicit(&g_gc.work_full_count, 1u, memory_order_relaxed);
                }
                pushed_full = true;
            } else {
                wb->next = g_gc.work_empty;
                g_gc.work_empty = wb;
                g_gc.work_empty_count++;
            }
            if (local_gcw) {
                if (local_gcw->n > 0) {
                    local_gcw->next = g_gc.work_full;
                    g_gc.work_full = local_gcw;
                    atomic_fetch_add_explicit(&g_gc.work_full_count, 1u, memory_order_relaxed);
                    pushed_full = true;
                } else {
                    local_gcw->next = g_gc.work_empty;
                    g_gc.work_empty = local_gcw;
                    g_gc.work_empty_count++;
                }
                local_gcw = NULL;
            }
            if (pushed_full && !atomic_load_explicit(&g_gc.in_stw, memory_order_acquire) &&
                !atomic_load_explicit(&g_gc.stw_requested, memory_order_acquire)) {
                pthread_cond_signal(&g_gc.work_cond);
            }
            if (!atomic_load_explicit(&g_gc.in_stw, memory_order_acquire) &&
                !atomic_load_explicit(&g_gc.stw_requested, memory_order_acquire) &&
                (g_gc.work_large != NULL || g_gc.work_full != NULL)) {
                /* Stay active and grab the next WorkBuf in the same lock acquisition! */
                if (g_gc.work_large) {
                    wb = g_gc.work_large;
                    g_gc.work_large = wb->next;
                    wb->next = NULL;
                    from_large = true;
                } else {
                    wb = g_gc.work_full;
                    g_gc.work_full = wb->next;
                    wb->next = NULL;
                    atomic_fetch_sub_explicit(&g_gc.work_full_count, 1u, memory_order_relaxed);
                    from_large = false;
                }
                pthread_mutex_unlock(&g_gc.work_mu);
                continue;
            }
            g_gc.active_markers--;
            if (g_gc.active_markers == 0 &&
                ((!g_gc.work_full && !g_gc.work_large) ||
                 atomic_load_explicit(&g_gc.in_stw, memory_order_acquire) ||
                 atomic_load_explicit(&g_gc.stw_requested, memory_order_acquire))) {
                pthread_cond_broadcast(&g_gc.work_done_cond);
            }
            pthread_mutex_unlock(&g_gc.work_mu);
            break;
        }
    }
    return NULL;
}

static void wait_mark_workers_idle(void) {
    pthread_mutex_lock(&g_gc.work_mu);
    while (g_gc.work_full || g_gc.work_large || g_gc.active_markers > 0) {
        pthread_cond_wait(&g_gc.work_done_cond, &g_gc.work_mu);
    }
    pthread_mutex_unlock(&g_gc.work_mu);
}

static void wait_active_markers_zero(void) {
    pthread_mutex_lock(&g_gc.work_mu);
    while (g_gc.active_markers > 0) {
        pthread_cond_wait(&g_gc.work_done_cond, &g_gc.work_mu);
    }
    pthread_mutex_unlock(&g_gc.work_mu);
}

static void drain_work_serial(WorkBuf **gcw) {
    for (;;) {
        while (*gcw && (*gcw)->n > 0) {
            void *obj = (*gcw)->objs[--(*gcw)->n];
            scan_object(gcw, obj);
        }
        pthread_mutex_lock(&g_gc.work_mu);
        WorkBuf *wb = g_gc.work_large;
        if (wb) {
            g_gc.work_large = wb->next;
            wb->next = NULL;
        } else {
            wb = g_gc.work_full;
            if (wb) {
                g_gc.work_full = wb->next;
                wb->next = NULL;
                atomic_fetch_sub_explicit(&g_gc.work_full_count, 1u, memory_order_relaxed);
            }
        }
        pthread_mutex_unlock(&g_gc.work_mu);
        if (!wb) {
            break;
        }
        while (wb->n > 0) {
            void *obj = wb->objs[--wb->n];
            scan_object(gcw, obj);
        }
        put_empty_workbuf(wb);
    }
    if (*gcw) {
        put_empty_workbuf(*gcw);
        *gcw = NULL;
    }
}

/* --------------------------------------------------------------------------
 * STW Stop / Start (Cooperative Fast Path + Async SIGURG Fallback!)
 * -------------------------------------------------------------------------- */

static inline int hgc_send_signal(HGCThread *th, int sig) {
#if defined(__APPLE__)
    return __pthread_kill(th->mach_port, sig);
#elif defined(__linux__)
    return (int)syscall(SYS_tgkill, getpid(), th->os_tid, sig);
#else
    return pthread_kill(th->pthread_id, sig);
#endif
}

static void stop_the_world(void) {
    pthread_mutex_lock(&g_gc.stw_mu);
    atomic_store_explicit(&g_gc.stw_requested, 1, memory_order_seq_cst);
    update_fast_flags();
    pthread_mutex_unlock(&g_gc.stw_mu);

    uint64_t t_start = now_ns();
    uint64_t last_sig_ns = 0;
    uint64_t grace_ns = g_gc.preempt_grace_ns ? g_gc.preempt_grace_ns : 100000ULL;

    for (;;) {
        bool all_stopped = true;
        uint64_t ack_before = atomic_load_explicit(&g_gc.stw_ack_seq, memory_order_acquire);
        uint64_t now = now_ns();
        /* Give cooperative mutators grace_ns (default 100 us) to self-park with
         * zero signal overhead; uncooperative C/syscall threads then receive
         * async SIGURG preemption so STW pauses stay tightly bounded. */
        bool send_signals = (now - t_start >= grace_ns) && (now - last_sig_ns >= 200000ULL);
        bool sent_any = false;

        pthread_mutex_lock(&g_gc.thread_mu);
        for (HGCThread *th = g_gc.threads; th; th = th->next) {
            int st = atomic_load_explicit(&th->state, memory_order_seq_cst);
            if (st == TH_RUNNING) {
                all_stopped = false;
                if (send_signals) {
                    atomic_store_explicit(&th->gc_sig_pending, 1, memory_order_release);
                    if (hgc_send_signal(th, SIG_HGC_SUSPEND) == 0) {
                        atomic_fetch_add_explicit(&g_gc.sig_preemptions, 1, memory_order_relaxed);
                    } else {
                        atomic_store_explicit(&th->gc_sig_pending, 0, memory_order_release);
                    }
                    sent_any = true;
                }
            } else if (st == TH_SIG_STOPPED &&
                       atomic_load_explicit(&th->sig_stopped_ready, memory_order_acquire) == 0) {
                /* Signal handler entered, wait for it to finish spilling ucontext */
                all_stopped = false;
            }
        }
        pthread_mutex_unlock(&g_gc.thread_mu);

        if (sent_any) {
            last_sig_ns = now;
        }
        if (all_stopped) {
            atomic_store_explicit(&g_gc.in_stw, 1, memory_order_release);
            return;
        }
        /* Yield while within the cooperative grace window or right after sending
         * SIGURG; then sleep in short monotonic nanosleep slices (25 us). Avoid
         * pthread_cond_timedwait here: signal-stopped threads cannot call
         * pthread_cond_signal, and Darwin coalesces un-signaled CLOCK_REALTIME
         * timedwaits to ~10 ms under load. */
        uint64_t spin_limit = grace_ns < 200000ULL ? grace_ns : 200000ULL;
        if (now - t_start < spin_limit ||
            sent_any ||
            (last_sig_ns != 0 && now - last_sig_ns < 50000ULL)) {
            sched_yield();
        } else if (atomic_load_explicit(&g_gc.stw_ack_seq, memory_order_acquire) == ack_before) {
            struct timespec ts = {0, 25000}; /* 25 us */
            nanosleep(&ts, NULL);
        }
    }
}

static void start_the_world(void) {
    atomic_store_explicit(&g_gc.in_stw, 0, memory_order_release);
    pthread_mutex_lock(&g_gc.stw_mu);
    atomic_store_explicit(&g_gc.stw_requested, 0, memory_order_release);
    update_fast_flags();
    pthread_cond_broadcast(&g_gc.stw_cond);
    pthread_mutex_unlock(&g_gc.stw_mu);

    /* Wake any threads suspended via SIGURG (at most one wakeup SIGURG per
     * stopped thread unless still stopped after a brief retry window, avoiding
     * spurious SIGURG leaks into os/signal). */
    uint64_t last_wake_ns = 0;
    for (;;) {
        bool any_sig_stopped = false;
        uint64_t now = now_ns();
        bool retry_wake = (last_wake_ns != 0) && (now - last_wake_ns >= 200000ULL);
        bool sent_any = false;
        pthread_mutex_lock(&g_gc.thread_mu);
        for (HGCThread *th = g_gc.threads; th; th = th->next) {
            if (atomic_load_explicit(&th->state, memory_order_acquire) == TH_SIG_STOPPED) {
                any_sig_stopped = true;
                if (!atomic_load_explicit(&th->sig_resume_sent, memory_order_relaxed) || retry_wake) {
                    atomic_store_explicit(&th->sig_resume_sent, 1, memory_order_relaxed);
                    atomic_store_explicit(&th->gc_sig_pending, 1, memory_order_release);
                    if (hgc_send_signal(th, SIG_HGC_SUSPEND) != 0) {
                        atomic_store_explicit(&th->gc_sig_pending, 0, memory_order_release);
                    }
                    atomic_store_explicit(&th->sig_resume_sent, 2, memory_order_release);
                    sent_any = true;
                }
            }
        }
        pthread_mutex_unlock(&g_gc.thread_mu);
        if (sent_any) {
            last_wake_ns = now;
        }
        if (!any_sig_stopped) {
            return;
        }
        sched_yield();
    }
}

static void record_pause_slot(uint64_t *arr, uint64_t *cnt, uint64_t *max_ns, uint64_t ns) {
    uint64_t c = *cnt;
    if (arr) {
        arr[c < MAX_PAUSES ? c : (c % MAX_PAUSES)] = ns;
    }
    *cnt = c + 1;
    if (ns > *max_ns) {
        *max_ns = ns;
    }
}

static void record_cycle_pauses(uint64_t stw1_ns, uint64_t stw2_ns) {
    pthread_mutex_lock(&g_gc.pause_mu);
    uint64_t *hist = g_gc.pause_hist;
    uint64_t *pauses = hist ? hist : NULL;
    uint64_t *stw1_pauses = hist ? (hist + MAX_PAUSES) : NULL;
    uint64_t *stw2_pauses = hist ? (hist + 2u * MAX_PAUSES) : NULL;
    uint64_t *cycle_pauses = hist ? (hist + 3u * MAX_PAUSES) : NULL;
    record_pause_slot(pauses, &g_gc.pause_count, &g_gc.pause_max_ns, stw1_ns);
    record_pause_slot(pauses, &g_gc.pause_count, &g_gc.pause_max_ns, stw2_ns);
    g_gc.pause_total_ns += stw1_ns + stw2_ns;

    record_pause_slot(stw1_pauses, &g_gc.stw1_count, &g_gc.stw1_max_ns, stw1_ns);
    record_pause_slot(stw2_pauses, &g_gc.stw2_count, &g_gc.stw2_max_ns, stw2_ns);
    record_pause_slot(cycle_pauses, &g_gc.cycle_count, &g_gc.cycle_max_ns, stw1_ns + stw2_ns);
    pthread_mutex_unlock(&g_gc.pause_mu);
}

static void scan_c_and_runtime_roots(WorkBuf **gcw, bool in_stw) {
#if defined(__APPLE__)
    (void)in_stw;
    scan_process_dynamic_roots(gcw);
#elif defined(__linux__)
    if (!in_stw) {
        scan_process_dynamic_roots(gcw);
    }
#else
    (void)in_stw;
#endif

    pthread_mutex_lock(&g_gc.root_mu);
#if defined(__linux__)
    if (in_stw) {
        for (StaticRoot *r = g_gc.main_exe_roots; r; r = r->next) {
            scan_memory_range(gcw, r->start, r->end);
        }
    }
#endif
    for (StaticRoot *r = g_gc.static_roots; r; r = r->next) {
        scan_memory_range(gcw, r->start, r->end);
    }
    size_t hdr = (sizeof(AllocRootNode) + 15u) & ~(size_t)15u;
    for (AllocRootNode *n = g_gc.alloc_roots; n; n = n->next) {
        uintptr_t p = (uintptr_t)n + hdr;
        scan_memory_range(gcw, p, p + n->size);
    }
    for (PinEntry *pe = g_gc.pins; pe; pe = pe->next) {
        shade_addr(gcw, (uintptr_t)pe->ptr);
    }
    for (ImmortalWeak *iw = g_gc.immortal_weaks; iw; iw = iw->next) {
        shade_addr(gcw, (uintptr_t)iw->handle);
    }
    pthread_mutex_unlock(&g_gc.root_mu);

    pthread_mutex_lock(&g_gc.fin_mu);
    for (Special *sp = g_gc.fin_head; sp; sp = sp->ready_next) {
        if (sp->ready_obj) {
            shade_addr(gcw, (uintptr_t)sp->ready_obj);
        }
        if (sp->kind == SPECIAL_FINALIZER && sp->u.fin.arg) {
            shade_addr(gcw, (uintptr_t)sp->u.fin.arg);
        } else if (sp->kind == SPECIAL_CLEANUP && sp->u.cln.arg) {
            shade_addr(gcw, (uintptr_t)sp->u.cln.arg);
        }
    }
    pthread_mutex_unlock(&g_gc.fin_mu);

    pthread_mutex_lock(&g_gc.heap_mu);
    Span *s = g_gc.special_spans;
    pthread_mutex_unlock(&g_gc.heap_mu);
    while (s) {
        if (__atomic_load_n(&s->state, __ATOMIC_ACQUIRE) == SPAN_INUSE &&
            atomic_load_explicit(&s->has_specials, memory_order_acquire)) {
            pthread_mutex_lock(&s->special_mu);
            for (Special *sp = s->specials; sp; sp = sp->next) {
                if (sp->kind == SPECIAL_FINALIZER && sp->u.fin.arg) {
                    shade_addr(gcw, (uintptr_t)sp->u.fin.arg);
                } else if (sp->kind == SPECIAL_CLEANUP && sp->u.cln.arg) {
                    shade_addr(gcw, (uintptr_t)sp->u.cln.arg);
                } else if (sp->kind == SPECIAL_WEAK && sp->u.weak.handle) {
                    shade_addr(gcw, (uintptr_t)sp->u.weak.handle);
                }
            }
            pthread_mutex_unlock(&s->special_mu);
        }
        s = s->special_next;
    }
}

/* --------------------------------------------------------------------------
 * Free-Span Scavenger & Pacer Memory Accounting
 * -------------------------------------------------------------------------- */

static void scavenge_free_spans(uint64_t headroom, uint32_t min_age) {
    uint32_t cur_gc = atomic_load_explicit(&g_gc.num_gc, memory_order_relaxed);
    size_t os_ps = hgc_os_page_size();
    pthread_mutex_lock(&g_gc.heap_mu);
    uint64_t total_unscav = g_gc.free_unscavenged_bytes;
    uint64_t total_releasable = 0;
    for (uint32_t b = 0; b < 16u; b++) {
        for (Span *fs = g_gc.free_spans[b].tail; fs; fs = fs->prev) {
            if (min_age > 0 && (uint32_t)(cur_gc - fs->free_gen) < min_age) {
                break;
            }
            total_releasable += span_os_scavenge_range(fs->start, fs->npages, os_ps, NULL, NULL);
        }
    }
    pthread_mutex_unlock(&g_gc.heap_mu);
    if (total_unscav <= headroom || total_releasable == 0) {
        return;
    }
    uint64_t to_release = total_unscav - headroom;
    if (to_release > total_releasable) {
        to_release = total_releasable;
    }
    static const uint32_t order[16] = {0, 15, 14, 13, 12, 11, 10, 9, 8, 7, 6, 5, 4, 3, 2, 1};
    for (int oi = 0; oi < 16 && to_release > 0; oi++) {
        uint32_t b = order[oi];
        if (b != 0 && (size_t)b * PAGE_SIZE < os_ps) {
            continue;
        }
        while (to_release > 0) {
            Span *batch[64];
            uint64_t batch_released[64];
            int nbatch = 0;
            uint64_t batch_goal = to_release;
            pthread_mutex_lock(&g_gc.heap_mu);
            Span *fs = g_gc.free_spans[b].tail;
            while (fs && nbatch < 64 && batch_goal > 0) {
                Span *prev = fs->prev;
                if (min_age > 0 && (uint32_t)(cur_gc - fs->free_gen) < min_age) {
                    break;
                }
                uint64_t rel = span_os_scavenge_range(fs->start, fs->npages, os_ps, NULL, NULL);
                if (rel == 0) {
                    fs = prev;
                    continue;
                }
                span_list_remove(&g_gc.free_spans[b], fs);
                batch[nbatch] = fs;
                batch_released[nbatch] = 0;
                nbatch++;
                batch_goal = (rel >= batch_goal) ? 0 : (batch_goal - rel);
                fs = prev;
            }
            pthread_mutex_unlock(&g_gc.heap_mu);
            if (nbatch == 0) {
                break;
            }
            bool any_failed = false;
            for (int bi = 0; bi < nbatch; bi++) {
                Span *cand = batch[bi];
                uintptr_t lo = 0, hi = 0;
                uint64_t rel = span_os_scavenge_range(cand->start, cand->npages, os_ps, &lo, &hi);
                if (rel == 0) {
                    any_failed = true;
                    continue;
                }
                bool ok = false;
#if defined(__APPLE__)
#if defined(MADV_FREE_REUSABLE)
                if (madvise((void *)lo, hi - lo, MADV_FREE_REUSABLE) == 0 ||
                    madvise((void *)lo, hi - lo, MADV_FREE) == 0) {
                    ok = true;
                }
#else
                if (madvise((void *)lo, hi - lo, MADV_FREE) == 0) {
                    ok = true;
                }
#endif
#elif defined(__linux__)
                if (madvise((void *)lo, hi - lo, MADV_DONTNEED) == 0) {
                    ok = true;
                }
#endif
                if (ok) {
                    batch_released[bi] = rel;
                    to_release = (rel >= to_release) ? 0 : (to_release - rel);
                    atomic_fetch_add_explicit(&g_gc.scavenged_bytes, rel, memory_order_relaxed);
                } else {
                    any_failed = true;
                }
            }
            pthread_mutex_lock(&g_gc.heap_mu);
            for (int bi = 0; bi < nbatch; bi++) {
                Span *cand = batch[bi];
                uint64_t rel = batch_released[bi];
                if (rel > 0) {
                    cand->scavenged = 1;
                    cand->scavenged_bytes = rel;
                    g_gc.free_unscavenged_bytes =
                        (g_gc.free_unscavenged_bytes >= rel) ? (g_gc.free_unscavenged_bytes - rel) : 0;
                    span_list_push_back(&g_gc.scavenged_spans[b], cand);
                } else {
                    cand->scavenged = 0;
                    cand->scavenged_bytes = 0;
                    span_list_push_front(&g_gc.free_spans[b], cand);
                }
            }
            pthread_mutex_unlock(&g_gc.heap_mu);
            if (any_failed) {
                break;
            }
        }
    }
}

static void refresh_pacer_memory_accounting(uint64_t live_override) {
    pthread_mutex_lock(&g_gc.heap_mu);
    uint64_t inuse = g_gc.heap_inuse_bytes;
    uint64_t free_unscav = g_gc.free_unscavenged_bytes;
    pthread_mutex_unlock(&g_gc.heap_mu);

    uint64_t heap_alloc = live_override > 0 ? live_override : inuse;
    if (inuse < heap_alloc) {
        inuse = heap_alloc;
    }
    uint64_t mapped_ready = inuse + free_unscav;

    pthread_mutex_lock(&g_gc.pacer_mu);
    g_gc.pacer.heap_alloc = heap_alloc;
    g_gc.pacer.heap_free = free_unscav;
    g_gc.pacer.mapped_ready = mapped_ready;
    hgc_pacer_commit(&g_gc.pacer, true);
    publish_pacer_targets_locked();
    pthread_mutex_unlock(&g_gc.pacer_mu);
}

/* --------------------------------------------------------------------------
 * Full Concurrent GC Cycle (Unified STOPWORLD_BEGIN -> STARTWORLD_END Timing)
 * -------------------------------------------------------------------------- */

static void run_gc_cycle(bool force_scavenge_all, uint64_t pending_scavenge_keep) {
    /* 0. Ensure previous cycle's background sweep is complete and WorkBuf pool is warm */
    uint64_t t_pre_sweep = now_ns();
    sweep_all_remaining();
    uint64_t pre_sweep_ns = now_ns() - t_pre_sweep;
    g_gc.pre_stw_sweep_total_ns += pre_sweep_ns;
    if (pre_sweep_ns > g_gc.pre_stw_sweep_max_ns) {
        g_gc.pre_stw_sweep_max_ns = pre_sweep_ns;
    }
    prewarm_workbufs(32);

    WorkBuf *gcw = NULL;
    uint64_t epoch = atomic_fetch_add_explicit(&g_gc.mark_epoch, 1, memory_order_acq_rel) + 1;
    uint64_t prev_live = atomic_load_explicit(&g_gc.live_bytes, memory_order_relaxed);
    uint64_t prev_scan = atomic_load_explicit(&g_gc.last_scan_bytes, memory_order_relaxed);
    uint64_t est_scan = prev_scan;
    if (est_scan == 0) {
        est_scan = (prev_live > (g_gc.cfg.min_heap_bytes / 2u))
                       ? (prev_live / 2u)
                       : (g_gc.cfg.min_heap_bytes / 4u);
    }
    if (est_scan < 65536u) {
        est_scan = 65536u;
    }
    atomic_store_explicit(&g_gc.est_scan_bytes, est_scan, memory_order_relaxed);
    atomic_store_explicit(&g_gc.marked_bytes, 0, memory_order_relaxed);
    atomic_store_explicit(&g_gc.scanned_bytes, 0, memory_order_relaxed);
    atomic_store_explicit(&g_gc.stack_scanned_bytes, 0, memory_order_relaxed);
    atomic_store_explicit(&g_gc.black_alloc_bytes, 0, memory_order_relaxed);
    atomic_store_explicit(&g_gc.alloc_during_mark, 0, memory_order_relaxed);
    atomic_store_explicit(&g_gc.bg_scan_credit, 0, memory_order_relaxed);
    uint64_t cycle_assist_wall_start = atomic_load_explicit(&g_gc.assist_wall_ns, memory_order_relaxed);
    g_gc.live_at_mark_start_sum += prev_live;

    /* ===== STW #1: Mark Setup + Active Stack Root Shading (ZERO libc malloc/free!) ===== */
    uint64_t t_stw1 = now_ns();
    stop_the_world();
    uint64_t t_stw1_stopped = now_ns();

    /* Shade stack roots of active threads already halted in STW #1 (pushing
     * root objects into WorkBufs without tracing) so large pointer graphs held
     * by non-allocating loops are traced concurrently in parallel rather than
     * serially inside STW #2. TH_BLOCKING threads stay deferred to concurrent
     * mark below. */
    uint64_t stw1_max_stack_scan = 0;
    pthread_mutex_lock(&g_gc.thread_mu);
    for (HGCThread *th = g_gc.threads; th; th = th->next) {
        int st = atomic_load_explicit(&th->state, memory_order_acquire);
        if (th->saved_sp != 0 && th->stack_high > th->saved_sp) {
            stw1_max_stack_scan += (uint64_t)(th->stack_high - th->saved_sp);
        } else {
            stw1_max_stack_scan += 8192u;
        }
        if (st == TH_STOPPED || st == TH_SIG_STOPPED) {
            scan_thread_stack(&gcw, th);
            atomic_store_explicit(&th->stack_scanned_epoch, epoch, memory_order_release);
        }
    }
    pthread_mutex_unlock(&g_gc.thread_mu);
    uint64_t t_stw1_scanned = now_ns();

    /* Initialize Go-ported pacer cycle state and publish immutable snapshot BEFORE
     * releasing gc_phase = GC_MARK so mutators observe consistent parameters lock-free. */
    uint64_t since_stw1 = atomic_load_explicit(&g_gc.bytes_since_gc, memory_order_relaxed);
    uint64_t scan_since_stw1 = atomic_load_explicit(&g_gc.scannable_bytes_since_gc, memory_order_relaxed);
    pthread_mutex_lock(&g_gc.pacer_mu);
    g_gc.pacer.heap_live = g_gc.pacer.heap_marked + since_stw1;
    g_gc.pacer.heap_scan = g_gc.pacer.last_heap_scan + scan_since_stw1;
    g_gc.pacer.max_stack_scan = stw1_max_stack_scan;
    hgc_pacer_start_cycle(&g_gc.pacer, (int64_t)t_stw1_scanned, g_gc.pacer_procs);
    g_gc.pacer_cycle_heap_marked = g_gc.pacer.heap_marked;
    g_gc.pacer_cycle_triggered = g_gc.pacer.triggered;
    g_gc.pacer_cycle_scan_expected =
        g_gc.pacer.last_heap_scan + g_gc.pacer.last_stack_scan + g_gc.pacer.globals_scan;
    g_gc.pacer_cycle_max_stack_scan = g_gc.pacer.max_stack_scan;
    g_gc.pacer_cycle_globals_scan = g_gc.pacer.globals_scan;
    g_gc.pacer_cycle_heap_scan_start = g_gc.pacer.heap_scan;
    publish_pacer_cycle_goal_locked(g_gc.pacer.gc_percent, hgc_pacer_heap_goal(&g_gc.pacer));
    pthread_mutex_unlock(&g_gc.pacer_mu);

    atomic_store_explicit(&g_gc.gc_phase, GC_MARK, memory_order_release);
    atomic_store_explicit(&g_gc.alloc_black, 1, memory_order_release);
    __atomic_store_n(&hgc_wb_enabled, 1, __ATOMIC_RELEASE);
    atomic_store_explicit(&g_gc.stack_scan_epoch, epoch, memory_order_release);

    start_the_world();
    uint64_t stw1_ns = now_ns() - t_stw1;
    uint64_t stw1_stop_ns = t_stw1_stopped - t_stw1;
    uint64_t stw1_scan_ns = t_stw1_scanned - t_stw1_stopped;
    if (stw1_stop_ns > g_gc.stw1_stop_max_ns) g_gc.stw1_stop_max_ns = stw1_stop_ns;
    if (stw1_scan_ns > g_gc.stw1_scan_max_ns) g_gc.stw1_scan_max_ns = stw1_scan_ns;

    /* ===== CONCURRENT MARK PHASE ===== */
    uint64_t t_conc = now_ns();
    gcw_flush(&gcw);
    pthread_mutex_lock(&g_gc.work_mu);
    if (g_gc.work_full || g_gc.work_large) {
        pthread_cond_broadcast(&g_gc.work_cond);
    }
    pthread_mutex_unlock(&g_gc.work_mu);

    scan_c_and_runtime_roots(&gcw, false);
    /* Scan TH_BLOCKING threads without holding thread_mu across stack scan or
     * stw_mu (preserves strict global lock order: stw_mu -> thread_mu). */
    for (;;) {
        HGCThread *target_th = NULL;
        pthread_mutex_lock(&g_gc.thread_mu);
        for (HGCThread *th = g_gc.threads; th; th = th->next) {
            if (atomic_load_explicit(&th->stack_scanned_epoch, memory_order_acquire) < epoch) {
                int expected = TH_BLOCKING;
                if (atomic_compare_exchange_strong_explicit(&th->state, &expected, TH_BLOCKING_SCANNING,
                                                            memory_order_acq_rel, memory_order_relaxed)) {
                    target_th = th;
                    break;
                }
            }
        }
        pthread_mutex_unlock(&g_gc.thread_mu);
        if (!target_th) {
            break;
        }
        scan_thread_stack(&gcw, target_th);
        atomic_store_explicit(&target_th->stack_scanned_epoch, epoch, memory_order_release);
        pthread_mutex_lock(&g_gc.stw_mu);
        atomic_store_explicit(&target_th->state, TH_BLOCKING, memory_order_release);
        pthread_cond_broadcast(&g_gc.stw_cond);
        pthread_mutex_unlock(&g_gc.stw_mu);
    }
    gcw_flush(&gcw);

    wait_mark_workers_idle();
    for (int spin = 0; spin < 2; spin++) {
        bool any_unscanned = false;
        pthread_mutex_lock(&g_gc.thread_mu);
        for (HGCThread *th = g_gc.threads; th; th = th->next) {
            int st = atomic_load_explicit(&th->state, memory_order_acquire);
            if (st == TH_RUNNING &&
                atomic_load_explicit(&th->stack_scanned_epoch, memory_order_acquire) < epoch) {
                any_unscanned = true;
                break;
            }
        }
        pthread_mutex_unlock(&g_gc.thread_mu);
        if (!any_unscanned) {
            break;
        }
        sched_yield();
        wait_mark_workers_idle();
    }
#if defined(__linux__)
    /* Rescan all currently loaded ELF images right before STW #2 (still outside
     * STW, so dl_iterate_phdr's loader lock can never deadlock with a mutator
     * preempted inside dlopen/dlclose) to capture C globals written during
     * concurrent mark in dynamically loaded shared libraries. */
    scan_process_dynamic_roots(&gcw);
    gcw_flush(&gcw);
    wait_mark_workers_idle();
#endif
    atomic_fetch_add_explicit(&g_gc.conc_mark_total_ns, now_ns() - t_conc, memory_order_relaxed);

    /* Ensure WorkBuf pool has ample buffers before STW #2 (0 libc malloc in STW!) */
    prewarm_workbufs(64);
    Special *deferred_free_specials = NULL;

    /* ===== STW #2: Mark Termination (ZERO libc malloc/free!) ===== */
    uint64_t t_stw2 = now_ns();
    stop_the_world();
    uint64_t t_stw2_stopped = now_ns();
    /* Ensure no background mark worker is still running from concurrent mark;
     * because in_stw == 1, workers won't start new WorkBufs during STW #2. */
    wait_active_markers_zero();
    uint64_t t_stw2_markers = now_ns();

    pthread_mutex_lock(&g_gc.thread_mu);
    for (HGCThread *th = g_gc.threads; th; th = th->next) {
        if (th->black_alloc_epoch == epoch && th->local_black_alloc_bytes > 0) {
            atomic_fetch_add_explicit(&g_gc.black_alloc_bytes, th->local_black_alloc_bytes, memory_order_relaxed);
            th->local_black_alloc_bytes = 0;
        }
        if (th->local_wb_shaded > 0) {
            atomic_fetch_add_explicit(&g_gc.wb_shaded_ptrs, th->local_wb_shaded, memory_order_relaxed);
            th->local_wb_shaded = 0;
        }
        uint32_t n = th->wb_n;
        th->wb_n = 0;
        for (uint32_t i = 0; i < n; i++) {
            shade_addr(&gcw, (uintptr_t)th->wb_buf[i]);
        }
        if (th->gcw) {
            while (th->gcw->n > 0) {
                void *obj = th->gcw->objs[--th->gcw->n];
                scan_object(&gcw, obj);
            }
            put_empty_workbuf(th->gcw);
            th->gcw = NULL;
        }
        if (atomic_load_explicit(&th->stack_scanned_epoch, memory_order_acquire) < epoch) {
            scan_thread_stack(&gcw, th);
            atomic_store_explicit(&th->stack_scanned_epoch, epoch, memory_order_release);
        }
    }
    pthread_mutex_unlock(&g_gc.thread_mu);

    /* Rescan C-writable static roots, AllocRoots, and Pinners */
    scan_c_and_runtime_roots(&gcw, true);
    drain_work_serial(&gcw);
    uint64_t t_stw2_drained = now_ns();

    /* 3-Pass Specials Processing (ZERO malloc/free inside STW #2!) */
    bool woke_fin = false;
    pthread_mutex_lock(&g_gc.fin_mu);

    /* Pass A: Weak pointers */
    for (Span *s = g_gc.special_spans; s; s = s->special_next) {
        if (__atomic_load_n(&s->state, __ATOMIC_ACQUIRE) != SPAN_INUSE ||
            !atomic_load_explicit(&s->has_specials, memory_order_relaxed)) {
            continue;
        }
        Special **pp = &s->specials;
        while (*pp) {
            Special *sp = *pp;
            uint32_t idx = (s->nelems > 1) ? (sp->offset / s->elem_size) : 0u;
            if (sp->kind == SPECIAL_WEAK && !span_is_marked(s, idx)) {
                atomic_store_explicit(&sp->u.weak.handle->live, 0, memory_order_release);
                *pp = sp->next;
                sp->next = deferred_free_specials;
                deferred_free_specials = sp;
                continue;
            }
            pp = &sp->next;
        }
        if (!s->specials) {
            atomic_store_explicit(&s->has_specials, 0, memory_order_release);
        }
    }

    /* Pass B1: Topological finalizer child pre-mark */
    bool any_fin_children = false;
    for (Span *s = g_gc.special_spans; s; s = s->special_next) {
        if (__atomic_load_n(&s->state, __ATOMIC_ACQUIRE) != SPAN_INUSE ||
            !atomic_load_explicit(&s->has_specials, memory_order_relaxed)) {
            continue;
        }
        for (Special *sp = s->specials; sp; sp = sp->next) {
            uint32_t idx = (s->nelems > 1) ? (sp->offset / s->elem_size) : 0u;
            if (sp->kind == SPECIAL_FINALIZER && !span_is_marked(s, idx)) {
                scan_object(&gcw, (void *)(s->start + sp->offset));
                any_fin_children = true;
            }
        }
    }
    if (any_fin_children) {
        drain_work_serial(&gcw);
    }

    /* Pass B2: Enqueue topological root finalizers & resurrect them (0 malloc!) */
    bool any_resurrected = false;
    for (Span *s = g_gc.special_spans; s; s = s->special_next) {
        if (__atomic_load_n(&s->state, __ATOMIC_ACQUIRE) != SPAN_INUSE ||
            !atomic_load_explicit(&s->has_specials, memory_order_relaxed)) {
            continue;
        }
        Special **pp = &s->specials;
        while (*pp) {
            Special *sp = *pp;
            uint32_t idx = (s->nelems > 1) ? (sp->offset / s->elem_size) : 0u;
            if (sp->kind == SPECIAL_FINALIZER && !span_is_marked(s, idx)) {
                uintptr_t obj_base = s->start + sp->offset;
                *pp = sp->next;
                sp->next = NULL;
                sp->ready_obj = (void *)(obj_base + sp->u.fin.orig_offset);
                enqueue_ready_special_locked(sp);
                woke_fin = true;
                any_resurrected = true;
                shade_addr(&gcw, obj_base);
                continue;
            }
            pp = &sp->next;
        }
        if (!s->specials) {
            atomic_store_explicit(&s->has_specials, 0, memory_order_release);
        }
    }
    pthread_mutex_unlock(&g_gc.fin_mu);

    if (any_resurrected) {
        drain_work_serial(&gcw);
    }

    /* Pass C: Cleanups (non-resurrecting, 0 malloc!) */
    pthread_mutex_lock(&g_gc.fin_mu);
    for (Span *s = g_gc.special_spans; s; s = s->special_next) {
        if (__atomic_load_n(&s->state, __ATOMIC_ACQUIRE) != SPAN_INUSE ||
            !atomic_load_explicit(&s->has_specials, memory_order_relaxed)) {
            continue;
        }
        Special **pp = &s->specials;
        while (*pp) {
            Special *sp = *pp;
            uint32_t idx = (s->nelems > 1) ? (sp->offset / s->elem_size) : 0u;
            if (sp->kind == SPECIAL_CLEANUP && !span_is_marked(s, idx)) {
                *pp = sp->next;
                sp->next = NULL;
                uint32_t expected = 0;
                if (atomic_compare_exchange_strong(&sp->u.cln.state, &expected, 2)) {
                    sp->ready_obj = NULL;
                    enqueue_ready_special_locked(sp);
                    woke_fin = true;
                } else {
                    sp->next = deferred_free_specials;
                    deferred_free_specials = sp;
                }
                continue;
            }
            pp = &sp->next;
        }
        if (!s->specials) {
            atomic_store_explicit(&s->has_specials, 0, memory_order_release);
        }
    }
    if (woke_fin) {
        pthread_cond_signal(&g_gc.fin_cond);
    }
    pthread_mutex_unlock(&g_gc.fin_mu);
    uint64_t t_stw2_specials = now_ns();

    /* Flush all mcache & page_cache spans so post-GC allocs sweep cleanly */
    pthread_mutex_lock(&g_gc.thread_mu);
    for (HGCThread *th = g_gc.threads; th; th = th->next) {
        for (uint32_t sc = 2; sc < NUM_SPAN_CLASSES; sc++) {
            if (th->mcache[sc]) {
                Span *s = th->mcache[sc];
                th->mcache[sc] = NULL;
                release_mcache_span(s);
            }
        }
        if (th->page_cache.large_count > 0) {
            pthread_mutex_lock(&g_gc.heap_mu);
            for (uint32_t i = 0; i < th->page_cache.large_count; i++) {
                Span *s = th->page_cache.large_cache[i];
                if (s->prev) s->prev->next = s->next;
                else g_gc.large_inuse = s->next;
                if (s->next) s->next->prev = s->prev;
                s->prev = s->next = NULL;
                g_gc.heap_inuse_bytes -= span_inuse_bytes(s);
                s->scavenged = 0;
                s->scavenged_bytes = 0;
                s->free_gen = atomic_load_explicit(&g_gc.num_gc, memory_order_relaxed);
                g_gc.free_unscavenged_bytes += (uint64_t)s->npages * PAGE_SIZE;
                span_list_push_front(&g_gc.free_spans[free_bucket(s->npages)], s);
            }
            th->page_cache.large_count = 0;
            pthread_mutex_unlock(&g_gc.heap_mu);
        }
    }
    pthread_mutex_unlock(&g_gc.thread_mu);
    uint64_t t_stw2_flushed = now_ns();

    __atomic_store_n(&hgc_wb_enabled, 0, __ATOMIC_RELEASE);
    atomic_store_explicit(&g_gc.alloc_black, 0, memory_order_release);
    atomic_fetch_add_explicit(&g_gc.sweep_gen, 2, memory_order_acq_rel);
    atomic_store_explicit(&g_gc.gc_phase, GC_SWEEP, memory_order_release);

    uint64_t traced_live = atomic_load_explicit(&g_gc.marked_bytes, memory_order_acquire);
    uint64_t cycle_scanned = atomic_load_explicit(&g_gc.scanned_bytes, memory_order_acquire);
    uint64_t cycle_stack_scanned = atomic_load_explicit(&g_gc.stack_scanned_bytes, memory_order_acquire);
    atomic_store_explicit(&g_gc.last_scan_bytes, cycle_scanned, memory_order_relaxed);
    uint64_t alloc_mark = atomic_load_explicit(&g_gc.black_alloc_bytes, memory_order_relaxed);
    atomic_store_explicit(&g_gc.alloc_during_mark, alloc_mark, memory_order_relaxed);
    g_gc.alloc_during_mark_sum += alloc_mark;
    if (alloc_mark > g_gc.alloc_during_mark_max) {
        g_gc.alloc_during_mark_max = alloc_mark;
    }

    /* Match Go's work.bytesMarked: traced marked objects plus objects allocated
     * black during concurrent mark (which survive until the next cycle's sweep). */
    uint64_t live = traced_live + alloc_mark;
    uint64_t since_end = atomic_load_explicit(&g_gc.bytes_since_gc, memory_order_relaxed);
    uint64_t cycle_assist_ns =
        atomic_load_explicit(&g_gc.assist_wall_ns, memory_order_relaxed) - cycle_assist_wall_start;
    uint64_t t_mark_end = now_ns();

    pthread_mutex_lock(&g_gc.pacer_mu);
    g_gc.pacer.heap_live = g_gc.pacer.heap_marked + since_end;
    g_gc.pacer.heap_scan_work = (int64_t)cycle_scanned;
    g_gc.pacer.stack_scan_work = (int64_t)cycle_stack_scanned;
    g_gc.pacer.globals_scan_work = 0;
    g_gc.pacer.assist_time_ns = (int64_t)cycle_assist_ns;
    g_gc.pacer.heap_alloc = live;
    hgc_pacer_end_cycle(&g_gc.pacer, (int64_t)t_mark_end, g_gc.pacer_procs);
    hgc_pacer_reset_live(&g_gc.pacer, live);
    hgc_pacer_commit(&g_gc.pacer, true);
    publish_pacer_targets_locked();
    pthread_mutex_unlock(&g_gc.pacer_mu);

    atomic_store_explicit(&g_gc.bytes_since_gc, 0, memory_order_relaxed);
    atomic_store_explicit(&g_gc.scannable_bytes_since_gc, 0, memory_order_relaxed);
    atomic_store_explicit(&g_gc.live_bytes, live, memory_order_relaxed);
    atomic_fetch_add_explicit(&g_gc.num_gc, 1, memory_order_release);

    start_the_world();
    uint64_t stw2_ns = now_ns() - t_stw2;
    uint64_t stw2_stop_ns = t_stw2_stopped - t_stw2;
    uint64_t stw2_wait_ns = t_stw2_markers - t_stw2_stopped;
    uint64_t stw2_drain_ns = t_stw2_drained - t_stw2_markers;
    uint64_t stw2_spec_ns = t_stw2_specials - t_stw2_drained;
    uint64_t stw2_flush_ns = t_stw2_flushed - t_stw2_specials;
    if (stw2_stop_ns > g_gc.stw2_stop_max_ns) g_gc.stw2_stop_max_ns = stw2_stop_ns;
    if (stw2_wait_ns > g_gc.stw2_wait_markers_max_ns) g_gc.stw2_wait_markers_max_ns = stw2_wait_ns;
    if (stw2_drain_ns > g_gc.stw2_drain_max_ns) g_gc.stw2_drain_max_ns = stw2_drain_ns;
    if (stw2_spec_ns > g_gc.stw2_specials_max_ns) g_gc.stw2_specials_max_ns = stw2_spec_ns;
    if (stw2_flush_ns > g_gc.stw2_flush_max_ns) g_gc.stw2_flush_max_ns = stw2_flush_ns;
    record_cycle_pauses(stw1_ns, stw2_ns);

    /* Free unlinked specials safely OUTSIDE STW! */
    while (deferred_free_specials) {
        Special *next = deferred_free_specials->next;
        free(deferred_free_specials);
        deferred_free_specials = next;
    }

    /* Sweep all unswept small & large spans right after STW #2 in the background
     * (outside STW, batched per MCentral shard) so:
     * 1. Empty small spans are returned to free_spans immediately for scavenging.
     * 2. The next GC cycle enters STW #1 immediately with ~0 ms pre-STW sweep lag. */
    uint64_t t_bg_sweep = now_ns();
    sweep_all_remaining();
    g_gc.bg_sweep_total_ns += now_ns() - t_bg_sweep;

    /* Scavenge excess free spans outside STW on the coordinator thread.
     * Retain headroom of max(live/4, 4 MiB) with a 1-cycle cooldown in normal
     * mode, tighten headroom immediately when a GOMEMLIMIT soft memory limit is
     * approached, and scavenge all eligible OS pages on FreeOSMemory requests. */
    uint64_t headroom = live / 4u;
    if (headroom < (4u << 20)) {
        headroom = (4u << 20);
    }
    uint32_t min_age = 1u;

    if (force_scavenge_all) {
        headroom = 0u;
        min_age = 0u;
    } else {
        if (pending_scavenge_keep < headroom) {
            headroom = pending_scavenge_keep;
            min_age = 0u;
        }
        pthread_mutex_lock(&g_gc.pacer_mu);
        int64_t mem_limit = g_gc.pacer.memory_limit;
        pthread_mutex_unlock(&g_gc.pacer_mu);

        if (mem_limit != INT64_MAX && mem_limit >= 0) {
            pthread_mutex_lock(&g_gc.heap_mu);
            uint64_t inuse = g_gc.heap_inuse_bytes;
            uint64_t free_unscav = g_gc.free_unscavenged_bytes;
            pthread_mutex_unlock(&g_gc.heap_mu);
            uint64_t ulim = (uint64_t)mem_limit;
            if (inuse + free_unscav > ulim) {
                uint64_t limit_headroom = (ulim > inuse) ? (ulim - inuse) : 0u;
                if (limit_headroom < headroom) {
                    headroom = limit_headroom;
                }
                min_age = 0u;
            }
        }
    }

    scavenge_free_spans(headroom, min_age);
    refresh_pacer_memory_accounting(live);
}

static void *gc_coordinator_main(void *unused) {
    (void)unused;
    for (;;) {
        pthread_mutex_lock(&g_gc.gc_mu);
        while (!atomic_load_explicit(&g_gc.gc_requested, memory_order_acquire) &&
               !g_gc.scavenge_requested &&
               !atomic_load_explicit(&g_gc.coord_shutdown, memory_order_acquire)) {
            pthread_cond_wait(&g_gc.gc_wake_cond, &g_gc.gc_mu);
        }
        if (atomic_load_explicit(&g_gc.coord_shutdown, memory_order_acquire)) {
            pthread_mutex_unlock(&g_gc.gc_mu);
            break;
        }
        bool run_gc = atomic_exchange_explicit(&g_gc.gc_requested, 0, memory_order_acq_rel) != 0;
        uint32_t is_explicit = atomic_exchange_explicit(&g_gc.gc_explicit, 0, memory_order_acq_rel);
        uint64_t free_req_seq = g_gc.free_os_mem_req_seq;
        bool want_free_os_mem = run_gc && (free_req_seq > g_gc.free_os_mem_done_seq);
        bool run_scav = false;
        uint64_t scav_keep = UINT64_MAX;
        if (g_gc.scavenge_requested) {
            scav_keep = g_gc.scavenge_target_keep;
            g_gc.scavenge_requested = 0;
            g_gc.scavenge_target_keep = UINT64_MAX;
            if (!run_gc) {
                run_scav = true;
            }
        }
        if (run_gc) {
            atomic_store_explicit(&g_gc.gc_running, 1, memory_order_release);
        }
        pthread_mutex_unlock(&g_gc.gc_mu);

        if (run_gc) {
            run_gc_cycle(want_free_os_mem, scav_keep);
            if (is_explicit) {
                sweep_all_remaining();
                if (want_free_os_mem) {
                    scavenge_free_spans(0u, 0u);
                    refresh_pacer_memory_accounting(
                        atomic_load_explicit(&g_gc.live_bytes, memory_order_relaxed));
                }
            }
            pthread_mutex_lock(&g_gc.gc_mu);
            if (want_free_os_mem && free_req_seq > g_gc.free_os_mem_done_seq) {
                g_gc.free_os_mem_done_seq = free_req_seq;
            }
            atomic_store_explicit(&g_gc.gc_running, 0, memory_order_release);
            pthread_cond_broadcast(&g_gc.gc_done_cond);
            pthread_mutex_unlock(&g_gc.gc_mu);
        } else if (run_scav) {
            scavenge_free_spans(scav_keep, 0u);
            refresh_pacer_memory_accounting(0u);
            pthread_mutex_lock(&g_gc.gc_mu);
            pthread_cond_broadcast(&g_gc.gc_done_cond);
            pthread_mutex_unlock(&g_gc.gc_mu);
        }
    }
    return NULL;
}

/* --------------------------------------------------------------------------
 * Public Lifecycle, Thread Registration (Exact OS Stack Bounds), GC & Stats
 * -------------------------------------------------------------------------- */

static int64_t parse_memlimit_env(const char *value) {
    if (!value || !*value || strcmp(value, "off") == 0) {
        return INT64_MAX;
    }
    size_t len = strlen(value);
    size_t num_len = len;
    uint64_t mult = 1ULL;
    if (value[len - 1u] >= '0' && value[len - 1u] <= '9') {
        mult = 1ULL;
    } else if (value[len - 1u] == 'B' && len >= 2u) {
        char prev = value[len - 2u];
        if (prev >= '0' && prev <= '9') {
            num_len = len - 1u;
            mult = 1ULL;
        } else if (prev == 'i' && len >= 4u) {
            switch (value[len - 3u]) {
            case 'K': mult = 1ULL << 10; break;
            case 'M': mult = 1ULL << 20; break;
            case 'G': mult = 1ULL << 30; break;
            case 'T': mult = 1ULL << 40; break;
            default: goto malformed;
            }
            num_len = len - 3u;
        } else {
            goto malformed;
        }
    } else {
        goto malformed;
    }

    /* Go parses the numeric prefix as a signed decimal and rejects values
     * below zero, so a leading plus and negative zero are valid. */
    bool negative = value[0] == '-';
    size_t digits = (value[0] == '+' || negative) ? 1u : 0u;
    if (digits >= num_len) {
        goto malformed;
    }
    uint64_t n = 0;
    for (size_t i = digits; i < num_len; i++) {
        char c = value[i];
        if (c < '0' || c > '9') {
            goto malformed;
        }
        uint64_t d = (uint64_t)(c - '0');
        if (n > ((uint64_t)INT64_MAX - d) / 10ULL) {
            goto malformed;
        }
        n = n * 10ULL + d;
    }
    if ((negative && n != 0) || n > (uint64_t)INT64_MAX / mult) {
        goto malformed;
    }
    return (int64_t)(n * mult);

malformed:
    fprintf(stderr, "GOMEMLIMIT=%s\nfatal error: malformed GOMEMLIMIT; see `go doc runtime/debug.SetMemoryLimit`\n",
            value);
    fflush(stderr);
    _exit(2);
}

static long env_in_range(const char *name, long min, long max, long fallback) {
    const char *value = getenv(name);
    if (!value || !*value) return fallback;
    char *end;
    long n = strtol(value, &end, 10);
    return *end == '\0' && n >= min && n <= max ? n : fallback;
}

void hgc_init(const HGCConfig *cfg) {
    if (atomic_exchange(&g_gc.initialized, 1) != 0) {
        return;
    }
    memset(&g_gc, 0, sizeof(g_gc));
    atomic_store(&g_gc.initialized, 1);
    init_size_tables();

    g_gc.cfg.gogc = cfg ? cfg->gogc : 100;
    g_gc.cfg.mark_workers = (cfg && cfg->mark_workers > 0) ? cfg->mark_workers : 2;
    if (g_gc.cfg.mark_workers > 8) {
        g_gc.cfg.mark_workers = 8;
    }
    g_gc.cfg.min_heap_bytes = (cfg && cfg->min_heap_bytes > 0) ? cfg->min_heap_bytes : (4u << 20);
    g_gc.cfg.disable_alloc_cache = cfg ? cfg->disable_alloc_cache : 0;
    g_gc.cfg.disable_heap_bits = cfg ? cfg->disable_heap_bits : 0;
    g_gc.cfg.record_pauses = cfg ? cfg->record_pauses : 0;
    g_gc.use_alloc_cache = (g_gc.cfg.disable_alloc_cache == 0);
    g_gc.use_heap_bits = (g_gc.cfg.disable_heap_bits == 0);
    if (g_gc.cfg.record_pauses) {
        g_gc.pause_hist = (uint64_t *)calloc(4u * MAX_PAUSES, sizeof(uint64_t));
    }
    g_gc.preempt_grace_ns = (uint64_t)env_in_range("HGC_PREEMPT_US", 10, 100000, 100) * 1000u;

    pthread_mutex_init(&g_gc.arena_mu, NULL);
    pthread_mutex_init(&g_gc.heap_mu, NULL);
    pthread_mutex_init(&g_gc.thread_mu, NULL);
    pthread_mutex_init(&g_gc.stw_mu, NULL);
    pthread_cond_init(&g_gc.stw_cond, NULL);
    pthread_cond_init(&g_gc.stw_ack_cond, NULL);
    pthread_mutex_init(&g_gc.gc_mu, NULL);
    pthread_cond_init(&g_gc.gc_wake_cond, NULL);
    pthread_cond_init(&g_gc.gc_done_cond, NULL);
    pthread_mutex_init(&g_gc.work_mu, NULL);
    pthread_cond_init(&g_gc.work_cond, NULL);
    pthread_cond_init(&g_gc.work_done_cond, NULL);
    pthread_mutex_init(&g_gc.root_mu, NULL);
#if defined(__linux__)
    pthread_mutex_init(&g_gc.dl_scan_mu, NULL);
    pthread_cond_init(&g_gc.dl_scan_req_cond, NULL);
    pthread_cond_init(&g_gc.dl_scan_done_cond, NULL);
#endif
    pthread_mutex_init(&g_gc.fin_mu, NULL);
    pthread_cond_init(&g_gc.fin_cond, NULL);
    pthread_cond_init(&g_gc.fin_drained_cond, NULL);
    pthread_mutex_init(&g_gc.pause_mu, NULL);
    pthread_mutex_init(&g_gc.pacer_mu, NULL);

    for (uint32_t i = 0; i < NUM_SPAN_CLASSES; i++) {
        pthread_mutex_init(&g_gc.centrals[i].mu, NULL);
    }

    install_signal_handlers();
    prewarm_workbufs(64);

    g_gc.mark_workers_n = (uint32_t)g_gc.cfg.mark_workers;
    long ncpu = sysconf(_SC_NPROCESSORS_ONLN);
    int procs = (ncpu > 0) ? (int)ncpu : 4;
    long gmp = env_in_range("GOMAXPROCS", 1, 1024, procs);
    if (gmp > 0) {
        procs = (int)gmp;
    }
    if (procs < (int)g_gc.mark_workers_n) {
        procs = (int)g_gc.mark_workers_n;
    }
    g_gc.pacer_procs = procs;

    atomic_store(&g_gc.sweep_gen, 2);
    g_gc.scavenge_target_keep = UINT64_MAX;
    int64_t init_mem_limit = parse_memlimit_env(getenv("GOMEMLIMIT"));
    hgc_pacer_init(&g_gc.pacer, (int32_t)g_gc.cfg.gogc, init_mem_limit, g_gc.cfg.min_heap_bytes);
    publish_pacer_targets_locked();

    for (uint32_t i = 0; i < g_gc.mark_workers_n; i++) {
        pthread_create(&g_gc.mark_threads[i], NULL, mark_worker_main, NULL);
    }
#if defined(__linux__)
    pthread_create(&g_gc.dl_scan_thread, NULL, dl_scan_worker_main, NULL);
#endif
    pthread_create(&g_gc.gc_coord_thread, NULL, gc_coordinator_main, NULL);
    pthread_create(&g_gc.fin_thread, NULL, finalizer_worker_main, NULL);
}

void hgc_shutdown(void) {
    if (atomic_load(&g_gc.initialized) == 0) {
        return;
    }
    atomic_store_explicit(&g_gc.coord_shutdown, 1, memory_order_release);
    pthread_mutex_lock(&g_gc.gc_mu);
    pthread_cond_broadcast(&g_gc.gc_wake_cond);
    pthread_mutex_unlock(&g_gc.gc_mu);
    pthread_join(g_gc.gc_coord_thread, NULL);

#if defined(__linux__)
    atomic_store_explicit(&g_gc.dl_scan_shutdown, 1, memory_order_release);
    pthread_mutex_lock(&g_gc.dl_scan_mu);
    pthread_cond_broadcast(&g_gc.dl_scan_req_cond);
    pthread_mutex_unlock(&g_gc.dl_scan_mu);
    pthread_join(g_gc.dl_scan_thread, NULL);
#endif

    atomic_store_explicit(&g_gc.gc_shutdown, 1, memory_order_release);
    pthread_mutex_lock(&g_gc.work_mu);
    pthread_cond_broadcast(&g_gc.work_cond);
    pthread_mutex_unlock(&g_gc.work_mu);
    for (uint32_t i = 0; i < g_gc.mark_workers_n; i++) {
        pthread_join(g_gc.mark_threads[i], NULL);
    }

    pthread_mutex_lock(&g_gc.fin_mu);
    pthread_cond_broadcast(&g_gc.fin_cond);
    pthread_mutex_unlock(&g_gc.fin_mu);
    pthread_join(g_gc.fin_thread, NULL);

    if (g_gc.using_shared_sigurg) {
        (void)llgo_traceback_set_gc_urgent_handler(NULL);
        g_gc.using_shared_sigurg = 0;
    }

    pthread_mutex_lock(&g_gc.root_mu);
    StaticRoot *mr = g_gc.main_exe_roots;
    g_gc.main_exe_roots = NULL;
    pthread_mutex_unlock(&g_gc.root_mu);
    while (mr) {
        StaticRoot *next = mr->next;
        free(mr);
        mr = next;
    }

    pthread_mutex_lock(&g_gc.pause_mu);
    free(g_gc.pause_hist);
    g_gc.pause_hist = NULL;
    pthread_mutex_unlock(&g_gc.pause_mu);

    pthread_mutex_lock(&g_gc.work_mu);
    WorkBufSlab *ws = g_gc.workbuf_slabs;
    g_gc.workbuf_slabs = NULL;
    g_gc.work_empty = NULL;
    g_gc.work_full = NULL;
    g_gc.work_large = NULL;
    atomic_store_explicit(&g_gc.work_full_count, 0u, memory_order_relaxed);
    g_gc.work_empty_count = 0;
    pthread_mutex_unlock(&g_gc.work_mu);
    while (ws) {
        WorkBufSlab *next = ws->next;
        munmap(ws, ws->len);
        ws = next;
    }

    atomic_store(&g_gc.initialized, 0);
}

static void os_current_thread_stack_bounds(void *fallback_hint, uintptr_t current_sp,
                                           uintptr_t *out_low, uintptr_t *out_high) {
#if defined(__APPLE__)
    void *top = pthread_get_stackaddr_np(pthread_self());
    size_t sz = pthread_get_stacksize_np(pthread_self());
    if (top && sz > 0) {
        uintptr_t hi = (uintptr_t)top;
        uintptr_t lo = hi - sz;
        /* Handle rare custom/expanded stack safely without truncating */
        if (current_sp < lo) {
            lo = current_sp;
        }
        if (current_sp > hi) {
            hi = current_sp;
        }
        *out_low = lo;
        *out_high = hi;
        return;
    }
#elif defined(__linux__)
    pthread_attr_t attr;
    if (pthread_getattr_np(pthread_self(), &attr) == 0) {
        void *addr = NULL;
        size_t sz = 0;
        if (pthread_attr_getstack(&attr, &addr, &sz) == 0 && addr && sz > 0) {
            pthread_attr_destroy(&attr);
            uintptr_t lo = (uintptr_t)addr;
            uintptr_t hi = lo + sz;
            if (current_sp < lo) lo = current_sp;
            if (current_sp > hi) hi = current_sp;
            *out_low = lo;
            *out_high = hi;
            return;
        }
        pthread_attr_destroy(&attr);
    }
#endif
    uintptr_t hi = fallback_hint ? (uintptr_t)fallback_hint : current_sp;
    *out_low = current_sp < hi ? current_sp : hi;
    *out_high = current_sp > hi ? current_sp : hi;
}

HGCThread *hgc_register_thread(void *stack_top_hint) {
    if (tls_thread) {
        return tls_thread;
    }
    HGCThread *th = (HGCThread *)calloc(1, sizeof(HGCThread));
    require_gc_metadata(th);
    volatile uintptr_t local_sp = 0;
    th->pthread_id = pthread_self();
#if defined(__APPLE__)
    th->mach_port = pthread_mach_thread_np(th->pthread_id);
#elif defined(__linux__)
    th->os_tid = (pid_t)syscall(SYS_gettid);
#endif
    /* Materialize inline write-barrier TLS storage before joining g_gc.threads
     * (so Darwin _tlv_get_addr never lazily allocates inside a signal handler),
     * and unblock SIGURG so inherited masks cannot stall STW preemption. */
    hgc_tls_state.crit_depth = 0;
    hgc_tls_state.sig_pending = 0;
    {
        sigset_t unblock_urg;
        sigemptyset(&unblock_urg);
        sigaddset(&unblock_urg, SIG_HGC_SUSPEND);
        pthread_sigmask(SIG_UNBLOCK, &unblock_urg, NULL);
    }
    os_current_thread_stack_bounds(stack_top_hint, (uintptr_t)&local_sp, &th->stack_low, &th->stack_high);
    th->saved_sp = (uintptr_t)&local_sp;
    atomic_store_explicit(&th->state, TH_RUNNING, memory_order_release);

    pthread_mutex_lock(&g_gc.stw_mu);
    while (atomic_load_explicit(&g_gc.stw_requested, memory_order_acquire) != 0) {
        pthread_cond_wait(&g_gc.stw_cond, &g_gc.stw_mu);
    }
    /* Match current stack_scan_epoch outside GC_MARK so newly registered
     * threads never trigger a premature stack scan during GC_SWEEP! */
    uint32_t phase = atomic_load_explicit(&g_gc.gc_phase, memory_order_acquire);
    uint64_t cur_epoch = atomic_load_explicit(&g_gc.stack_scan_epoch, memory_order_acquire);
    atomic_store_explicit(&th->stack_scanned_epoch, (phase == GC_MARK) ? 0ULL : cur_epoch,
                          memory_order_release);
    pthread_mutex_lock(&g_gc.thread_mu);
    th->next = g_gc.threads;
    if (g_gc.threads) {
        g_gc.threads->prev = th;
    }
    g_gc.threads = th;
    pthread_mutex_unlock(&g_gc.thread_mu);
    pthread_mutex_unlock(&g_gc.stw_mu);

    tls_thread = th;
    return th;
}

void hgc_unregister_thread(HGCThread *volatile th) {
    if (!th) {
        th = tls_thread;
        if (!th) {
            return;
        }
    }
    th->gc_crit_depth++;
    atomic_signal_fence(memory_order_seq_cst);

    flush_wb_buf(th);
    gcw_flush(&th->gcw);
    if (th->local_black_alloc_bytes > 0 &&
        th->black_alloc_epoch == atomic_load_explicit(&g_gc.mark_epoch, memory_order_relaxed) &&
        atomic_load_explicit(&g_gc.gc_phase, memory_order_acquire) == GC_MARK) {
        atomic_fetch_add_explicit(&g_gc.black_alloc_bytes, th->local_black_alloc_bytes, memory_order_relaxed);
    }
    th->local_black_alloc_bytes = 0;
    if (th->local_alloc_bytes > 0) {
        atomic_fetch_add_explicit(&g_gc.total_alloc_bytes, th->local_alloc_bytes, memory_order_relaxed);
        atomic_fetch_add_explicit(&g_gc.total_mallocs, th->local_mallocs, memory_order_relaxed);
        if (th->local_scan_alloc_bytes > 0) {
            atomic_fetch_add_explicit(&g_gc.scannable_bytes_since_gc, th->local_scan_alloc_bytes, memory_order_relaxed);
        }
        th->local_alloc_bytes = 0;
        th->local_scan_alloc_bytes = 0;
        th->local_mallocs = 0;
    }
    for (uint32_t sc = 2; sc < NUM_SPAN_CLASSES; sc++) {
        if (th->mcache[sc]) {
            release_mcache_span(th->mcache[sc]);
            th->mcache[sc] = NULL;
        }
    }
    if (th->page_cache.large_count > 0) {
        pthread_mutex_lock(&g_gc.heap_mu);
        for (uint32_t i = 0; i < th->page_cache.large_count; i++) {
            Span *s = th->page_cache.large_cache[i];
            if (s->prev) s->prev->next = s->next;
            else g_gc.large_inuse = s->next;
            if (s->next) s->next->prev = s->prev;
            s->prev = s->next = NULL;
            g_gc.heap_inuse_bytes -= span_inuse_bytes(s);
            s->scavenged = 0;
            s->scavenged_bytes = 0;
            s->free_gen = atomic_load_explicit(&g_gc.num_gc, memory_order_relaxed);
            g_gc.free_unscavenged_bytes += (uint64_t)s->npages * PAGE_SIZE;
            span_list_push_front(&g_gc.free_spans[free_bucket(s->npages)], s);
        }
        th->page_cache.large_count = 0;
        pthread_mutex_unlock(&g_gc.heap_mu);
    }

    volatile uintptr_t marker = 0;
    pthread_mutex_lock(&g_gc.stw_mu);
    while (atomic_load_explicit(&g_gc.stw_requested, memory_order_acquire) != 0) {
        th->saved_sp = (uintptr_t)&marker;
        (void)_setjmp(th->saved_regs);
        th->saved_mcontext_len = 0;
        atomic_store_explicit(&th->state, TH_STOPPED, memory_order_release);
        pthread_cond_signal(&g_gc.stw_ack_cond);
        pthread_cond_wait(&g_gc.stw_cond, &g_gc.stw_mu);
    }
    pthread_mutex_lock(&g_gc.thread_mu);
    if (th->prev) th->prev->next = th->next;
    else g_gc.threads = th->next;
    if (th->next) th->next->prev = th->prev;
    pthread_mutex_unlock(&g_gc.thread_mu);
    pthread_mutex_unlock(&g_gc.stw_mu);

    if (tls_thread == th) {
        tls_thread = NULL;
    }
    free(th);
}

HGCThread *hgc_current_thread(void) {
    return tls_thread;
}

__attribute__((noinline))
static void hgc_collect_th(HGCThread *th) {
    uint32_t start_gc = atomic_load_explicit(&g_gc.num_gc, memory_order_acquire);

    volatile uintptr_t marker = 0;
    if (th) {
        th->gc_crit_depth++;
        atomic_signal_fence(memory_order_seq_cst);
        th->saved_sp = (uintptr_t)&marker;
        (void)_setjmp(th->saved_regs);
        th->saved_mcontext_len = 0;
        atomic_store_explicit(&th->state, TH_BLOCKING, memory_order_release);
        pthread_mutex_lock(&g_gc.stw_mu);
        pthread_cond_signal(&g_gc.stw_ack_cond);
        pthread_mutex_unlock(&g_gc.stw_mu);
        th->sig_pending_stop = 0;
        th->gc_crit_depth--;
        atomic_signal_fence(memory_order_seq_cst);
    }

#if defined(__linux__)
    atomic_fetch_add_explicit(&g_gc.collect_waiters, 1, memory_order_acq_rel);
#endif
    uint64_t helped_seq = 0;
    pthread_mutex_lock(&g_gc.gc_mu);
    atomic_store_explicit(&g_gc.gc_explicit, 1, memory_order_release);
    atomic_store_explicit(&g_gc.gc_requested, 1, memory_order_release);
    pthread_cond_signal(&g_gc.gc_wake_cond);
    while (atomic_load_explicit(&g_gc.num_gc, memory_order_acquire) <= start_gc ||
           atomic_load_explicit(&g_gc.gc_running, memory_order_acquire) != 0) {
        wait_gc_done_helping_dl_scan_locked(&helped_seq);
    }
    pthread_mutex_unlock(&g_gc.gc_mu);
#if defined(__linux__)
    atomic_fetch_sub_explicit(&g_gc.collect_waiters, 1, memory_order_acq_rel);
#endif

    if (th) {
        th->gc_crit_depth++;
        atomic_signal_fence(memory_order_seq_cst);
        pthread_mutex_lock(&g_gc.stw_mu);
        for (;;) {
            int st = atomic_load_explicit(&th->state, memory_order_acquire);
            if (st == TH_BLOCKING_SCANNING) {
                pthread_cond_wait(&g_gc.stw_cond, &g_gc.stw_mu);
                continue;
            }
            if (atomic_load_explicit(&g_gc.stw_requested, memory_order_acquire) != 0) {
                atomic_store_explicit(&th->state, TH_STOPPED, memory_order_release);
                atomic_fetch_add_explicit(&g_gc.stw_ack_seq, 1u, memory_order_release);
                pthread_cond_signal(&g_gc.stw_ack_cond);
                pthread_cond_wait(&g_gc.stw_cond, &g_gc.stw_mu);
                continue;
            }
            if (atomic_compare_exchange_strong_explicit(&th->state, &st, TH_RUNNING,
                                                        memory_order_acq_rel, memory_order_acquire)) {
                break;
            }
        }
        pthread_mutex_unlock(&g_gc.stw_mu);
        th->sig_pending_stop = 0;
        hgc_tls_state.sig_pending = 0;
        atomic_signal_fence(memory_order_seq_cst);
        th->gc_crit_depth--;
    }
}

void hgc_collect(HGCThread *th) {
    hgc_collect_th(th ? th : tls_thread);
}

void hgc_reset_pause_stats(void) {
    pthread_mutex_lock(&g_gc.pause_mu);
    g_gc.pause_count = 0;
    g_gc.stw1_count = 0;
    g_gc.stw2_count = 0;
    g_gc.cycle_count = 0;
    g_gc.pause_total_ns = 0;
    g_gc.pause_max_ns = 0;
    g_gc.stw1_max_ns = 0;
    g_gc.stw2_max_ns = 0;
    g_gc.cycle_max_ns = 0;
    pthread_mutex_unlock(&g_gc.pause_mu);
    atomic_store_explicit(&g_gc.sig_preemptions, 0, memory_order_relaxed);
}

static int cmp_u64(const void *a, const void *b) {
    uint64_t x = *(const uint64_t *)a;
    uint64_t y = *(const uint64_t *)b;
    return (x > y) - (x < y);
}

static void calc_percentiles(const uint64_t *src, uint64_t count, uint64_t *p50, uint64_t *p99) {
    size_t n = count < MAX_PAUSES ? (size_t)count : MAX_PAUSES;
    if (!src || n == 0) {
        if (p50) *p50 = 0;
        if (p99) *p99 = 0;
        return;
    }
    uint64_t *sorted = (uint64_t *)malloc(n * sizeof(uint64_t));
    if (!sorted) {
        if (p50) *p50 = 0;
        if (p99) *p99 = 0;
        return;
    }
    memcpy(sorted, src, n * sizeof(uint64_t));
    qsort(sorted, n, sizeof(uint64_t), cmp_u64);
    if (p50) *p50 = sorted[n / 2];
    if (p99) *p99 = sorted[(n * 99) / 100];
    free(sorted);
}

void hgc_get_stats(HGCStats *out) {
    memset(out, 0, sizeof(*out));
    out->total_alloc_bytes = atomic_load_explicit(&g_gc.total_alloc_bytes, memory_order_relaxed);
    out->total_mallocs = atomic_load_explicit(&g_gc.total_mallocs, memory_order_relaxed);
    out->total_frees = atomic_load_explicit(&g_gc.total_frees, memory_order_relaxed);
    out->live_bytes = atomic_load_explicit(&g_gc.live_bytes, memory_order_relaxed);
    out->num_gc = atomic_load_explicit(&g_gc.num_gc, memory_order_acquire);
    out->conc_mark_total_ns = atomic_load_explicit(&g_gc.conc_mark_total_ns, memory_order_relaxed);
    out->wb_shaded_ptrs = atomic_load_explicit(&g_gc.wb_shaded_ptrs, memory_order_relaxed);
    out->assist_mark_steps = atomic_load_explicit(&g_gc.assist_mark_steps, memory_order_relaxed);
    out->sig_preemptions = atomic_load_explicit(&g_gc.sig_preemptions, memory_order_relaxed);
    out->sweep_reclaimed_bytes = atomic_load_explicit(&g_gc.sweep_reclaimed_bytes, memory_order_relaxed);

    HGCThread *th = tls_thread;
    if (th) {
        crit_enter(th);
    }
    pthread_mutex_lock(&g_gc.heap_mu);
    out->heap_inuse_bytes = g_gc.heap_inuse_bytes;
    out->heap_sys_bytes = g_gc.heap_sys_bytes;
    pthread_mutex_unlock(&g_gc.heap_mu);
    if (th) {
        crit_exit(th);
    }

    pthread_mutex_lock(&g_gc.pause_mu);
    out->stw_pause_count = g_gc.pause_count;
    out->stw_pause_total_ns = g_gc.pause_total_ns;
    out->stw_pause_max_ns = g_gc.pause_max_ns;
    out->stw1_max_ns = g_gc.stw1_max_ns;
    out->stw2_max_ns = g_gc.stw2_max_ns;
    out->cycle_stw_max_ns = g_gc.cycle_max_ns;
    const uint64_t *hist = g_gc.pause_hist;
    if (hist) {
        calc_percentiles(hist, g_gc.pause_count, &out->stw_pause_p50_ns, &out->stw_pause_p99_ns);
        calc_percentiles(hist + MAX_PAUSES, g_gc.stw1_count, &out->stw1_p50_ns, NULL);
        calc_percentiles(hist + 2u * MAX_PAUSES, g_gc.stw2_count, &out->stw2_p50_ns, NULL);
        calc_percentiles(hist + 3u * MAX_PAUSES, g_gc.cycle_count, &out->cycle_stw_p50_ns, &out->cycle_stw_p99_ns);
    }
    pthread_mutex_unlock(&g_gc.pause_mu);
}

/* ==========================================================================
 * LLGo Runtime Integration ABI (llgo_hgc_*)
 * ========================================================================== */

static pthread_once_t g_llgo_hgc_once = PTHREAD_ONCE_INIT;
static pthread_key_t g_llgo_tls_dtor_key;
static int g_llgo_tls_dtor_ready = 0;

static void llgo_hgc_print_stats_atexit(void) {
    HGCStats st;
    hgc_get_stats(&st);
    fprintf(stderr,
            "HGC_STATS num_gc=%u alloc_mb=%.1f live_mb=%.1f inuse_mb=%.1f sys_mb=%.1f "
            "stw_cnt=%llu stw_sum_ms=%.3f stw1_p50_ms=%.3f stw1_max_ms=%.3f "
            "stw2_p50_ms=%.3f stw2_max_ms=%.3f cyc_p50_ms=%.3f cyc_p99_ms=%.3f cyc_max_ms=%.3f "
            "conc_ms=%.1f sig_preempt=%llu wb_ptrs=%llu assist=%llu\n",
            st.num_gc,
            (double)st.total_alloc_bytes / (1024.0 * 1024.0),
            (double)st.live_bytes / (1024.0 * 1024.0),
            (double)st.heap_inuse_bytes / (1024.0 * 1024.0),
            (double)st.heap_sys_bytes / (1024.0 * 1024.0),
            (unsigned long long)st.stw_pause_count,
            (double)st.stw_pause_total_ns / 1e6,
            (double)st.stw1_p50_ns / 1e6,
            (double)st.stw1_max_ns / 1e6,
            (double)st.stw2_p50_ns / 1e6,
            (double)st.stw2_max_ns / 1e6,
            (double)st.cycle_stw_p50_ns / 1e6,
            (double)st.cycle_stw_p99_ns / 1e6,
            (double)st.cycle_stw_max_ns / 1e6,
            (double)st.conc_mark_total_ns / 1e6,
            (unsigned long long)st.sig_preemptions,
            (unsigned long long)st.wb_shaded_ptrs,
            (unsigned long long)st.assist_mark_steps);
    double live_start_avg = st.num_gc ? ((double)g_gc.live_at_mark_start_sum / (double)st.num_gc / (1024.0 * 1024.0)) : 0.0;
    double alloc_mark_avg = st.num_gc ? ((double)g_gc.alloc_during_mark_sum / (double)st.num_gc / (1024.0 * 1024.0)) : 0.0;
    pthread_mutex_lock(&g_gc.pacer_mu);
    double pacer_cons_mark = g_gc.pacer.cons_mark;
    uint64_t pacer_abs_trigger = 0;
    hgc_pacer_trigger(&g_gc.pacer, &pacer_abs_trigger, NULL);
    pthread_mutex_unlock(&g_gc.pacer_mu);
    fprintf(stderr,
            "HGC_PHASE live_start_avg_mb=%.1f alloc_mark_avg_mb=%.1f alloc_mark_max_mb=%.1f "
            "bg_mark_mb=%.1f assist_mb=%.1f bg_scan_mb=%.1f assist_scan_mb=%.1f "
            "bg_mark_wall_ms=%.2f bg_mark_cpu_ms=%.2f assist_wall_ms=%.2f assist_max_ms=%.3f scav_mb=%.1f "
            "pre_sweep_ms=%.2f pre_sweep_max_ms=%.3f bg_sweep_ms=%.2f "
            "stw1_stop_max_ms=%.3f stw1_scan_max_ms=%.3f "
            "stw2_stop_max_ms=%.3f stw2_wait_max_ms=%.3f stw2_drain_max_ms=%.3f "
            "stw2_spec_max_ms=%.3f stw2_flush_max_ms=%.3f "
            "pacer_cons_mark=%.4f pacer_trigger_delta_mb=%.1f pacer_abs_trigger_mb=%.1f pacer_goal_mb=%.1f\n",
            live_start_avg,
            alloc_mark_avg,
            (double)g_gc.alloc_during_mark_max / (1024.0 * 1024.0),
            (double)atomic_load_explicit(&g_gc.bg_marked_bytes, memory_order_relaxed) / (1024.0 * 1024.0),
            (double)atomic_load_explicit(&g_gc.assist_marked_bytes, memory_order_relaxed) / (1024.0 * 1024.0),
            (double)atomic_load_explicit(&g_gc.bg_scanned_bytes, memory_order_relaxed) / (1024.0 * 1024.0),
            (double)atomic_load_explicit(&g_gc.assist_scanned_bytes, memory_order_relaxed) / (1024.0 * 1024.0),
            (double)atomic_load_explicit(&g_gc.bg_mark_wall_ns, memory_order_relaxed) / 1e6,
            (double)atomic_load_explicit(&g_gc.bg_mark_cpu_ns, memory_order_relaxed) / 1e6,
            (double)atomic_load_explicit(&g_gc.assist_wall_ns, memory_order_relaxed) / 1e6,
            (double)atomic_load_explicit(&g_gc.assist_max_ns, memory_order_relaxed) / 1e6,
            (double)atomic_load_explicit(&g_gc.scavenged_bytes, memory_order_relaxed) / (1024.0 * 1024.0),
            (double)g_gc.pre_stw_sweep_total_ns / 1e6,
            (double)g_gc.pre_stw_sweep_max_ns / 1e6,
            (double)g_gc.bg_sweep_total_ns / 1e6,
            (double)g_gc.stw1_stop_max_ns / 1e6,
            (double)g_gc.stw1_scan_max_ns / 1e6,
            (double)g_gc.stw2_stop_max_ns / 1e6,
            (double)g_gc.stw2_wait_markers_max_ns / 1e6,
            (double)g_gc.stw2_drain_max_ns / 1e6,
            (double)g_gc.stw2_specials_max_ns / 1e6,
            (double)g_gc.stw2_flush_max_ns / 1e6,
            pacer_cons_mark,
            (double)atomic_load_explicit(&g_gc.trigger_gc_bytes, memory_order_relaxed) / (1024.0 * 1024.0),
            (double)pacer_abs_trigger / (1024.0 * 1024.0),
            (double)atomic_load_explicit(&g_gc.next_gc_bytes, memory_order_relaxed) / (1024.0 * 1024.0));
}

static void llgo_hgc_tls_destructor(void *val) {
    HGCThread *th = (HGCThread *)val;
    if (th) {
        hgc_unregister_thread(th);
    }
}

static void llgo_hgc_init_once(void) {
    HGCConfig cfg;
    memset(&cfg, 0, sizeof(cfg));
    cfg.gogc = 100;
    long ncpu = sysconf(_SC_NPROCESSORS_ONLN);
    int default_workers = (ncpu > 0) ? (int)(ncpu / 4) : 2;
    if (default_workers < 2) {
        default_workers = 2;
    } else if (default_workers > 4) {
        default_workers = 4;
    }
    cfg.mark_workers = default_workers;
    cfg.min_heap_bytes = 4u << 20;

    const char *gogc_env = getenv("GOGC");
    if (gogc_env && gogc_env[0] != '\0') {
        if (strcmp(gogc_env, "off") == 0 || strcmp(gogc_env, "OFF") == 0) {
            cfg.gogc = -1;
        } else {
            char *end = NULL;
            long v = strtol(gogc_env, &end, 10);
            if (end && *end == '\0') {
                if (v < 0) {
                    cfg.gogc = -1;
                } else if (v > 1000000) {
                    cfg.gogc = 1000000;
                } else {
                    cfg.gogc = (int)v;
                }
            }
        }
    }

    cfg.mark_workers = (int)env_in_range("HGC_WORKERS", 1, 8, default_workers);

    const char *stats_env = getenv("HGC_PRINT_STATS");
    int print_stats = (stats_env && stats_env[0] != '\0' && strcmp(stats_env, "0") != 0);
    const char *record_pauses_env = getenv("HGC_RECORD_PAUSES");
    if (print_stats || (record_pauses_env && record_pauses_env[0] != '\0' && strcmp(record_pauses_env, "0") != 0)) {
        cfg.record_pauses = 1;
    }

    if (pthread_key_create(&g_llgo_tls_dtor_key, llgo_hgc_tls_destructor) == 0) {
        g_llgo_tls_dtor_ready = 1;
    }

    hgc_init(&cfg);

    hgc_register_process_static_roots();

    if (print_stats) {
        atexit(llgo_hgc_print_stats_atexit);
    }
}

static HGCThread *ensure_thread_slow(void) {
    pthread_once(&g_llgo_hgc_once, llgo_hgc_init_once);
    HGCThread *th = tls_thread;
    if (!th) {
        int anchor = 0;
        th = hgc_register_thread(&anchor);
        if (g_llgo_tls_dtor_ready) {
            pthread_setspecific(g_llgo_tls_dtor_key, th);
        }
    }
    return th;
}

static inline HGCThread *ensure_thread(void) {
    HGCThread *th = tls_thread;
    if (__builtin_expect(th != NULL, 1)) {
        return th;
    }
    return ensure_thread_slow();
}

/* Write-barrier slow paths can only execute while hgc_wb_enabled != 0, which
 * implies hgc_init() has already run. Avoiding a reference to llgo_hgc_init_once
 * lets allocation-free binaries dead-strip the collector startup and mark engine
 * even if package init writes a global pointer. */
static HGCThread *ensure_thread_wb_slow(void) {
    if (atomic_load_explicit(&g_gc.initialized, memory_order_acquire) == 0) {
        return NULL;
    }
    HGCThread *th = tls_thread;
    if (!th) {
        int anchor = 0;
        th = hgc_register_thread(&anchor);
        if (g_llgo_tls_dtor_ready) {
            pthread_setspecific(g_llgo_tls_dtor_key, th);
        }
    }
    return th;
}

static inline HGCThread *ensure_thread_wb(void) {
    HGCThread *th = tls_thread;
    if (__builtin_expect(th != NULL, 1)) {
        return th;
    }
    return ensure_thread_wb_slow();
}

void llgo_hgc_init(void) {
    (void)ensure_thread();
}

static void *wait_gc_idle_blocking_cb(void *unused) {
    (void)unused;
#if defined(__linux__)
    atomic_fetch_add_explicit(&g_gc.collect_waiters, 1, memory_order_acq_rel);
#endif
    uint64_t helped_seq = 0;
    pthread_mutex_lock(&g_gc.gc_mu);
    while (atomic_load_explicit(&g_gc.gc_running, memory_order_acquire) != 0) {
        wait_gc_done_helping_dl_scan_locked(&helped_seq);
    }
    pthread_mutex_unlock(&g_gc.gc_mu);
#if defined(__linux__)
    atomic_fetch_sub_explicit(&g_gc.collect_waiters, 1, memory_order_acq_rel);
#endif
    return NULL;
}

int32_t llgo_hgc_set_gc_percent(int32_t percent) {
    HGCThread *th = ensure_thread();
    crit_enter(th);
    pthread_mutex_lock(&g_gc.pacer_mu);
    int32_t prev = hgc_pacer_set_gc_percent(&g_gc.pacer, percent);
    __atomic_store_n(&g_gc.cfg.gogc, (int)g_gc.pacer.gc_percent, __ATOMIC_RELEASE);
    hgc_pacer_commit(&g_gc.pacer, true);
    publish_pacer_targets_locked();
    if (atomic_load_explicit(&g_gc.gc_phase, memory_order_acquire) == GC_MARK) {
        /* Mirror Go 1.27 gcControllerCommit -> revise() during an active mark cycle
         * so concurrent mutator assists immediately pace against the updated goal. */
        publish_pacer_cycle_goal_locked(g_gc.pacer.gc_percent, hgc_pacer_heap_goal(&g_gc.pacer));
        hgc_pacer_revise(&g_gc.pacer);
    }
    pthread_mutex_unlock(&g_gc.pacer_mu);
    crit_exit(th);
    if (percent < 0) {
        /* Wait for any already-running automatic cycle to complete before
         * returning so callers observe stable NumGC once GOGC=-1 takes effect. */
        hgc_do_blocking(th, wait_gc_idle_blocking_cb, NULL);
    } else if (atomic_load_explicit(&g_gc.bytes_since_gc, memory_order_relaxed) >=
               atomic_load_explicit(&g_gc.trigger_gc_bytes, memory_order_relaxed)) {
        trigger_gc_async();
    }
    return prev;
}

static void *wait_free_os_mem_blocking_cb(void *unused) {
    (void)unused;
#if defined(__linux__)
    atomic_fetch_add_explicit(&g_gc.collect_waiters, 1, memory_order_acq_rel);
#endif
    uint64_t helped_seq = 0;
    pthread_mutex_lock(&g_gc.gc_mu);
    uint64_t target_seq = ++g_gc.free_os_mem_req_seq;
    atomic_store_explicit(&g_gc.gc_explicit, 1, memory_order_release);
    atomic_store_explicit(&g_gc.gc_requested, 1, memory_order_release);
    pthread_cond_signal(&g_gc.gc_wake_cond);
    while (g_gc.free_os_mem_done_seq < target_seq) {
        wait_gc_done_helping_dl_scan_locked(&helped_seq);
    }
    pthread_mutex_unlock(&g_gc.gc_mu);
#if defined(__linux__)
    atomic_fetch_sub_explicit(&g_gc.collect_waiters, 1, memory_order_acq_rel);
#endif
    return NULL;
}

int64_t llgo_hgc_set_memory_limit(int64_t limit) {
    HGCThread *th = ensure_thread();
    crit_enter(th);
    pthread_mutex_lock(&g_gc.heap_mu);
    uint64_t inuse = g_gc.heap_inuse_bytes;
    uint64_t free_unscav = g_gc.free_unscavenged_bytes;
    pthread_mutex_unlock(&g_gc.heap_mu);

    pthread_mutex_lock(&g_gc.pacer_mu);
    int64_t prev = hgc_pacer_set_memory_limit(&g_gc.pacer, limit);
    if (limit >= 0) {
        g_gc.pacer.heap_free = free_unscav;
        g_gc.pacer.mapped_ready = inuse + free_unscav;
        hgc_pacer_commit(&g_gc.pacer, true);
        publish_pacer_targets_locked();
        if (atomic_load_explicit(&g_gc.gc_phase, memory_order_acquire) == GC_MARK) {
            publish_pacer_cycle_goal_locked(g_gc.pacer.gc_percent, hgc_pacer_heap_goal(&g_gc.pacer));
            hgc_pacer_revise(&g_gc.pacer);
        }
    }
    pthread_mutex_unlock(&g_gc.pacer_mu);

    if (limit >= 0 && inuse + free_unscav > (uint64_t)limit) {
        uint64_t keep = ((uint64_t)limit > inuse) ? ((uint64_t)limit - inuse) : 0u;
        pthread_mutex_lock(&g_gc.gc_mu);
        if (!g_gc.scavenge_requested || keep < g_gc.scavenge_target_keep) {
            g_gc.scavenge_target_keep = keep;
        }
        g_gc.scavenge_requested = 1;
        pthread_cond_signal(&g_gc.gc_wake_cond);
        pthread_mutex_unlock(&g_gc.gc_mu);
    }
    crit_exit(th);

    if (limit >= 0 &&
        atomic_load_explicit(&g_gc.bytes_since_gc, memory_order_relaxed) >=
            atomic_load_explicit(&g_gc.trigger_gc_bytes, memory_order_relaxed)) {
        trigger_gc_async();
    }
    return prev;
}

void llgo_hgc_free_os_memory(void) {
    HGCThread *th = ensure_thread();
    hgc_do_blocking(th, wait_free_os_mem_blocking_cb, NULL);
}

void *llgo_hgc_malloc(size_t size) {
    return hgc_alloc(ensure_thread(), size);
}

void *llgo_hgc_malloc_typed(size_t size, size_t ptr_bytes) {
    return hgc_alloc_typed(ensure_thread(), size, ptr_bytes);
}

void *llgo_hgc_malloc_bitmap(size_t size, size_t ptr_bytes, const uint8_t *gcdata) {
    return hgc_alloc_bitmap(ensure_thread(), size, gcdata, ptr_bytes);
}

void *llgo_hgc_malloc_atomic(size_t size) {
    return hgc_alloc_atomic(ensure_thread(), size);
}

void *llgo_hgc_malloc_atomic_z(size_t size) {
    return hgc_alloc_atomic_z(ensure_thread(), size);
}

void *llgo_hgc_memalign(size_t alignment, size_t size) {
    HGCThread *th = ensure_thread();
    if (alignment <= 8u) {
        return hgc_alloc(th, size);
    }
    if ((alignment & (alignment - 1u)) != 0) {
        return NULL;
    }
    if (alignment == 16u && size < MAX_SMALL_SIZE) {
        uint32_t sc = size_to_class(size + 1u);
        if ((kSizeClassBytes[sc] & 15u) == 0) {
            return hgc_alloc(th, size);
        }
    }
    if (size > SIZE_MAX - alignment) {
        return NULL;
    }
    void *raw = hgc_alloc(th, size + alignment - 1u);
    if (!raw) {
        return NULL;
    }
    uintptr_t mask = alignment - 1u;
    return (void *)(((uintptr_t)raw + mask) & ~mask);
}

void *llgo_hgc_malloc_uncollectable(size_t size) {
    (void)ensure_thread();
    return hgc_alloc_root(size);
}

void llgo_hgc_free_root(void *ptr) {
    hgc_free_root(ptr);
}

void *llgo_hgc_base(const void *ptr) {
    return hgc_base(ptr);
}

void *llgo_hgc_span_start(const void *ptr) {
    Span *s;
    uint32_t idx;
    uintptr_t base;
    if (!resolve_interior((uintptr_t)ptr, &s, &idx, &base)) {
        return NULL;
    }
    return (void *)s->start;
}

size_t llgo_hgc_usable_size(const void *ptr) {
    return hgc_usable_size(ptr);
}

#if defined(__APPLE__) || defined(__linux__)
static atomic_size_t g_llgo_hgc_page_size;
#if defined(__APPLE__) && defined(MADV_ZERO)
static atomic_int g_llgo_hgc_madv_zero_unsupported;
#endif

static size_t llgo_hgc_get_page_size(void) {
    size_t ps = atomic_load_explicit(&g_llgo_hgc_page_size, memory_order_relaxed);
    if (ps == 0) {
        long v = sysconf(_SC_PAGESIZE);
        ps = v > 0 ? (size_t)v : 4096u;
        atomic_store_explicit(&g_llgo_hgc_page_size, ps, memory_order_relaxed);
    }
    return ps;
}

static int llgo_hgc_zero_pages_os(uintptr_t start, size_t span, size_t ps) {
#if defined(__APPLE__)
#if defined(MADV_ZERO)
    if (!atomic_load_explicit(&g_llgo_hgc_madv_zero_unsupported, memory_order_relaxed)) {
        if (madvise((void *)start, span, MADV_ZERO) == 0) {
            return 1;
        }
        if (errno == EINVAL) {
            atomic_store_explicit(&g_llgo_hgc_madv_zero_unsupported, 1, memory_order_relaxed);
        }
    }
#endif
    uintptr_t mid = start + ((span / 2u) & ~(ps - 1u));
    char resident = 0;
    if (mincore((const void *)mid, ps, &resident) == 0 && (resident & MINCORE_INCORE) != 0) {
        return 0;
    }
    return mmap((void *)start, span, PROT_READ | PROT_WRITE,
                MAP_PRIVATE | MAP_ANON | MAP_FIXED, -1, 0) != MAP_FAILED;
#elif defined(__linux__)
    if (span < (256u << 10)) {
        return 0;
    }
    uintptr_t mid = start + ((span / 2u) & ~(ps - 1u));
    unsigned char resident = 0;
    if (mincore((void *)mid, ps, &resident) == 0 && (resident & 1u) != 0) {
        return 0;
    }
    return madvise((void *)start, span, MADV_DONTNEED) == 0;
#else
    (void)start;
    (void)span;
    (void)ps;
    return 0;
#endif
}
#endif

void llgo_hgc_zero_atomic_large(void *p, size_t size) {
    if (!p || size == 0) {
        return;
    }
#if defined(__APPLE__) || defined(__linux__)
    size_t ps = llgo_hgc_get_page_size();
    if (ps == 0 || size < 4u * ps) {
        memset(p, 0, size);
        return;
    }
    uintptr_t addr = (uintptr_t)p;
    uintptr_t end_addr = addr + size;
    if (end_addr < addr) {
        memset(p, 0, size);
        return;
    }
    uintptr_t mask = ps - 1u;
    uintptr_t start = (addr + mask) & ~mask;
    uintptr_t end = end_addr & ~mask;
    if (start < addr || end <= start || (end - start) < 2u * ps) {
        memset(p, 0, size);
        return;
    }
    size_t span = (size_t)(end - start);
    if (!llgo_hgc_zero_pages_os(start, span, ps)) {
        memset(p, 0, size);
        return;
    }
    if (start > addr) {
        memset(p, 0, (size_t)(start - addr));
    }
    if (end_addr > end) {
        memset((void *)end, 0, (size_t)(end_addr - end));
    }
#else
    memset(p, 0, size);
#endif
}

typedef struct {
    void *(*start_routine)(void *);
    void *arg;
} HGCThreadStartArgs;

static void llgo_hgc_thread_exit_cleanup(void *raw) {
    HGCThread *th = (HGCThread *)raw;
    if (g_llgo_tls_dtor_ready) {
        pthread_setspecific(g_llgo_tls_dtor_key, NULL);
    }
    hgc_unregister_thread(th);
}

static void *llgo_hgc_thread_trampoline(void *raw) {
    int stack_anchor = 0;
    HGCThread *th = hgc_register_thread(&stack_anchor);
    if (g_llgo_tls_dtor_ready) {
        pthread_setspecific(g_llgo_tls_dtor_key, th);
    }
    HGCThreadStartArgs *sa = (HGCThreadStartArgs *)raw;
    void *(*routine)(void *) = sa->start_routine;
    void *arg = sa->arg;
    hgc_free_root(sa);

    void *ret = NULL;
    pthread_cleanup_push(llgo_hgc_thread_exit_cleanup, th);
    ret = routine(arg);
    pthread_cleanup_pop(1);
    return ret;
}

int llgo_hgc_pthread_create(pthread_t *thread, const pthread_attr_t *attr,
                            void *(*start_routine)(void *), void *arg) {
    HGCThread *th = ensure_thread();
    HGCThreadStartArgs *sa = (HGCThreadStartArgs *)hgc_alloc_root(sizeof(HGCThreadStartArgs));
    if (!sa) {
        return ENOMEM;
    }
    sa->start_routine = start_routine;
    sa->arg = arg;
    if (__builtin_expect(__atomic_load_n(&hgc_wb_enabled, __ATOMIC_RELAXED), 0) && arg != NULL) {
        crit_enter(th);
        if (__atomic_load_n(&hgc_wb_enabled, __ATOMIC_ACQUIRE)) {
            wb_buffer_ptr(th, arg);
        }
        crit_exit(th);
    }
    int err = pthread_create(thread, attr, llgo_hgc_thread_trampoline, sa);
    if (err != 0) {
        hgc_free_root(sa);
    }
    return err;
}

void *llgo_hgc_do_blocking(HGCBlockingFn fn, void *arg) {
    return hgc_do_blocking(ensure_thread(), fn, arg);
}

typedef struct {
    pthread_cond_t *cond;
    pthread_mutex_t *mutex;
    int err;
} HGCCondWaitArgs;

static void *llgo_hgc_cond_wait_cb(void *raw) {
    HGCCondWaitArgs *args = (HGCCondWaitArgs *)raw;
    args->err = pthread_cond_wait(args->cond, args->mutex);
    return NULL;
}

int llgo_hgc_cond_wait(void *cond, void *mutex) {
    HGCThread *th = ensure_thread();
    HGCCondWaitArgs args;
    args.cond = (pthread_cond_t *)cond;
    args.mutex = (pthread_mutex_t *)mutex;
    args.err = 0;
    hgc_do_blocking(th, llgo_hgc_cond_wait_cb, &args);
    return args.err;
}

int llgo_hgc_register_foreign_thread(void) {
    pthread_once(&g_llgo_hgc_once, llgo_hgc_init_once);
    if (tls_thread != NULL) {
        return 0;
    }
    int anchor = 0;
    HGCThread *th = hgc_register_thread(&anchor);
    if (g_llgo_tls_dtor_ready) {
        pthread_setspecific(g_llgo_tls_dtor_key, th);
    }
    return 1;
}

void llgo_hgc_unregister_foreign_thread(void) {
    HGCThread *th = tls_thread;
    if (!th) {
        return;
    }
    if (g_llgo_tls_dtor_ready) {
        pthread_setspecific(g_llgo_tls_dtor_key, NULL);
    }
    hgc_unregister_thread(th);
}

int llgo_hgc_thread_is_registered(void) {
    return tls_thread != NULL ? 1 : 0;
}

static void hgc_wb_shade_ptr_slow(HGCThread *th, void *ptr) {
    if ((uintptr_t)ptr < 0x10000ULL) {
        return;
    }
    if (!th) {
        th = tls_thread;
        if (!th) {
            return;
        }
    }
    crit_enter(th);
    if (__builtin_expect(__atomic_load_n(&hgc_wb_enabled, __ATOMIC_ACQUIRE) != 0, 1)) {
        wb_buffer_ptr(th, ptr);
    }
    crit_exit(th);
}

HGC_NOINLINE HGC_PRESERVE_MOST void llgo_hgc_wb_ptr(void **slot, void *new_val) {
    hgc_wb_slow(ensure_thread_wb(), slot, new_val);
}

void llgo_hgc_wb_ptr_checked(void **slot, void *new_val) {
    if (__builtin_expect(__atomic_load_n(&hgc_wb_enabled, __ATOMIC_RELAXED) == 0, 1)) {
        return;
    }
    hgc_wb_slow(ensure_thread_wb(), slot, new_val);
}

HGC_NOINLINE HGC_PRESERVE_MOST void llgo_hgc_wb_clear_ptr(void **slot) {
    hgc_wb_clear_ptr_slow(ensure_thread_wb(), slot);
}

void llgo_hgc_wb_clear_ptr_checked(void **slot) {
    if (__builtin_expect(__atomic_load_n(&hgc_wb_enabled, __ATOMIC_RELAXED) == 0, 1)) {
        return;
    }
    hgc_wb_clear_ptr_slow(ensure_thread_wb(), slot);
}

void llgo_hgc_wb_struct(void *dst, const void *src, size_t size) {
    if (__builtin_expect(__atomic_load_n(&hgc_wb_enabled, __ATOMIC_RELAXED) == 0, 1)) {
        return;
    }
    hgc_bulk_barrier(ensure_thread_wb(), dst, src, size);
}

HGC_NOINLINE HGC_PRESERVE_MOST void llgo_hgc_wb_struct_bitmap(void *dst, const void *src, const uint8_t *gcdata, size_t ptr_bytes) {
    if (__builtin_expect(__atomic_load_n(&hgc_wb_enabled, __ATOMIC_RELAXED) == 0, 1)) {
        return;
    }
    if (!dst || !gcdata || ptr_bytes == 0) {
        return;
    }
    HGCThread *th = ensure_thread_wb();
    if (!th) {
        return;
    }
    crit_enter(th);
    if (__builtin_expect(__atomic_load_n(&hgc_wb_enabled, __ATOMIC_ACQUIRE) != 0, 1)) {
        hgc_bulk_barrier_bitmap_locked(th, dst, src, gcdata, ptr_bytes);
    }
    crit_exit(th);
}

void llgo_hgc_bulk_barrier(void *dst, const void *src, size_t size) {
    llgo_hgc_wb_struct(dst, src, size);
}

void llgo_hgc_write_barrier_ptr(void **slot, void *new_val) {
    llgo_hgc_wb_ptr_checked(slot, new_val);
}

void llgo_hgc_wb_clear(void *dst, size_t size) {
    if (__builtin_expect(__atomic_load_n(&hgc_wb_enabled, __ATOMIC_RELAXED) == 0, 1)) {
        return;
    }
    hgc_bulk_barrier_clear(ensure_thread_wb(), dst, size);
}

void llgo_hgc_wb_shade(void *ptr) {
    if (!ptr) {
        return;
    }
    if (__builtin_expect(__atomic_load_n(&hgc_wb_enabled, __ATOMIC_RELAXED), 0)) {
        HGCThread *th = ensure_thread_wb();
        if (!th) {
            return;
        }
        crit_enter(th);
        if (__atomic_load_n(&hgc_wb_enabled, __ATOMIC_ACQUIRE)) {
            wb_buffer_ptr(th, ptr);
        }
        crit_exit(th);
    }
}

HGC_NOINLINE HGC_PRESERVE_MOST void llgo_hgc_wb_shade_ptr(void *ptr) {
    hgc_wb_shade_ptr_slow(ensure_thread_wb(), ptr);
}

HGC_NOINLINE HGC_PRESERVE_MOST void llgo_hgc_wb_park(void) {
    hgc_wb_park();
}

void llgo_hgc_wb_crit_enter(void) {
    hgc_wb_crit_enter();
}

void llgo_hgc_wb_crit_exit(void) {
    hgc_wb_crit_exit();
}

/* Out-of-line write-barrier store helpers for -Os/-Oz and package init
 * functions. Each preserves the exact [check -> barrier -> store] critical
 * region bounded by hgc_tls_state.crit_depth so async SIGURG never splits a
 * barrier check from its store before STW #2 termination. */
HGC_NOINLINE HGC_PRESERVE_MOST void llgo_hgc_store_ptr(void **slot, void *new_val) {
    hgc_tls_state.crit_depth++;
    atomic_signal_fence(memory_order_seq_cst);
    if (__builtin_expect(__atomic_load_n(&hgc_wb_enabled, __ATOMIC_RELAXED) != 0, 0)) {
        hgc_wb_slow(ensure_thread_wb(), slot, new_val);
    }
    __atomic_store_n(slot, new_val, __ATOMIC_RELAXED);
    atomic_signal_fence(memory_order_seq_cst);
    uint32_t d = --hgc_tls_state.crit_depth;
    atomic_signal_fence(memory_order_seq_cst);
    if (d == 0 && __builtin_expect(hgc_tls_state.sig_pending, 0)) {
        hgc_wb_park();
    }
}

HGC_NOINLINE HGC_PRESERVE_MOST void llgo_hgc_store_ptr_const(void **slot, void *new_val) {
    hgc_tls_state.crit_depth++;
    atomic_signal_fence(memory_order_seq_cst);
    if (__builtin_expect(__atomic_load_n(&hgc_wb_enabled, __ATOMIC_RELAXED) != 0, 0)) {
        hgc_wb_clear_ptr_slow(ensure_thread_wb(), slot);
    }
    __atomic_store_n(slot, new_val, __ATOMIC_RELAXED);
    atomic_signal_fence(memory_order_seq_cst);
    uint32_t d = --hgc_tls_state.crit_depth;
    atomic_signal_fence(memory_order_seq_cst);
    if (d == 0 && __builtin_expect(hgc_tls_state.sig_pending, 0)) {
        hgc_wb_park();
    }
}

HGC_NOINLINE HGC_PRESERVE_MOST void llgo_hgc_store_ptr_fresh(void **slot, void *new_val) {
    hgc_tls_state.crit_depth++;
    atomic_signal_fence(memory_order_seq_cst);
    if (__builtin_expect(__atomic_load_n(&hgc_wb_enabled, __ATOMIC_RELAXED) != 0, 0)) {
        hgc_wb_shade_ptr_slow(ensure_thread_wb(), new_val);
    }
    __atomic_store_n(slot, new_val, __ATOMIC_RELAXED);
    atomic_signal_fence(memory_order_seq_cst);
    uint32_t d = --hgc_tls_state.crit_depth;
    atomic_signal_fence(memory_order_seq_cst);
    if (d == 0 && __builtin_expect(hgc_tls_state.sig_pending, 0)) {
        hgc_wb_park();
    }
}

HGC_NOINLINE HGC_PRESERVE_MOST void llgo_hgc_store_ptr_atomic(void **slot, void *new_val) {
    hgc_tls_state.crit_depth++;
    atomic_signal_fence(memory_order_seq_cst);
    if (__builtin_expect(__atomic_load_n(&hgc_wb_enabled, __ATOMIC_RELAXED) != 0, 0)) {
        hgc_wb_slow(ensure_thread_wb(), slot, new_val);
    }
    __atomic_store_n(slot, new_val, __ATOMIC_SEQ_CST);
    atomic_signal_fence(memory_order_seq_cst);
    uint32_t d = --hgc_tls_state.crit_depth;
    atomic_signal_fence(memory_order_seq_cst);
    if (d == 0 && __builtin_expect(hgc_tls_state.sig_pending, 0)) {
        hgc_wb_park();
    }
}

HGC_NOINLINE HGC_PRESERVE_MOST void llgo_hgc_store_struct_bitmap(void *dst, const void *src,
                                                    const uint8_t *gcdata,
                                                    size_t ptr_bytes,
                                                    size_t total_bytes) {
    hgc_tls_state.crit_depth++;
    atomic_signal_fence(memory_order_seq_cst);
    if (__builtin_expect(__atomic_load_n(&hgc_wb_enabled, __ATOMIC_RELAXED) != 0, 0)) {
        if (gcdata && ptr_bytes != 0) {
            HGCThread *th = ensure_thread_wb();
            if (th) {
                crit_enter(th);
                if (__builtin_expect(__atomic_load_n(&hgc_wb_enabled, __ATOMIC_ACQUIRE) != 0, 1)) {
                    hgc_bulk_barrier_bitmap_locked(th, dst, src, gcdata, ptr_bytes);
                }
                crit_exit(th);
            }
        }
    }
    if (total_bytes != 0) {
        memcpy(dst, src, total_bytes);
    }
    atomic_signal_fence(memory_order_seq_cst);
    uint32_t d = --hgc_tls_state.crit_depth;
    atomic_signal_fence(memory_order_seq_cst);
    if (d == 0 && __builtin_expect(hgc_tls_state.sig_pending, 0)) {
        hgc_wb_park();
    }
}

HGC_NOINLINE HGC_PRESERVE_MOST void llgo_hgc_store_struct(void *dst, const void *src, size_t size) {
    hgc_tls_state.crit_depth++;
    atomic_signal_fence(memory_order_seq_cst);
    if (__builtin_expect(__atomic_load_n(&hgc_wb_enabled, __ATOMIC_RELAXED) != 0, 0)) {
        if (size >= sizeof(void *)) {
            HGCThread *th = ensure_thread_wb();
            if (th) {
                crit_enter(th);
                if (__builtin_expect(__atomic_load_n(&hgc_wb_enabled, __ATOMIC_ACQUIRE) != 0, 1)) {
                    hgc_bulk_barrier_locked(th, dst, src, size);
                }
                crit_exit(th);
            }
        }
    }
    if (size != 0) {
        memmove(dst, src, size);
    }
    atomic_signal_fence(memory_order_seq_cst);
    uint32_t d = --hgc_tls_state.crit_depth;
    atomic_signal_fence(memory_order_seq_cst);
    if (d == 0 && __builtin_expect(hgc_tls_state.sig_pending, 0)) {
        hgc_wb_park();
    }
}

int llgo_hgc_wb_sig_pending(void) {
    return hgc_tls_state.sig_pending != 0 ? 1 : 0;
}

void llgo_hgc_recover_fault_crit(void) {
    bool had_crit = (hgc_tls_state.crit_depth != 0);
    hgc_tls_state.crit_depth = 0;
    HGCThread *th = tls_thread;
    if (th && th->gc_crit_depth != 0) {
        had_crit = true;
        th->gc_crit_depth = 0;
    }
    atomic_signal_fence(memory_order_seq_cst);
    if (had_crit && (hgc_tls_state.sig_pending || (th && th->sig_pending_stop))) {
        hgc_wb_park();
    }
}

void llgo_hgc_memmove_ptr(void *dst, const void *src, size_t size) {
    if (src) bulk_pointer_write(NULL, dst, src, size, true, false, NULL);
}

HGC_NOINLINE HGC_PRESERVE_MOST void llgo_hgc_store_memmove(void *dst, const void *src, size_t size) {
    llgo_hgc_memmove_ptr(dst, src, size);
}

void llgo_hgc_memclr_ptr(void *dst, size_t size) {
    bulk_pointer_write(NULL, dst, NULL, size, true, false, NULL);
}

void llgo_hgc_copy_to_fresh(void *dst, const void *src, size_t size) {
    if (src) bulk_pointer_write(NULL, dst, src, size, true, true, NULL);
}

void llgo_hgc_write_typed(void *dst, const void *src, size_t size, size_t elem_size,
                          size_t ptr_bytes, const uint8_t *bitmap) {
    BulkLayout layout = {elem_size, ptr_bytes, bitmap};
    bulk_pointer_write(NULL, dst, src, size, true, false, &layout);
}

void llgo_hgc_atomic_store_ptr(void **slot, void *new_val) {
    hgc_tls_state.crit_depth++;
    atomic_signal_fence(memory_order_seq_cst);
    if (__builtin_expect(__atomic_load_n(&hgc_wb_enabled, __ATOMIC_ACQUIRE) != 0, 0)) {
        hgc_wb_slow(ensure_thread_wb(), slot, new_val);
    }
    __atomic_store_n(slot, new_val, __ATOMIC_SEQ_CST);
    atomic_signal_fence(memory_order_seq_cst);
    uint32_t d = --hgc_tls_state.crit_depth;
    atomic_signal_fence(memory_order_seq_cst);
    if (d == 0 && __builtin_expect(hgc_tls_state.sig_pending, 0)) {
        hgc_wb_park();
    }
}

int llgo_hgc_atomic_cas_ptr(void **slot, void *old_val, void *new_val) {
    hgc_tls_state.crit_depth++;
    atomic_signal_fence(memory_order_seq_cst);
    if (__builtin_expect(__atomic_load_n(&hgc_wb_enabled, __ATOMIC_ACQUIRE) != 0, 0)) {
        hgc_wb_slow(ensure_thread_wb(), slot, new_val);
    }
    void *expected = old_val;
    int ok = __atomic_compare_exchange_n(slot, &expected, new_val, false,
                                         __ATOMIC_SEQ_CST, __ATOMIC_SEQ_CST) ? 1 : 0;
    atomic_signal_fence(memory_order_seq_cst);
    uint32_t d = --hgc_tls_state.crit_depth;
    atomic_signal_fence(memory_order_seq_cst);
    if (d == 0 && __builtin_expect(hgc_tls_state.sig_pending, 0)) {
        hgc_wb_park();
    }
    return ok;
}

int llgo_hgc_using_shared_sigurg(void) {
    (void)ensure_thread();
    return g_gc.using_shared_sigurg;
}

void llgo_hgc_set_finalizer(void *ptr, HGCFinalizerFn fn, void *arg) {
    (void)ensure_thread();
    hgc_set_finalizer(ptr, fn, arg);
}

uint64_t llgo_hgc_add_cleanup(void *ptr, HGCCleanupFn fn, void *arg) {
    (void)ensure_thread();
    return hgc_add_cleanup(ptr, fn, arg);
}

void llgo_hgc_stop_cleanup(uint64_t cleanup_id) {
    (void)ensure_thread();
    hgc_stop_cleanup(cleanup_id);
}

void *llgo_hgc_register_weak(void *ptr) {
    (void)ensure_thread();
    return hgc_register_weak(ptr);
}

void *llgo_hgc_weak_value(void *handle) {
    return hgc_weak_value(ensure_thread(), (HGCWeakHandle *)handle);
}

void llgo_hgc_collect(void) {
    hgc_collect(ensure_thread());
}

void llgo_hgc_drain_finalizers(void) {
    (void)ensure_thread();
    hgc_drain_finalizers();
}

void llgo_hgc_get_memstats(uint64_t *heap_alloc, uint64_t *total_alloc, uint64_t *heap_sys,
                           uint64_t *heap_inuse, uint64_t *mallocs, uint64_t *frees,
                           uint32_t *num_gc, uint64_t *pause_total_ns) {
    (void)ensure_thread();
    HGCStats st;
    hgc_get_stats(&st);
    if (heap_alloc) *heap_alloc = st.live_bytes;
    if (total_alloc) *total_alloc = st.total_alloc_bytes;
    if (heap_sys) *heap_sys = st.heap_sys_bytes;
    if (heap_inuse) *heap_inuse = st.heap_inuse_bytes;
    if (mallocs) *mallocs = st.total_mallocs;
    if (frees) *frees = st.total_frees;
    if (num_gc) *num_gc = st.num_gc;
    if (pause_total_ns) *pause_total_ns = st.stw_pause_total_ns;
}
