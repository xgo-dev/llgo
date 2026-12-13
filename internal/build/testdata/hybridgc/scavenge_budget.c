#define madvise hgc_test_madvise
#include "hybridgc.c"
#undef madvise

static Span first, second;
static unsigned failures, successes;

/* Fail every advice mode on the first span, including the Darwin fallback. */
int hgc_test_madvise(void *addr, size_t length, int advice) {
    (void)advice;
    if ((uintptr_t)addr == first.start) {
        failures++;
        errno = EAGAIN;
        return -1;
    }
    assert((uintptr_t)addr == second.start && length == second.npages * PAGE_SIZE);
    successes++;
    return 0;
}

int main(void) {
    const size_t os_page = hgc_os_page_size();
    const uint32_t pages = os_page > PAGE_SIZE ? (uint32_t)(os_page / PAGE_SIZE) : 1u;
    assert(pages < 16u);
    /* Both ranges are OS-page aligned. Bucket zero is visited first. The
     * addresses are used only by the mock and never dereferenced. */
    first.start = 0x100000;
    first.npages = 16;
    second.start = 0x200000;
    second.npages = pages;
    pthread_mutex_init(&g_gc.heap_mu, NULL);
    span_list_push_front(&g_gc.free_spans[0], &first);
    span_list_push_front(&g_gc.free_spans[pages], &second);
    uint64_t keep = (uint64_t)first.npages * PAGE_SIZE;
    uint64_t target = (uint64_t)pages * PAGE_SIZE;
    g_gc.free_unscavenged_bytes = keep + target;
    scavenge_free_spans(keep, 0);
    assert(failures > 0 && successes == 1);
    assert(first.scavenged_bytes == 0 && second.scavenged_bytes == target);
    assert(g_gc.free_unscavenged_bytes == keep && atomic_load(&g_gc.scavenged_bytes) == target);
    assert(g_gc.heap_released_bytes == target);
    assert(span_list_pop(&g_gc.free_spans[0]) == &first);
    g_gc.free_unscavenged_bytes -= keep;
    assert(pop_free_span_locked(pages) == &second);
    assert(g_gc.heap_released_bytes == 0 && atomic_load(&g_gc.scavenged_bytes) == target);
    pthread_mutex_destroy(&g_gc.heap_mu);
    return 0;
}
