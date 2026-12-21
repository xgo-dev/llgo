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
 * NOLOAD passengers; this pool takes what the section leaves). Nothing
 * here is static: the pool array does not exist at link time, so a build
 * whose target has no PSRAM (esp32c3flash) simply links the weak anchors
 * as 0 and every lp_* call falls through to the plain libc allocator -
 * the same path it took before this file existed. */
#include <stdint.h>
#include <stddef.h>
#include <stdlib.h>
#include <string.h>

#include "lwip/sys.h"

/* Weak anchors: 0 on targets without the PSRAM bring-up (esp32c3flash) or
 * without the .psram_bss section export. */
__attribute__((weak)) uintptr_t llgo_psram_heap_start(void);
extern uint8_t __psram_bss_end[] __attribute__((weak));

/* The chip top: psram_seg ends at the 16 MiB boundary of the 0x50000000
 * window (targets/esp32s31-f-flash.memory.ld). Kept in one place here; the
 * pool never grows past it. */
#define PSRAM_TOP     0x51000000u
#define LP_POOL_BYTES (64u * 1024u)
#define LP_ALIGN      8u

static uint8_t *lp_pool;
static size_t   lp_pool_cap;
static int      lp_psram_ok = -1; /* -1 = undecided, 0 = absent, 1 = live */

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
#define LP_BFTR_SET(b, sz) \
    (*(size_t *)((uint8_t *)(b) + (sz) - LP_FTR) = (sz))

#define LP_BHDR(b)      (*(size_t *)(b))
#define LP_BSIZE(b)     (LP_BHDR(b) & ~LP_ALLOC_BIT)
#define LP_IS_ALLOC(b)  (LP_BHDR(b) & LP_ALLOC_BIT)
#define LP_PAYLOAD(b)   ((void *)((uint8_t *)(b) + LP_HDR))
#define LP_BLK_OF(p)    ((uint8_t *)(p) - LP_HDR)
#define LP_FREE_NEXT(b) (*(uint8_t **)((uint8_t *)(b) + LP_HDR))

static uint8_t *lp_free_list;

static int lp_ensure(void) {
    int ok = lp_psram_ok;
    if (ok >= 0) {
        return ok;
    }
    /* The bring-up (MPLL calibration polls, a full-cache invalidate) runs
     * OUTSIDE the critical section: it is idempotent, internally ordered,
     * and far too slow to hold interrupts disabled over. Two concurrent
     * first callers both run it, then serialize below on the carve. */
    int have_psram = (llgo_psram_heap_start != 0 && __psram_bss_end != 0 &&
                      llgo_psram_heap_start() != 0);
    uintptr_t base = 0;
    if (have_psram) {
        base = ((uintptr_t)__psram_bss_end + LP_ALIGN - 1u) &
               ~(uintptr_t)(LP_ALIGN - 1u);
        if (!(base > 0x50000000u && base + LP_POOL_BYTES <= PSRAM_TOP)) {
            base = 0;
        }
    }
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
        return malloc(req);
    }
    pp = &lp_free_list;
    lp_spin();
    while ((blk = *pp) != NULL) {
        size_t bsz = LP_BSIZE(blk);
        if (bsz >= need) {
            size_t rem = bsz - need;
            if (rem >= LP_MIN_BLK) {
                LP_BHDR(blk) = rem;
                LP_BFTR_SET(blk, rem);
                blk += rem;
                LP_BHDR(blk) = need | LP_ALLOC_BIT;
                LP_BFTR_SET(blk, need);
            } else {
                *pp = LP_FREE_NEXT(blk);
                LP_BHDR(blk) = bsz | LP_ALLOC_BIT;
                LP_BFTR_SET(blk, bsz);
            }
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

void *lp_calloc(size_t n, size_t size) {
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
    if (!p) {
        return;
    }
    if (lp_pool == NULL) {
        free(p);
        return;
    }
    blk = LP_BLK_OF(p);
    if (blk < lp_pool || blk >= lp_pool + lp_pool_cap) {
        /* allocated before the pool came up (or on the fallback path) */
        free(p);
        return;
    }
    lp_spin();
    if (!LP_IS_ALLOC(blk)) {
        lp_unspin();
        return;
    }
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
            if (*pp == prev) {
                *pp = LP_FREE_NEXT(prev);
            }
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
