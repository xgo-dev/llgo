//go:build llgo && baremetal && (esp32c3flash || esp32s3)
#if !defined(ESPRADIO_S31)

#if defined(__riscv) || defined(__XTENSA__) || defined(ESPRADIO_HOST_TEST)
#include <stdint.h>
#include <stddef.h>
#include <string.h>
#include <stdio.h>

/* Arena allocator: boundary-tag free-list allocator inside a Go-allocated pool.
 *
 * TinyGo's malloc IS the Go GC allocator (picolibc's malloc/sbrk are not
 * compiled).  The WiFi blob stores allocated pointers in ROM BSS which the
 * GC cannot scan, so individual malloc'd objects get collected → crash.
 *
 * Solution: Go allocates one large []byte (kept alive by a package-level
 * variable) and passes its backing array here.  All blob allocations are
 * sub-allocated from this pool using a first-fit free-list with boundary
 * tags for O(1) coalescing on free.
 *
 * Block layout:
 *   [header: size_t]  payload ...  [footer: size_t]
 * The size field = total block size (header+payload+footer).
 * Low bit of header = 1 means allocated, 0 means free.
 * Free blocks additionally store a next pointer in the first sizeof(void*)
 * bytes of the payload area.
 *
 * Minimum block size = HDR + max(sizeof(void*), ALIGN) + FTR.
 */

#define ALIGN      8
#define HDR        sizeof(size_t)
#define FTR        sizeof(size_t)
#define OVERHEAD   (HDR + FTR)
#define MIN_PAYLOAD (sizeof(void *) > ALIGN ? sizeof(void *) : ALIGN)
#define MIN_BLOCK  (OVERHEAD + MIN_PAYLOAD)
#define ALLOC_BIT  ((size_t)1)

/* Access helpers */
#define BLK_HDR(b)       (*(size_t *)(b))
#define BLK_SIZE(b)      (BLK_HDR(b) & ~ALLOC_BIT)
#define BLK_ALLOC(b)     (BLK_HDR(b) & ALLOC_BIT)
#define BLK_FTR(b)       (*(size_t *)((uint8_t *)(b) + BLK_SIZE(b) - FTR))
#define BLK_PAYLOAD(b)   ((void *)((uint8_t *)(b) + HDR))
#define PAYLOAD_BLK(p)   ((uint8_t *)(p) - HDR)
#define BLK_NEXT(b)      ((uint8_t *)((uint8_t *)(b) + BLK_SIZE(b)))
/* Free-list next pointer stored at start of payload */
#define FREE_NEXT(b)     (*(uint8_t **)((uint8_t *)(b) + HDR))

static uint8_t *arena_base;
static size_t   arena_cap;
static uint8_t *free_list;   /* singly-linked list of free blocks */

/* The allocator mutates a single free list from both CPU0 fibers and CPU1
 * blob threads (and from interrupt context preempting either), so plain
 * code runs interleaved on two harts. Gate every list mutation with a
 * hardware amoswap spinlock: hart-local interrupt masking cannot order
 * the other core. */
static volatile unsigned int arena_core_lock;

#if defined(__riscv)
#if __riscv_atomic
/* Dual-hart targets (S31): the amoswap orders both harts. Mask local
 * interrupts before the spin: an interrupt handler that allocates would
 * spin forever against the interrupted holder on the same hart. */
static uint32_t arena_spin_lock(void) {
    unsigned int w;
    uint32_t mstatus;
    __asm__ volatile("csrrci %0, mstatus, 8" : "=r"(mstatus));
    do {
        w = 1u;
        __asm__ volatile("amoswap.w.aq %0, %0, (%1)"
                         : "+r"(w) : "r"(&arena_core_lock) : "memory");
    } while (w != 0u);
    return mstatus;
}

static void arena_spin_unlock(uint32_t mstatus_g) {
    __asm__ volatile("amoswap.w.rl zero, zero, (%0)"
                     :: "r"(&arena_core_lock) : "memory");
    __asm__ volatile("csrw mstatus, %0" :: "r"(mstatus_g));
}
#else
/* Single-hart rv32imc (C3 has no A extension): masking interrupts alone
 * serializes allocators - there is no other hart to order against, and
 * the cooperative scheduler never preempts the holder. */
static uint32_t arena_spin_lock(void) {
    uint32_t mstatus;
    __asm__ volatile("csrrci %0, mstatus, 8" : "=r"(mstatus));
    return mstatus;
}

static void arena_spin_unlock(uint32_t mstatus_g) {
    __asm__ volatile("csrw mstatus, %0" :: "r"(mstatus_g));
}
#endif
#elif defined(__xtensa__)
/* Single-hart Xtensa (S3): masking interrupts (rsil 15) keeps an
 * interrupt-driven context switch from interleaving with a half-updated
 * free list. */
static uint32_t arena_spin_lock(void) {
    uint32_t prev;
    __asm__ volatile("rsil %0, 15" : "=r"(prev) : : "memory");
    return prev;
}

static void arena_spin_unlock(uint32_t prev) {
    __asm__ volatile("wsr.ps %0\n\trsync" :: "r"(prev) : "memory");
}
#else
/* Host builds (coverage harness) run single-threaded. */
static uint32_t arena_spin_lock(void) { return 0; }

static void arena_spin_unlock(uint32_t mstatus_g) { (void)mstatus_g; }
#endif

#if 0
#define ARENA_DBG(...) printf(__VA_ARGS__)
#else
#define ARENA_DBG(...) ((void)0)
#endif

void espradio_arena_init(uint8_t *base, size_t cap) {
    arena_base = base;
    arena_cap  = cap;

    /* Align base forward */
    uintptr_t misalign = ((uintptr_t)base) & (ALIGN - 1);
    if (misalign) {
        size_t pad = ALIGN - misalign;
        base += pad;
        cap  -= pad;
    }

    /* Round cap down to alignment */
    cap &= ~(size_t)(ALIGN - 1);

    arena_base = base;
    arena_cap  = cap;

    /* Initialise entire pool as one free block */
    BLK_HDR(base) = cap;  /* size, ALLOC_BIT=0 → free */
    BLK_FTR(base) = cap;
    FREE_NEXT(base) = NULL;
    free_list = base;
}

static void *arena_alloc_locked(size_t size);
static void arena_free(void *ptr);

static void *arena_alloc(size_t size) {
    uint32_t m = arena_spin_lock();
    void *p = arena_alloc_locked(size);
    arena_spin_unlock(m);
    return p;
}

static void *arena_alloc_locked(size_t size) {
    if (size == 0) size = 1;
    if (size > arena_cap) return NULL;
    /* Round payload up to alignment */
    size = (size + ALIGN - 1) & ~(size_t)(ALIGN - 1);
    size_t need = size + OVERHEAD;
    if (need < MIN_BLOCK) need = MIN_BLOCK;

    /* First-fit search */
    uint8_t **prev = &free_list;
    uint8_t  *blk  = free_list;
    while (blk) {
        size_t bsz = BLK_SIZE(blk);
        if (bsz >= need) {
            /* Try to split */
            size_t rem = bsz - need;
            if (rem >= MIN_BLOCK) {
                /* Shrink this free block, allocate from the end */
                BLK_HDR(blk) = rem;       /* free block is now smaller */
                BLK_FTR(blk) = rem;
                uint8_t *alloc_blk = blk + rem;
                BLK_HDR(alloc_blk) = need | ALLOC_BIT;
                BLK_FTR(alloc_blk) = need | ALLOC_BIT;
                ARENA_DBG("arena: alloc %zu @ %p (split, free_rem=%zu)\n",
                          size, BLK_PAYLOAD(alloc_blk), rem);
                return BLK_PAYLOAD(alloc_blk);
            } else {
                /* Use entire block */
                *prev = FREE_NEXT(blk);
                BLK_HDR(blk) = bsz | ALLOC_BIT;
                BLK_FTR(blk) = bsz | ALLOC_BIT;
                ARENA_DBG("arena: alloc %zu @ %p (exact %zu)\n",
                          size, BLK_PAYLOAD(blk), bsz);
                return BLK_PAYLOAD(blk);
            }
        }
        prev = (uint8_t **)((uint8_t *)blk + HDR); /* &FREE_NEXT(blk) */
        blk = FREE_NEXT(blk);
    }
    ARENA_DBG("arena: alloc %zu FAILED (OOM)\n", size);
    return NULL;
}

static void *arena_calloc(size_t n, size_t size) {
    if (size != 0 && n > SIZE_MAX / size) return NULL;
    size_t total = n * size;
    void *p = arena_alloc(total);
    if (p) {
        /* Zero the whole block payload, including the alignment padding
         * after the requested size: the ESP32-S3 libnet80211 reads the word
         * at offset 108 of the 108-byte wpa_funcs struct (the older
         * wpa_parse_wpa_ie_scan_only slot), so that padding must read 0. */
        size_t payload = BLK_SIZE(PAYLOAD_BLK(p)) - OVERHEAD;
        memset(p, 0, payload);
    }
    return p;
}

static void arena_free_locked(void *p) {
    if (!p) return;
    uint8_t *blk = PAYLOAD_BLK(p);

    /* Reject pointers outside the arena pool.  With --wrap=free on
     * Xtensa, ALL free() calls arrive here — including frees of
     * non-arena memory (picolibc internals, ROM buffers, etc.).
     * Without this check the coalescing code below would interpret
     * random memory as block headers and corrupt the Go heap. */
    if (blk < arena_base || blk >= arena_base + arena_cap) {
        ARENA_DBG("arena: free %p OUTSIDE pool [%p, %p) — ignored\n",
                  p, arena_base, arena_base + arena_cap);
        return;
    }

    if (!BLK_ALLOC(blk)) {
        ARENA_DBG("arena: double free %p ignored\n", p);
        return;
    }

    size_t bsz = BLK_SIZE(blk);

    /* Sanity-check the block header. */
    if (bsz == 0 || bsz > arena_cap || blk + bsz > arena_base + arena_cap) {
        ARENA_DBG("arena: free %p corrupt header (bsz=%zu) — ignored\n", p, bsz);
        return;
    }

    ARENA_DBG("arena: free %p (blk %p, size %zu)\n", p, blk, bsz);

    /* Clear the alloc bit first so a second free is caught after coalescing. */
    BLK_HDR(blk) = bsz;

    /* Coalesce with next block */
    uint8_t *next = blk + bsz;
    if (next < arena_base + arena_cap && !BLK_ALLOC(next)) {
        /* Remove next from free list */
        uint8_t **pp = &free_list;
        while (*pp && *pp != next) pp = (uint8_t **)(*pp + HDR);
        if (*pp == next) *pp = FREE_NEXT(next);
        bsz += BLK_SIZE(next);
    }

    /* Coalesce with previous block */
    if (blk > arena_base) {
        size_t prev_sz = *(size_t *)(blk - FTR) & ~ALLOC_BIT;
        uint8_t *prev_blk = blk - prev_sz;
        if (prev_blk >= arena_base && !BLK_ALLOC(prev_blk)) {
            /* Remove prev from free list */
            uint8_t **pp = &free_list;
            while (*pp && *pp != prev_blk) pp = (uint8_t **)(*pp + HDR);
            if (*pp == prev_blk) *pp = FREE_NEXT(prev_blk);
            blk = prev_blk;
            bsz += BLK_SIZE(prev_blk);
        }
    }

    /* Mark free and add to front of free list */
    BLK_HDR(blk) = bsz;           /* ALLOC_BIT=0 */
    BLK_FTR(blk) = bsz;
    FREE_NEXT(blk) = free_list;
    free_list = blk;
}

static void *arena_realloc(void *ptr, size_t new_size) {
    if (!ptr) return arena_alloc(new_size);
    if (new_size == 0) { arena_free(ptr); return NULL; }

    uint8_t *blk = PAYLOAD_BLK(ptr);
    /* Reject non-arena pointers (see the arena_free comment). */
    if (blk < arena_base || blk >= arena_base + arena_cap) {
        return arena_alloc(new_size);
    }
    size_t old_total = BLK_SIZE(blk);
    if (old_total == 0 || old_total > arena_cap || blk + old_total > arena_base + arena_cap) {
        return arena_alloc(new_size);
    }
    size_t old_payload = old_total - OVERHEAD;

    void *np = arena_alloc(new_size);
    if (np) {
        memcpy(np, ptr, old_payload < new_size ? old_payload : new_size);
        arena_free(ptr);
    }
    return np;
}

static void arena_stats(uint32_t *used, uint32_t *capacity) {
    /* Walk all blocks to compute used bytes */
    uint32_t u = 0;
    uint8_t *blk = arena_base;
    uint8_t *end = arena_base + arena_cap;
    while (blk < end) {
        size_t bsz = BLK_SIZE(blk);
        if (bsz == 0 || bsz > (size_t)(end - blk)) break;
        if (BLK_ALLOC(blk)) u += (uint32_t)bsz;
        blk += bsz;
    }
    if (used)     *used     = u;
    if (capacity) *capacity = (uint32_t)arena_cap;
}

/* Protect the arena with interrupt masking so an ISR cannot re-enter while
 * a task holds the arena lock on a single-core RISC-V CPU. */
extern uint32_t espradio_c3_int_disable(void);
extern void espradio_c3_int_restore(uint32_t mask);
static uint32_t arena_irq_mask;
static uint32_t arena_lock_depth;

static void arena_lock_take(void) {
    uint32_t m = espradio_c3_int_disable();
    if (arena_lock_depth == 0) {
        arena_irq_mask = m;
    }
    arena_lock_depth++;
}

static void arena_lock_give(void) {
    if (arena_lock_depth > 0) {
        arena_lock_depth--;
        if (arena_lock_depth == 0) {
            espradio_c3_int_restore(arena_irq_mask);
        }
    }
}

#if defined(__riscv)
/* The C3 WiFi blob arena. BLE + WiFi coexistence keeps ~60 KiB live
 * (BLE init ~29 KiB, WiFi setup/scan/WPA handshake the rest), so the default
 * is 64 KiB. Builds that intentionally shrink the arena pass
 * -DLLGO_WIFI_ARENA_BYTES=49152 through the wifiarena48k build tag. */
#ifndef LLGO_WIFI_ARENA_BYTES
#define LLGO_WIFI_ARENA_BYTES (64 * 1024)
#endif
static uint8_t s_static_wifi_arena[LLGO_WIFI_ARENA_BYTES] __attribute__((section(".wifiarena"), aligned(16)));
#elif defined(__xtensa__)
/* Xtensa targets run the WiFi blob and mbedTLS out of this pool: the blob
 * keeps ~29 KiB live and a TLS handshake needs another ~40 KiB. */
static uint8_t s_static_wifi_arena[96 * 1024] __attribute__((aligned(16)));
#else
static uint8_t s_static_wifi_arena[60 * 1024] __attribute__((aligned(16)));
#endif

static void arena_ensure_init(void) {
    if (!arena_base) {
        espradio_arena_init(s_static_wifi_arena, sizeof(s_static_wifi_arena));
    }
}

static void arena_free(void *p) {
    if (!p) return;
    uint32_t m = arena_spin_lock();
    arena_free_locked(p);
    arena_spin_unlock(m);
}

void *espradio_arena_alloc(size_t size) {
    arena_lock_take();
    arena_ensure_init();
    void *p = arena_alloc(size);
    arena_lock_give();
    return p;
}

void *espradio_arena_calloc(size_t n, size_t size) {
    arena_lock_take();
    arena_ensure_init();
    void *p = arena_calloc(n, size);
    arena_lock_give();
    return p;
}

void espradio_arena_free(void *p) {
    arena_lock_take();
    if (arena_base) arena_free(p);
    arena_lock_give();
}

void *espradio_arena_realloc(void *ptr, size_t new_size) {
    arena_lock_take();
    arena_ensure_init();
    void *p = arena_realloc(ptr, new_size);
    arena_lock_give();
    return p;
}

void espradio_arena_stats(uint32_t *used, uint32_t *capacity) {
    arena_lock_take();
    arena_ensure_init();
    arena_stats(used, capacity);
    arena_lock_give();
}

/* Note: malloc/calloc/free/realloc are already wrapped by llgo tinygogc. */

#endif

#endif
