/* Pure-C slices of osi_osal.c that run on the host.
 *
 * The OSAL ISR staging rings, the boundary-tag arena, the exact-size
 * recycler, hexstr2bin, the semaphore/mutex mirrors and the remote timer
 * arm ring carry no hardware dependency beyond a few RISC-V asm lock
 * instructions, which fall back to no-ops on the host. osi_osal.c includes
 * this file in place of those sections so the target build compiles the
 * same translation unit, while the host coverage harness compiles this
 * file directly.
 */
#include <stdarg.h>
#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <unistd.h>

#if defined(__APPLE__)
#define OSAL_PSRAM_BSS __attribute__((aligned(8)))
#else
#define OSAL_PSRAM_BSS __attribute__((section(".psram_bss"), aligned(8)))
#endif

/* ---- ISR staging rings ---- */

/* One ring per queue handle. The blob's queues are small (the pp task queue
 * is created via _wifi_create_queue; pp_post stages into xphyQueue which is
 * one of them), so 8 slots at the create-time item size covers the real
 * producer (MAC ISR posts pp events) with slack. A full ring drops and
 * counts - the same observable failure shape as espradio's QueueSendFull.
 */
#define OSAL_ISR_RING_SLOTS 128

/* [S31-BT-BUSLOCK v2 - cross-core state] amoswap spinlock with local IRQ
 * mask: value = holder hart, 0 = free. The aq/rl bits order the two harts;
 * the mask keeps a same-hart handler from spinning against the interrupted
 * holder. Every shared osal state below (csem mirror, isr rings, cmut
 * mirror) takes this around its count/index mutations so CPU0 fibers and
 * CPU1 blob code stay coherent. */
typedef struct { volatile uint32_t v; } osal_xlock_t;

static inline void osal_xlock_init(osal_xlock_t *l) { l->v = 0; }

#if defined(__riscv)
static inline void osal_xlock_lock(osal_xlock_t *l) {
    uint32_t hart, old;
    __asm__ volatile("csrr %0, mhartid" : "=r"(hart) :: "memory");
    __asm__ volatile("csrrci %0, mstatus, 8" : "=r"(old) :: "memory");
    for (;;) {
        __asm__ volatile("amoswap.w.aq %0, %1, (%2)"
                         : "=r"(old) : "r"(hart), "r"(&l->v) : "memory");
        if (old == 0) {
            return;
        }
    }
}

static inline void osal_xlock_unlock(osal_xlock_t *l) {
    uint32_t old;
    __asm__ volatile("amoswap.w.rl zero, zero, (%0)"
                     :: "r"(&l->v) : "memory");
    __asm__ volatile("csrsi mstatus, 8" ::: "memory");
}
#else
/* Host builds (coverage harness) run single-threaded. */
static inline void osal_xlock_lock(osal_xlock_t *l) { (void)l; }
static inline void osal_xlock_unlock(osal_xlock_t *l) { (void)l; }
#endif

typedef struct {
    uint32_t item_size;
    volatile uint32_t head;
    volatile uint32_t tail;
    uint32_t cap;      /* slot count (registered queue depth) */
    uint32_t drops;
    osal_xlock_t lock; /* cross-hart MPSC producer guard */
    uint32_t stride;   /* per-slot bytes: align4(item_size), 4..64 */
    uint8_t slots[][64]; /* stride-strided; the [][64] is decl-only */
} osal_isr_ring_t;

/* Slot addressing goes through the stride, so an 8-byte-item ring costs
 * cap*8 bytes instead of cap*64 - a lazy 128-slot ring is 1 KB, not the
 * 8 KB that fragmented the OSAL arena late in bring-up (the BTC media
 * queue's ring could then never allocate and every event post to it
 * failed silently). */
#define RING_SLOT(r, i) ((uint8_t *)(r)->slots + (size_t)(i) * (r)->stride)
#define RING_STRIDE(item_size) ((uint32_t)(((item_size) + 3u) & ~3u))

#define OSAL_ISR_RING_MAX 16
static osal_isr_ring_t *s_isr_rings[OSAL_ISR_RING_MAX];
/* Create-time item sizes, mirrored from the Go queue registry at
 * llgo_osal_queue_create - plain stores so ISR-context reads never touch
 * Go (a sync.Mutex call from an ISR wedges the single-hart scheduler). */
static uint32_t s_isr_ring_size[OSAL_ISR_RING_MAX + 1];

uint32_t llgo_osal_isr_ring_size_hint(uint32_t handle) {
    handle = handle & 0x0FFFFFFFu;
    if (handle == 0 || handle > OSAL_ISR_RING_MAX) {
        return 0;
    }
    return s_isr_ring_size[handle];
}

void llgo_osal_isr_ring_register_size(uint32_t handle, uint32_t size) {
    handle = handle & 0x0FFFFFFFu;
    if (handle == 0 || handle > OSAL_ISR_RING_MAX) {
        return;
    }
    s_isr_ring_size[handle] = size;
}

/* Task-side helpers shared with queue_recv (called from Go via linkname). */
/* Diagnostic: total ISR-staged posts since boot (timing-window forensics;
 * a bare increment, no locks/logs, negligible perturbation). */
volatile uint32_t llgo_osal_isr_put_count;
volatile uint32_t llgo_osal_isr_put_last_line;

static void *osal_arena_malloc(size_t req);

/* [S31-RX1 probe - NOT for commit] silent ring put failures: overflow and
 * out-of-range handles both drop items with no other trace. */
volatile uint32_t llgo_osal_ring_put_fail;
volatile uint32_t llgo_osal_ring_put_oor;

int32_t llgo_osal_isr_ring_put(uint32_t handle, void *item, uint32_t item_size) {
    llgo_osal_isr_put_count++;
    handle = handle & 0x0FFFFFFFu;
    if (handle == 0 || handle > OSAL_ISR_RING_MAX) {
        llgo_osal_ring_put_oor++;
        if (llgo_osal_ring_put_oor <= 10 || llgo_osal_ring_put_oor % 32 == 0) {
            extern int ets_printf(const char *, ...);
            ets_printf("[RINGO] h=%u n=%u\n", handle, llgo_osal_ring_put_oor);
        }
        return 0;
    }
    osal_isr_ring_t *r = s_isr_rings[handle - 1];
    if (r == 0) {
        /* Lazy ring: any queue can gain ISR/timer-goroutine staging (the BT
         * callout path posts event pointers here from the runtime's timer
         * goroutine, which cannot touch Go channels). Item size comes from
         * the first post. */
        uint32_t sz = item_size;
        if (sz == 0) {
            sz = llgo_osal_isr_ring_size_hint(handle);
        }
        if (sz == 0) {
            sz = 4;
        }
        if (sz > 64) {
            sz = 64;
        }
        uint32_t cap = OSAL_ISR_RING_SLOTS;
        uint32_t stride = RING_STRIDE(sz);
        r = osal_arena_malloc(sizeof(osal_isr_ring_t) + cap * stride);
        if (r == 0) {
            extern int ets_printf(const char *, ...);
            ets_printf("[RINGM] h=%u need=%u\n", handle,
                       (unsigned)(sizeof(osal_isr_ring_t) + cap * stride));
            return 0;
        }
        memset(r, 0, sizeof(osal_isr_ring_t) + cap * stride);
        r->item_size = sz;
        r->cap = cap;
        r->stride = stride;
        s_isr_rings[handle - 1] = r;
    }
    /* Cross-hart MPSC: producers live on both harts (CPU0 fibers/ISRs and
     * the CPU1 controller), so the index mutation takes the ring spinlock;
     * the local IRQ mask inside it keeps a same-hart handler safe. */
    osal_xlock_lock(&r->lock);
    uint32_t head = r->head;
    uint32_t next = (head + 1u) % r->cap;
    int32_t ok = 0;
    if (next != r->tail) {
        memcpy(RING_SLOT(r, head), item, r->item_size);
        r->head = next;
        ok = 1;
    } else {
        r->drops++;
        llgo_osal_ring_put_fail++;
        if (llgo_osal_ring_put_fail <= 10 || llgo_osal_ring_put_fail % 32 == 0) {
            extern int ets_printf(const char *, ...);
            ets_printf("[RINGF] h=%u cap=%u n=%u\n", handle, r->cap,
                       llgo_osal_ring_put_fail);
        }
    }
    osal_xlock_unlock(&r->lock);
    (void)item_size;
    return ok;
}

/* Per-queue consumer-hart tracking: the first receive on a queue pins the
 * consuming hart (0 unknown, 1 CPU0, 2 CPU1). Producers consult it to pick
 * the storage - CPU1 consumers can only see the C ring, CPU0 consumers only
 * the full-depth Go storage; guessing wrong strands items cross-core. */
volatile uint8_t s_q_cons[OSAL_ISR_RING_MAX + 1];

uint32_t llgo_osal_q_consumer(uint32_t handle) {
    handle = handle & 0x0FFFFFFFu;
    if (handle == 0 || handle > OSAL_ISR_RING_MAX) {
        return 0;
    }
    return s_q_cons[handle];
}

int32_t llgo_osal_isr_ring_get(uint32_t handle, void *out) {
    /* tagged handles arrive raw from the Go recv path - mask like put does
     * (the missing mask here starved every staged item pre-v2) */
    {
        uint32_t raw = handle & 0x0FFFFFFFu;
#if defined(__riscv)
        uint32_t hart;
        __asm__ volatile("csrr %0, mhartid" : "=r"(hart) :: "memory");
#else
        uint32_t hart = 0;
#endif
        if (raw != 0 && raw <= OSAL_ISR_RING_MAX && s_q_cons[raw] == 0) {
            s_q_cons[raw] = (uint8_t)(hart + 1u);
        }
    }
    handle = handle & 0x0FFFFFFFu;
    if (handle == 0 || handle > OSAL_ISR_RING_MAX) {
        return 0;
    }
    osal_isr_ring_t *r = s_isr_rings[handle - 1];
    if (r == 0) {
        return 0;
    }
    osal_xlock_lock(&r->lock);
    int32_t ok = 0;
    if (r->tail != r->head) {
        memcpy(out, RING_SLOT(r, r->tail), r->item_size);
        r->tail = (r->tail + 1u) % r->cap;
        ok = 1;
    }
    osal_xlock_unlock(&r->lock);
    return ok;
}

/* Count of staged items (CPU1 is-empty checks; tagged handle, no Go). */
uint32_t llgo_osal_isr_ring_count(uint32_t handle) {
    handle = handle & 0x0FFFFFFFu;
    if (handle == 0 || handle > OSAL_ISR_RING_MAX) {
        return 0;
    }
    osal_isr_ring_t *r = s_isr_rings[handle - 1];
    if (r == 0) {
        return 0;
    }
    osal_xlock_lock(&r->lock);
    uint32_t n = (r->head + r->cap - r->tail) % r->cap;
    osal_xlock_unlock(&r->lock);
    return n;
}

/* Eager ring at queue create: cap = the registered queue depth, so
 * free-buffer pools (183 deep) hold their whole init fill in C storage
 * both harts can serve. */
void llgo_osal_q_create_ring(uint32_t handle, uint32_t cap, uint32_t item_size) {
    handle = handle & 0x0FFFFFFFu;
    if (handle == 0 || handle > OSAL_ISR_RING_MAX || s_isr_rings[handle - 1] != 0) {
        return;
    }
    if (cap == 0) {
        cap = OSAL_ISR_RING_SLOTS;
    }
    if (cap > 512) {
        cap = 512;
    }
    if (item_size == 0 || item_size > 64) {
        item_size = 64;
    }
    uint32_t stride = RING_STRIDE(item_size);
    osal_isr_ring_t *r = osal_arena_malloc(sizeof(osal_isr_ring_t) + cap * stride);
    if (r == 0) {
        return;
    }
    memset(r, 0, sizeof(osal_isr_ring_t) + cap * stride);
    r->item_size = item_size;
    r->cap = cap;
    r->stride = stride;
    osal_xlock_init(&r->lock);
    s_isr_rings[handle - 1] = r;
}

/* _queue_send_from_isr: stage into the C ring, never touch Go state. */
int32_t llgo_osal_queue_send_from_isr(void *q, void *item, void *hptw) {
    (void)hptw; /* FreeRTOS high-priority-task wake marker; no preemption here */
    uintptr_t h = (uintptr_t)q;
    return llgo_osal_isr_ring_put(h, item, 0);
}

/* hexstr2bin: the blob references it directly (wpa_supplicant's converter;
 * llgo's newlib does not carry it). Returns bytes written, -1 on odd input
 * length, matching the upstream contract closely enough for the library's
 * uses (IE parsing). */
static int osal_hexval(char c) {
    if (c >= '0' && c <= '9') return c - '0';
    if (c >= 'a' && c <= 'f') return c - 'a' + 10;
    if (c >= 'A' && c <= 'F') return c - 'A' + 10;
    return -1;
}

__attribute__((weak)) int hexstr2bin(const char *hex, uint8_t *buf, size_t len) {
    size_t i;
    for (i = 0; i < len * 2; i += 2) {
        int a = osal_hexval(hex[i]);
        int b = osal_hexval(hex[i + 1]);
        if (a < 0 || b < 0) {
            return -1;
        }
        buf[i / 2] = (uint8_t)((a << 4) | b);
    }
    return (int)(len * 2);
}

/* ---- Non-GC boundary-tag arena for S31 radio/BT/coex C blobs ----
 *
 * LLGO baremetal's malloc() is backed by Go's conservative GC heap. WiFi,
 * coexist, PHY, and BT blobs store heap pointers in ROM fixed RAM slots
 * (0x2f07ff30..0x2f07ffff) and hardware DMA descriptors that Go's GC cannot
 * scan, causing live tables (such as coexist_funcs at 0x2f07ff9c) to be
 * reclaimed and zeroed mid-session. Serve all OSAL C allocations from
 * boundary-tag arenas invisible to the Go GC.
 *
 * The v6.1.1 element/transport pools (evt/evtq/co/sem/mutex + the HCI
 * buffer pools) all ride this arena, and the controller stores the buflink
 * / packet pointers it hands to OLC as 20-bit SRAM words - so those
 * allocations must live in internal SRAM. Its window is linker-defined (see
 * __osal_arena_start/__osal_arena_end below); a2dpsrc.ArenaStats() streams
 * the live usage so starvation (compressed assert 711) is evidence-backed.
 */
#define OSAL_ARENA_ALIGN  8u
#define OSAL_BLK_HDR      sizeof(size_t)
#define OSAL_BLK_FTR      sizeof(size_t)
#define OSAL_BLK_OVERHEAD (OSAL_BLK_HDR + OSAL_BLK_FTR)
#define OSAL_BLK_MIN      (OSAL_BLK_OVERHEAD + OSAL_ARENA_ALIGN)
#define OSAL_ALLOC_BIT    ((size_t)1u)

#define OSAL_BLK_HDR_OF(b)     (*(size_t *)(b))
#define OSAL_BLK_SIZE(b)       (OSAL_BLK_HDR_OF(b) & ~OSAL_ALLOC_BIT)
#define OSAL_BLK_IS_ALLOC(b)   (OSAL_BLK_HDR_OF(b) & OSAL_ALLOC_BIT)
#define OSAL_BLK_FTR_OF(b)     (*(size_t *)((uint8_t *)(b) + OSAL_BLK_SIZE(b) - OSAL_BLK_FTR))
#define OSAL_BLK_PAYLOAD(b)    ((void *)((uint8_t *)(b) + OSAL_BLK_HDR))
#define OSAL_PAYLOAD_BLK(p)    ((uint8_t *)(p) - OSAL_BLK_HDR)
#define OSAL_FREE_NEXT(b)      (*(uint8_t **)((uint8_t *)(b) + OSAL_BLK_HDR))

/* Two boundary-tag arenas back the OSAL C heap. The controller blob stores
 * the pointers it hands to the OLC/EMS layer as 20-bit words
 * (0x2f000000 | ((p & 0xfffff) << 2)), i.e. only the internal SRAM window
 * [0x2f000000, 0x2f400000) fits the encoding: a buflink allocated out of
 * the PSRAM arena decodes into a wild SRAM address and the next push
 * faults (0x50f20070 -> 0x2f320070). The linker script carves the SRAM
 * window between .bss and the collector's SRAM floor
 * (__osal_arena_start/__osal_arena_end), so every target gets as much
 * arena as its own SRAM budget affords.
 *
 * Allocation policy follows that constraint:
 *  - osal_arena_malloc_sram(): the BT controller's own allocator
 *    (wr_btdm_osal_malloc) - SRAM only, NULL when the window is full, so a
 *    packed-pointer object can never silently land in PSRAM;
 *  - osal_arena_malloc(): everything else (WiFi/coex/lwip/Go-hooked C
 *    malloc) - PSRAM first, the SRAM window only as a fallback. They must
 *    not take SRAM space away from the packed-pointer allocations.
 *
 * The PSRAM arena is 512 KiB in .psram_bss; host builds carry a single
 * static array and an empty overflow arena (the PSRAM-first order then
 * falls through to the static array). */
typedef struct {
    uint8_t *base;
    uint8_t *end;
    uint8_t *free_list;
    size_t used;
    int ready;
} osal_arena_t;

static osal_arena_t s_osal_arena;      /* SRAM: packed-pointer objects only */
static osal_arena_t s_osal_arena_low;  /* PSRAM: general allocations */

#if defined(__riscv)
extern uint8_t __osal_arena_start[];
extern uint8_t __osal_arena_end[];
#define OSAL_PSRAM_ARENA_SIZE (512 * 1024)
static uint8_t s_osal_arena_low_mem[OSAL_PSRAM_ARENA_SIZE] OSAL_PSRAM_BSS;
#else
#define OSAL_ARENA_SIZE (128 * 1024)
static uint8_t s_osal_arena_mem[OSAL_ARENA_SIZE];
#endif

/* mstatus-IE masking alone is per-hart: the CPU1 blob thread allocates
 * from the same list in true parallel. Order the two harts with a
 * hardware amoswap spinlock taken under the local mask (the mask also
 * keeps a same-hart interrupt handler from spinning against the
 * interrupted holder). */
static volatile unsigned int osal_arena_core_lock;

#if defined(__riscv)
static inline unsigned int osal_arena_core_spin(void) {
    unsigned int w;
    do {
        w = 1u;
        __asm__ volatile("amoswap.w.aq %0, %0, (%1)"
                         : "+r"(w) : "r"(&osal_arena_core_lock) : "memory");
    } while (w != 0u);
    return 1u;
}

static inline void osal_arena_core_unspin(void) {
    __asm__ volatile("amoswap.w.rl zero, zero, (%0)"
                     :: "r"(&osal_arena_core_lock) : "memory");
}

static inline uint32_t osal_arena_irq_lock(void) {
    uint32_t mstatus;
    __asm__ volatile("csrrci %0, mstatus, 8" : "=r"(mstatus));
    (void)osal_arena_core_spin();
    return mstatus;
}

static inline void osal_arena_irq_unlock(uint32_t mstatus) {
    osal_arena_core_unspin();
    __asm__ volatile("csrw mstatus, %0" :: "r"(mstatus));
}
#else
/* Host builds (coverage harness) run single-threaded. */
static inline unsigned int osal_arena_core_spin(void) { return 1u; }
static inline void osal_arena_core_unspin(void) {}
static inline uint32_t osal_arena_irq_lock(void) { return 0; }
static inline void osal_arena_irq_unlock(uint32_t mstatus) { (void)mstatus; }
#endif

static int osal_arena_in(const osal_arena_t *A, const void *p) {
    return (const uint8_t *)p >= A->base && (const uint8_t *)p < A->end;
}

static void osal_arena_region_init(osal_arena_t *A, uint8_t *base, uint8_t *end) {
    if (A->ready) return;
    A->base = base;
    A->end = base;
    A->free_list = NULL;
    A->used = 0;
    A->ready = 1;
    if (base == NULL || end <= base) return;
    size_t sz = (size_t)(end - base) & ~(size_t)(OSAL_ARENA_ALIGN - 1u);
    if (sz < OSAL_BLK_MIN) return;
    A->end = base + sz;
    OSAL_BLK_HDR_OF(base) = sz;
    OSAL_BLK_FTR_OF(base) = sz;
    OSAL_FREE_NEXT(base) = NULL;
    A->free_list = base;
}

static void osal_arena_ensure_init(void) {
    if (s_osal_arena.ready) return;
#if defined(__riscv)
    osal_arena_region_init(&s_osal_arena, __osal_arena_start, __osal_arena_end);
    osal_arena_region_init(&s_osal_arena_low, s_osal_arena_low_mem,
                           s_osal_arena_low_mem + sizeof(s_osal_arena_low_mem));
#else
    osal_arena_region_init(&s_osal_arena, s_osal_arena_mem,
                           s_osal_arena_mem + sizeof(s_osal_arena_mem));
    osal_arena_region_init(&s_osal_arena_low, NULL, NULL);
#endif
}

static int osal_arena_owns(const void *p) {
    osal_arena_ensure_init();
    return osal_arena_in(&s_osal_arena, p) || osal_arena_in(&s_osal_arena_low, p);
}

static void osal_fl_remove(osal_arena_t *A, uint8_t *target) {
    uint8_t **pp = &A->free_list;
    while (*pp) {
        if (*pp == target) {
            *pp = OSAL_FREE_NEXT(target);
            return;
        }
        pp = &OSAL_FREE_NEXT(*pp);
    }
}

/* caller holds the arena lock */
static void *osal_arena_try_alloc(osal_arena_t *A, size_t req) {
    if (req == 0) req = 1;
    size_t aligned = (req + OSAL_ARENA_ALIGN - 1u) & ~(size_t)(OSAL_ARENA_ALIGN - 1u);
    size_t need = aligned + OSAL_BLK_OVERHEAD;
    if (need < OSAL_BLK_MIN) need = OSAL_BLK_MIN;

    uint8_t **pp = &A->free_list;
    while (*pp) {
        uint8_t *blk = *pp;
        size_t bsz = OSAL_BLK_SIZE(blk);
        if (bsz >= need) {
            *pp = OSAL_FREE_NEXT(blk);
            size_t rem = bsz - need;
            if (rem >= OSAL_BLK_MIN) {
                OSAL_BLK_HDR_OF(blk) = need | OSAL_ALLOC_BIT;
                OSAL_BLK_FTR_OF(blk) = need | OSAL_ALLOC_BIT;
                uint8_t *split = blk + need;
                OSAL_BLK_HDR_OF(split) = rem;
                OSAL_BLK_FTR_OF(split) = rem;
                OSAL_FREE_NEXT(split) = A->free_list;
                A->free_list = split;
                A->used += need;
            } else {
                OSAL_BLK_HDR_OF(blk) = bsz | OSAL_ALLOC_BIT;
                OSAL_BLK_FTR_OF(blk) = bsz | OSAL_ALLOC_BIT;
                A->used += bsz;
            }
            return OSAL_BLK_PAYLOAD(blk);
        }
        pp = &OSAL_FREE_NEXT(blk);
    }
    return NULL;
}

/* General allocations: PSRAM first so they cannot consume the internal
 * SRAM window that the BT controller's packed-pointer objects need (the
 * SRAM arena falls back last, e.g. host builds with no PSRAM arena). */
static void *osal_arena_malloc(size_t req) {
    uint32_t irq = osal_arena_irq_lock();
    osal_arena_ensure_init();
    void *p = osal_arena_try_alloc(&s_osal_arena_low, req);
    if (p == NULL) {
        p = osal_arena_try_alloc(&s_osal_arena, req);
    }
    osal_arena_irq_unlock(irq);
    return p;
}

/* BT controller allocations (wr_btdm_osal_malloc): internal SRAM only.
 * The controller packs pointers it gets from here into 20-bit SRAM words,
 * so a PSRAM address would decode to a wild SRAM pointer later; returning
 * NULL (and letting the caller's wrapper log it) is the only safe overflow
 * behaviour. */
void *osal_arena_malloc_sram(size_t req) {
    uint32_t irq = osal_arena_irq_lock();
    osal_arena_ensure_init();
    void *p = osal_arena_try_alloc(&s_osal_arena, req);
    osal_arena_irq_unlock(irq);
    return p;
}

extern volatile uint32_t llgo_osal_1004_frees;
/* caller holds the arena lock */
static void osal_arena_free_to(osal_arena_t *A, uint8_t *p) {
    uint8_t *blk = OSAL_PAYLOAD_BLK(p);
    if (!OSAL_BLK_IS_ALLOC(blk)) {
        return;
    }
    size_t bsz = OSAL_BLK_SIZE(blk);
    if (bsz >= 1004u && bsz <= 1032u) llgo_osal_1004_frees++;
    A->used -= bsz;
    OSAL_BLK_HDR_OF(blk) = bsz;
    OSAL_BLK_FTR_OF(blk) = bsz;

    uint8_t *next = blk + bsz;
    if (next < A->end && !OSAL_BLK_IS_ALLOC(next)) {
        osal_fl_remove(A, next);
        bsz += OSAL_BLK_SIZE(next);
        OSAL_BLK_HDR_OF(blk) = bsz;
        OSAL_BLK_FTR_OF(blk) = bsz;
    }
    if (blk > A->base) {
        size_t prev_ftr = *(size_t *)(blk - OSAL_BLK_FTR);
        if (!(prev_ftr & OSAL_ALLOC_BIT)) {
            size_t prev_sz = prev_ftr & ~OSAL_ALLOC_BIT;
            uint8_t *prev = blk - prev_sz;
            osal_fl_remove(A, prev);
            bsz += prev_sz;
            blk = prev;
            OSAL_BLK_HDR_OF(blk) = bsz;
            OSAL_BLK_FTR_OF(blk) = bsz;
        }
    }
    OSAL_FREE_NEXT(blk) = A->free_list;
    A->free_list = blk;
}

static void osal_arena_free(void *ptr) {
    if (!ptr) return;
    uint32_t irq = osal_arena_irq_lock();
    osal_arena_ensure_init();
    if (osal_arena_in(&s_osal_arena, ptr)) {
        osal_arena_free_to(&s_osal_arena, (uint8_t *)ptr);
    } else if (osal_arena_in(&s_osal_arena_low, ptr)) {
        osal_arena_free_to(&s_osal_arena_low, (uint8_t *)ptr);
    } else {
        osal_arena_irq_unlock(irq);
        free(ptr);
        return;
    }
    osal_arena_irq_unlock(irq);
}

static void *osal_arena_calloc(size_t n, size_t size) {
    size_t total = n * size;
    void *p = osal_arena_malloc(total);
    if (p) memset(p, 0, total);
    return p;
}

static void *osal_arena_calloc_sram(size_t n, size_t size) {
    size_t total = n * size;
    void *p = osal_arena_malloc_sram(total);
    if (p) memset(p, 0, total);
    return p;
}

static void *osal_arena_realloc(void *ptr, size_t size) {
    if (!ptr) return osal_arena_malloc(size);
    if (size == 0) {
        osal_arena_free(ptr);
        return NULL;
    }
    osal_arena_ensure_init();
    osal_arena_t *A = NULL;
    if (osal_arena_in(&s_osal_arena, ptr)) {
        A = &s_osal_arena;
    } else if (osal_arena_in(&s_osal_arena_low, ptr)) {
        A = &s_osal_arena_low;
    }
    if (A == NULL) {
        return realloc(ptr, size);
    }
    uint8_t *blk = OSAL_PAYLOAD_BLK((uint8_t *)ptr);
    size_t old_payload = OSAL_BLK_SIZE(blk) - OSAL_BLK_OVERHEAD;
    if (old_payload >= size) return ptr;
    void *np = osal_arena_malloc(size);
    if (!np) return NULL;
    memcpy(np, ptr, old_payload);
    osal_arena_free(ptr);
    return np;
}

/* ---- exact-size recycling for the bump region ----
 *
 * The bump pool leaks by design (free is a no-op there), and two blobs'
 * allocations repeat at a handful of exact sizes forever: the scan BSS
 * table (1004) and the sniffer frame wrappers (~300). Recycling them
 * needs only a (ptr -> size) memory and per-size buckets - no coalescing,
 * no splitting, none of the code paths whose bug once corrupted the coex
 * callback table. A bucket pop only ever returns a block of the exact
 * same requested size, so a stale or duplicated pointer cannot widen a
 * live object's bounds; over-full buckets fall back to leaking, which is
 * today's behavior anyway. */
#define OSAL_REC_RING_N 96
static struct {
    uint32_t ptr;
    uint32_t size; /* 0 once recycled: the block lives in a bucket now */
} s_rec_ring[OSAL_REC_RING_N];
static uint32_t s_rec_ring_i;

#define OSAL_REC_BUCKET_N 64
#define OSAL_REC_BUCKET_CAP 16
/* Blocks recycle by 64-byte size class instead of exact request size: the
 * TX eb sizes the blob asks for vary with every frame (ws/TLS payload
 * length), so an exact-size table parks one block per distinct size and
 * the 64 KiB pool starves after a few dozen uplink frames. Rounding the
 * bucket key up to 64 bytes lets any block of a class serve any request
 * that falls in it; the allocation itself is rounded to the same class,
 * so a reused block is never smaller than the request. */
#define OSAL_REC_GRAN 64u
/* Largest request the recycler can park or serve: the bucket table tops
 * out at bucket OSAL_REC_BUCKET_N - 1 = 4032 bytes. */
#define OSAL_REC_MAX_SIZE ((OSAL_REC_BUCKET_N - 1u) * OSAL_REC_GRAN)
/* Bookkeeping only (the parked blocks stay in SRAM), so the table lives in
 * PSRAM: 16 size buckets filled up after connect and every later size (the
 * 242-byte TX ebs) then fell back to leaking in the bump pool. */
#if defined(__riscv)
#define OSAL_REC_BUCKETS_SECTION __attribute__((section(".psram_bss.recbuckets")))
#else
/* Host builds (coverage harness) have no .psram_bss window. */
#define OSAL_REC_BUCKETS_SECTION
#endif
static struct {
    uint32_t size;
    uint32_t blocks[OSAL_REC_BUCKET_CAP];
    int top;
} s_rec_buckets[OSAL_REC_BUCKET_N] OSAL_REC_BUCKETS_SECTION;

static void osal_rec_note(uint32_t ptr, uint32_t size) {
    uint32_t i = s_rec_ring_i++ % OSAL_REC_RING_N;
    s_rec_ring[i].ptr = ptr;
    s_rec_ring[i].size = size;
}

static int osal_rec_bucket(uint32_t size) {
    uint32_t c = (size + OSAL_REC_GRAN - 1u) & ~(OSAL_REC_GRAN - 1u);
    uint32_t idx = c / OSAL_REC_GRAN;
    if (idx == 0 || idx >= OSAL_REC_BUCKET_N) {
        return -1;
    }
    if (s_rec_buckets[idx].size == 0) {
        s_rec_buckets[idx].size = c;
    }
    return (int)idx;
}

/* free-side: look the pointer up and park the block in its exact-size
 * bucket. Returns 1 when recycled, 0 when unknown (caller keeps leaking
 * it, exactly as before). */
static int osal_rec_free(uint32_t ptr) {
    for (uint32_t k = 0; k < OSAL_REC_RING_N; k++) {
        if (s_rec_ring[k].ptr == ptr && s_rec_ring[k].size != 0) {
            uint32_t size = s_rec_ring[k].size;
            s_rec_ring[k].size = 0;
            int b = osal_rec_bucket(size);
            if (b < 0 || s_rec_buckets[b].top >= OSAL_REC_BUCKET_CAP) {
                return 0;
            }
            for (int j = 0; j < s_rec_buckets[b].top; j++) {
                if (s_rec_buckets[b].blocks[j] == ptr) {
                    return 0; /* double free: ignore, keep leaking */
                }
            }
            s_rec_buckets[b].blocks[s_rec_buckets[b].top++] = ptr;
            return 1;
        }
    }
    return 0;
}

/* Drop recycler bookkeeping for blocks at or above `lo`, the new bump
 * watermark after a pool reset: the bump allocator is about to re-issue
 * those bytes, so a bucket or ring entry still holding them would alias a
 * live allocation. */
void osal_rec_drop_from(uint32_t lo) {
    for (uint32_t k = 0; k < OSAL_REC_RING_N; k++) {
        if (s_rec_ring[k].ptr >= lo) {
            s_rec_ring[k].size = 0;
        }
    }
    for (int b = 0; b < OSAL_REC_BUCKET_N; b++) {
        int n = 0;
        for (int j = 0; j < s_rec_buckets[b].top; j++) {
            uint32_t p = s_rec_buckets[b].blocks[j];
            if (p < lo) {
                s_rec_buckets[b].blocks[n++] = p;
            }
        }
        s_rec_buckets[b].top = n;
    }
}

/* malloc-side: same exact size only, pop one block. */
static void *osal_rec_take(uint32_t size) {
    int b = osal_rec_bucket(size);
    if (b < 0 || s_rec_buckets[b].top == 0) {
        return 0;
    }
    uint32_t ptr = s_rec_buckets[b].blocks[--s_rec_buckets[b].top];
    /* Re-arm the free-side note: osal_rec_free clears the ring entry when
     * it parks the block, so without this the block's next free cannot
     * find its size and it is dropped - every re-used block then leaks
     * one bump slot. */
    for (uint32_t k = 0; k < OSAL_REC_RING_N; k++) {
        if (s_rec_ring[k].ptr == ptr) {
            s_rec_ring[k].size = size;
            break;
        }
    }
    return (void *)(uintptr_t)ptr;
}

/* ---- counting semaphores over plain counters ----
 * The channel-based Go semaphore path (select with one case per give/take)
 * sits on the panic site of the B4 tear family; these C counters keep the
 * OSI semaphore surface allocation-free and channel-free. Single hart:
 * give (fiber or ISR) and take (fiber) interleave only through the IRQ
 * mask, which is what the RMW below provides. */
#define OSAL_CSEM_MAX 256
static volatile uint32_t s_csem_val[OSAL_CSEM_MAX];
static volatile uint32_t s_csem_max[OSAL_CSEM_MAX];

static inline uint32_t osal_csem_idx(uintptr_t h) {
    /* handles carry a type tag in the top nibble (see osal.go) */
    uint32_t i = (uint32_t)(h & 0x0FFFFFFFu);
    return i ? (i - 1u) % OSAL_CSEM_MAX : 0;
}

/* Give caps at the create-time max and reports the drop (the old channel
 * semaphore returned false on a full one - FreeRTOS gives on a full
 * counting semaphore fail the same way). */
static osal_xlock_t s_csem_lock[OSAL_CSEM_MAX];

uint32_t llgo_osal_csem_give(uintptr_t h) {
    uint32_t idx = osal_csem_idx(h);
    uint32_t old;
    osal_xlock_lock(&s_csem_lock[idx]);
    old = s_csem_val[idx];
    if (old < s_csem_max[idx]) {
        s_csem_val[idx] = old + 1;
    }
    osal_xlock_unlock(&s_csem_lock[idx]);
    return old;
}

/* 1 = a unit was added, 0 = the semaphore was full (shim dispatch reports
 * the FreeRTOS give-failure shape). */
uint32_t llgo_osal_csem_give_r(uintptr_t h) {
    uint32_t idx = osal_csem_idx(h);
    uint32_t ok = 0;
    osal_xlock_lock(&s_csem_lock[idx]);
    uint32_t old = s_csem_val[idx];
    if (old < s_csem_max[idx]) {
        s_csem_val[idx] = old + 1;
        ok = 1;
    }
    osal_xlock_unlock(&s_csem_lock[idx]);
    return ok;
}

uint32_t llgo_osal_csem_take(uintptr_t h) {
    uint32_t idx = osal_csem_idx(h);
    uint32_t old, got = 0;
    osal_xlock_lock(&s_csem_lock[idx]);
    old = s_csem_val[idx];
    if (old > 0) {
        s_csem_val[idx] = old - 1;
        got = 1;
    }
    osal_xlock_unlock(&s_csem_lock[idx]);
    return got;
}

uint32_t llgo_osal_csem_count(uintptr_t h) {
    uint32_t idx = osal_csem_idx(h);
    uint32_t v;
    osal_xlock_lock(&s_csem_lock[idx]);
    v = s_csem_val[idx];
    osal_xlock_unlock(&s_csem_lock[idx]);
    return v;
}

void llgo_osal_csem_init(uintptr_t h, uint32_t max, uint32_t init) {
    uint32_t idx = osal_csem_idx(h);
    s_csem_max[idx] = max ? max : 1u;
    s_csem_val[idx] = init > s_csem_max[idx] ? s_csem_max[idx] : init;
}

/* ---- cross-core mutex mirror (recursive) ----
 * The blob's host mutexes used to be Go sync.Mutex objects, which CPU1
 * cannot touch. One C-side state serves both harts: CPU0's Go lock/unlock
 * and CPU1's blob mutex_pend/release meet in these amoswap-locked cells.
 * owner is the caller's task identity (Go curTask id or the blob's own
 * task id); count gives the recursion. */
typedef struct {
    volatile uint32_t used;
    osal_xlock_t lock;
    volatile uint32_t owner;
    volatile uint32_t count;
} osal_cmut_t;

static osal_cmut_t s_cmut[OSAL_CSEM_MAX];

void llgo_osal_cmut_init(uintptr_t h) {
    uint32_t idx = osal_csem_idx(h);
    if (idx >= OSAL_CSEM_MAX) return;
    osal_xlock_init(&s_cmut[idx].lock);
    s_cmut[idx].owner = 0;
    s_cmut[idx].count = 0;
    s_cmut[idx].used = 1;
}

void llgo_osal_cmut_destroy(uintptr_t h) {
    uint32_t idx = osal_csem_idx(h);
    if (idx >= OSAL_CSEM_MAX) return;
    s_cmut[idx].used = 0;
}

/* 1 = acquired (or re-entered), 0 = held elsewhere. */
uint32_t llgo_osal_cmut_lock(uintptr_t h, uint32_t owner) {
    uint32_t idx = osal_csem_idx(h);
    if (idx >= OSAL_CSEM_MAX || !s_cmut[idx].used) return 0;
    osal_xlock_lock(&s_cmut[idx].lock);
    uint32_t ok = 0;
    if (s_cmut[idx].count == 0 || s_cmut[idx].owner == owner) {
        s_cmut[idx].owner = owner;
        s_cmut[idx].count++;
        ok = 1;
    }
    osal_xlock_unlock(&s_cmut[idx].lock);
    return ok;
}

void llgo_osal_cmut_unlock(uintptr_t h, uint32_t owner) {
    uint32_t idx = osal_csem_idx(h);
    if (idx >= OSAL_CSEM_MAX || !s_cmut[idx].used) return;
    osal_xlock_lock(&s_cmut[idx].lock);
    if (s_cmut[idx].owner == owner && s_cmut[idx].count > 0) {
        s_cmut[idx].count--;
        if (s_cmut[idx].count == 0) {
            s_cmut[idx].owner = 0;
        }
    }
    osal_xlock_unlock(&s_cmut[idx].lock);
}

/* ---- remote timer arm ring (CPU1 -> CPU0 timer goroutine) ----
 * esp_timer arm/stop from the CPU1 controller must not enter the Go timer
 * registry; requests stage here and the CPU0 timer service drains them on
 * every scan pass. repeat: 0 = once, 1 = periodic, -1 = stop. */
typedef struct {
    uintptr_t h;
    uint32_t us;
    int32_t repeat;
} osal_arm_req_t;

#define OSAL_ARM_RING_SLOTS 32
static osal_arm_req_t s_arm_ring[OSAL_ARM_RING_SLOTS];
static osal_xlock_t s_arm_lock;
static volatile uint32_t s_arm_head, s_arm_tail;
static int s_arm_lock_init;

static void arm_ring_lock(void) {
    if (!s_arm_lock_init) {
        osal_xlock_init(&s_arm_lock);
        s_arm_lock_init = 1;
    }
    osal_xlock_lock(&s_arm_lock);
}

uint32_t llgo_osal_timer_arm_remote(uintptr_t h, uint32_t us, int32_t repeat) {
    arm_ring_lock();
    uint32_t next = (s_arm_head + 1u) % OSAL_ARM_RING_SLOTS;
    uint32_t ok = 0;
    if (next != s_arm_tail) {
        s_arm_ring[s_arm_head].h = h;
        s_arm_ring[s_arm_head].us = us;
        s_arm_ring[s_arm_head].repeat = repeat;
        s_arm_head = next;
        ok = 1;
    }
    osal_xlock_unlock(&s_arm_lock);
    return ok;
}

/* Pop one request into out (12 bytes: h, us, repeat); 0 when empty. */
uint32_t llgo_osal_timer_arm_pop(void *out) {
    if (!s_arm_lock_init) {
        return 0;
    }
    osal_xlock_lock(&s_arm_lock);
    uint32_t ok = 0;
    if (s_arm_tail != s_arm_head) {
        osal_arm_req_t *r = (osal_arm_req_t *)out;
        *r = s_arm_ring[s_arm_tail];
        s_arm_tail = (s_arm_tail + 1u) % OSAL_ARM_RING_SLOTS;
        ok = 1;
    }
    osal_xlock_unlock(&s_arm_lock);
    return ok;
}
