//go:build llgo && baremetal && (esp32c3flash || esp32s31 || esp32s3)

/* lwip's PSRAM heap: the pool the mem.c mem_clib_* seam routes the stack's
 * allocations through (lwipopts.h defines mem_clib_malloc/free/calloc to the
 * lp_* entry points here).
 *
 * Why: the S31 OSAL arena is the coexistence budget's critical SRAM. With
 * MEM_LIBC_MALLOC=1 every lwip allocation (pbuf payloads, PCBs, socket
 * buffers, DHCP/ARP scratch) lands in that arena on top of the BT blob's
 * measured 156.8K steady state (A2DP streaming, arena telemetry) - the
 * WiFi share pushes past the 168K arena. lwip's allocations are CPU-only
 * (the WiFi blob's RX callback copies into pbufs; no DMA descriptor points
 * into them), so they are exactly the passenger class that belongs in
 * external memory. Packet payloads are checksum-verified end to end, so a
 * torn read inside a BT inquiry window (the PSRAM load-fault class) costs
 * a dropped packet and a retransmit, not state corruption.
 *
 * The pool is carved at runtime from the PSRAM region right above the
 * .psram_bss section end (the f-flash layout reserves the top 256 KiB for
 * NOLOAD passengers; this pool takes what the section leaves). On targets
 * without PSRAM (esp32c3flash) the weak anchors link as 0 and the same
 * allocator serves a static .bss pool instead, keeping every lwip block
 * outside the Go GC heap on both target classes. */
#include <stdint.h>
#include <stddef.h>
#include <string.h>

#include "lwip/sys.h"

/* Xtensa (ESP32-S3) has a small newlib sbrk pool but its radio arena is
 * shared with mbedTLS; keep lwIP on its own static SRAM fallback when PSRAM
 * is absent or not yet mapped (the PSRAM path above still wins when present).
 * 24 KiB keeps the non-PSRAM Go heap window large enough for Wi-Fi + TLS. */
#if defined(__XTENSA__) && LP_SRAM_POOL_BYTES == 0
#undef LP_SRAM_POOL_BYTES
#define LP_SRAM_POOL_BYTES (24u * 1024u)
#endif

#if LP_SRAM_POOL_BYTES == 0
/* C3 has no PSRAM and a tight Go heap window; share the radio arena, which
 * is already outside the GC heap and never collected. */
extern void *espradio_arena_alloc(size_t size);
extern void espradio_arena_free(void *p);
#endif

/* Weak anchors: 0 on targets without the PSRAM bring-up (esp32c3flash) or
 * without the .psram_bss section export. */
__attribute__((weak)) uintptr_t llgo_psram_heap_start(void);
extern uint8_t __psram_bss_end[] __attribute__((weak));
#if defined(__XTENSA__)
__attribute__((weak)) uintptr_t llgo_psram_heap_end(void);
#endif

/* The chip top: psram_seg ends at the 16 MiB boundary of the 0x50000000
 * window (targets/esp32s31-f-flash.memory.ld). Kept in one place here; the
 * pool never grows past it. */
#define PSRAM_TOP     0x51000000u
#define LP_POOL_BYTES (64u * 1024u)
#define LP_ALIGN      8u

/* Fallback pool for targets without the PSRAM bring-up (esp32c3flash): a
 * static .bss carve so the stack's allocations still land OUTSIDE the Go GC
 * heap. The C3 flash profile passes a smaller LP_SRAM_POOL_BYTES (24 KiB)
 * because its GC heap window is what net/http is short of; the default
 * stays 48 KiB for the other targets. Falling back to libc malloc would route through llgo's
 * --wrap=malloc into GC-managed segments, where a pbuf referenced only from
 * a mailbox the collector does not root can be swept mid-flight - observed
 * as pbuf_realloc walking a clobbered chain 108 minutes into an overnight
 * run. .bss is scanned as globals by the collector and never owned by it,
 * so pbuf lifetime here is pure allocator lifetime.
 *
 * The RX burst the pool must absorb is bounded by the lwIP input path:
 * TCPIP_MBOX_SIZE queued pbufs (8) plus the netconns' in-flight buffers,
 * each PBUF_POOL link PBUF_POOL_BUFSIZE - 48 KiB covers that with room
 * for the PCB/msg population. Overflow reports NULL and lwIP drops the
 * packet, the same graceful path a pool exhaustion already takes. */
#ifndef LP_SRAM_POOL_BYTES
#define LP_SRAM_POOL_BYTES (48u * 1024u)
#endif

#if LP_SRAM_POOL_BYTES > 0
static uint8_t s_lwip_sram_pool[LP_SRAM_POOL_BYTES] __attribute__((aligned(16)));
#endif

static uint8_t *lp_pool;
static size_t   lp_pool_cap;
static int      lp_psram_ok = -1; /* -1 = undecided, 0 = absent, 1 = live */

static int lp_in_pool(const void *p) {
    const uint8_t *b = (const uint8_t *)p;
    return b >= lp_pool && b < lp_pool + lp_pool_cap;
}

static int lp_in_sram(const void *p) {
#if LP_SRAM_POOL_BYTES > 0
    const uint8_t *b = (const uint8_t *)p;
    return b >= s_lwip_sram_pool && b < s_lwip_sram_pool + sizeof(s_lwip_sram_pool);
#else
    (void)p;
    return 0;
#endif
}

/* Locking rides lwip's own critical section (sys_arch.c): portable across
 * the single-core zaamo-less esp32c3 world and the dual-hart S31 world
 * alike, and already the serialization every other lwip entry point uses. */
static sys_prot_t lp_lock_depth;

static void lp_spin(void) {
    lp_lock_depth = sys_arch_protect();
}

static void lp_unspin(void) {
    sys_arch_unprotect(lp_lock_depth);
}

/* Boundary-tag block layout, same shape as the radio arena allocator:
 * [hdr size|alloc] payload [ftr size|alloc]; a free block carries its
 * next-pointer at the start of the payload. */
#define LP_HDR        sizeof(size_t)
#define LP_FTR        sizeof(size_t)
#define LP_OVERHEAD   (LP_HDR + LP_FTR)
#define LP_MIN_BLK    (LP_OVERHEAD + LP_ALIGN)
#define LP_ALLOC_BIT  ((size_t)1u)
/* Block-footer write helper: the footer sits at block+size-LP_FTR. */
/* Footer offset uses the untagged size; the stored value carries the tag. */
#define LP_BFTR_SET(b, sz) \
    (*(size_t *)((uint8_t *)(b) + ((sz) & ~LP_ALLOC_BIT) - LP_FTR) = (sz))

#define LP_BHDR(b)      (*(size_t *)(b))
#define LP_BSIZE(b)     (LP_BHDR(b) & ~LP_ALLOC_BIT)
#define LP_IS_ALLOC(b)  (LP_BHDR(b) & LP_ALLOC_BIT)
#define LP_PAYLOAD(b)   ((void *)((uint8_t *)(b) + LP_HDR))
#define LP_BLK_OF(p)    ((uint8_t *)(p) - LP_HDR)
#define LP_FREE_NEXT(b) (*(uint8_t **)((uint8_t *)(b) + LP_HDR))

static uint8_t *lp_free_list;

/* Post-mortem bookkeeping: the last pool operations before the list goes
 * bad. The corruption path that motivated this file fires seconds after
 * boot with the list already poisoned, so the tail names the culprit
 * sequence without a live debugger. */
struct lp_op {
    void       *caller;
    void       *ptr;
    uint32_t    size;
    uint32_t    isFree;
};
#define LP_OPLOG 16
static struct lp_op s_lp_ops[LP_OPLOG];
static uint32_t     s_lp_ops_n;

static void lp_op_log(void *caller, int isFree, void *ptr, size_t size) {
    struct lp_op *e = &s_lp_ops[s_lp_ops_n % LP_OPLOG];
    e->caller = caller;
    e->isFree = (uint32_t)isFree;
    e->ptr = ptr;
    e->size = (uint32_t)size;
    s_lp_ops_n++;
}

/* Full free-list audit: every node must live in the pool, carry a free
 * header of sane size, and terminate. Cap the walk so a cycle costs a
 * report, not a hang. */
static int lp_list_sane(void) {
    uint8_t *n = lp_free_list;
    int depth;
    for (depth = 0; n != NULL && depth < 512; depth++) {
        if (!lp_in_pool(n) && !lp_in_sram(n)) {
            printf("lp: list node %p outside pool\n", (void *)n);
            return 0;
        }
        size_t sz = LP_BSIZE(n);
        if (LP_IS_ALLOC(n) || sz < LP_MIN_BLK || sz > lp_pool_cap ||
            (sz & (LP_ALIGN - 1u)) != 0) {
            printf("lp: list node %p bad header 0x%08x\n", (void *)n, (unsigned)LP_BHDR(n));
            return 0;
        }
        n = LP_FREE_NEXT(n);
    }
    if (n != NULL) {
        printf("lp: list cycle past 512 nodes\n");
        return 0;
    }
    return 1;
}

static uint8_t *s_walk[8];
static size_t   s_walk_sz[8];
static int      s_walk_n;

static void lp_op_dump(void) {
    uint32_t i;
    int k;
    printf("lp: last walk:");
    for (k = 0; k < s_walk_n && k < 8; k++) {
        printf(" %p/%lu", s_walk[k], (unsigned long)s_walk_sz[k]);
    }
    printf("\n");
    printf("lp: last %u ops:\n", (unsigned)(s_lp_ops_n > LP_OPLOG ? LP_OPLOG : s_lp_ops_n));
    for (i = 0; i < s_lp_ops_n && i < LP_OPLOG; i++) {
        struct lp_op *e = &s_lp_ops[(s_lp_ops_n - 1 - i) % LP_OPLOG];
        printf("lp:  %s %p %lu ra=%p\n", e->isFree ? "free" : "alloc", e->ptr,
               (unsigned long)e->size, e->caller);
    }
}

static int lp_ensure(void) {
    int ok = lp_psram_ok;
    if (ok >= 0) {
        return ok;
    }
    /* The bring-up (MPLL calibration polls, a full-cache invalidate) runs
     * OUTSIDE the critical section: it is idempotent, internally ordered,
     * and far too slow to hold interrupts disabled over. Two concurrent
     * first callers both run it, then serialize below on the carve. */
    uintptr_t base = 0;
#if defined(__XTENSA__)
    /* ESP32-S3 has no .psram_bss anchor: the board brings up the MMU window
     * dynamically and exposes [start, end). The runtime reserves the first
     * 5 MiB of that range for srmodels/espsr and starts the GC heap at
     * +5 MiB (os_baremetal_psram.go). Put the lwIP pool at the top of the
     * reserved span when PSRAM is large enough; on a <=5 MiB part the GC
     * does not use PSRAM at all, so the first MiB after the srmodels slot
     * is available. */
    int have_psram = (llgo_psram_heap_start != 0 && llgo_psram_heap_end != 0 &&
                      llgo_psram_heap_start() != 0);
    if (have_psram) {
        uintptr_t s = llgo_psram_heap_start();
        uintptr_t e = llgo_psram_heap_end();
        const uintptr_t gc_reserve = 5u << 20;
        if (e > s && e - s >= gc_reserve + LP_POOL_BYTES) {
            base = s + gc_reserve - LP_POOL_BYTES;
        } else if (e > s && e - s >= (1u << 20) + LP_POOL_BYTES) {
            base = s + (1u << 20);
        }
        base = (base + LP_ALIGN - 1u) & ~(uintptr_t)(LP_ALIGN - 1u);
        if (base < s || base + LP_POOL_BYTES > e) {
            base = 0;
        }
    }
#else
    int have_psram = (llgo_psram_heap_start != 0 && __psram_bss_end != 0 &&
                      llgo_psram_heap_start() != 0);
    if (have_psram) {
        base = ((uintptr_t)__psram_bss_end + LP_ALIGN - 1u) &
               ~(uintptr_t)(LP_ALIGN - 1u);
        if (!(base > 0x50000000u && base + LP_POOL_BYTES <= PSRAM_TOP)) {
            base = 0;
        }
    }
#endif
    lp_spin();
    ok = lp_psram_ok;
    if (ok < 0) {
        ok = 0;
        if (base != 0) {
            lp_pool = (uint8_t *)base;
            lp_pool_cap = LP_POOL_BYTES;
            memset(lp_pool, 0, lp_pool_cap);
            LP_BHDR(lp_pool) = lp_pool_cap;
            LP_BFTR_SET(lp_pool, lp_pool_cap);
            LP_FREE_NEXT(lp_pool) = NULL;
            lp_free_list = lp_pool;
            ok = 1;
        } else {
#if LP_SRAM_POOL_BYTES > 0
            /* No PSRAM (esp32c3flash): serve out of the static SRAM pool
             * with the same allocator. Blocks stay outside the GC heap. */
            lp_pool = s_lwip_sram_pool;
            lp_pool_cap = sizeof(s_lwip_sram_pool);
            LP_BHDR(lp_pool) = lp_pool_cap;
            LP_BFTR_SET(lp_pool, lp_pool_cap);
            LP_FREE_NEXT(lp_pool) = NULL;
            lp_free_list = lp_pool;
            ok = 1;
#else
            /* No SRAM fallback pool on this target (the f-flash world
             * always has the PSRAM heap, so the pool would be dead .bss). */
            ok = 0;
#endif
        }
        lp_psram_ok = ok;
    }
    lp_unspin();
    return ok;
}

static void *lp_alloc(size_t req) {
    size_t aligned, need;
    uint8_t **pp, *blk;
    if (req == 0) {
        req = 1;
    }
    aligned = (req + LP_ALIGN - 1u) & ~(size_t)(LP_ALIGN - 1u);
    need = aligned + LP_OVERHEAD;
    if (need < LP_MIN_BLK) {
        need = LP_MIN_BLK;
    }
    if (!lp_ensure()) {
#if LP_SRAM_POOL_BYTES == 0
        return espradio_arena_alloc(req);
#else
        return NULL;
#endif
    }
    pp = &lp_free_list;
    lp_spin();
    if (!lp_list_sane()) {
        lp_op_dump();
        printf("lp: alloc refused, size=%lu\n", (unsigned long)need);
        lp_unspin();
        return NULL;
    }
    lp_op_log(__builtin_return_address(0), 0, NULL, need);
    s_walk_n = 0;
    while ((blk = *pp) != NULL) {
        size_t bsz = LP_BSIZE(blk);
        if (s_walk_n < 8) {
            s_walk[s_walk_n] = blk;
            s_walk_sz[s_walk_n] = bsz;
            s_walk_n++;
        }
        if (bsz >= need) {
            size_t rem = bsz - need;
            if (rem >= LP_MIN_BLK) {
                LP_BHDR(blk) = rem;
                LP_BFTR_SET(blk, rem);
                blk += rem;
                LP_BHDR(blk) = need | LP_ALLOC_BIT;
                LP_BFTR_SET(blk, need | LP_ALLOC_BIT);
            } else {
                *pp = LP_FREE_NEXT(blk);
                LP_BHDR(blk) = bsz | LP_ALLOC_BIT;
                LP_BFTR_SET(blk, bsz | LP_ALLOC_BIT);
            }
            s_lp_ops[(s_lp_ops_n - 1) % LP_OPLOG].ptr = LP_PAYLOAD(blk);
            lp_unspin();
            return LP_PAYLOAD(blk);
        }
        pp = (uint8_t **)&LP_FREE_NEXT(blk);
    }
    lp_unspin();
    return NULL;
}

void *lp_malloc(size_t size) {
    return lp_alloc(size);
}

/* Ownership probe for the input-path integrity check (tcpip.c): reports
 * whether p lives in whichever pool this build serves from. */
int lp_ptr_in_pool(const void *p) {
#if LP_SRAM_POOL_BYTES == 0
    if (lp_pool == NULL) {
        return 1; /* C3 fallback allocations live in the radio arena. */
    }
#endif
    return lp_in_pool(p) || lp_in_sram(p);
}

void *lp_calloc(size_t n, size_t size) {
    if (n != 0 && size > (size_t)-1 / n) {
        return NULL;
    }
    size_t total = n * size;
    void *p = lp_alloc(total);
    if (p) {
        memset(p, 0, total);
    }
    return p;
}

void lp_free(void *p) {
    uint8_t *blk, *next;
    size_t bsz;
    void *caller = __builtin_return_address(0);
    if (!p) {
        return;
    }
    if (lp_pool == NULL) {
#if LP_SRAM_POOL_BYTES == 0
        espradio_arena_free(p);
#endif
        return;
    }
    blk = LP_BLK_OF(p);
    lp_spin();
    if (!lp_in_pool(p) && !lp_in_sram(p)) {
        /* Allocated before the pool came up (or by another allocator):
         * never hand a foreign pointer to the pool walker or to the
         * wrapped free (with malloc diverted to the GC heap that would
         * release an unowned pointer into tinygogc). */
        lp_unspin();
        return;
    }
    if (!LP_IS_ALLOC(blk)) {
        printf("lp: double free of %p\n", p);
        lp_op_dump();
        lp_unspin();
        return;
    }
    /* Boundary-tag invariant: the block's footer must mirror the size in
     * its header (footers never carry the alloc bit). A pointer that is
     * not a real block start - typically a stale structure pointer lwIP
     * frees after its block was reabsorbed into a neighbour - fails this
     * check; honoring it would carve phantom blocks overlapping live
     * allocations and poison the free list downstream (the overnight
     * pbuf_realloc crash was exactly this class). Refuse and report. */
    {
        size_t hdr = LP_BHDR(blk);
        size_t sz = hdr & ~LP_ALLOC_BIT;
        size_t ftr = (sz >= LP_FTR && sz <= lp_pool_cap && blk + sz <= lp_pool + lp_pool_cap)
                     ? *(size_t *)((uint8_t *)blk + sz - LP_FTR) : 0xdeadbeef;
        if (sz < LP_MIN_BLK || sz > lp_pool_cap ||
            blk + sz > lp_pool + lp_pool_cap ||
            (ftr != sz && ftr != (sz | LP_ALLOC_BIT))) {
            printf("lp: free %p bogus block hdr=0x%08x ftr=0x%08x bsize=%lu\n",
                   p, (unsigned)hdr, (unsigned)ftr, (unsigned long)sz);
            lp_op_dump();
            lp_unspin();
            return;
        }
    }
    if (!lp_list_sane()) {
        lp_op_dump();
        printf("lp: free %p refused (list already corrupt)\n", p);
        lp_unspin();
        return;
    }
    lp_op_log(caller, 1, p, LP_BSIZE(blk));
    bsz = LP_BSIZE(blk);
    LP_BHDR(blk) = bsz;
    LP_BFTR_SET(blk, bsz);
    next = blk + bsz;
    if (next < lp_pool + lp_pool_cap && !LP_IS_ALLOC(next)) {
        uint8_t **pp = &lp_free_list;
        while (*pp && *pp != next) {
            pp = (uint8_t **)&LP_FREE_NEXT(*pp);
        }
        if (*pp == next) {
            *pp = LP_FREE_NEXT(next);
        }
        bsz += LP_BSIZE(next);
        LP_BHDR(blk) = bsz;
        LP_BFTR_SET(blk, bsz);
    }
    if (blk > lp_pool) {
        size_t prev_ftr = *(size_t *)(blk - LP_FTR);
        if (!(prev_ftr & LP_ALLOC_BIT)) {
            uint8_t *prev = blk - (prev_ftr & ~LP_ALLOC_BIT);
            uint8_t **pp = &lp_free_list;
            while (*pp && *pp != prev) {
                pp = (uint8_t **)&LP_FREE_NEXT(*pp);
            }
            /* The footer claims the left neighbour is free; only merge when
             * it really is a live list node and its header agrees with the
             * footer. Anything else is memory corruption: keep the block
             * separate rather than swallow a possibly-live neighbour. */
            if (*pp != prev || LP_BSIZE(prev) != (prev_ftr & ~LP_ALLOC_BIT)) {
                lp_op_dump();
                printf("lp: free %p prev-merge refused hdr=%08lx ftr=%08lx\n",
                       p, (unsigned long)LP_BHDR(prev),
                       (unsigned long)prev_ftr);
                lp_unspin();
                return;
            }
            *pp = LP_FREE_NEXT(prev);
            blk = prev;
            bsz += prev_ftr & ~LP_ALLOC_BIT;
            LP_BHDR(blk) = bsz;
            LP_BFTR_SET(blk, bsz);
        }
    }
    LP_FREE_NEXT(blk) = lp_free_list;
    lp_free_list = blk;
    lp_unspin();
}

/* Explicit early bring-up: lwip.EnsureInit calls this before tcpip_init so
 * the pool exists (or the fallback is decided) before the stack's first
 * allocation. */
void llgo_lwip_psram_heap_ensure(void) {
    (void)lp_ensure();
}
