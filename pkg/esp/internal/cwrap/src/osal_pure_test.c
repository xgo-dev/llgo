/* Host coverage harness for _wrap/osal_pure.c (ISR rings, OSAL arena,
 * exact-size recycler, hexstr2bin, csem/cmut mirrors, remote timer ring). */
#include "../../bluedroid/_wrap/osal_pure.c"
#include <assert.h>

volatile uint32_t llgo_osal_1004_frees;

static int printf_calls;
int ets_printf(const char *fmt, ...) {
    (void)fmt;
    printf_calls++;
    return 0;
}

#define CHECK(cond) do { if (!(cond)) { printf("FAIL %s:%d: %s\n", __FILE__, __LINE__, #cond); return 1; } } while (0)

static int test_hexstr2bin(void) {
    uint8_t out[8];
    CHECK(hexstr2bin("48656c6C6f", out, 5) == 10);
    CHECK(memcmp(out, "Hello", 5) == 0);
    CHECK(hexstr2bin("zz", out, 1) == -1);
    CHECK(hexstr2bin("4g", out, 1) == -1);
    CHECK(hexstr2bin("", out, 0) == 0);
    CHECK(osal_hexval('0') == 0 && osal_hexval('9') == 9);
    CHECK(osal_hexval('a') == 10 && osal_hexval('f') == 15);
    CHECK(osal_hexval('A') == 10 && osal_hexval('F') == 15);
    CHECK(osal_hexval('g') == -1 && osal_hexval('/') == -1);
    return 0;
}

static int test_isr_rings(void) {
    uint32_t v0 = 0x11223344;
    uint8_t v[64] = {0};
    memcpy(v, &v0, 4);
    uint32_t out[16];
    uint32_t h5 = 5u | 0x50000000u; /* tagged handle */

    /* size hint / register */
    CHECK(llgo_osal_isr_ring_size_hint(0) == 0);
    CHECK(llgo_osal_isr_ring_size_hint(OSAL_ISR_RING_MAX + 1) == 0);
    llgo_osal_isr_ring_register_size(0, 8);
    llgo_osal_isr_ring_register_size(OSAL_ISR_RING_MAX + 1, 8);
    llgo_osal_isr_ring_register_size(h5, 8);
    CHECK(llgo_osal_isr_ring_size_hint(h5) == 8);

    /* out-of-range handles drop and count */
    for (int i = 0; i < 40; i++) {
        CHECK(llgo_osal_isr_ring_put(0, v, 4) == 0);
        CHECK(llgo_osal_isr_ring_put(OSAL_ISR_RING_MAX + 1, v, 4) == 0);
    }
    CHECK(llgo_osal_ring_put_oor == 80);
    CHECK(printf_calls > 0);

    /* get/count/q_consumer on handles without a ring */
    CHECK(llgo_osal_isr_ring_get(0, out) == 0);
    CHECK(llgo_osal_isr_ring_get(OSAL_ISR_RING_MAX + 1, out) == 0);
    CHECK(llgo_osal_isr_ring_get(OSAL_ISR_RING_MAX, out) == 0);
    CHECK(llgo_osal_isr_ring_count(0) == 0);
    CHECK(llgo_osal_isr_ring_count(OSAL_ISR_RING_MAX + 1) == 0);
    CHECK(llgo_osal_isr_ring_count(OSAL_ISR_RING_MAX) == 0);
    CHECK(llgo_osal_q_consumer(0) == 0);
    CHECK(llgo_osal_q_consumer(OSAL_ISR_RING_MAX + 1) == 0);
    CHECK(llgo_osal_q_consumer(15) == 0);

    /* lazy ring: size from hint */
    CHECK(llgo_osal_isr_ring_put(h5, v, 0) == 1);
    CHECK(llgo_osal_isr_ring_count(h5) == 1);
    CHECK(llgo_osal_isr_ring_get(h5, out) == 1);
    CHECK(out[0] == v0);
    CHECK(llgo_osal_q_consumer(h5) == 1); /* pinned to hart 0 + 1 */
    CHECK(llgo_osal_isr_ring_count(h5) == 0);
    CHECK(llgo_osal_isr_ring_get(h5, out) == 0);

    /* lazy ring: no hint -> 4-byte items; oversized item clamps to 64 */
    CHECK(llgo_osal_isr_ring_put(6, v, 0) == 1);
    CHECK(llgo_osal_isr_ring_put(7, v, 200) == 1);
    CHECK(s_isr_rings[5]->item_size == 4 && s_isr_rings[5]->stride == 4);
    CHECK(s_isr_rings[6]->item_size == 64 && s_isr_rings[6]->stride == 64);
    CHECK(llgo_osal_isr_ring_get(6, out) == 1 && out[0] == v0);
    CHECK(llgo_osal_isr_ring_get(7, out) == 1 && out[0] == v0);

    /* eager ring via q_create_ring: existing handle is ignored */
    uint32_t n = llgo_osal_isr_ring_size_hint(0); /* silence unused */
    (void)n;
    llgo_osal_q_create_ring(0, 4, 4);
    llgo_osal_q_create_ring(OSAL_ISR_RING_MAX + 1, 4, 4);
    llgo_osal_q_create_ring(6, 4, 4); /* already exists */
    CHECK(s_isr_rings[5]->item_size == 4);

    /* cap 0 -> default 128; item_size 0 or >64 -> 64 */
    llgo_osal_q_create_ring(8, 0, 0);
    CHECK(s_isr_rings[7] != NULL && s_isr_rings[7]->cap == OSAL_ISR_RING_SLOTS);
    CHECK(s_isr_rings[7]->item_size == 64 && s_isr_rings[7]->stride == 64);
    llgo_osal_q_create_ring(9, 1000, 100);
    CHECK(s_isr_rings[8] != NULL && s_isr_rings[8]->cap == 512);
    CHECK(s_isr_rings[8]->item_size == 64);

    /* tiny ring: full path and wrap-around */
    llgo_osal_q_create_ring(4, 2, 4);
    CHECK(s_isr_rings[3] != NULL && s_isr_rings[3]->cap == 2 && s_isr_rings[3]->stride == 4);
    uint32_t a = 0xaaaa, b = 0xbbbb;
    CHECK(llgo_osal_isr_ring_put(4, &a, 0) == 1);
    CHECK(llgo_osal_isr_ring_put(4, &b, 0) == 0);
    CHECK(s_isr_rings[3]->drops == 1);
    for (int i = 0; i < 40; i++) CHECK(llgo_osal_isr_ring_put(4, &b, 0) == 0);
    CHECK(llgo_osal_isr_ring_get(4, out) == 1 && out[0] == a);
    CHECK(llgo_osal_isr_ring_put(4, &b, 0) == 1);
    CHECK(llgo_osal_isr_ring_count(4) == 1);
    CHECK(llgo_osal_isr_ring_get(4, out) == 1 && out[0] == b);
    CHECK(llgo_osal_isr_ring_get(4, out) == 0);

    /* queue_send_from_isr stages through the same ring */
    CHECK(llgo_osal_queue_send_from_isr((void *)(uintptr_t)4, &a, NULL) == 1);
    CHECK(llgo_osal_isr_ring_get(4, out) == 1 && out[0] == a);

    /* arena OOM: lazy creation and eager creation both bail out */
    uint8_t *saved = s_osal_arena.free_list;
    s_osal_arena.free_list = NULL;
    CHECK(llgo_osal_isr_ring_put(12, v, 4) == 0);
    CHECK(s_isr_rings[11] == NULL);
    llgo_osal_q_create_ring(13, 4, 4);
    CHECK(s_isr_rings[12] == NULL);
    s_osal_arena.free_list = saved;
    return 0;
}

static int test_osal_arena(void) {
    uint32_t used0 = (uint32_t)s_osal_arena.used;

    /* malloc: zero-size rounds up, split path, exact-fit path */
    void *p0 = osal_arena_malloc(0);
    CHECK(p0 != NULL && s_osal_arena.ready == 1);
    void *p1 = osal_arena_malloc(16);
    void *p2 = osal_arena_malloc(16);
    CHECK(p1 && p2 && p1 != p2);
    CHECK(s_osal_arena.used > used0);

    /* walk past a too-small free block: alloc small, free it, then alloc
     * something that cannot fit in the small hole */
    osal_arena_free(p1);
    void *p3 = osal_arena_malloc(64);
    CHECK(p3 != NULL);

    /* exact fit: request sized so remainder < OSAL_BLK_MIN */
    void *big = osal_arena_malloc(OSAL_ARENA_SIZE - OSAL_BLK_OVERHEAD - 100);
    CHECK(big == NULL); /* larger than the free block(s) available */

    /* free outside pointer falls through to libc free */
    void *heap = malloc(32);
    CHECK(heap != NULL);
    osal_arena_free(heap);
    osal_arena_free(NULL);

    /* double free is ignored */
    osal_arena_free(p2);
    osal_arena_free(p2);

    /* 1004-class block bumps the counter */
    llgo_osal_1004_frees = 0;
    void *q1004 = osal_arena_malloc(1004);
    CHECK(q1004 != NULL);
    osal_arena_free(q1004);
    CHECK(llgo_osal_1004_frees == 1);

    /* coalesce with next and previous, including a multi-entry free list */
    void *a = osal_arena_malloc(16);
    void *b = osal_arena_malloc(16);
    void *c = osal_arena_malloc(16);
    void *d = osal_arena_malloc(16);
    CHECK(a && b && c && d);
    osal_arena_free(b);
    osal_arena_free(d);
    osal_arena_free(c); /* next free (d), prev free (b) */
    osal_arena_free(a);
    /* removing a block that is not in the free list walks the list to NULL */
    uint8_t local[16];
    osal_fl_remove(&s_osal_arena, local);
    CHECK(s_osal_arena.free_list != NULL);

    /* calloc zeroes and propagates failure */
    void *cz = osal_arena_calloc(8, 8);
    CHECK(cz != NULL);
    for (int i = 0; i < 64; i++) CHECK(((uint8_t *)cz)[i] == 0);
    CHECK(osal_arena_calloc(1u << 20, 4) == NULL); /* 4 MiB > arena */

    /* realloc paths */
    void *r = osal_arena_realloc(NULL, 32);
    CHECK(r != NULL);
    memset(r, 0x5a, 32);
    void *same = osal_arena_realloc(r, 16); /* old_payload >= size */
    CHECK(same == r);
    void *grown = osal_arena_realloc(r, 64);
    CHECK(grown != NULL && grown != r);
    for (int i = 0; i < 32; i++) CHECK(((uint8_t *)grown)[i] == 0x5a);
    CHECK(osal_arena_realloc(grown, 0) == NULL);
    void *heap2 = malloc(16);
    void *hr = osal_arena_realloc(heap2, 32);
    CHECK(hr != NULL);
    free(hr);

    /* SRAM-only path (wr_btdm_osal_malloc on the device): serves the
     * internal-SRAM arena and never falls back to the PSRAM overflow. On the
     * host build the PSRAM arena is empty, so this exercises the same two
     * outcomes the device sees: a block, or NULL when the window is full. */
    void *sram = osal_arena_malloc_sram(32);
    CHECK(sram != NULL);
    osal_arena_free(sram);
    uint8_t *sfl = s_osal_arena.free_list;
    s_osal_arena.free_list = NULL;
    CHECK(osal_arena_malloc_sram(16) == NULL);
    s_osal_arena.free_list = sfl;
    /* the SRAM-only calloc variant zeroes too, and fails without touching
     * the PSRAM arena when the SRAM window is empty */
    void *sc = osal_arena_calloc_sram(4, 8);
    CHECK(sc != NULL);
    for (int i = 0; i < 32; i++) CHECK(((uint8_t *)sc)[i] == 0);
    osal_arena_free(sc);
    s_osal_arena.free_list = NULL;
    CHECK(osal_arena_calloc_sram(4, 8) == NULL);
    s_osal_arena.free_list = sfl;

    /* realloc growth failure returns NULL and leaves the block intact */
    void *keep = osal_arena_malloc(16);
    CHECK(keep != NULL);
    uint8_t *saved = s_osal_arena.free_list;
    s_osal_arena.free_list = NULL;
    CHECK(osal_arena_malloc(16) == NULL);
    CHECK(osal_arena_realloc(keep, 64) == NULL);
    s_osal_arena.free_list = saved;
    osal_arena_free(keep);

    /* exhaust the arena: exact-fit block followed by an allocation failure */
    size_t largest = 0;
    for (uint8_t *blk = s_osal_arena.free_list; blk;) {
        size_t sz = OSAL_BLK_SIZE(blk);
        if (sz > largest) largest = sz;
        uint8_t *nx = OSAL_FREE_NEXT(blk);
        if (nx == blk) break;
        blk = nx;
    }
    CHECK(largest >= OSAL_BLK_MIN);
    void *fill = osal_arena_malloc(largest - OSAL_BLK_OVERHEAD); /* exact fit */
    CHECK(fill != NULL);
    CHECK(osal_arena_malloc(largest + 8) == NULL);
    osal_arena_free(fill);
    return 0;
}

static int test_rec(void) {
    /* bucket classification */
    CHECK(osal_rec_bucket(0) == -1);
    CHECK(osal_rec_bucket(1) == 1);
    CHECK(osal_rec_bucket(64) == 1);
    CHECK(osal_rec_bucket(65) == 2);
    CHECK(osal_rec_bucket(4096) == -1);
    CHECK(s_rec_buckets[1].size == 64);

    /* unknown pointer */
    CHECK(osal_rec_free(0xdead) == 0);

    /* note + free + take round trip */
    osal_rec_note(0x1000, 100);
    CHECK(osal_rec_free(0x1000) == 1);
    CHECK(s_rec_buckets[2].top == 1);
    void *t = osal_rec_take(100);
    CHECK((uintptr_t)t == 0x1000);
    CHECK(s_rec_buckets[2].top == 0);
    CHECK(osal_rec_take(100) == 0);
    CHECK(osal_rec_take(0) == 0);
    CHECK(osal_rec_take(4096) == 0);

    /* take re-arms the ring entry for a block still noted */
    osal_rec_note(0x2000, 128);
    CHECK(osal_rec_free(0x2000) == 1);
    CHECK(osal_rec_take(128) != 0);
    int armed = 0;
    for (int k = 0; k < OSAL_REC_RING_N; k++) {
        if (s_rec_ring[k].ptr == 0x2000 && s_rec_ring[k].size == 128) armed = 1;
    }
    CHECK(armed);

    /* double free of the same parked pointer is rejected */
    osal_rec_note(0x3000, 128);
    CHECK(osal_rec_free(0x3000) == 1);
    osal_rec_note(0x3000, 128);
    CHECK(osal_rec_free(0x3000) == 0);

    /* invalid size class is rejected after clearing the ring entry */
    osal_rec_note(0x4000, 5000);
    CHECK(osal_rec_free(0x4000) == 0);

    /* ring entry with zero size is skipped */
    osal_rec_note(0x5000, 0);
    CHECK(osal_rec_free(0x5000) == 0);

    /* full bucket rejects further blocks */
    for (uint32_t i = 0; i < OSAL_REC_BUCKET_CAP; i++) {
        uint32_t ptr = 0x6000 + i;
        osal_rec_note(ptr, 64);
        CHECK(osal_rec_free(ptr) == 1);
    }
    osal_rec_note(0x7000, 64);
    CHECK(osal_rec_free(0x7000) == 0);

    /* ring wrap-around */
    for (uint32_t i = 0; i < OSAL_REC_RING_N + 8; i++) osal_rec_note(0x8000 + i, 256);

    /* classes above the old 2048 take gate: a 2462-byte request (the
     * blob's malloc_internal TX eb: 1694 + the 0x300 pad) rounds to the
     * 2496 class and must recycle like the smaller ones */
    osal_rec_note(0x9000, 2462);
    CHECK(osal_rec_free(0x9000) == 1);
    CHECK(s_rec_buckets[39].top == 1);
    CHECK((uintptr_t)osal_rec_take(2462) == 0x9000);
    CHECK(osal_rec_take(2462) == 0);
    /* the top class still recycles; past the table it is rejected */
    CHECK(OSAL_REC_MAX_SIZE == 4032);
    osal_rec_note(0x9100, OSAL_REC_MAX_SIZE);
    CHECK(osal_rec_free(0x9100) == 1);
    CHECK((uintptr_t)osal_rec_take(OSAL_REC_MAX_SIZE) == 0x9100);
    osal_rec_note(0x9200, OSAL_REC_MAX_SIZE + 64);
    CHECK(osal_rec_free(0x9200) == 0);

    /* drop_from: blocks at or above the new watermark lose their recycler
     * state, blocks below it keep it */
    osal_rec_note(0xa000, 128);
    osal_rec_note(0xb000, 128);
    CHECK(osal_rec_free(0xa000) == 1);
    CHECK(osal_rec_free(0xb000) == 1);
    osal_rec_drop_from(0xb000);
    /* the 128 class already holds 0x3000 from the double-free test below it */
    CHECK((uintptr_t)osal_rec_take(128) == 0xa000);
    CHECK((uintptr_t)osal_rec_take(128) == 0x3000);
    CHECK(osal_rec_take(128) == 0);
    for (int k = 0; k < OSAL_REC_RING_N; k++) {
        CHECK(!(s_rec_ring[k].ptr == 0xb000 && s_rec_ring[k].size != 0));
    }
    return 0;
}

static int test_csem_cmut(void) {
    /* csem index mapping */
    CHECK(osal_csem_idx(0) == 0);
    CHECK(osal_csem_idx(1) == 0);
    CHECK(osal_csem_idx(2) == 1);
    CHECK(osal_csem_idx(1u | 0x50000000u) == 0);
    CHECK(osal_csem_idx(257) == 0);

    /* init clamps max/init */
    llgo_osal_csem_init(1, 0, 5);
    CHECK(s_csem_max[0] == 1 && s_csem_val[0] == 1);
    llgo_osal_csem_init(2, 3, 0);
    CHECK(llgo_osal_csem_count(2) == 0);

    /* take on empty fails */
    CHECK(llgo_osal_csem_take(2) == 0);
    /* give reports the previous value and caps at max */
    CHECK(llgo_osal_csem_give(2) == 0);
    CHECK(llgo_osal_csem_give(2) == 1);
    CHECK(llgo_osal_csem_give(2) == 2);
    CHECK(llgo_osal_csem_give(2) == 3);
    CHECK(llgo_osal_csem_count(2) == 3);
    /* give_r reports success/full */
    CHECK(llgo_osal_csem_give_r(2) == 0);
    CHECK(llgo_osal_csem_take(2) == 1);
    CHECK(llgo_osal_csem_count(2) == 2);
    CHECK(llgo_osal_csem_give_r(2) == 1);
    CHECK(llgo_osal_csem_count(2) == 3);

    /* cmut mirror */
    CHECK(llgo_osal_cmut_lock(10, 7) == 0); /* not initialised */
    llgo_osal_cmut_init(10);
    CHECK(llgo_osal_cmut_lock(10, 7) == 1);
    CHECK(llgo_osal_cmut_lock(10, 7) == 1); /* recursive */
    CHECK(llgo_osal_cmut_lock(10, 8) == 0); /* held by another owner */
    llgo_osal_cmut_unlock(10, 8);           /* wrong owner: no-op */
    CHECK(s_cmut[9].count == 2 && s_cmut[9].owner == 7);
    llgo_osal_cmut_unlock(10, 7);
    CHECK(s_cmut[9].count == 1 && s_cmut[9].owner == 7);
    llgo_osal_cmut_unlock(10, 7);
    CHECK(s_cmut[9].count == 0 && s_cmut[9].owner == 0);
    CHECK(llgo_osal_cmut_lock(10, 8) == 1);
    llgo_osal_cmut_destroy(10);
    CHECK(llgo_osal_cmut_lock(10, 8) == 0);
    llgo_osal_cmut_unlock(10, 8); /* destroyed: no-op */
    return 0;
}

static int test_arm_ring(void) {
    osal_arm_req_t req;
    /* pop before any arm: ring not initialised yet */
    CHECK(llgo_osal_timer_arm_pop(&req) == 0);

    CHECK(llgo_osal_timer_arm_remote(0x11, 1000, 0) == 1);
    CHECK(llgo_osal_timer_arm_pop(&req) == 1);
    CHECK(req.h == 0x11 && req.us == 1000 && req.repeat == 0);
    CHECK(llgo_osal_timer_arm_pop(&req) == 0);

    /* fill the ring: 32 slots, 31 usable */
    for (uint32_t i = 0; i < OSAL_ARM_RING_SLOTS - 1; i++) {
        CHECK(llgo_osal_timer_arm_remote(0x100 + i, 10 + i, 1) == 1);
    }
    CHECK(llgo_osal_timer_arm_remote(0x999, 1, -1) == 0);
    for (uint32_t i = 0; i < OSAL_ARM_RING_SLOTS - 1; i++) {
        CHECK(llgo_osal_timer_arm_pop(&req) == 1);
        CHECK(req.h == 0x100 + i && req.us == 10 + i && req.repeat == 1);
    }
    CHECK(llgo_osal_timer_arm_pop(&req) == 0);

    /* wrap-around across the array end */
    for (int round = 0; round < 3; round++) {
        for (uint32_t i = 0; i < 8; i++) CHECK(llgo_osal_timer_arm_remote(i, i, 0) == 1);
        for (uint32_t i = 0; i < 8; i++) {
            CHECK(llgo_osal_timer_arm_pop(&req) == 1 && req.h == i);
        }
    }
    return 0;
}

int main(void) {
    if (test_hexstr2bin()) return 1;
    if (test_isr_rings()) return 1;
    if (test_osal_arena()) return 1;
    if (test_rec()) return 1;
    if (test_csem_cmut()) return 1;
    if (test_arm_ring()) return 1;
    printf("osal_pure harness OK\n");
    return 0;
}
