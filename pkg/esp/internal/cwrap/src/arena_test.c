/* Host coverage harness for _wrap/arena.c.
 *
 * Includes the target file directly so the test can drive both the public
 * espradio_arena_* entry points and the static block helpers, and provides
 * the interrupt shims the arena lock calls into.
 */
#include "../../radio/_wrap/arena.c"
#include <assert.h>

static int irq_disable_calls;
static int irq_restore_calls;
static uint32_t irq_restore_mask;

uint32_t espradio_c3_int_disable(void) {
    irq_disable_calls++;
    return 0x88u;
}

void espradio_c3_int_restore(uint32_t mask) {
    irq_restore_calls++;
    irq_restore_mask = mask;
}

static uint8_t pool[1024] __attribute__((aligned(16)));

#define CHECK(cond) do { if (!(cond)) { printf("FAIL %s:%d: %s\n", __FILE__, __LINE__, #cond); return 1; } } while (0)

int main(void) {
    uint32_t used = 0, cap = 0;

    /* ---- pre-init paths and lock nesting ---- */
    espradio_arena_free((void *)0x1000); /* arena_base == NULL: skipped */
    CHECK(irq_disable_calls == 1 && irq_restore_calls == 1);
    arena_lock_give(); /* depth 0: no-op */
    CHECK(irq_restore_calls == 1);
    arena_lock_take();
    arena_lock_take();
    arena_lock_give();
    arena_lock_give();
    CHECK(irq_disable_calls == 3 && irq_restore_calls == 2);

    /* First stats call lazily initialises the static 60 KiB arena. */
    espradio_arena_stats(&used, &cap);
    CHECK(cap == 60 * 1024 && used == 0);
    espradio_arena_stats(NULL, NULL);

    /* ---- init alignment rounding ---- */
    espradio_arena_init(pool + 3, 1000);
    espradio_arena_stats(&used, &cap);
    CHECK(cap == 992 && used == 0);
    espradio_arena_init(pool, 1001);
    espradio_arena_stats(&used, &cap);
    CHECK(cap == 1000 && used == 0);

    /* ---- alloc: zero, too big, exact fit, OOM ---- */
    espradio_arena_init(pool, sizeof pool);
    void *z = espradio_arena_alloc(0);
    CHECK(z != NULL);
    espradio_arena_free(z);
    CHECK(espradio_arena_alloc(sizeof pool + 1) == NULL);
    void *exact = espradio_arena_alloc(sizeof pool - OVERHEAD);
    CHECK(exact != NULL);
    CHECK(espradio_arena_alloc(8) == NULL); /* free list empty */
    espradio_arena_free(exact);
    espradio_arena_stats(&used, &cap);
    CHECK(used == 0 && cap == 1024);

    /* ---- alloc split, free and coalesce back to one block ---- */
    void *a = espradio_arena_alloc(8);
    void *b = espradio_arena_alloc(8);
    CHECK(a && b && a != b);
    CHECK(((uintptr_t)a & (ALIGN - 1)) == 0);
    espradio_arena_free(a);
    espradio_arena_free(b);
    espradio_arena_stats(&used, &cap);
    CHECK(used == 0);

    /* ---- first-fit skips a too-small block ---- */
    espradio_arena_init(pool, sizeof pool);
    void *s1 = espradio_arena_alloc(8);   /* 24-byte block */
    void *s2 = espradio_arena_alloc(8);
    void *big = espradio_arena_alloc(200); /* 216-byte block */
    void *s3 = espradio_arena_alloc(8);
    CHECK(s1 && s2 && big && s3);
    espradio_arena_free(big);
    espradio_arena_free(s1); /* free list: s1 (24), big (216) */
    void *mid = espradio_arena_alloc(64); /* need 80: skips s1 */
    CHECK(mid != NULL);
    espradio_arena_stats(&used, &cap);
    CHECK(used > 0);

    /* ---- calloc ---- */
    espradio_arena_init(pool, sizeof pool);
    void *cz = espradio_arena_calloc(8, 4);
    CHECK(cz != NULL);
    for (int i = 0; i < 32; i++) CHECK(((uint8_t *)cz)[i] == 0);
    CHECK(espradio_arena_calloc(0, 4) != NULL);
    CHECK(espradio_arena_calloc(4, 0) != NULL);
    CHECK(espradio_arena_calloc((SIZE_MAX / 2) + 1, 3) == NULL);
    CHECK(espradio_arena_calloc(4096, 4) == NULL);

    /* ---- free: null, outside pool, double free, corrupt headers ---- */
    espradio_arena_free(NULL);
    uint8_t local[64];
    espradio_arena_free(local); /* outside pool */
    arena_free_locked(pool + 8); /* payload pointer before arena_base */
    espradio_arena_init(pool, sizeof pool);
    void *d = espradio_arena_alloc(16);
    CHECK(d != NULL);
    espradio_arena_free(d);
    espradio_arena_free(d); /* double free ignored */
    uint8_t *blk = (uint8_t *)d - HDR;
    BLK_HDR(blk) = ALLOC_BIT; /* bsz == 0 */
    espradio_arena_free(d);
    BLK_HDR(blk) = (sizeof pool + 64) | ALLOC_BIT; /* bsz > cap */
    espradio_arena_free(d);
    blk = pool + 24;
    BLK_HDR(blk) = sizeof pool | ALLOC_BIT; /* blk + bsz > end */
    arena_free_locked(blk + HDR);
    espradio_arena_init(pool, sizeof pool);

    /* ---- coalesce with next in free list ---- */
    void *n1 = espradio_arena_alloc(8);
    void *n2 = espradio_arena_alloc(8);
    CHECK(n1 && n2);
    espradio_arena_free(n1);
    espradio_arena_free(n2); /* next (n1) is free and in the list */
    espradio_arena_stats(&used, &cap);
    CHECK(used == 0);

    /* ---- coalesce with next/prev not present in free list ---- */
    espradio_arena_init(pool, sizeof pool);
    n1 = espradio_arena_alloc(8);
    n2 = espradio_arena_alloc(8);
    CHECK(n1 && n2);
    espradio_arena_free(n1);
    free_list = NULL; /* detach the list to take the miss branches */
    espradio_arena_free(n2);
    espradio_arena_init(pool, sizeof pool);

    /* ---- previous block footer pointing before the arena ---- */
    memset(pool, 0, sizeof pool);
    BLK_HDR(pool + 64) = 32 | ALLOC_BIT;
    BLK_FTR(pool + 64) = 32 | ALLOC_BIT;
    *(size_t *)(pool + 64 - FTR) = 128; /* prev_blk = pool - 64 < base */
    arena_free_locked(pool + 64 + HDR);
    espradio_arena_init(pool, sizeof pool);

    /* ---- realloc ---- */
    void *r = espradio_arena_realloc(NULL, 8);
    CHECK(r != NULL);
    memcpy(r, "abcd", 4);
    void *rg = espradio_arena_realloc(r, 64);
    CHECK(rg != NULL && memcmp(rg, "abcd", 4) == 0);
    void *rs = espradio_arena_realloc(rg, 8);
    CHECK(rs != NULL && memcmp(rs, "abcd", 4) == 0);
    CHECK(espradio_arena_realloc(rs, 0) == NULL); /* frees */
    espradio_arena_stats(&used, &cap);
    CHECK(used == 0);
    CHECK(espradio_arena_realloc(local, 16) != NULL);        /* outside high/low */
    CHECK(espradio_arena_realloc(pool + 8, 16) != NULL);     /* before base */
    CHECK(espradio_arena_realloc(pool + sizeof pool + 16, 16) != NULL); /* after end */

    /* realloc of blocks with corrupt headers falls back to a fresh alloc */
    espradio_arena_init(pool, sizeof pool);
    memset(pool + 64, 0, 64);
    BLK_HDR(pool + 64) = ALLOC_BIT; /* old_total == 0 */
    CHECK(espradio_arena_realloc(pool + 64 + HDR, 16) != NULL);
    espradio_arena_init(pool, sizeof pool);
    BLK_HDR(pool + 64) = (sizeof pool + 8) | ALLOC_BIT; /* old_total > cap */
    CHECK(espradio_arena_realloc(pool + 64 + HDR, 16) != NULL);
    espradio_arena_init(pool, sizeof pool);
    BLK_HDR(pool + 64) = sizeof pool | ALLOC_BIT; /* blk + old_total > end */
    CHECK(espradio_arena_realloc(pool + 64 + HDR, 16) != NULL);

    /* realloc growth that cannot be satisfied leaves the block intact */
    espradio_arena_init(pool, sizeof pool);
    void *keep = espradio_arena_alloc(16);
    CHECK(keep != NULL);
    CHECK(espradio_arena_realloc(keep, sizeof pool * 2) == NULL);
    espradio_arena_stats(&used, &cap);
    CHECK(used == 32);
    espradio_arena_free(keep);

    /* ---- stats walk guards ---- */
    espradio_arena_init(pool, sizeof pool);
    BLK_HDR(pool) = 0; /* bsz == 0 breaks the walk */
    arena_stats(&used, &cap);
    CHECK(used == 0 && cap == 1024);
    BLK_HDR(pool) = (sizeof pool + 2) | ALLOC_BIT; /* bsz > remaining */
    arena_stats(&used, &cap);
    CHECK(used == 0);
    BLK_HDR(pool) = sizeof pool | ALLOC_BIT; /* one allocated block */
    arena_stats(&used, &cap);
    CHECK(used == 1024);

    /* static-arena free path after ensure_init */
    espradio_arena_init(s_static_wifi_arena, sizeof s_static_wifi_arena);
    void *sp = espradio_arena_alloc(32);
    CHECK(sp != NULL);
    espradio_arena_free(sp);

    printf("arena harness OK\n");
    return 0;
}
