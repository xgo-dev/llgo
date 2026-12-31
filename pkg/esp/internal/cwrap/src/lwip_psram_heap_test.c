/* Host coverage harness for lwip/_wrap/psram_heap.c. The weak PSRAM anchors
 * are left undefined, so the allocator serves the static SRAM fallback pool
 * exactly as it does on targets without PSRAM. Static state is reachable
 * through the include so corruption/refusal paths can be exercised. */
#include "../../lwip/_wrap/psram_heap.c"
#include <stdio.h>

/* Weak anchors from the linker script are absent on the host: make the
 * PSRAM probe report "no PSRAM" so the SRAM fallback pool is used. */
uintptr_t llgo_psram_heap_start(void) { return 0; }
uint8_t __psram_bss_end[1];

static int prot_calls, unprot_calls;
static sys_prot_t last_prot;

sys_prot_t sys_arch_protect(void) { prot_calls++; return 0x99; }
void sys_arch_unprotect(sys_prot_t p) { unprot_calls++; last_prot = p; }

#define CHECK(cond) do { if (!(cond)) { printf("FAIL %s:%d: %s\n", __FILE__, __LINE__, #cond); return 1; } } while (0)

static void reset_allocator(void) {
    lp_pool = NULL;
    lp_pool_cap = 0;
    lp_free_list = NULL;
    lp_psram_ok = -1;
    lp_lock_depth = 0;
}

int main(void) {
    lp_free((void *)0x10);
    CHECK(lp_ptr_in_pool((void *)0x10) == 0);

    llgo_lwip_psram_heap_ensure();
    CHECK(lp_psram_ok == 1);
    CHECK(lp_pool == s_lwip_sram_pool && lp_pool_cap == sizeof(s_lwip_sram_pool));
    llgo_lwip_psram_heap_ensure();
    CHECK(prot_calls == 1 && unprot_calls == 1 && last_prot == 0x99);

    void *a = lp_malloc(0);
    CHECK(a != NULL);
    CHECK(lp_ptr_in_pool(a) == 1);
    CHECK(lp_ptr_in_pool((void *)0x10) == 0);
    void *b = lp_calloc(4, 16);
    CHECK(b != NULL);
    for (int i = 0; i < 64; i++) CHECK(((uint8_t *)b)[i] == 0);
    void *big = lp_malloc(sizeof(s_lwip_sram_pool));
    CHECK(big == NULL);
    lp_free(a);
    lp_free(b);
    lp_free(NULL);

    int stack_var;
    lp_free(&stack_var);

    void *p1 = lp_malloc(64);
    void *p2 = lp_malloc(64);
    void *p3 = lp_malloc(64);
    CHECK(p1 && p2 && p3);
    lp_free(p2);
    lp_free(p1);
    lp_free(p3);
    CHECK(lp_list_sane());

    p1 = lp_malloc(64);
    p2 = lp_malloc(64);
    CHECK(p1 && p2);
    lp_free(p1);
    lp_free(p2);
    CHECK(lp_list_sane());

    void *fit = lp_malloc(sizeof(s_lwip_sram_pool) - LP_OVERHEAD);
    CHECK(fit != NULL);
    lp_free(fit);

    void *d = lp_malloc(32);
    CHECK(d != NULL);
    lp_free(d);
    lp_free(d);
    CHECK(lp_list_sane());

    reset_allocator();
    llgo_lwip_psram_heap_ensure();
    void *bad = lp_malloc(48);
    CHECK(bad != NULL);
    uint8_t *blk = (uint8_t *)bad - LP_HDR;
    size_t saved_hdr = LP_BHDR(blk);
    LP_BHDR(blk) = 0;
    lp_free(bad);
    LP_BHDR(blk) = saved_hdr;
    size_t sz = LP_BSIZE(blk);
    size_t *ftr = (size_t *)(blk + sz - LP_FTR);
    size_t saved_ftr = *ftr;
    *ftr = 0xdead;
    lp_free(bad);
    *ftr = saved_ftr;
    LP_BHDR(blk) = (lp_pool_cap + 16) | LP_ALLOC_BIT;
    lp_free(bad);
    LP_BHDR(blk) = saved_hdr;
    lp_free(bad);
    CHECK(lp_list_sane());

    uint8_t *saved_list = lp_free_list;
    lp_free_list = (uint8_t *)0x10;
    CHECK(lp_malloc(16) == NULL);
    lp_free_list = saved_list;

    lp_free_list = lp_pool;
    LP_BHDR(lp_pool) = lp_pool_cap | LP_ALLOC_BIT;
    CHECK(lp_list_sane() == 0);
    LP_BHDR(lp_pool) = lp_pool_cap;

    LP_BHDR(lp_pool) = 0;
    CHECK(lp_list_sane() == 0);
    LP_BHDR(lp_pool) = lp_pool_cap + 8;
    CHECK(lp_list_sane() == 0);
    LP_BHDR(lp_pool) = 16;
    CHECK(lp_list_sane() == 0);
    LP_BHDR(lp_pool) = lp_pool_cap - 1;
    CHECK(lp_list_sane() == 0);
    LP_BHDR(lp_pool) = lp_pool_cap;
    LP_BFTR_SET(lp_pool, lp_pool_cap);
    LP_FREE_NEXT(lp_pool) = NULL;
    CHECK(lp_list_sane() == 1);

    LP_FREE_NEXT(lp_pool) = lp_pool;
    CHECK(lp_list_sane() == 0);
    LP_FREE_NEXT(lp_pool) = NULL;

    lp_free_list = (uint8_t *)0x10;
    CHECK(lp_malloc(16) == NULL);
    void *q = lp_malloc(16);
    CHECK(q == NULL);
    lp_free_list = lp_pool;
    CHECK(lp_list_sane() == 1);

    /* lp_ensure failure path. */
    lp_psram_ok = 0;
    CHECK(lp_malloc(16) == NULL);
    lp_psram_ok = 1;

    /* free when the free list is already corrupt. */
    reset_allocator();
    llgo_lwip_psram_heap_ensure();
    void *fc = lp_malloc(32);
    CHECK(fc != NULL);
    saved_list = lp_free_list;
    lp_free_list = (uint8_t *)0x10;
    lp_free(fc);
    lp_free_list = saved_list;
    CHECK(lp_list_sane());

    /* Next-block merge with another free node ahead in the list. */
    reset_allocator();
    llgo_lwip_psram_heap_ensure();
    void *n1 = lp_malloc(64);
    void *n2 = lp_malloc(64);
    void *n3 = lp_malloc(64);
    void *n4 = lp_malloc(64);
    CHECK(n1 && n2 && n3 && n4);
    /* Memory order (low to high) is n4, n3, n2, n1 because allocations
     * carve from the end of the free block. Free n2 (next to n1), then n4
     * (head of list), then n3: its next neighbour n2 is free but not the
     * list head, so the next-merge walk iterates. */
    lp_free(n2);
    lp_free(n4);
    lp_free(n3);
    lp_free(n1);
    CHECK(lp_list_sane());

    /* Previous-block merge where the free neighbour is not the list head:
     * free n3, then n4, then n2 (prev is n3, behind n4 in the list). */
    reset_allocator();
    llgo_lwip_psram_heap_ensure();
    n1 = lp_malloc(64);
    n2 = lp_malloc(64);
    n3 = lp_malloc(64);
    n4 = lp_malloc(64);
    CHECK(n1 && n2 && n3 && n4);
    lp_free(n3);
    lp_free(n4);
    lp_free(n2);
    lp_free(n1);
    CHECK(lp_list_sane());

    /* Previous-block merge refused when the free neighbour's header and
     * footer disagree: free n3, corrupt its header, then free n2 whose
     * footer still points at n3. */
    reset_allocator();
    llgo_lwip_psram_heap_ensure();
    n1 = lp_malloc(64);
    n2 = lp_malloc(64);
    n3 = lp_malloc(64);
    n4 = lp_malloc(64);
    CHECK(n1 && n2 && n3 && n4);
    lp_free(n3);
    uint8_t *prev_blk = (uint8_t *)n3 - LP_HDR;
    size_t prev_sz = LP_BSIZE(prev_blk);
    LP_BHDR(prev_blk) = prev_sz - LP_ALIGN;
    lp_free(n2);
    reset_allocator();
    llgo_lwip_psram_heap_ensure();

    for (int i = 0; i < 20; i++) {
        void *x = lp_malloc(24);
        CHECK(x != NULL);
        lp_free(x);
    }
    lp_list_sane();

    CHECK(prot_calls == unprot_calls);
    printf("lwip_psram_heap_test ok\n");
    return 0;
}
