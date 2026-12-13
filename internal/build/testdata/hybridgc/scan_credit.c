#include "hybridgc.c"

int main(void) {
    HGCConfig cfg = {.gogc = -1, .mark_workers = 2};
    hgc_init(&cfg);
    int anchor;
    HGCThread *thread = hgc_register_thread(&anchor);
    const size_t bytes = 8u << 20;
    uintptr_t *array = hgc_alloc_typed(thread, bytes, bytes);
    void *leaf = hgc_alloc_atomic_z(thread, 32);
    assert(array && leaf);
    array[bytes / sizeof(*array) - 1] = (uintptr_t)leaf;

    WorkBuf *work = NULL;
    uint64_t marked = 0, scanned = 0;
    scan_object_cnt(&work, array, &marked, &scanned, true);
    wait_mark_workers_idle();
    assert(scanned == OBLET_BYTES);
    assert(marked == 0);
    assert(atomic_load(&g_gc.bg_marked_bytes) == hgc_usable_size(leaf));
    assert(atomic_load(&g_gc.bg_scan_credit) == (int64_t)(bytes - scanned));
    assert(atomic_load(&g_gc.bg_scanned_bytes) == bytes - scanned);

    // Revisiting a marked leaf still incurs the cost of scanning the array.
    scanned = 0;
    scan_object_cnt(&work, array, &marked, &scanned, false);
    assert(scanned == bytes);
    assert(marked == 0);

    hgc_unregister_thread(thread);
    hgc_shutdown();
    return 0;
}
