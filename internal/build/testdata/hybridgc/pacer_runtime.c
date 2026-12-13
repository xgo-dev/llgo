#include "hybridgc.c"

#include <assert.h>
#include <math.h>
#include <pthread.h>
#include <stdio.h>

typedef struct {
    size_t count;
    size_t size;
    size_t expected_billed;
} ExitingBlackAllocArg;

static void *exiting_black_alloc_worker(void *raw) {
    ExitingBlackAllocArg *arg = (ExitingBlackAllocArg *)raw;
    int anchor = 0;
    HGCThread *th = hgc_register_thread(&anchor);
    assert(th != NULL);
    size_t total = 0;
    for (size_t i = 0; i < arg->count; i++) {
        void *p = hgc_alloc_atomic(th, arg->size);
        assert(p != NULL);
        total += hgc_usable_size(p);
    }
    arg->expected_billed = total;
    /* Exiting mid-mark must flush thread-local black-allocated bytes into g_gc.black_alloc_bytes. */
    hgc_unregister_thread(th);
    return NULL;
}

static void test_exact_black_alloc_accounting(HGCThread *th) {
    /* Start from a clean idle state with automatic GC disabled. */
    th->paced_alloc_bytes = atomic_load_explicit(&th->alloc_bytes, memory_order_relaxed);
    th->local_scan_alloc_bytes = 0;
    th->local_black_alloc_bytes = 0;
    th->black_alloc_epoch = 0;
    atomic_store_explicit(&g_gc.gc_phase, GC_OFF, memory_order_release);
    atomic_store_explicit(&g_gc.alloc_black, 0, memory_order_release);
    atomic_store_explicit(&g_gc.fast_flags, 0, memory_order_release);

    /* 1. Allocate 31 KiB BEFORE mark begins (below the 32 KiB batch flush threshold). */
    for (int i = 0; i < 31; i++) {
        void *p = hgc_alloc_atomic(th, 1024);
        assert(p != NULL);
    }
    assert(atomic_load_explicit(&th->alloc_bytes, memory_order_relaxed) - th->paced_alloc_bytes == 31u * 1024u);
    assert(th->local_black_alloc_bytes == 0);

    /* 2. Enter a simulated mark phase. */
    uint64_t ep = atomic_fetch_add_explicit(&g_gc.mark_epoch, 1u, memory_order_acq_rel) + 1u;
    atomic_store_explicit(&g_gc.black_alloc_bytes, 0, memory_order_relaxed);
    atomic_store_explicit(&g_gc.bytes_since_gc, 0, memory_order_relaxed);
    pthread_mutex_lock(&g_gc.pacer_mu);
    g_gc.pacer.heap_marked = 16u << 20;
    g_gc.pacer.heap_live = 16u << 20;
    g_gc.pacer.last_heap_scan = 8u << 20;
    hgc_pacer_set_gc_percent(&g_gc.pacer, 100);
    hgc_pacer_commit(&g_gc.pacer, true);
    hgc_pacer_start_cycle(&g_gc.pacer, 0, 4);
    g_gc.pacer_cycle_heap_marked = g_gc.pacer.heap_marked;
    g_gc.pacer_cycle_triggered = g_gc.pacer.triggered;
    g_gc.pacer_cycle_scan_expected = g_gc.pacer.last_heap_scan;
    g_gc.pacer_cycle_max_stack_scan = 0;
    g_gc.pacer_cycle_globals_scan = 0;
    g_gc.pacer_cycle_heap_scan_start = g_gc.pacer.heap_scan;
    publish_pacer_cycle_goal_locked(g_gc.pacer.gc_percent, hgc_pacer_heap_goal(&g_gc.pacer));
    pthread_mutex_unlock(&g_gc.pacer_mu);

    atomic_store_explicit(&g_gc.alloc_black, 1, memory_order_release);
    atomic_store_explicit(&g_gc.fast_flags, FAST_FLAG_ALLOC_BLACK, memory_order_release);
    atomic_store_explicit(&g_gc.gc_phase, GC_MARK, memory_order_release);

    /* 3. Allocate 4 KiB black: crosses the 32 KiB batch threshold (31 + 4 = 35 KiB),
     *    triggering mutator_assist_mark, then allocate 3 KiB more (sub-32 KiB tail). */
    size_t main_black_expected = 0;
    for (int i = 0; i < 7; i++) {
        void *p = hgc_alloc_atomic(th, 1024);
        assert(p != NULL);
        main_black_expected += hgc_usable_size(p);
    }
    assert(main_black_expected == 7u * 1024u);
    /* Must NOT include the 31 KiB allocated before mark started! */
    assert(th->black_alloc_epoch == ep);
    assert(th->local_black_alloc_bytes == main_black_expected);

    /* 4. Spawn a thread that allocates 2 KiB black and exits mid-mark. */
    ExitingBlackAllocArg arg = {.count = 2, .size = 1024, .expected_billed = 0};
    pthread_t worker;
    assert(pthread_create(&worker, NULL, exiting_black_alloc_worker, &arg) == 0);
    assert(pthread_join(worker, NULL) == 0);
    assert(arg.expected_billed == 2u * 1024u);
    assert(atomic_load_explicit(&g_gc.black_alloc_bytes, memory_order_relaxed) == arg.expected_billed);

    /* 5. Simulate STW #2 summation across active threads. */
    pthread_mutex_lock(&g_gc.thread_mu);
    for (HGCThread *cur = g_gc.threads; cur; cur = cur->next) {
        if (cur->black_alloc_epoch == ep && cur->local_black_alloc_bytes > 0) {
            atomic_fetch_add_explicit(&g_gc.black_alloc_bytes, cur->local_black_alloc_bytes, memory_order_relaxed);
            cur->local_black_alloc_bytes = 0;
        }
    }
    pthread_mutex_unlock(&g_gc.thread_mu);

    uint64_t total_black = atomic_load_explicit(&g_gc.black_alloc_bytes, memory_order_relaxed);
    assert(total_black == main_black_expected + arg.expected_billed);

    /* Clean up simulated mark state. */
    atomic_store_explicit(&g_gc.gc_phase, GC_OFF, memory_order_release);
    atomic_store_explicit(&g_gc.alloc_black, 0, memory_order_release);
    atomic_store_explicit(&g_gc.fast_flags, 0, memory_order_release);
}

typedef struct {
    _Atomic int stop;
    _Atomic int seen_200;
    _Atomic int seen_100;
    uint64_t reads;
} ConcurrentGoalReaderArg;

static void *concurrent_goal_reader(void *raw) {
    ConcurrentGoalReaderArg *arg = (ConcurrentGoalReaderArg *)raw;
    const uint64_t MiB = 1ULL << 20;
    uint64_t n = 0;
    while (!atomic_load_explicit(&arg->stop, memory_order_acquire)) {
        int32_t pct = 0;
        uint64_t goal = 0;
        read_pacer_cycle_goal(&pct, &goal);
        assert((pct == 200 && goal == 300u * MiB) ||
               (pct == 100 && goal == 200u * MiB));
        if (pct == 200) {
            atomic_store_explicit(&arg->seen_200, 1, memory_order_release);
        } else {
            atomic_store_explicit(&arg->seen_100, 1, memory_order_release);
        }
        n++;
    }
    arg->reads = n;
    return NULL;
}

static void test_mid_cycle_set_gc_percent_updates_assist(void) {
    /* Set up an active mark cycle:
     * heap_marked = 100 MiB, triggered = 180 MiB (bytes_since_gc = 80 MiB),
     * last_heap_scan = 80 MiB, scanned_bytes = 0.
     * With GOGC=200 -> goal = 300 MiB -> heapRemaining = 120 MiB -> ratio = 80 / 120 = 0.6667.
     * After mid-cycle SetGCPercent(100) -> goal = 200 MiB -> heapRemaining = 20 MiB -> ratio = 80 / 20 = 4.0. */
    const uint64_t MiB = 1ULL << 20;
    atomic_store_explicit(&g_gc.bytes_since_gc, 80u * MiB, memory_order_relaxed);
    atomic_store_explicit(&g_gc.scanned_bytes, 0, memory_order_relaxed);
    atomic_store_explicit(&g_gc.stack_scanned_bytes, 0, memory_order_relaxed);

    pthread_mutex_lock(&g_gc.pacer_mu);
    hgc_pacer_init(&g_gc.pacer, 200, INT64_MAX, 4u * MiB);
    g_gc.pacer.heap_marked = 100u * MiB;
    g_gc.pacer.heap_live = 180u * MiB;
    g_gc.pacer.last_heap_scan = 80u * MiB;
    g_gc.pacer.heap_scan = 80u * MiB;
    g_gc.pacer.last_stack_scan = 0;
    g_gc.pacer.max_stack_scan = 0;
    g_gc.pacer.globals_scan = 0;
    hgc_pacer_commit(&g_gc.pacer, true);
    hgc_pacer_start_cycle(&g_gc.pacer, 0, 4);
    g_gc.pacer_cycle_heap_marked = g_gc.pacer.heap_marked;
    g_gc.pacer_cycle_triggered = g_gc.pacer.triggered;
    g_gc.pacer_cycle_scan_expected = g_gc.pacer.last_heap_scan;
    g_gc.pacer_cycle_max_stack_scan = 0;
    g_gc.pacer_cycle_globals_scan = 0;
    g_gc.pacer_cycle_heap_scan_start = g_gc.pacer.heap_scan;
    publish_pacer_cycle_goal_locked(g_gc.pacer.gc_percent, hgc_pacer_heap_goal(&g_gc.pacer));
    pthread_mutex_unlock(&g_gc.pacer_mu);

    atomic_store_explicit(&g_gc.gc_phase, GC_MARK, memory_order_release);

    double ratio_before = current_mutator_assist_ratio();
    assert(fabs(ratio_before - (80.0 / 120.0)) < 1e-6);

    /* Lower GOGC mid-cycle from 200 -> 100 and verify live assist ratio updates immediately. */
    int32_t old = llgo_hgc_set_gc_percent(100);
    assert(old == 200);
    int32_t cur_pct = 0;
    uint64_t cur_goal = 0;
    read_pacer_cycle_goal(&cur_pct, &cur_goal);
    assert(cur_pct == 100);
    assert(cur_goal == 200u * MiB);

    double ratio_after = current_mutator_assist_ratio();
    assert(fabs(ratio_after - (80.0 / 20.0)) < 1e-6);
    assert(ratio_after > ratio_before * 5.0);

    /* Concurrent seqlock publish/read stress: hold each of the first two target
     * values until both readers confirm observing it (avoiding startup-scheduling
     * flakes where the writer finishes before a reader starts), then freely toggle
     * between 200 (300 MiB) and 100 (200 MiB) and verify zero torn pairs. */
    ConcurrentGoalReaderArg r1 = {.stop = 0, .seen_200 = 0, .seen_100 = 0, .reads = 0};
    ConcurrentGoalReaderArg r2 = {.stop = 0, .seen_200 = 0, .seen_100 = 0, .reads = 0};
    pthread_t t1, t2;
    (void)llgo_hgc_set_gc_percent(200);
    assert(pthread_create(&t1, NULL, concurrent_goal_reader, &r1) == 0);
    assert(pthread_create(&t2, NULL, concurrent_goal_reader, &r2) == 0);
    while (!atomic_load_explicit(&r1.seen_200, memory_order_acquire) ||
           !atomic_load_explicit(&r2.seen_200, memory_order_acquire)) {
        sched_yield();
    }
    (void)llgo_hgc_set_gc_percent(100);
    while (!atomic_load_explicit(&r1.seen_100, memory_order_acquire) ||
           !atomic_load_explicit(&r2.seen_100, memory_order_acquire)) {
        sched_yield();
    }
    for (int i = 0; i < 4000; i++) {
        (void)llgo_hgc_set_gc_percent((i & 1) ? 100 : 200);
    }
    atomic_store_explicit(&r1.stop, 1, memory_order_release);
    atomic_store_explicit(&r2.stop, 1, memory_order_release);
    assert(pthread_join(t1, NULL) == 0);
    assert(pthread_join(t2, NULL) == 0);
    assert(r1.reads > 0 && r2.reads > 0);

    /* Restore GOGC=-1 and idle phase before shutdown. */
    atomic_store_explicit(&g_gc.gc_phase, GC_OFF, memory_order_release);
    (void)llgo_hgc_set_gc_percent(-1);
}

static void test_exiting_thread_triggers_gc(HGCThread *th) {
    /* Reset prior fixture accounting. The worker's 2 KiB never reach the
     * normal batching threshold, so only unregister can request this GC. */
    atomic_store(&g_gc.bytes_since_gc, 0);
    atomic_store(&g_gc.trigger_gc_bytes, 2048);
    uint32_t before = atomic_load(&g_gc.num_gc);
    ExitingBlackAllocArg arg = {.count = 2, .size = 1024};
    pthread_t worker;
    assert(pthread_create(&worker, NULL, exiting_black_alloc_worker, &arg) == 0);
    assert(pthread_join(worker, NULL) == 0);
    uint64_t deadline = now_ns() + 3000000000ULL;
    while (atomic_load(&g_gc.num_gc) == before && now_ns() < deadline) {
        hgc_safepoint(th);
        sched_yield();
    }
    assert(atomic_load(&g_gc.num_gc) > before);
}

static void test_memory_limit_counts_inuse_spans_once(HGCThread *th) {
    const uint64_t MiB = 1ULL << 20;
    for (int i = 0; i < 36; i++) {
        assert(hgc_alloc_atomic(th, MiB) != NULL);
    }

    /* Keep a premature cycle from changing the snapshot before we inspect it. */
    crit_enter(th);
    int64_t prev = llgo_hgc_set_memory_limit(64u * MiB);
    pthread_mutex_lock(&g_gc.pacer_mu);
    uint64_t goal = hgc_pacer_heap_goal(&g_gc.pacer);
    assert(g_gc.pacer.heap_alloc >= 36u * MiB);
    assert(g_gc.pacer.mapped_ready == g_gc.pacer.heap_alloc + g_gc.pacer.heap_free);
    assert(goal > 60u * MiB);
    pthread_mutex_unlock(&g_gc.pacer_mu);
    crit_exit(th);

    llgo_hgc_set_memory_limit(prev);
}

int main(void) {
    HGCConfig cfg = {.gogc = -1, .mark_workers = 2};
    hgc_init(&cfg);
    int anchor = 0;
    HGCThread *th = hgc_register_thread(&anchor);
    assert(th != NULL);

    test_memory_limit_counts_inuse_spans_once(th);
    test_exact_black_alloc_accounting(th);
    test_mid_cycle_set_gc_percent_updates_assist();
    test_exiting_thread_triggers_gc(th);

    hgc_unregister_thread(th);
    hgc_shutdown();
    printf("PACER_RUNTIME_WIRING_OK\n");
    return 0;
}
