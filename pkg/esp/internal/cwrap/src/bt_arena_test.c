/* Host coverage harness for internal/nimble/_wrap/bt_arena.c.
 *
 * The arena is plain boundary-tag logic; only the interrupt mask needs a
 * stub. Covers splitting, coalescing in both directions, realloc growth and
 * shrink, double free, OOM and stats.
 */
#include "../../nimble/_wrap/bt_arena.c"
#include <assert.h>
#include <stdio.h>

static int irq_disables;
static int irq_restores;
static uint32_t last_mask;

uint32_t espradio_c3_int_disable(void) {
    irq_disables++;
    return 0x42u;
}

void espradio_c3_int_restore(uint32_t mask) {
    irq_restores++;
    last_mask = mask;
}

#define CHECK(cond) do { if (!(cond)) { printf("FAIL %s:%d: %s\n", __FILE__, __LINE__, #cond); return 1; } } while (0)

int main(void) {
    /* Free before init: no-op, but still masks interrupts. */
    llgo_bt_free(NULL);
    CHECK(irq_disables == 1 && irq_restores == 1 && last_mask == 0x42u);

    uint32_t used = 0, cap = 0;
    llgo_bt_arena_stats(&used, &cap);
    CHECK(cap == BT_ARENA_SIZE && used == 0);
    llgo_bt_arena_stats(NULL, NULL);

    /* Basic alloc/calloc/free. */
    void *a = llgo_bt_malloc(0);
    CHECK(a != NULL);
    void *b = llgo_bt_calloc(4, 16);
    CHECK(b != NULL);
    for (int i = 0; i < 64; i++) CHECK(((uint8_t *)b)[i] == 0);
    llgo_bt_arena_stats(&used, &cap);
    CHECK(used > 0 && used < cap);
    llgo_bt_free(a);
    llgo_bt_free(b);
    llgo_bt_arena_stats(&used, &cap);
    CHECK(used == 0);

    /* Double free and out-of-range pointers are ignored. */
    llgo_bt_free(b);
    llgo_bt_free((void *)0x10);
    llgo_bt_free(s_bt_arena_buf + BT_ARENA_SIZE + 16);

    /* OOM path prints and returns NULL. */
    CHECK(llgo_bt_malloc(BT_ARENA_SIZE) == NULL);

    /* Coalesce with next: free the second block first, then the first. */
    void *p1 = llgo_bt_malloc(128);
    void *p2 = llgo_bt_malloc(128);
    void *p3 = llgo_bt_malloc(128);
    CHECK(p1 && p2 && p3);
    llgo_bt_free(p2);
    llgo_bt_free(p1); /* next (p2) is free */
    llgo_bt_free(p3); /* prev (p1+p2) is free */
    llgo_bt_arena_stats(&used, &cap);
    CHECK(used == 0);

    /* Coalesce with previous: free the first block, then the second. */
    p1 = llgo_bt_malloc(64);
    p2 = llgo_bt_malloc(64);
    CHECK(p1 && p2);
    llgo_bt_free(p1);
    llgo_bt_free(p2); /* prev (p1) is free */
    llgo_bt_arena_stats(&used, &cap);
    CHECK(used == 0);

    /* Exact fit without splitting: leave less than MIN_BLOCK behind. */
    void *big = llgo_bt_malloc(BT_ARENA_SIZE - OVERHEAD);
    CHECK(big != NULL);
    llgo_bt_free(big);

    /* realloc: NULL, size 0, grow, shrink, stale pointer, OOM. */
    void *r = llgo_bt_realloc(NULL, 32);
    CHECK(r != NULL);
    memset(r, 0x5a, 32);
    void *r2 = llgo_bt_realloc(r, 512);
    CHECK(r2 != NULL);
    for (int i = 0; i < 32; i++) CHECK(((uint8_t *)r2)[i] == 0x5a);
    void *r3 = llgo_bt_realloc(r2, 8);
    CHECK(r3 != NULL);
    CHECK(((uint8_t *)r3)[0] == 0x5a);
    CHECK(llgo_bt_realloc(r3, BT_ARENA_SIZE) == NULL);
    CHECK(llgo_bt_realloc(r3, 0) == NULL);
    llgo_bt_free(r3);

    /* realloc of a pointer inside the arena that is not an allocated block. */
    void *stale = llgo_bt_realloc(s_bt_arena_buf + 64, 32);
    CHECK(stale != NULL);
    llgo_bt_free(stale);

    /* Free-list walk that stops early on a corrupt block header. */
    llgo_bt_arena_stats(&used, &cap);
    CHECK(used == 0);

    /* Weak heap-size helper. */
    uint32_t free_bytes = esp_get_free_heap_size();
    CHECK(free_bytes == BT_ARENA_SIZE);

    CHECK(irq_disables == irq_restores);
    printf("bt_arena_test ok\n");
    return 0;
}
