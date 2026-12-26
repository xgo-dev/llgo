/* wifi_osi_funcs_t (OS adapter v0x9) for the S31 blob on the llgo fiber
 * runtime.
 *
 * The table matches idfparts/include/esp_wifi/esp_private/wifi_os_adapter.h
 * from the pinned blob build (espressif/idf:latest, IDF ad20ded62a2, see
 * idfparts/MANIFEST.md); the S31 #if blocks resolve as: no phy_common_clock
 * (ESP32/S2 only), has slowclk_cal_get, has the S31 regdma/sleep-retention
 * and coex_configure_preemption_end_cb blocks, has wifi_disable_ac_ax
 * (CONFIG_SOC_WIFI_HE_SUPPORT=1).
 *
 * Entry mapping rules (espradio's osi.c is the reference for the pitfalls):
 *
 *   - blocking primitives (sem/mutex/queue/event-group/task-delay/timer)
 *     point at Go exports: they park the calling goroutine on fiber-runtime
 *     primitives and preserve the goroutine-identity variable across the
 *     park (the package comment in osal.go).
 *   - everything reachable from the MAC/BB ISRs stays in C: int masking,
 *     _is_from_isr, _queue_send_from_isr, _task_yield_from_isr. ISRs never
 *     touch the Go scheduler; see _wrap/osal_intr.c for the trap machinery.
 *   - memory entries are newlib allocator passthroughs - the blob also
 *     calls malloc/free directly (outside the table), so one allocator
 *     serves both worlds and pointers may cross in either direction.
 *   - coex/sleep-retention/NVS entries are stubs: no BT coexistence, no
 *     modem power management, and PHY calibration is not persisted (P1).
 *     Their stub return values follow the IDF adapter's CONFIG=n branches
 *     (verified in esp32s31/esp_adapter.c of the pinned IDF).
 *
 * ISR staging rings: _queue_send_from_isr may run on the MAC ISR (pp_post
 * -> xphyQueue). It stages the item into a C-owned lock-free ring (one per
 * queue) and the task-side _queue_recv drains it before each park, which is
 * how an ISR-posted item wakes a parked goroutine without any scheduler
 * access from interrupt context (espradio solves this with the same shape:
 * wifi_isr.go's lock-free ring plus drain-on-entry).
 */

#include <stdarg.h>
#include <stdbool.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <malloc.h>
#include <unistd.h>

#include "esp_private/wifi_os_adapter.h"

/* Allocation accounting (forward decls; defined near the memory section). */
extern volatile uint32_t llgo_osal_alloc_count;
extern volatile uint32_t llgo_osal_alloc_fail;
extern volatile uint32_t llgo_osal_alloc_max;
extern volatile uint32_t llgo_osal_alloc_bytes;
void *osal_counted_malloc_r(void *reent, size_t size);
#include "esp_phy_init.h"   /* esp_phy_init_data_t, esp_phy_calibration_data_t */
#include "phy_init_data.h"  /* phy_init_data default table (phy_init_data.c) */

/* ---- Go exports referenced by the table (exported.go) ---- */

extern bool llgo_osal_env_is_chip(void);

extern void *llgo_osal_semphr_create(uint32_t max, uint32_t init);
extern void llgo_osal_semphr_delete(void *sem);
extern int32_t llgo_osal_semphr_take(void *sem, uint32_t tick);
extern void *llgo_osal_mutex_create(void);
extern void *llgo_osal_recursive_mutex_create(void);
extern void llgo_osal_mutex_delete(void *m);
extern void *llgo_osal_queue_create(uint32_t len, uint32_t item_size);
extern void llgo_osal_queue_delete(void *q);
extern void *llgo_osal_event_group_create(void);
extern void llgo_osal_event_group_delete(void *e);
extern uint32_t llgo_osal_event_group_clear_bits(void *e, uint32_t bits);
extern int32_t llgo_osal_task_get_max_priority(void);
extern int32_t llgo_osal_semphr_give(void *sem);
extern void *llgo_osal_wifi_thread_semphr_get(void);
extern int32_t llgo_osal_mutex_lock(void *m, uint32_t tick);
extern int32_t llgo_osal_mutex_unlock(void *m);
extern int32_t llgo_osal_queue_send(void *q, void *item, uint32_t tick);
extern int32_t llgo_osal_queue_send_to_back(void *q, void *item, uint32_t tick);
extern int32_t llgo_osal_queue_send_to_front(void *q, void *item, uint32_t tick);
extern int32_t llgo_osal_queue_recv(void *q, void *item, uint32_t tick);
extern uint32_t llgo_osal_queue_msg_waiting(void *q);
extern uint32_t llgo_osal_event_group_set_bits(void *e, uint32_t bits);
extern uint32_t llgo_osal_event_group_wait_bits(void *e, uint32_t bits, int32_t clear, int32_t all, uint32_t tick);
extern int32_t llgo_osal_task_create_pinned_to_core(void *fn, const char *name, uint32_t stack, void *param, uint32_t prio, void *handle_out, uint32_t core);
extern int32_t llgo_osal_task_create(void *fn, const char *name, uint32_t stack, void *param, uint32_t prio, void *handle_out);
extern void llgo_osal_task_delete(void *h);
extern void llgo_osal_task_delay(uint32_t tick);
extern int32_t llgo_osal_task_ms_to_tick(uint32_t ms);
extern void *llgo_osal_task_get_current_task(void);
extern int32_t llgo_osal_event_post(const char *base, int32_t id, void *data, size_t size, uint32_t tick);
extern void llgo_osal_timer_arm(void *t, uint32_t ms, int32_t repeat);
extern void llgo_osal_timer_arm_us(void *t, uint32_t us, int32_t repeat);

/* The OSI mutex entries carry no tick parameter (IDF adapters take the
 * mutex without timeout); the Go exports keep the tick shape for queue-recv
 * parity, normalized through these shims. */
static int32_t osal_mutex_lock_c(void *m) {
    return llgo_osal_mutex_lock(m, OSI_FUNCS_TIME_BLOCKING);
}
static int32_t osal_mutex_unlock_c(void *m) {
    return llgo_osal_mutex_unlock(m);
}

/* bool is a 1-byte ABI type; the Go side reads a full word, so normalize
 * through these shims instead of casting the table entry. */
static void osal_timer_arm_c(void *t, uint32_t ms, bool repeat) {
    llgo_osal_timer_arm(t, ms, repeat ? 1 : 0);
}
static void osal_timer_arm_us_c(void *t, uint32_t us, bool repeat) {
    llgo_osal_timer_arm_us(t, us, repeat ? 1 : 0);
}
extern void llgo_osal_timer_disarm(void *t);
extern void llgo_osal_timer_setfn(void *t, void *fn, void *arg);
extern void llgo_osal_timer_done(void *t);
extern void llgo_osal_crit_enter(void);
extern void llgo_osal_crit_exit(void);

/* ---- interrupt machinery (osal_intr.c) ---- */

extern int32_t llgo_osal_is_from_isr_context(void); /* the Go export's C ABI */
extern void llgo_osal_set_intr(int32_t cpu, uint32_t source, uint32_t num, int32_t prio);
extern void llgo_osal_clear_intr(uint32_t source, uint32_t num);
extern void llgo_osal_set_isr(int32_t n, void *f, void *arg);
extern void llgo_osal_ints_on(uint32_t mask);
extern void llgo_osal_ints_off(uint32_t mask);
extern uint32_t llgo_osal_wifi_int_disable(void *mux);
extern void llgo_osal_wifi_int_restore(void *mux, uint32_t prev);
extern void *llgo_osal_spin_lock_create(void);
extern void llgo_osal_spin_lock_delete(void *lock);
extern void llgo_osal_task_yield_from_isr(void);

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
        uint32_t hart;
        __asm__ volatile("csrr %0, mhartid" : "=r"(hart) :: "memory");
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

/* ---- queue create/delete: Go registry + C ring, both keyed by the handle ---- */


/* _wifi_create_queue contract (pinned IDF esp32s31/esp_adapter.c:
 * wifi_create_queue): the return value is a wifi_static_queue_t* - the blob
 * dereferences it (pp_create_task reads the handle at offset 0 and publishes
 * it to the ROM xphyQueue slot), so this cannot be an opaque integer like
 * the plain _os_queue_create handles. The wrapper carries our opaque queue
 * id in the handle field and no storage (our Go queue owns its buffer). */
typedef struct {
    uintptr_t handle; /* our opaque queue id, at the offset the blob reads */
    void *storage;    /* FreeRTOS static-storage slot; unused here */
} osal_wifi_queue_t;

static void *osal_arena_malloc(size_t req);
static void osal_arena_free(void *ptr);
static void *osal_sram_malloc(size_t req);

void *llgo_osal_wifi_create_queue(int queue_len, int item_size) {
    uintptr_t h = (uintptr_t)llgo_osal_queue_create((uint32_t)queue_len, (uint32_t)item_size);
    uint32_t raw = (uint32_t)(h & 0x0FFFFFFFu);
    if (raw == 0 || raw > OSAL_ISR_RING_MAX) {
        return 0;
    }
    /* The blob-created queues (xphyQueue among them) need a real ring:
     * a struct without cap/stride makes every slot alias the same bytes
     * and % cap divide by zero. Same eager ring as the Go queue path. */
    llgo_osal_q_create_ring(raw, (uint32_t)queue_len, (uint32_t)item_size);
    osal_wifi_queue_t *w = osal_arena_malloc(sizeof(osal_wifi_queue_t));
    if (w == 0) {
        return 0;
    }
    w->handle = h;
    w->storage = 0;
    return w;
}

void llgo_osal_wifi_delete_queue(void *q) {
    osal_wifi_queue_t *w = (osal_wifi_queue_t *)q;
    if (w == 0) {
        return;
    }
    uintptr_t h = w->handle;
    uint32_t raw = (uint32_t)(h & 0x0FFFFFFFu); /* drop the queue tag */
    if (raw >= 1 && raw <= OSAL_ISR_RING_MAX) {
        osal_arena_free(s_isr_rings[raw - 1]);
        s_isr_rings[raw - 1] = 0;
    }
    llgo_osal_queue_delete((void *)h);
    osal_arena_free(w);
}

/* ---- queue_recv with ISR-ring drain (Go owns the park; this is the C
 * wrapper the table points at) ---- */

void rxpol_sample(void);

/* per-signal consumption histogram over the xphyQueue stream: keyed by
 * the item's first word (the pp sig). The pp task's recv should show the
 * same signals pp_post increments; a signal the pp task never consumes
 * (sig6 = the scan-frame posts) pins the break. */
volatile uint32_t s_sig_hist[20];
volatile uint32_t s_sig_other;
int32_t llgo_osal_queue_recv_wrap(void *q, void *item, uint32_t tick) {
    rxpol_sample();
    int32_t got = 0;
    /* Drain staged ISR items first so an ISR post wakes the parked recv on
     * its next bounded-park tick. */
    if (llgo_osal_isr_ring_get((uintptr_t)q, item)) {
        got = 1;
    } else if (llgo_osal_queue_recv(q, item, tick)) {
        got = 1;
    }
    if (got && (uintptr_t)q == *(volatile uint32_t *)(uintptr_t)0x2f07ff0cu) {
        uint32_t w = *(volatile uint32_t *)item;
        if (w < 20) {
            s_sig_hist[w]++;
        } else {
            s_sig_other++;
        }
    }
    return got;
}
int32_t llgo_osal_sig_hist_dump(void) {
    extern int ets_printf(const char *, ...);
    ets_printf("[sigh] 0..7=%u %u %u %u %u %u %u %u 8..15=%u %u %u %u %u %u %u %u other=%u\n",
               (unsigned)s_sig_hist[0], (unsigned)s_sig_hist[1],
               (unsigned)s_sig_hist[2], (unsigned)s_sig_hist[3],
               (unsigned)s_sig_hist[4], (unsigned)s_sig_hist[5],
               (unsigned)s_sig_hist[6], (unsigned)s_sig_hist[7],
               (unsigned)s_sig_hist[8], (unsigned)s_sig_hist[9],
               (unsigned)s_sig_hist[10], (unsigned)s_sig_hist[11],
               (unsigned)s_sig_hist[12], (unsigned)s_sig_hist[13],
               (unsigned)s_sig_hist[14], (unsigned)s_sig_hist[15],
               (unsigned)s_sig_other);
    return 0;
}


/* ---- blob-facing helpers ---- */

/* ---- ROM newlib syscall table ----
 * The ESP32-S31 ROM's newlib entries are table-jump stubs: they load
 * `syscall_table_ptr` (ROM BSS at 0x2f07ffc8, zero-initialized here - the
 * emu's ROM model does not run the ROM's own init) and jump through a slot
 * (observed: __getreent slot 0, _malloc_r slot 4, _printf_float slot 0x88,
 * __sinit slot 0x94). Any call reaching such a stub with the pointer still
 * NULL faults on the slot dereference. This device has strong newlib
 * implementations of everything the ROM table routes to, so install a
 * static table that pins every slot used by ROM entries to a safe target:
 * the known slots to the matching strong symbols, everything else to a
 * logging abort stub. */
extern void **syscall_table_ptr;

/* The strong device-libc implementations the table routes to. malloc.h /
 * stdlib.h (included above) already carry the _r allocator prototypes;
 * reent/stdio prototypes come from the same headers, so only the entries
 * without a usable declaration are spelled out here. */
extern struct _reent *__getreent(void);
extern int _fstat_r(struct _reent *, int, void *);
extern void *_sbrk_r(struct _reent *, int);
/* Internal newlib stdio initializer - no public header declares it. */
extern void __sinit(struct _reent *);

/* Newlib stdio retarget locks (syscall table slots 0x74/0x84). The ROM stdio
 * paths (the blob's direct printf calls land there) take and release these
 * around every FILE operation. Single-hart cooperative fibers never observe
 * concurrent stdio, and no OSAL entry yields inside a stdio call, so no-op
 * bodies are sufficient for P1. */
static void osal_lock_noop(void) {}

/* Single reent for every caller: the ROM stdio path resolves per-thread
 * reentrancy through this slot, and blob-task contexts (the wifi/pp task
 * goroutines) have no newlib thread registration - the default
 * __getreent then hands back a struct whose _stdout was never sinit-ed and
 * fwrite faults. All cooperative fibers share one console, so handing the
 * global impure reent to everyone is exactly right here. */
extern struct _reent *_impure_ptr;
static struct _reent *osal_global_getreent(void) { return _impure_ptr; }

static void *s_rom_syscall_table[42]; /* covers slot 0x98 and a little more */

/* Slot-catch-all: called when a ROM stub jumps through a slot we did not
 * route deliberately. The slot-jump stubs tail into the table entry, so the
 * return address is the ROM stub itself - print it so a new ROM caller shows
 * up as an identifiable address instead of a bare fault. Manual hex (no
 * newlib stdio in this path). */
static void osal_print_hex(uintptr_t v) {
    char buf[11];
    buf[0] = '0';
    buf[1] = 'x';
    for (int i = 9; i >= 2; i--) {
        unsigned d = (unsigned)(v & 0xfu);
        buf[i] = d < 10 ? ('0' + d) : ('a' + d - 10);
        v >>= 4;
    }
    buf[10] = '\n';
    write(1, buf, sizeof(buf));
}

static void *llgo_osal_rom_slot_miss(void) {
    static const char msg[] = "osal: ROM syscall slot miss, stub=";
    uintptr_t ra;
    __asm__ volatile ("mv %0, ra" : "=r"(ra));
    write(1, msg, sizeof(msg) - 1);
    osal_print_hex(ra);
    return 0;
}

static void *osal_arena_sbrk_r(struct _reent *reent, ptrdiff_t incr);
void __wrap__free_r(struct _reent *reent, void *ptr);
void *__wrap__realloc_r(struct _reent *reent, void *ptr, size_t size);

void llgo_osal_gc_world_suspend(void);
void llgo_osal_gc_world_resume(void);

void llgo_osal_boot_install(void) {
    /* NOTE: the earlier PMS-widen + BSS-clear here was based on a
     * misaligned disassembly phantom (an "interface-enable array at
     * 0x2f850000" that never existed - the working IDF control faults on
     * reads to that address too, and lmac.o has no reference to it). The
     * phantom sweep LOCKUPed every boot with store faults; keep it out.
     * lmacTxFrame's real gate is P[0] bit16 where P = *(ic+52). */
    static const char ok[] = "osal: syscall table installed\n";
    for (unsigned i = 0; i < 42; i++) {
        s_rom_syscall_table[i] = (void *)llgo_osal_rom_slot_miss;
    }
    /* Slot offsets read off the ROM stub disassembly (each stub loads
     * syscall_table_ptr then jumps through its slot); routed to the matching
     * strong device-libc implementations so a stray ROM newlib call behaves
     * instead of faulting. Unrouted slots (assert helper, _printf_float,
     * _cleanup_r) stay on the logging catch-all so their callers show up as
     * text. */
    s_rom_syscall_table[0] = (void *)osal_global_getreent; /* 0x00 */
    s_rom_syscall_table[1] = (void *)osal_counted_malloc_r; /* malloc  0x04 */
    /* The device-libc archive members that used to provide strong
     * _free_r/_realloc_r are not linked into the BT build, so these names
     * resolve to the ROM stubs themselves - pointing the slots at them made
     * every reentrant free/realloc recurse until the stack died in a ROM
     * ebreak. Route them onto the blob arena instead. */
    s_rom_syscall_table[2] = (void *)__wrap__free_r;    /* _free_r    0x08 */
    s_rom_syscall_table[3] = (void *)__wrap__realloc_r; /* _realloc_r 0x0c */
    s_rom_syscall_table[5] = (void *)abort;        /* abort           0x14 */
    s_rom_syscall_table[14] = (void *)_fstat_r;    /* _fstat_r        0x38 */
    s_rom_syscall_table[15] = (void *)osal_arena_sbrk_r;   /* _sbrk_r    0x3c */
    s_rom_syscall_table[29] = (void *)osal_lock_noop; /* acquire_recursive 0x74 */
    s_rom_syscall_table[33] = (void *)osal_lock_noop; /* release_recursive 0x84 */
    s_rom_syscall_table[37] = (void *)__sinit;     /* __sinit         0x94 */
    syscall_table_ptr = s_rom_syscall_table;
    /* The ROM code was built hard-float: even non-FP library entries carry
     * fsw/flw prologue saves (ROM setjmp does), and the boot state leaves
     * mstatus.FS off, so any of those executing traps illegal-instruction.
     * This core has an FPU - turn it on (FS = Initial, bits 14:13 = 01). */
    __asm__ volatile("csrs mstatus, %0" :: "r"(1u << 14) : "memory");
    /* Bring the PSRAM chip up before any constructor after this one
     * allocates: the malloc hooks route into the blob arena, and the arena
     * lives in the linker's .psram_bss window - a store into it before the
     * MSPI/PHY sequence has run faults on real silicon (the emulator's flat
     * memory never surfaced this). The entry is the lazy bring-up the Go
     * side also uses (bluedroid EnsureBoot's eager psramHeapStartEarly),
     * so this only moves the first call earlier; every later call is a
     * no-op. */
    {
        extern uintptr_t llgo_psram_heap_start(void);
        llgo_psram_heap_start();
    }
    write(1, ok, sizeof(ok) - 1);
}

void llgo_osal_install_alloc_hooks(void);

/* Run from crt0's __libc_init_array (the same hook the device file uses for
 * its WDT/trap setup) - before main and before Go package inits, i.e. before
 * anything can reach a ROM newlib entry. */
__attribute__((constructor)) static void osal_boot_early(void) {
    llgo_osal_install_alloc_hooks();
    static const char hi[] = "osal: constructor\n";
    write(1, hi, sizeof(hi) - 1);
    llgo_osal_boot_install();
}

/* Goroutine trampoline for _task_create: enter a library task body through
 * its raw C function pointer (espradio's espradio_run_task shape; the Go
 * trampoline calls this from its goroutine). */
void llgo_osal_run_task(void (*fn)(void *), void *arg) {
    fn(arg);
}

/* ets_timer callback entry: void (*)(void *). Records which timer
 * callback the OSAL fires, so the periodic dump shows whether the schm
 * period timer walks through our timerService. */
volatile uint32_t llgo_osal_sp_min = 0xffffffffu;
volatile uint32_t llgo_osal_sp_base;
uint32_t llgo_osal_sp_now(void) {
    uint32_t v;
    __asm__ volatile("mv %0, sp" : "=r"(v));
    return v;
}
void llgo_osal_sp_note(void) {
    uint32_t v = llgo_osal_sp_now();
    if (v < llgo_osal_sp_min) {
        llgo_osal_sp_min = v;
    }
}

extern int32_t llgo_osal_cur_task_id(void);
void llgo_osal_call_void_ptrptr(void (*fn)(void *), void *arg) {
    extern void llgo_osal_schm_rec_pub(uint8_t tag, uint32_t a0, uint32_t a1, int32_t ret);
    llgo_osal_schm_rec_pub(4, (uint32_t)(uintptr_t)fn,
                           (uint32_t)(uintptr_t)arg,
                           llgo_osal_cur_task_id());
    fn(arg);
}

/* esp_event handler entry: void (*)(void *arg, esp_event_base_t base,
 * int32_t id, void *data). */
void llgo_osal_call_event_handler(void *fn, void *arg, const char *base, int32_t id, void *data) {
    ((void (*)(void *, const char *, int32_t, void *))fn)(arg, base, id, data);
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

/* Library debug printfs (lib_printf.c equivalents): straight console
 * passthrough - the wlog level filtering is the blob's own business. */
/* One shared body: vsnprintf into a stack buffer, one write. */
#include <unistd.h>
uint32_t llgo_osal_log_timestamp(void);
static int osal_lib_printf(const char *format, va_list args) {
    char buf[256];
    int n = vsnprintf(buf, sizeof(buf), format, args);
    if (n > 0) {
        if ((size_t)n >= sizeof(buf)) {
            n = (int)sizeof(buf) - 1;
        }
        /* [S31-BT-P2 probe - NOT for commit] the lib logs went to stdout
         * (USB-Serial-JTAG console, no visible reader on this board) - phy
         * calibration errors were silently lost. Bridge them to the ROM
         * UART so they land on the diagnostic port. */
        extern int ets_printf(const char *, ...);
        buf[n] = '\0';
        ets_printf("%s", buf);
    }
    return n;
}

int pp_printf(const char *format, ...) {
    va_list args;
    va_start(args, format);
    int n = osal_lib_printf(format, args);
    va_end(args);
    return n;
}

int net80211_printf(const char *format, ...) {
    va_list args;
    va_start(args, format);
    int n = osal_lib_printf(format, args);
    va_end(args);
    return n;
}

int sc_printf(const char *format, ...) {
    va_list args;
    va_start(args, format);
    int n = osal_lib_printf(format, args);
    va_end(args);
    return n;
}

int mesh_printf(const char *format, ...) {
    va_list args;
    va_start(args, format);
    int n = osal_lib_printf(format, args);
    va_end(args);
    return n;
}

/* phy_printf: libphy's logging entry (referenced by register_chipv7_phy and
 * friends once the PHY calibration member joins the link). */
int phy_printf(const char *format, ...) {
    va_list args;
    va_start(args, format);
    int n = osal_lib_printf(format, args);
    va_end(args);
    return n;
}

/* coexist_printf: libcoexist's logging entry. */
int coexist_printf(const char *format, ...) {
    va_list args;
    va_start(args, format);
    int n = osal_lib_printf(format, args);
    va_end(args);
    return n;
}

/* rtc_clk_xtal_freq_get: the hal clock query register_chipv7_phy needs.
 * Routes to the ROM's ets_clk_get_xtal_freq, which reads the real clock
 * config (the emu models those registers). */
extern unsigned int ets_clk_get_xtal_freq(void);
unsigned int rtc_clk_xtal_freq_get(void) {
    unsigned int f = ets_clk_get_xtal_freq();
    if (f >= 1000000u) f /= 1000000u;
    return f ? f : 40u;
}

/* ---- log ---- */

/* Library debug printfs, redirected to the llgo console. Everything stays
 * in C: Go exports cannot be variadic, and the output rides the device's
 * retargeted write() (fd 1) rather than stdio FILE* machinery, whose
 * defining newlib member is not pulled into this link (stdout stays weakly
 * undefined; printf would dereference it).
 */
#include <unistd.h>

static void osal_console_line(const char *tag, const char *body, unsigned ts) {
    char buf[288];
    int n = snprintf(buf, sizeof(buf), "[%u][%s] %s\n", ts, tag ? tag : "?", body);
    if (n > 0) {
        if ((size_t)n >= sizeof(buf)) {
            n = (int)sizeof(buf) - 1;
        }
        write(1, buf, (size_t)n);
    }
}

void llgo_osal_log_write(unsigned int level, const char *tag, const char *format, ...) {
    char buf[256];
    va_list args;
    va_start(args, format);
    vsnprintf(buf, sizeof(buf), format, args);
    va_end(args);
    rxpol_sample();
    osal_console_line(tag, buf, (unsigned)llgo_osal_log_timestamp());
}

void llgo_osal_log_writev(unsigned int level, const char *tag, const char *format, va_list args) {
    char buf[256];
    va_list copy;
    va_copy(copy, args);
    vsnprintf(buf, sizeof(buf), format, copy);
    va_end(copy);
    osal_console_line(tag, buf, (unsigned)llgo_osal_log_timestamp());
}

/* Stub observability: one console line per distinct stub name, then silent
 * counters, so bring-up sees which unimplemented paths the blob touches
 * without flooding the log.
 */
void llgo_osal_note_stub(const char *what) {
    static const char *s_seen[16];
    static int s_count[16];
    static int s_n;
    char buf[64];
    for (int i = 0; i < s_n; i++) {
        if (s_seen[i] == what) {
            s_count[i]++;
            if (s_count[i] == 100 || s_count[i] == 10000) {
                snprintf(buf, sizeof(buf), "[osal-stub] %s x%d\n", what, s_count[i]);
                write(1, buf, strlen(buf));
            }
            return;
        }
    }
    if (s_n < 16) {
        s_seen[s_n] = what;
        s_count[s_n] = 1;
        s_n++;
    }
    snprintf(buf, sizeof(buf), "[osal-stub] %s\n", what);
    write(1, buf, strlen(buf));
}

uint32_t llgo_osal_log_timestamp(void) {
    extern int64_t llgo_osal_esp_timer_get_time(void);
    return (uint32_t)(llgo_osal_esp_timer_get_time() / 1000);
}

/* ---- memory: newlib passthroughs ---- */

/* Allocation accounting: the blob stores allocation results into g_ic
 * fields during init, so a NULL from the allocator later faults in scan.
 * Two plain counters plus the largest request make that visible without a
 * breakpoint: alloc_fail should stay 0. */
volatile uint32_t llgo_osal_alloc_count;
volatile uint32_t llgo_osal_alloc_bytes;

/* Counts every ROM-side allocation (slot 0x04) - the blob's only malloc
 * path, since it has no direct newlib calls. A NULL result here ends up
 * stored into g_ic fields and faults later in scan. */
void *osal_counted_malloc_r(void *reent, size_t size) {
    (void)reent;
    void *p = malloc(size);
    llgo_osal_alloc_count++;
    llgo_osal_alloc_bytes += (uint32_t)size;
    if ((uint32_t)size > llgo_osal_alloc_max) llgo_osal_alloc_max = (uint32_t)size;
    if (p == 0) llgo_osal_alloc_fail++;
    return p;
}

volatile uint32_t llgo_osal_alloc_fail;
volatile uint32_t llgo_osal_alloc_max;

/* ---- Non-GC boundary-tag arena for S31 radio/BT/coex C blobs ----
 *
 * LLGO baremetal's malloc() is backed by Go's conservative GC heap. WiFi,
 * coexist, PHY, and BT blobs store heap pointers in ROM fixed RAM slots
 * (0x2f07ff30..0x2f07ffff) and hardware DMA descriptors that Go's GC cannot
 * scan, causing live tables (such as coexist_funcs at 0x2f07ff9c) to be
 * reclaimed and zeroed mid-session. Serve all OSAL C allocations from a
 * static .bss arena invisible to the Go GC.
 */
/* the v6.1.1 element/transport pools (evt/evtq/co/sem/mutex + the HCI
 * buffer pools) all ride this arena - the 96K original starved them. 160K
 * is the coordinated SRAM budget: the gate-era peak measured 148K, the
 * A2DP source adds its media-task/AVDTP allocations on top, and the Go
 * heap segment (which must stay in SRAM for the BT session) lives between
 * the arena's end and the stack floor - a2dpsrc.ArenaStats() streams the
 * live usage so starvation (compressed assert 711) is evidence-backed and
 * the size can be revisited with real numbers. */
#define OSAL_ARENA_SIZE   (512 * 1024)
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

static uint8_t s_osal_arena[OSAL_ARENA_SIZE]
    __attribute__((section(".psram_bss"), aligned(8)));
static uint8_t *s_osal_arena_end;
static uint8_t *s_osal_free_list;
static size_t s_osal_arena_used;
static int s_osal_arena_ready;

/* mstatus-IE masking alone is per-hart: the CPU1 blob thread allocates
 * from the same list in true parallel. Order the two harts with a
 * hardware amoswap spinlock taken under the local mask (the mask also
 * keeps a same-hart interrupt handler from spinning against the
 * interrupted holder). */
static volatile unsigned int osal_arena_core_lock;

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

static void osal_arena_ensure_init(void) {
    if (s_osal_arena_ready) return;
    size_t sz = OSAL_ARENA_SIZE & ~(OSAL_ARENA_ALIGN - 1u);
    s_osal_arena_end = s_osal_arena + sz;
    OSAL_BLK_HDR_OF(s_osal_arena) = sz;
    OSAL_BLK_FTR_OF(s_osal_arena) = sz;
    OSAL_FREE_NEXT(s_osal_arena) = NULL;
    s_osal_free_list = s_osal_arena;
    s_osal_arena_used = 0;
    s_osal_arena_ready = 1;
}

static void osal_fl_remove(uint8_t *target) {
    uint8_t **pp = &s_osal_free_list;
    while (*pp) {
        if (*pp == target) {
            *pp = OSAL_FREE_NEXT(target);
            return;
        }
        pp = &OSAL_FREE_NEXT(*pp);
    }
}

static void *osal_arena_malloc(size_t req) {
    if (req == 0) req = 1;
    size_t aligned = (req + OSAL_ARENA_ALIGN - 1u) & ~(OSAL_ARENA_ALIGN - 1u);
    size_t need = aligned + OSAL_BLK_OVERHEAD;
    if (need < OSAL_BLK_MIN) need = OSAL_BLK_MIN;

    uint32_t irq = osal_arena_irq_lock();
    osal_arena_ensure_init();

    uint8_t **pp = &s_osal_free_list;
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
                OSAL_FREE_NEXT(split) = s_osal_free_list;
                s_osal_free_list = split;
                s_osal_arena_used += need;
            } else {
                OSAL_BLK_HDR_OF(blk) = bsz | OSAL_ALLOC_BIT;
                OSAL_BLK_FTR_OF(blk) = bsz | OSAL_ALLOC_BIT;
                s_osal_arena_used += bsz;
            }
            osal_arena_irq_unlock(irq);
            return OSAL_BLK_PAYLOAD(blk);
        }
        pp = &OSAL_FREE_NEXT(blk);
    }
    osal_arena_irq_unlock(irq);
    return NULL;
}

extern volatile uint32_t llgo_osal_1004_frees;
static void osal_arena_free(void *ptr) {
    if (!ptr) return;
    uint8_t *p = (uint8_t *)ptr;
    if (p < s_osal_arena || p >= s_osal_arena + OSAL_ARENA_SIZE) {
        free(ptr);
        return;
    }
    uint32_t irq = osal_arena_irq_lock();
    uint8_t *blk = OSAL_PAYLOAD_BLK(p);
    if (!OSAL_BLK_IS_ALLOC(blk)) {
        osal_arena_irq_unlock(irq);
        return;
    }
    size_t bsz = OSAL_BLK_SIZE(blk);
    if (bsz >= 1004u && bsz <= 1032u) llgo_osal_1004_frees++;
    s_osal_arena_used -= bsz;
    OSAL_BLK_HDR_OF(blk) = bsz;
    OSAL_BLK_FTR_OF(blk) = bsz;

    uint8_t *next = blk + bsz;
    if (next < s_osal_arena_end && !OSAL_BLK_IS_ALLOC(next)) {
        osal_fl_remove(next);
        bsz += OSAL_BLK_SIZE(next);
        OSAL_BLK_HDR_OF(blk) = bsz;
        OSAL_BLK_FTR_OF(blk) = bsz;
    }
    if (blk > s_osal_arena) {
        size_t prev_ftr = *(size_t *)(blk - OSAL_BLK_FTR);
        if (!(prev_ftr & OSAL_ALLOC_BIT)) {
            size_t prev_sz = prev_ftr & ~OSAL_ALLOC_BIT;
            uint8_t *prev = blk - prev_sz;
            osal_fl_remove(prev);
            bsz += prev_sz;
            blk = prev;
            OSAL_BLK_HDR_OF(blk) = bsz;
            OSAL_BLK_FTR_OF(blk) = bsz;
        }
    }
    OSAL_FREE_NEXT(blk) = s_osal_free_list;
    s_osal_free_list = blk;
    osal_arena_irq_unlock(irq);
}

static void *osal_arena_calloc(size_t n, size_t size) {
    size_t total = n * size;
    void *p = osal_arena_malloc(total);
    if (p) memset(p, 0, total);
    return p;
}

static void *osal_arena_realloc(void *ptr, size_t size) {
    if (!ptr) return osal_arena_malloc(size);
    if (size == 0) {
        osal_arena_free(ptr);
        return NULL;
    }
    uint8_t *p = (uint8_t *)ptr;
    if (p < s_osal_arena || p >= s_osal_arena + OSAL_ARENA_SIZE) {
        return realloc(ptr, size);
    }
    uint8_t *blk = OSAL_PAYLOAD_BLK(p);
    size_t old_payload = OSAL_BLK_SIZE(blk) - OSAL_BLK_OVERHEAD;
    if (old_payload >= size) return ptr;
    void *np = osal_arena_malloc(size);
    if (!np) return NULL;
    memcpy(np, ptr, old_payload);
    osal_arena_free(ptr);
    return np;
}

/* ---- wifi SRAM data-path pool (bump-only) ----
 *
 * The WiFi MAC DMA engine only reaches HP SRAM, not PSRAM: IDF allocates
 * every radio-owned buffer with MALLOC_CAP_INTERNAL, and the alloc/mi ring
 * dumps proved all 48 radio requests landed in the .psram_bss arena at
 * 0x50f0xxxx - the RX DMA write targets and TX DMA read sources were
 * unreachable, which is the running explanation for the silent radio.
 *
 * A bump allocator, deliberately without a free list: the radio's buffer
 * set is long-lived (static RX pool, descriptor rings, wdev structure),
 * the only repeating allocation is the scan BSS table, and the earlier
 * free-list pool corrupted the coex scheduler callback table - every
 * coalescing/splitting code path is gone here. The ROM derives descriptor
 * buffers as ret-0x300, so _malloc_internal adds a 0x300 prefix and the
 * prefix space absorbs that convention. Freed pool pointers are ignored.
 * Plain .bss placement keeps the pool in the 0x2f000000 SRAM window. */
#define WIFI_SRAM_SIZE (64u * 1024u)
/* Two slot size classes so tiny objects cannot starve the 1 KiB class the
 * per-channel scan buffers need: 16 x 256 B for the small control
 * allocations, 8 x 1 KiB for the scan buffers themselves. Anything larger
 * goes to the bump region, which never reuses. */
#define WIFI_SRAM_SMALL_N 16
#define WIFI_SRAM_SMALL_SZ 256u
#define WIFI_SRAM_BIG_N 8
#define WIFI_SRAM_BIG_SZ 1024u
/* The wifi MAC DMA can only reach SRAM: the same pool in PSRAM boots
 * fine but the radio goes completely deaf (1.5 s promiscuous window on
 * the pinned channel = zero frames, vs a continuous beacon stream with
 * the pool in SRAM). So this stays in .bss, and the buffer counts in
 * espradio_s31_wifi_init are sized so RX/TX descriptors plus the scan
 * BSS table fit without the EXHAUSTED starvation that pinned them to
 * 6/4/6 in the first place. */
static uint8_t s_wifi_sram[WIFI_SRAM_SIZE] __attribute__((aligned(8)));
static uint32_t s_wifi_sram_off;
static uint8_t s_wifi_small[WIFI_SRAM_SMALL_N][WIFI_SRAM_SMALL_SZ]
    __attribute__((aligned(8)));
static uint8_t s_wifi_small_used[WIFI_SRAM_SMALL_N];
static uint8_t s_wifi_big[WIFI_SRAM_BIG_N][WIFI_SRAM_BIG_SZ]
    __attribute__((aligned(8)));
static uint8_t s_wifi_big_used[WIFI_SRAM_BIG_N];
static unsigned s_wifi_big_allocs;
static unsigned s_wifi_big_frees;
unsigned llgo_wifi_big_allocs(void) { return s_wifi_big_allocs; }
unsigned llgo_wifi_big_frees(void) { return s_wifi_big_frees; }

/* Bump-region watermark: everything allocated before the mark is
 * permanent (RX pool, descriptor rings, wdev structure), everything
 * after it is per-scan scratch the blob abandons without freeing.
 * The ladder resets to the mark before each round. */
uint32_t llgo_sram_pool_mark(void) {
    return s_wifi_sram_off;
}
void llgo_sram_pool_reset(uint32_t off) {
    if (off <= s_wifi_sram_off) {
        s_wifi_sram_off = off;
    }
}

extern int ets_printf(const char *, ...);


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
/* Bookkeeping only (the parked blocks stay in SRAM), so the table lives in
 * PSRAM: 16 size buckets filled up after connect and every later size (the
 * 242-byte TX ebs) then fell back to leaking in the bump pool. */
static struct {
    uint32_t size;
    uint32_t blocks[OSAL_REC_BUCKET_CAP];
    int top;
} s_rec_buckets[OSAL_REC_BUCKET_N] __attribute__((section(".psram_bss")));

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

volatile uint32_t llgo_osal_rec_hits;
volatile uint32_t llgo_osal_rec_recycled;

/* The scan BSS table allocates 1004-byte records through malloc_internal:
 * host-side parsed-beacon copies with no DMA involvement. With the wifi
 * RX/TX frames (which the MAC DMA can only reach in SRAM) sharing the
 * same 64 KiB pool, these records squeezed the pool into starvation -
 * records dropped, the scan returning zero BSS, and the whole connect
 * path with it. Route that one size to the PSRAM arena, which has half
 * a megabyte of headroom. */
volatile uint32_t llgo_osal_1004_allocs;
volatile uint32_t llgo_osal_1004_frees;

volatile uint32_t llgo_sz1848_req, llgo_sz1848_fail, llgo_sz1014_req, llgo_sz1014_fail;
/* Exact-size tally of bump-region allocations, printed when the pool runs
 * out: the ring dump shows only the last few calls, this shows which sizes
 * accumulated over the whole boot. */
#define SRAM_HIST_N 24
static struct { uint32_t size, count; } s_sram_hist[SRAM_HIST_N];
void llgo_sram_hist_reset(void) { memset(s_sram_hist, 0, sizeof(s_sram_hist)); }
static void sram_hist_note(uint32_t sz) {
    for (int i = 0; i < SRAM_HIST_N; i++) {
        if (s_sram_hist[i].size == sz) { s_sram_hist[i].count++; return; }
    }
    for (int i = 0; i < SRAM_HIST_N; i++) {
        if (s_sram_hist[i].size == 0) { s_sram_hist[i].size = sz; s_sram_hist[i].count = 1; return; }
    }
}
static void *osal_sram_malloc(size_t req) {
    if (req == 1848u) llgo_sz1848_req++;
    if (req == 1014u) llgo_sz1014_req++;
    if (req == 1004u) {
        void *ps = osal_arena_malloc(req);
        if (ps) {
            llgo_osal_1004_allocs++;
            return ps;
        }
    }
    if (req == 0) req = 1;
    if (req <= WIFI_SRAM_SMALL_SZ) {
        for (unsigned i = 0; i < WIFI_SRAM_SMALL_N; i++) {
            if (!s_wifi_small_used[i]) {
                s_wifi_small_used[i] = 1;
                return s_wifi_small[i];
            }
        }
    } else if (req <= WIFI_SRAM_BIG_SZ) {
        s_wifi_big_allocs++;
        for (unsigned i = 0; i < WIFI_SRAM_BIG_N; i++) {
            if (!s_wifi_big_used[i]) {
                s_wifi_big_used[i] = 1;
                return s_wifi_big[i];
            }
        }
        ets_printf("[sram] big slots full ra=%p\n", __builtin_return_address(0));
    }
    if (req <= 2048u) {
        void *hit = osal_rec_take((uint32_t)req);
        if (hit != 0) {
            llgo_osal_rec_hits++;
            return hit;
        }
    }
    size_t aligned = (req + OSAL_REC_GRAN - 1u) & ~(size_t)(OSAL_REC_GRAN - 1u);
    if ((size_t)s_wifi_sram_off + aligned > WIFI_SRAM_SIZE) {
        if (req == 1848u) llgo_sz1848_fail++;
        if (req == 1014u) llgo_sz1014_fail++;
        ets_printf("[sram] EXHAUSTED req=%u off=%u\n", (unsigned)req, s_wifi_sram_off);
        {
            extern volatile uint32_t llgo_osal_alloc_ring_n;
            extern volatile uint32_t llgo_osal_alloc_ring[64][3];
            static uint32_t ex_dumped;
            if (!ex_dumped) {
                ex_dumped = 1;
                uint32_t n = llgo_osal_alloc_ring_n;
                ets_printf("[sram] ring n=%u\n", (unsigned)n);
                for (uint32_t k = 0; k < 6u; k++) {
                    uint32_t idx = (n - 1u - k) % 64u;
                    ets_printf("[sram] ring -%u ra=%08x size=%u ptr=%08x\n",
                               (unsigned)k,
                               (unsigned)llgo_osal_alloc_ring[idx][0],
                               (unsigned)llgo_osal_alloc_ring[idx][1],
                               (unsigned)llgo_osal_alloc_ring[idx][2]);
                }
                {
                    extern int32_t llgo_wifi_txstate_dump(void);
                    llgo_wifi_txstate_dump();
                }
                {
                    extern volatile uint32_t llgo_osal_rec_hits, llgo_osal_rec_recycled;
                    ets_printf("[sram] rec hits=%u recycled=%u\n",
                               (unsigned)llgo_osal_rec_hits, (unsigned)llgo_osal_rec_recycled);
                    ets_printf("[sram] buckets:");
                    for (int i = 0; i < OSAL_REC_BUCKET_N; i++) {
                        if (s_rec_buckets[i].size)
                            ets_printf(" %u(top=%d)", (unsigned)s_rec_buckets[i].size, s_rec_buckets[i].top);
                    }
                    ets_printf("\n");
                }
                ets_printf("[sram] hist:");
                for (int i = 0; i < SRAM_HIST_N; i++) {
                    if (s_sram_hist[i].size) {
                        ets_printf(" %u=%u", (unsigned)s_sram_hist[i].size, (unsigned)s_sram_hist[i].count);
                    }
                }
                ets_printf("\n");
            }
        }
        return NULL;
    }
    void *p = &s_wifi_sram[s_wifi_sram_off];
    s_wifi_sram_off += (uint32_t)aligned;
    osal_rec_note((uint32_t)(uintptr_t)p, (uint32_t)req);
    sram_hist_note((uint32_t)req);
    return p;
}

static int osal_in_sram_pool(const void *p) {
    const uint8_t *q = (const uint8_t *)p;
    if (q >= &s_wifi_small[0][0] &&
        q < &s_wifi_small[0][0] + WIFI_SRAM_SMALL_N * WIFI_SRAM_SMALL_SZ) {
        return 1;
    }
    if (q >= &s_wifi_big[0][0] &&
        q < &s_wifi_big[0][0] + WIFI_SRAM_BIG_N * WIFI_SRAM_BIG_SZ) {
        return 1;
    }
    return q >= s_wifi_sram && q < s_wifi_sram + WIFI_SRAM_SIZE;
}

static void osal_sram_free_hint(void *p) {
    extern volatile uint32_t llgo_osal_free_hist[8];
    /* size lookup via the recycler's allocation ring: the bump pool does
     * not store sizes, so the ring note taken at malloc is the only map */
    uint32_t fsz = 0;
    for (uint32_t k = 0; k < OSAL_REC_RING_N; k++) {
        if (s_rec_ring[k].ptr == (uint32_t)(uintptr_t)p) {
            fsz = s_rec_ring[k].size;
            break;
        }
    }
    {
        int b = fsz <= 64 ? 0 : fsz <= 128 ? 1 : fsz <= 256 ? 2 : fsz <= 512 ? 3
              : fsz <= 1024 ? 4 : fsz <= 1536 ? 5 : fsz <= 2048 ? 6 : 7;
        llgo_osal_free_hist[b]++;
    }
    uint8_t *q = (uint8_t *)p;
    if (q >= &s_wifi_big[0][0] &&
        q < &s_wifi_big[0][0] + WIFI_SRAM_BIG_N * WIFI_SRAM_BIG_SZ) {
        unsigned idx = (unsigned)(q - &s_wifi_big[0][0]) / WIFI_SRAM_BIG_SZ;
        if (!s_wifi_big_used[idx]) {
            ets_printf("[sram] double-free big slot %u\n", idx);
        }
        s_wifi_big_used[idx] = 0;
        s_wifi_big_frees++;
        return;
    }
    if (q >= &s_wifi_small[0][0] &&
        q < &s_wifi_small[0][0] + WIFI_SRAM_SMALL_N * WIFI_SRAM_SMALL_SZ) {
        s_wifi_small_used[(unsigned)(q - &s_wifi_small[0][0]) / WIFI_SRAM_SMALL_SZ] = 0;
        return;
    }
    if (q >= &s_wifi_big[0][0] &&
        q < &s_wifi_big[0][0] + WIFI_SRAM_BIG_N * WIFI_SRAM_BIG_SZ) {
        s_wifi_big_used[(unsigned)(q - &s_wifi_big[0][0]) / WIFI_SRAM_BIG_SZ] = 0;
        return;
    }
    /* bump-region pointers: recycle through the exact-size buckets */
    if (osal_rec_free((uint32_t)(uintptr_t)q)) {
        llgo_osal_rec_recycled++;
    }
}

/* Free-size histogram (8 buckets: <=64, <=128, <=256, <=512, <=1024,
 * <=1536, <=2048, larger). The RX eb payload frees (if the blob ever
 * recycles them) land in the 1536 bucket; a flat zero histogram after a
 * scan proves the blob-side recycle call never happens. */
volatile uint32_t llgo_osal_free_hist[8];
void llgo_osal_free_hist_dump(void) {
    extern int ets_printf(const char *, ...);
    ets_printf("[freehist] <=64=%u <=128=%u <=256=%u <=512=%u <=1024=%u <=1536=%u <=2048=%u big=%u\n",
               (unsigned)llgo_osal_free_hist[0], (unsigned)llgo_osal_free_hist[1],
               (unsigned)llgo_osal_free_hist[2], (unsigned)llgo_osal_free_hist[3],
               (unsigned)llgo_osal_free_hist[4], (unsigned)llgo_osal_free_hist[5],
               (unsigned)llgo_osal_free_hist[6], (unsigned)llgo_osal_free_hist[7]);
}

static void *osal_sram_calloc(size_t n, size_t size) {
    size_t total = n * size;
    void *p = osal_sram_malloc(total);
    if (p) memset(p, 0, total);
    return p;
}

static void *osal_sram_realloc(void *ptr, size_t size) {
    /* No in-place growth: a fresh bump block with the old contents copied;
     * the old block is abandoned (the bump pool never reuses). */
    void *np = osal_sram_malloc(size);
    if (!np) return NULL;
    if (ptr && osal_in_sram_pool(ptr)) {
        uint8_t *blk = OSAL_PAYLOAD_BLK(ptr);
        size_t old_payload = OSAL_BLK_SIZE(blk) - OSAL_BLK_OVERHEAD;
        if (old_payload > size) old_payload = size;
        memcpy(np, ptr, old_payload);
    }
    return np;
}

/* ---- blob allocator bridge (GC malloc-hook targets) ----
 *
 * The tinygogc --wrap=malloc family routes every C allocation to the GC
 * heap. When that heap spills into PSRAM, blob-owned buffers (DMA
 * descriptors, buflink chains) become unreachable by the radio hardware and
 * every descriptor word reads back as garbage. The BT package installs the
 * hooks below at init, so blob-era C allocations land in the static SRAM
 * arena instead: DMA-reachable and invisible to the collector.
 * Foreign (non-arena) pointers - allocated before the hooks went live - are
 * released back to the collector through the unhooked entry points. */
static int osal_in_arena(const void *p) {
    return (const uint8_t *)p >= s_osal_arena &&
           (const uint8_t *)p < s_osal_arena + OSAL_ARENA_SIZE;
}

/* Task backing stacks: permanent-lifetime allocations, so they live in
 * the arena instead of the Go GC heap - the flash-target SRAM window
 * leaves the GC heap only the tail between bss end and the stack guard
 * (a few KB), and four host tasks double their requested depth, which
 * exhausted it at the fourth task creation (llgo panic p=0x2f059700).
 * Arena blocks are never freed, matching the library task lifecycle. */
extern void ets_delay_us(unsigned);
void *llgo_osal_task_stack_alloc(unsigned long size) {
    void *p = osal_arena_malloc((size_t)size);
    extern int ets_printf(const char *, ...);
    ets_printf("[ARN] stack req=%u p=%p\n", (unsigned)size, p);
    return p;
}

void *llgo_osal_blob_malloc(size_t size) {
    void *p = osal_arena_malloc(size);
    extern int ets_printf(const char *, ...);
    if (p == NULL) {
        ets_printf("[M] FAIL %u\n", (unsigned)size);
        ets_delay_us(3000);
    }
    return p;
}

void *llgo_osal_blob_calloc(size_t n, size_t size) {
    return osal_arena_calloc(n, size);
}

void *llgo_osal_blob_realloc(void *ptr, size_t size) {
    if (ptr != NULL && !osal_in_arena(ptr)) {
        extern void *llgo_gc_realloc_unhooked(void *ptr, size_t size);
        return llgo_gc_realloc_unhooked(ptr, size);
    }
    return osal_arena_realloc(ptr, size);
}

void llgo_osal_blob_free(void *ptr) {
    if (ptr != NULL && !osal_in_arena(ptr)) {
        extern void llgo_gc_free_unhooked(void *ptr);
        llgo_gc_free_unhooked(ptr);
        return;
    }
    osal_arena_free(ptr);
}

/* Walk the arena and hex-dump the first bytes of every allocated
 * 1004-ish block (the ROM scan BSS records) - shows whether the
 * records carry real SSIDs or empty shells. */
void llgo_osal_dump_1004(void) {
    uint8_t *b = s_osal_arena;
    int shown = 0;
    while (b < s_osal_arena_end && shown < 6) {
        size_t hdr = OSAL_BLK_HDR_OF(b);
        size_t sz = hdr & ~(size_t)OSAL_ALLOC_BIT;
        if (sz < OSAL_BLK_MIN) break;
        if (OSAL_BLK_IS_ALLOC(b) && sz >= 1004u && sz <= 1032u) {
            ets_printf("[rec] @%p sz=%u :",
                       (void *)(b + OSAL_BLK_HDR), (unsigned)sz);
            for (int i = 0; i < 64; i++) {
                uint8_t c = b[OSAL_BLK_HDR + i];
                ets_printf("%02x", (unsigned)c);
            }
            ets_printf("\n");
            shown++;
        }
        b += sz;
    }
}

/* Public arena shims for the radio glue's scan-fetch buffer routing
 * (the arena internals are file-local here). */
void *llgo_osal_arena_malloc_pub(size_t req) { return osal_arena_malloc(req); }
void llgo_osal_arena_free_pub(void *ptr) { osal_arena_free(ptr); }

/* Strong reentrant newlib entry points. The blob's GOT carries BOTH the
 * plain malloc/free symbols (wrapped onto the arena by the GC allocator
 * hooks) and direct _malloc_r/_free_r calls (newlib internals and some blob
 * objects). With the C allocations diverted to the arena, a direct
 * _free_r receiving an arena pointer walks the nano-malloc free list into
 * foreign memory and trips its freelist asserts (observed: assert
 * "cmpl_callback" -> abort -> the semihosting ebreak ~9s in). The bt
 * package adds --wrap=_malloc_r/--wrap=_free_r/--wrap=_realloc_r/
 * --wrap=_calloc_r to the link so every reentrant reference resolves to
 * these arena-backed shims; the nano heap never wakes up. The reent
 * argument is ignored: every context shares the one arena. */
/* The blob/library asserts print through the ROM fiprintf, which is dead
 * on this build, so assert failures exit silently through semihosting.
 * Intercept the assert entry and write file/line through the working
 * console write before aborting. */
void __wrap___assert_func(const char *file, int line, const char *func, const char *expr);

/* abort() goes straight to the semihosting _exit with no diagnostics;
 * record the caller's return address and park. */
void __wrap_abort(void);

void __wrap_abort(void) {
    char b[64];
    uintptr_t ra = (uintptr_t)__builtin_return_address(0);
    int n = snprintf(b, sizeof b, "ABORT called from ra=%x\n", (unsigned)ra);
    write(1, b, (size_t)n);
    for (;;) {
    }
}

void __wrap___assert_func(const char *file, int line, const char *func, const char *expr) {
    /* the runtime console (fd 1) is the USB-Serial/JTAG CDC with no bench
     * listener - mirror the text to the ROM UART bridge too */
    extern int ets_printf(const char *, ...);
    char b[192];
    int n = snprintf(b, sizeof b, "ASSERT: %s:%d (%s) expr=%s\n",
                     file ? file : "?", line, func ? func : "?", expr ? expr : "?");
    write(1, b, (size_t)n);
    ets_printf("[AS] %s:%d (%s) expr=%s\n", file ? file : "?", line,
               func ? func : "-", expr ? expr : "?");
    ets_delay_us(6000);
    for (;;) {
        /* park instead of semihosting _exit: keeps the board halted for
         * post-mortem and avoids the silent exit path entirely */
    }
}

void *__wrap__malloc_r(struct _reent *reent, size_t size) {
    (void)reent;
    return osal_arena_malloc(size);
}

void *__wrap__calloc_r(struct _reent *reent, size_t n, size_t size) {
    (void)reent;
    return osal_arena_calloc(n, size);
}

void __wrap__free_r(struct _reent *reent, void *ptr) {
    (void)reent;
    llgo_osal_blob_free(ptr);
}

void *__wrap__realloc_r(struct _reent *reent, void *ptr, size_t size) {
    (void)reent;
    return llgo_osal_blob_realloc(ptr, size);
}

static void osal_arena_free_r(void *reent, void *ptr) {
    _free_r(reent, ptr);
}

static void *osal_arena_sbrk_r(struct _reent *reent, ptrdiff_t incr) {
    (void)reent;
    (void)incr;
    return (void *)-1; /* no linear heap behind the ROM stubs */
}

/* Install the collector allocator hooks (tinygogc's --wrap=malloc family).
 * Runs from the early-init constructor below, before any blob allocation. */
/* GC world hooks: mask every radio CLIC line while the collector runs its
 * mark/sweep state writes, so a radio ISR interleaving Go code cannot race
 * the two-bit state machine. Lines are read at call time - the BT intr
 * allocation happens later than boot, so this tracks whatever is live. */
extern const int btdm_intr_line_first, btdm_intr_line_last;
extern uint8_t btdm_line_used[];

static uint32_t s_gc_masked_lines;

static uint32_t s_gc_suspend_n;
static uint32_t s_gc_mtie_was;
extern void llgo_bt_ets_printf(const char *fmt, ...);
extern volatile uint32_t llgo_osal_isr_nest;

void llgo_osal_gc_world_suspend(void) {
    /* Mask every external CLIC line (16..31), not just the OSAL-registered
     * set: peripheral ISRs outside the OSAL framework (runtime timer, USB
     * serial) also run Go code and the cooperative gcMutex cannot serialize
     * them against the collector. A full gc() cycle is a few milliseconds -
     * the latency hit is acceptable. */
    s_gc_masked_lines = 0xffff0000u;
    if (s_gc_suspend_n < 3) {
        llgo_bt_ets_printf("gc: world suspend #%u mask=%08x nest=%u\n",
                           s_gc_suspend_n++, s_gc_masked_lines,
                           llgo_osal_isr_nest);
    }
    if (s_gc_masked_lines) {
        llgo_osal_ints_off(s_gc_masked_lines);
    }
    /* The runtime ticker fires on the CLIC machine-timer line, outside the
     * OSAL registry - its callbacks allocate on the ISR stack, which the
     * cooperative gcMutex cannot serialize. Mask MTIE around the cycle. */
    __asm__ volatile("csrr %0, mie" : "=r"(s_gc_mtie_was));
    s_gc_mtie_was &= 0x80u;
    if (s_gc_mtie_was) {
        __asm__ volatile("csrc mie, %0" :: "r"(0x80u));
    }
}

void llgo_osal_gc_world_resume(void) {
    if (s_gc_masked_lines) {
        llgo_osal_ints_on(s_gc_masked_lines);
        s_gc_masked_lines = 0;
    }
    if (s_gc_mtie_was) {
        __asm__ volatile("csrs mie, %0" :: "r"(s_gc_mtie_was));
        s_gc_mtie_was = 0;
    }
}

void llgo_osal_install_alloc_hooks(void) {
    void llgo_gc_set_alloc_hooks(void *m, void *c, void *r, void *f);
    llgo_gc_set_alloc_hooks((void *)llgo_osal_blob_malloc,
                            (void *)llgo_osal_blob_calloc,
                            (void *)llgo_osal_blob_realloc,
                            (void *)llgo_osal_blob_free);
    void llgo_gc_set_world_hooks(void *suspend_fn, void *resume_fn);
    llgo_gc_set_world_hooks((void *)llgo_osal_gc_world_suspend,
                            (void *)llgo_osal_gc_world_resume);
}

void *llgo_osal_malloc(size_t size) {
    void *p = osal_arena_malloc(size);
    llgo_osal_alloc_count++;
    if ((uint32_t)size > llgo_osal_alloc_max) llgo_osal_alloc_max = (uint32_t)size;
    if (p == 0) llgo_osal_alloc_fail++;
    return p;
}
/* Free-path forensics: the coexist dispatch table (0x38 bytes, allocated
 * by coex_rom_osi_funcs_init via _malloc_internal and published at ROM slot
 * 0x2f07ff9c) must stay valid for the whole radio session - the blob's
 * grant-protect path dispatches through it on every channel switch. Record
 * the return address of any free() that targets it, plus ring-buffer the
 * table's dispatch slots so a recycle between the 1 Hz stats dumps shows up
 * with its exact ordering. */
volatile uint32_t llgo_osal_coextbl_snap_n;
volatile uint32_t llgo_osal_slot_free_n[3];
volatile uint32_t llgo_osal_slot_free_ra[3];
#define COEXTBL_SNAP 64
static volatile uint32_t s_coextbl_snap[COEXTBL_SNAP];
static volatile uint32_t s_coextbl_val[COEXTBL_SNAP];
static volatile uint32_t s_coextbl_nf[COEXTBL_SNAP];
static volatile uint32_t s_coextbl_nfv[COEXTBL_SNAP];
static volatile uint32_t s_coextbl_wf[COEXTBL_SNAP];
static volatile uint32_t s_coextbl_sig[COEXTBL_SNAP];
void llgo_osal_coextbl_note(void) {
    uint32_t slot = *(volatile uint32_t *)0x2f07ff9cu;
    uint32_t v = (slot >= 0x2f000000u && slot < 0x2f080000u)
                     ? *(volatile uint32_t *)(slot + 0x30) : 0;
    uint32_t nf = *(volatile uint32_t *)0x2f07ff90u;
    uint32_t nfv = (nf >= 0x2f000000u && nf < 0x2f080000u)
                       ? *(volatile uint32_t *)(nf + 0x134) : 0;
    uint32_t wf = *(volatile uint32_t *)0x2f07ff48u;
    uint32_t sig = slot ^ (v << 1) ^ (nf << 3) ^ (nfv << 5) ^ (wf << 7);
    uint32_t n = llgo_osal_coextbl_snap_n;
    if (n < 0x80000000u && (n == 0 || s_coextbl_sig[(n - 1) % COEXTBL_SNAP] != sig)) {
        s_coextbl_snap[n % COEXTBL_SNAP] = slot;
        s_coextbl_val[n % COEXTBL_SNAP] = v;
        s_coextbl_nf[n % COEXTBL_SNAP] = nf;
        s_coextbl_nfv[n % COEXTBL_SNAP] = nfv;
        s_coextbl_wf[n % COEXTBL_SNAP] = wf;
        s_coextbl_sig[n % COEXTBL_SNAP] = sig;
        llgo_osal_coextbl_snap_n = n + 1;
    }
}
void llgo_osal_coextbl_dump(void) {
    char b[96];
    {
        extern uint32_t coex_schm_status_bitmap_get(void);
        extern void *coex_schm_curr_phase_get(void);
        int n2 = snprintf(b, sizeof b,
                          "wifi-raw: coex live bitmap=%x phase=%p\n",
                          (unsigned)coex_schm_status_bitmap_get(),
                          coex_schm_curr_phase_get());
        write(1, b, (size_t)n2);
    }
    {
        /* ieee80211_timer_process dispatch table: sig -> cb for non-NULL
         * entries. The GROUP base pointer for sig=8 stays raw: the table
         * is only partially populated, so no field walks. */
        static char tb[240];
        int n2 = 0;
        n2 += snprintf(tb, sizeof tb, "wifi-raw: tdisp");
        for (int i = 0; i < 0x2e; i++) {
            void *cb = *(void **)(0x2f00109c + (uintptr_t)i * 8 + 4);
            if (cb) {
                n2 += snprintf(tb + n2, sizeof tb - n2, " %d:%p", i, cb);
            }
        }
        n2 += snprintf(tb + n2, sizeof tb - n2, "\n");
        write(1, tb, (size_t)n2);
        void **grp8 = (void **)(0x2f00109c + 8 * 8);
        n2 = snprintf(b, sizeof b, "wifi-raw: tdisp grp8 base=%p cb=%p\n",
                      grp8[0], grp8[1]);
        write(1, b, (size_t)n2);
    }
    uint32_t total = llgo_osal_coextbl_snap_n;
    uint32_t start = total > COEXTBL_SNAP ? total - COEXTBL_SNAP : 0;
    int n = snprintf(b, sizeof b,
                     "wifi-raw: coextbl snaps=%u free=[%u/%x %u/%x %u/%x]\n",
                     (unsigned)total,
                     (unsigned)llgo_osal_slot_free_n[0],
                     (unsigned)llgo_osal_slot_free_ra[0],
                     (unsigned)llgo_osal_slot_free_n[1],
                     (unsigned)llgo_osal_slot_free_ra[1],
                     (unsigned)llgo_osal_slot_free_n[2],
                     (unsigned)llgo_osal_slot_free_ra[2]);
    write(1, b, (size_t)n);
    for (; start < total; start++) {
        uint32_t i = start % COEXTBL_SNAP;
        n = snprintf(b, sizeof b,
                     "wifi-raw:  coextbl[%u] tbl=%x s30=%x nf=%x n134=%x wf=%x\n",
                     (unsigned)start, (unsigned)s_coextbl_snap[i],
                     (unsigned)s_coextbl_val[i], (unsigned)s_coextbl_nf[i],
                     (unsigned)s_coextbl_nfv[i], (unsigned)s_coextbl_wf[i]);
        write(1, b, (size_t)n);
    }
}
/* ROM slot pointers whose targets must live for the whole radio session;
 * a free() hitting any of them invalidates a dispatch table the blob keeps
 * calling through (coexist_funcs / net80211_funcs / pp_wdev_funcs). */
static const volatile uint32_t *const s_live_slots[3] = {
    (const volatile uint32_t *)0x2f07ff9cu,
    (const volatile uint32_t *)0x2f07ff90u,
    (const volatile uint32_t *)0x2f07ff48u,
};
/* Defined with the _malloc_internal prefix allocator below. */
#define LLGO_OSAL_MINTERNAL_PREFIX 0u
extern volatile uint32_t llgo_osal_mi_ring[64][3];
static int mi_ring_find(uint32_t q);
void llgo_osal_free(void *p) {
    if (p != 0 && (uintptr_t)p >= 0x2f000000u && (uintptr_t)p < 0x2f080000u) {
        for (int i = 0; i < 3; i++) {
            if ((uint32_t)(uintptr_t)p == *s_live_slots[i]) {
                llgo_osal_slot_free_ra[i] = (uint32_t)__builtin_return_address(0);
                llgo_osal_slot_free_n[i]++;
            }
        }
        uint32_t mbase = 0;
        int mi = mi_ring_find((uint32_t)(uintptr_t)p);
        if (mi >= 0) {
            mbase = llgo_osal_mi_ring[mi][2] - LLGO_OSAL_MINTERNAL_PREFIX;
            llgo_osal_mi_ring[mi][2] = 0; /* freed: stale entries must not map again */
        }
        if (mbase != 0 && osal_in_sram_pool((void *)(uintptr_t)mbase)) {
            osal_sram_free_hint((void *)(uintptr_t)mbase);
            return;
        }
    }
    if (osal_in_sram_pool(p)) {
        osal_sram_free_hint(p);
        return;
    }
    osal_arena_free(p);
}
volatile uint32_t llgo_osal_minternal_n;
volatile uint32_t llgo_osal_minternal_fail;
volatile uint32_t llgo_osal_minternal_last;
/* Allocation ring: every C-heap malloc/calloc/zalloc through the osi shims
 * records (return-address, size, result) so a corrupted allocation (e.g. the
 * RX descriptor ring overlapping its buffer pool) can be traced to the exact
 * call site and size. */
#define ALLOC_RING_N 64
volatile uint32_t llgo_osal_alloc_ring_n;
volatile uint32_t llgo_osal_alloc_ring[ALLOC_RING_N][3];
static void alloc_ring_note(uint32_t ra, uint32_t size, void *p) {
    uint32_t i = llgo_osal_alloc_ring_n++ % ALLOC_RING_N;
    llgo_osal_alloc_ring[i][0] = ra;
    llgo_osal_alloc_ring[i][1] = size;
    llgo_osal_alloc_ring[i][2] = (uint32_t)(uintptr_t)p;
}
/* The S31 ROM treats _malloc_internal results as chunk_start+0x300: the RX
 * descriptor ring's buf field is derived as (ret - 0x300) and the RX DMA
 * writes received frames there. With a plain heap that address lands before
 * the chunk start, corrupting whatever was allocated immediately before it
 * (with our heap layout that is the descriptor array itself; the same ROM
 * build works on the IDF heap only because its layout keeps them apart).
 * Reserve the 0x300 prefix so ret - 0x300 is the real chunk start; callers
 * that use ret raw still land inside the chunk, so both conventions work. */
#define LLGO_OSAL_MINTERNAL_PREFIX 0u
#define MI_RING_N 64
volatile uint32_t llgo_osal_mi_ring_n;
volatile uint32_t llgo_osal_mi_ring[MI_RING_N][3];
static void mi_ring_note(uint32_t ra, uint32_t size, void *ret) {
    uint32_t i = llgo_osal_mi_ring_n++ % MI_RING_N;
    llgo_osal_mi_ring[i][0] = ra;
    llgo_osal_mi_ring[i][1] = size;
    llgo_osal_mi_ring[i][2] = (uint32_t)(uintptr_t)ret;
}
/* Find the mi_ring entry the ROM is handing back: the pointer may be either
 * the returned ret or the ret-0x300 base. Returns the entry index, or -1 when
 * the pointer did not come from _malloc_internal/_realloc_internal. */
static int mi_ring_find(uint32_t q) {
    for (unsigned i = 0; i < MI_RING_N; i++) {
        uint32_t r = llgo_osal_mi_ring[i][2];
        if (r != 0 && (r == q || r - LLGO_OSAL_MINTERNAL_PREFIX == q)) {
            return (int)i;
        }
    }
    return -1;
}
/* Probe: which blob caller asks for the 948/952/1306 host structures
 * (the ones that exhaust the 64 KiB SRAM pool in the connected state).
 * One line per size, first occurrence. */
static void probe_size_ra(size_t size, void *ra) {
    static uint32_t seen;
    uint32_t bit = size == 948u ? 1u : size == 952u ? 2u : size == 1306u ? 4u : 0u;
    if (bit && !(seen & bit)) {
        seen |= bit;
        extern int ets_printf(const char *, ...);
        ets_printf("[sz] size=%u ra=%p\n", (unsigned)size, ra);
    }
}
/* Backtrace probe for the esf_buf sizes that exhaust the pool in the
 * connected state (242/246/1080 payload = 1010/1014/1848 with the 0x300
 * prefix): dump the stack words that look like code pointers. */
static void probe_esf_bt(size_t size) {
    static uint32_t n;
    if ((size != 242u && size != 246u && size != 1080u) || n >= 4u) return;
    n++;
    volatile uint32_t anchor[2];
    anchor[0] = 0;
    uint32_t sp0 = (uint32_t)(uintptr_t)&anchor[0];
    ets_printf("[bt242] n=%u size=%u sp=%08x\n", (unsigned)n, (unsigned)size, (unsigned)sp0);
    for (uint32_t i = 0; i < 64u; i++) {
        uint32_t w = *(volatile uint32_t *)(uintptr_t)(sp0 + i * 4u);
        if ((w >= 0x40000000u && w < 0x40400000u) ||
            (w >= 0x2f800000u && w < 0x2f900000u)) {
            ets_printf("[bt242] +%03x %08x\n", (unsigned)(i * 4u), (unsigned)w);
        }
    }
}
void *llgo_osal_malloc_internal(size_t size) {
    probe_esf_bt(size);
    void *base = osal_sram_malloc(size + 0x300u);
    void *ret = base ? (void *)((uintptr_t)base + LLGO_OSAL_MINTERNAL_PREFIX) : NULL;
    alloc_ring_note((uint32_t)(uintptr_t)__builtin_return_address(0), (uint32_t)size, ret);
    mi_ring_note((uint32_t)(uintptr_t)__builtin_return_address(0), (uint32_t)size, ret);
    probe_size_ra(size, __builtin_return_address(0));
    llgo_osal_minternal_n++;
    llgo_osal_minternal_last = (uint32_t)size;
    if (!base) llgo_osal_minternal_fail++;
    return ret;
}
void *llgo_osal_realloc_internal(void *p, size_t size) {
    if (p != 0) {
        int i = mi_ring_find((uint32_t)(uintptr_t)p);
        if (i >= 0) {
            void *base = (void *)(uintptr_t)(llgo_osal_mi_ring[i][2] - LLGO_OSAL_MINTERNAL_PREFIX);
            void *nb = osal_sram_malloc(size + 0x300u);
            if (nb == NULL) return NULL;
            memcpy(nb, base, size < 1024u ? size : 1024u);
            if (nb != NULL) {
                llgo_osal_mi_ring[i][2] = (uint32_t)(uintptr_t)nb + LLGO_OSAL_MINTERNAL_PREFIX;
                return (void *)((uintptr_t)nb + LLGO_OSAL_MINTERNAL_PREFIX);
            }
            return NULL;
        }
    }
    return osal_sram_realloc(p, size);
}
void *llgo_osal_calloc_internal(size_t n, size_t size) { return osal_sram_calloc(n, size); }
void *llgo_osal_zalloc_internal(size_t size) {
    void *p = osal_sram_calloc(1, size);
    alloc_ring_note((uint32_t)(uintptr_t)__builtin_return_address(0), (uint32_t)size, p);
    llgo_osal_alloc_count++;
    if ((uint32_t)size > llgo_osal_alloc_max) llgo_osal_alloc_max = (uint32_t)size;
    if (p == 0) llgo_osal_alloc_fail++;
    return p;
}
static void bt_probe_1848(size_t size) {
    static uint32_t n;
    if (size != 1848u || n >= 3u) return;
    n++;
    volatile uint32_t anchor[2];
    anchor[0] = 0;
    uint32_t sp0 = (uint32_t)(uintptr_t)&anchor[0];
    extern int ets_printf(const char *, ...);
    ets_printf("[bt1848] n=%u sp=%08x\n", (unsigned)n, (unsigned)sp0);
    for (uint32_t i = 0; i < 64u; i++) {
        uint32_t w = *(volatile uint32_t *)(uintptr_t)(sp0 + i * 4u);
        if ((w >= 0x40000000u && w < 0x40400000u) ||
            (w >= 0x2f800000u && w < 0x2f900000u)) {
            ets_printf("[bt1848] +%03x %08x\n", (unsigned)(i * 4u), (unsigned)w);
        }
    }
}

void *llgo_osal_wifi_malloc(size_t size) {
    bt_probe_1848(size);
    void *p = osal_sram_malloc(size);
    alloc_ring_note((uint32_t)(uintptr_t)__builtin_return_address(0), (uint32_t)size, p);
    probe_size_ra(size, __builtin_return_address(0));
    return p;
}
void *llgo_osal_wifi_realloc(void *p, size_t size) { return osal_sram_realloc(p, size); }
void *llgo_osal_wifi_calloc(size_t n, size_t size) { return osal_sram_calloc(n, size); }
void *llgo_osal_wifi_zalloc(size_t size) {
    void *p = osal_sram_calloc(1, size);
    llgo_osal_alloc_count++;
    if (p == 0) llgo_osal_alloc_fail++;
    probe_size_ra(size, __builtin_return_address(0));
    return p;
}

/* _get_free_heap_size: non-GC arena free bytes (blob uses it for flow control). */
void llgo_osal_arena_stats(uint32_t *used, uint32_t *total) {
    osal_arena_ensure_init();
    if (used) *used = (uint32_t)s_osal_arena_used;
    if (total) *total = (uint32_t)OSAL_ARENA_SIZE;
}

uint32_t llgo_osal_get_free_heap_size(void) {
    if (s_osal_arena_used >= OSAL_ARENA_SIZE) return 0;
    return (uint32_t)(OSAL_ARENA_SIZE - s_osal_arena_used);
}

/* ---- time ---- */

/* _esp_timer_get_time: 64-bit microseconds from the runtime's calibrated
 * clock - the same reader (llgoRiscv32Cycle) and the same tick rate
 * (llgoTimeTicksPerUs, measured once at boot against the ROM's
 * ets_delay_us) that Go's BaremetalNanoTime converts with, so the blob's
 * esp_timer and Go's time.Now cannot drift apart. On the S31 the reader is
 * the SYSTIMER (XTAL-derived, immune to both CPU-PLL switches and the
 * blob's mcountinhibit programming); the C3 family reads its own SYSTIMER.
 *
 * The 32-bit counter wraps (134 s at 16 MHz, ~17.9 s at a 240 MHz cycle
 * CSR); the wrap folds into a base accumulator whenever this function
 * observes the counter go backwards, so callers must hit it at least once
 * per wrap period - the blob calls it at timer and poll granularity, far
 * above that. (A call exactly between the wrap and the next observation
 * would be off by one wrap; accepted for P1.) */
extern unsigned int llgoRiscv32Cycle(void);
extern unsigned int llgoTimeTicksPerUs(void);

int64_t llgo_osal_esp_timer_get_time(void) {
    static uint32_t s_last_lo;
    static int64_t s_base_us;
    uint32_t lo = llgoRiscv32Cycle();
    uint32_t cpu = llgoTimeTicksPerUs(); /* calibrated; never 0 */
    if (lo < s_last_lo) {
        s_base_us += (int64_t)4294967296u / cpu;
    }
    s_last_lo = lo;
    return s_base_us + (int64_t)lo / cpu;
}

/* _get_time: wall-clock seconds; no RTC on the baremetal target, so 0. The
 * only caller (net80211) uses it for timestamps in optional logs. */
int llgo_osal_get_time(void *t);

/* ---- RX-policy sampler ----
 * The blob's rx filter lives in the hal_mac_rx_set_policy register set
 * (config words 0x201040D8+policy*4, enable words 0x20104004+policy*8).
 * The connect-time inner scan re-arms these, and the working hypothesis
 * for "inner scan hears zero beacons" is a filter mode that our
 * bring-up never restores. The blob calls _get_time at high frequency,
 * so sampling here records every transition through the connect window
 * at effectively 1 ms granularity. Armed from Go around wifi.Connect. */
#define RXPOL_RING_N 48
static volatile int s_rxpol_armed;
static uint32_t s_rxpol_ring[RXPOL_RING_N][7];
static volatile uint32_t s_rxpol_ring_n;
static uint32_t s_rxpol_last[6];
static int s_rxpol_last_valid;
static volatile uint32_t s_rxpol_ticks;
static const uint32_t s_rxpol_addrs[6] = {
    0x20104004u, 0x2010400cu, 0x20104014u,
    0x201040d8u, 0x201040dcu, 0x201040e0u,
};
/* Auth-window sniffer: sample the current rx descriptor (wDevCtrl->4)
 * and report management frames (subtype 0xb0 auth / 0xc0 deauth /
 * 0xa0) plus anything addressed to our MAC, with the HW to-us stamp
 * (desc->3 bit7) - tells whether the auth response reaches the chip
 * and whether the MAC filter marks it. Rate-limited to 5 Hz. */
static uint32_t s_tous_last_ms;
static void tous_sniff(void) {
    uint32_t now = llgo_osal_log_timestamp();
    if (now - s_tous_last_ms < 200u) return;
    s_tous_last_ms = now;
    uint32_t wc = *(volatile uint32_t *)(uintptr_t)0x2f07ff40u;
    if (wc < 0x2f000000u || wc >= 0x2f080000u) return;
    uint32_t desc = *(volatile uint32_t *)(uintptr_t)(wc + 4u);
    if (desc < 0x2f000000u || desc >= 0x2f080000u) return;
    uint8_t b3 = *(volatile uint8_t *)(uintptr_t)(desc + 3u);
    uint32_t pl = *(volatile uint32_t *)(uintptr_t)(desc + 4u);
    if (pl < 0x2f000000u || pl >= 0x2f080000u) return;
    uint8_t f0 = *(volatile uint8_t *)(uintptr_t)pl;
    uint8_t f1 = *(volatile uint8_t *)(uintptr_t)(pl + 1u);
    uint8_t d0 = *(volatile uint8_t *)(uintptr_t)(pl + 4u);
    uint8_t d5 = *(volatile uint8_t *)(uintptr_t)(pl + 9u);
    int is_mgmt = ((f0 & 0x0cu) == 0u);
    int is_auth_fam = is_mgmt && (f1 & 0xf0u) >= 0xa0u && (f1 & 0xf0u) != 0xf0u;
    int to_us = (d0 == 0x1cu) && (d5 == 0xfcu);
    if (!is_auth_fam && !to_us) return;
    ets_printf("[tous] fc=%02x%02x dst=%02x:%02x:%02x:%02x:%02x:%02x d3=%02x%s\n",
               (unsigned)f0, (unsigned)f1,
               (unsigned)d0,
               (unsigned)*(volatile uint8_t *)(uintptr_t)(pl + 5u),
               (unsigned)*(volatile uint8_t *)(uintptr_t)(pl + 6u),
               (unsigned)*(volatile uint8_t *)(uintptr_t)(pl + 7u),
               (unsigned)*(volatile uint8_t *)(uintptr_t)(pl + 8u),
               (unsigned)d5,
               (unsigned)b3, (b3 & 0x80u) ? " TOUS-STAMP" : "");
}

void rxpol_sample(void) {
    tous_sniff();
    if (!s_rxpol_armed) return;
    uint32_t cur[6];
    for (int i = 0; i < 6; i++) {
        cur[i] = *(volatile uint32_t *)(uintptr_t)s_rxpol_addrs[i];
    }
    s_rxpol_ticks++;
    if (s_rxpol_last_valid) {
        int same = 1;
        for (int i = 0; i < 6; i++) if (cur[i] != s_rxpol_last[i]) { same = 0; break; }
        if (same) return;
    }
    for (int i = 0; i < 6; i++) s_rxpol_last[i] = cur[i];
    s_rxpol_last_valid = 1;
    uint32_t n = s_rxpol_ring_n;
    if (n < RXPOL_RING_N) {
        s_rxpol_ring[n][0] = s_rxpol_ticks;
        for (int i = 0; i < 6; i++) s_rxpol_ring[n][1 + i] = cur[i];
        s_rxpol_ring_n = n + 1;
    }
}
void rxpol_sample(void);
int llgo_osal_get_time(void *t) {
    (void)t;
    rxpol_sample();
    return 0;
}
int32_t llgo_wifi_rxpol_now(void) {
    rxpol_sample();
    return (int32_t)s_rxpol_ring_n;
}
/* The explicit prescan runs with the rx filter in its hearing shape
 * (policy=4); the connect's inner sweep overwrites the same registers
 * with the deaf shape (policy=3). Capture the hearing shape right
 * after the prescan and let the auth-window watcher replay it across
 * the sweep so the sweep's beacons actually reach the driver. */
static uint32_t s_rxpol_snap[6];
/* The connect sweep's scan-context struct: gScanStruct (the blob bss
 * symbol; the sweep's event arg is gScanStruct+0x50). Snapshot it right
 * after the prescan (whose beacons DO get recorded) and diff against the
 * live copy mid-sweep (whose beacons don't) - the differing word is the
 * gate. Resolved via the extern symbol so link-order drift cannot
 * misalign the dump again. */
extern uint8_t gScanStruct[];
#define SCTX_WORDS 56u
static uint32_t s_sctx_snap[SCTX_WORDS];
int32_t llgo_wifi_rxpol_capture(void) {
    rxpol_sample();
    for (int i = 0; i < 6; i++) {
        s_rxpol_snap[i] = *(volatile uint32_t *)(uintptr_t)s_rxpol_addrs[i];
    }
    for (int i = 0; i < SCTX_WORDS; i++) {
        s_sctx_snap[i] = *(volatile uint32_t *)(uintptr_t)(gScanStruct + 4u * i);
    }
    return 0;
}
/* The channel-manager context (gChmCxt, 252 bytes): snapshot after the
 * prescan and diff live during the connect sweep - the connect's
 * TX-active channel marking should appear as DIFF words here. */
extern uint8_t gChmCxt[];
#define CHM_WORDS 63u
static uint32_t s_chm_snap[CHM_WORDS];
int32_t llgo_chm_diff(void) {
    ets_printf("[chmx] diff vs prescan-snap:\n");
    for (int i = 0; i < CHM_WORDS; i++) {
        uint32_t now = *(volatile uint32_t *)(uintptr_t)(gChmCxt + 4u * i);
        uint32_t snap = s_chm_snap[i];
        ets_printf("  +%03u: snap=%08x now=%08x%s\n", (unsigned)(4u * i),
                   (unsigned)snap, (unsigned)now,
                   (now != snap) ? "  DIFF" : "");
    }
    return 0;
}
int32_t llgo_wifi_sctx_diff(void) {
    ets_printf("[sctx] diff vs prescan-snap:\n");
    for (int i = 0; i < SCTX_WORDS; i++) {
        uint32_t now = *(volatile uint32_t *)(uintptr_t)(gScanStruct + 4u * i);
        uint32_t snap = s_sctx_snap[i];
        int diff = (now != snap);
        ets_printf("  +%03u: snap=%08x now=%08x%s\n", (unsigned)(4u * i),
                   (unsigned)snap, (unsigned)now, diff ? "  DIFF" : "");
    }
    return 0;
}
int32_t llgo_wifi_rxpol_force(void) {
    for (int i = 0; i < 6; i++) {
        *(volatile uint32_t *)(uintptr_t)s_rxpol_addrs[i] = s_rxpol_snap[i];
    }
    return 0;
}
int32_t llgo_wifi_rxpol_arm(int32_t on) {
    if (on) {
        s_rxpol_ring_n = 0;
        s_rxpol_last_valid = 0;
        s_rxpol_ticks = 0;
    }
    s_rxpol_armed = (int)on;
    return 0;
}
int32_t llgo_wifi_rxpol_dump(void) {
    extern int ets_printf(const char *, ...);
    ets_printf("[rxpol] armed=%d ticks=%u n=%u\n", (int)s_rxpol_armed,
               (unsigned)s_rxpol_ticks, (unsigned)s_rxpol_ring_n);
    for (uint32_t k = 0; k < s_rxpol_ring_n; k++) {
        ets_printf("[rxpol] t%u %08x %08x %08x %08x %08x %08x\n",
                   (unsigned)s_rxpol_ring[k][0],
                   (unsigned)s_rxpol_ring[k][1], (unsigned)s_rxpol_ring[k][2],
                   (unsigned)s_rxpol_ring[k][3], (unsigned)s_rxpol_ring[k][4],
                   (unsigned)s_rxpol_ring[k][5], (unsigned)s_rxpol_ring[k][6]);
    }
    s_rxpol_armed = 0;
    return 0;
}

/* _slowclk_cal_get: RTC-slow-clock calibration (light-sleep timing). No
 * light sleep on P1: 0, the value IDF produces before the first calibration.
 */
uint32_t llgo_osal_slowclk_cal_get(void) {
    return 0;
}

/* ---- random ---- */

/* TRNG data register (DR_REG_TRNG_BASE + 0x0, pinned IDF reg_base.h
 * 0x20814000). Each read yields entropy once the TRNG clock is on; the WiFi
 * stack calls these around PHY enable, whose clock gates ride the PHY port
 * (see the phy_enable stub note). The emu synthesizes TRNG data.
 */
#define OSAL_REG32(addr) (*(volatile uint32_t *)(uintptr_t)(addr))

/* AUDIT FINDING: the ROM's lmacTxFrame TX path seeds the TXOP grant
 * mask with esp_random(): mask = ~(all-ones << ac_width) & rand
 * (ROM 2f8346b0-2f8346d2). With a full random that zeroes the low
 * ac_width bits one draw in 2^w - the observed ~1/8 frame-death rate
 * matches ac_width 3 exactly. The hardware TRNG register is therefore
 * NOT safe to expose raw here; return all-ones so every frame's grant
 * mask is the full width. Non-security use only (the blob uses rand
 * for jitter, not keys). */
uint32_t llgo_osal_rand(void) {
    return OSAL_REG32(0x20814000u) | 0xFFFFFFFFu;
}

unsigned long llgo_osal_random(void) {
    return llgo_osal_rand();
}

int llgo_osal_get_random(uint8_t *buf, size_t len) {
    for (size_t i = 0; i < len; i += 4) {
        uint32_t w = llgo_osal_rand();
        for (size_t j = 0; j < 4 && i + j < len; j++) {
            buf[i + j] = (uint8_t)(w >> (8 * j));
        }
    }
    return 0;
}

/* ---- MAC ---- */

/* _read_mac: P1 uses a fixed locally-administered base MAC. The efuse read
 * (esp_efuse_mac_get_default path in IDF) needs the efuse component's block
 * machinery; the blob and the emu accept any unicast MAC, and the demo
 * prints what it uses. Types follow esp_mac_type_t: 0/1 = base/STA, 2 = AP
 * (locally-administered flip), 3+ fall back to base.
 */
static const uint8_t s_osal_base_mac[6] = {0x42, 0xf0, 0x07, 0x31, 0x00, 0x01};

int llgo_osal_read_mac(uint8_t *mac, unsigned int type) {
    extern int esp_read_mac(uint8_t *mac, unsigned int type);
    if (mac == 0) {
        return -1;
    }
    if (esp_read_mac(mac, type) == 0) {
        return 0;
    }
    memcpy(mac, s_osal_base_mac, 6);
    if (type == 1 || type == 2) { /* ESP_MAC_WIFI_SOFTAP */
        mac[5] += 1;
    }
    return 0;
}

/* ---- PHY / modem clock / low power ---- */

/* _phy_enable drives esp_phy_enable reduced to the hardware-independent
 * core (phy_init.c): param table install + first-time full RF calibration
 * via register_chipv7_phy, then phy_wakeup_init on later enables. The emu
 * models the RF/I2C hardware the ROM PHY code drives, so the real
 * calibration flow runs against it. No PMU/REGDMA/sleep-retention branches
 * (all off in this sdkconfig), and no modem clock gating (emu clocks are
 * always on). */
extern void llgo_osal_note_stub(const char *what);

extern int register_chipv7_phy(const esp_phy_init_data_t *init_data,
                               esp_phy_calibration_data_t *cal_data,
                               esp_phy_calibration_mode_t mode);
extern void phy_wakeup_init(void);
/* IDF esp_phy_enable runs the RF PLL temperature trackers right after
 * calibration (phy_init_esp32hxx.c: "Immediately track pll when phy
 * enabled"). Without them the RF front end comes up on an untracked PLL
 * and phy_wifi_enable_set wedges on cold boots. */
extern void phy_track_pll_init(void);
extern void phy_track_pll(void);

static bool s_phy_calibrated;

/* The calibration record stays allocated for the radio's whole lifetime:
 * the PHY re-reads parts of it at runtime (coex events, RF off/on cycles).
 * Returning it to the arena after register_chipv7_phy made every boot a
 * coin flip on whether the freed bytes got reused before the blob touched
 * them - the visible/invisible radio nondeterminism. */
static bool s_cal_reserved;

/* IDF's esp_phy_enable_wrapper (pinned esp32s31/esp_adapter.c) is
 *   esp_phy_enable(PHY_MODEM_WIFI);
 *   phy_wifi_enable_set(1);
 *   set_bb_wdg(true, false, 0x18, 0xaa, false, false, false);
 * The last two are part of the contract: phy_wifi_enable_set gates the PHY
 * front-end, and the BB watchdog config is what IDF uses to keep the BB from
 * panicking on RXTXPANIC while coex runs. Both symbols resolve (ROM
 * phy_wifi_enable_set, blob set_bb_wdg). */
extern void set_bb_wdg(bool busy_chk, bool srch_chk, uint16_t max_busy,
                       uint16_t max_srch, bool rst_en, bool int_en, bool clr);


/* Minimal regi2c access for the BOD threshold field: S31 block REGI2C_ULP
 * (0x61, bit mask BIT(6) in ANA_CONF1/2), register 0x05 bits 2:0.
 * IDF's esp_brownout_init sets that field to 7 (lowest threshold) while the
 * bootloader leaves the reset default and only enables the ana reset. */
static int llgo_ulp_regi2c_xfer(uint8_t addr, uint8_t *data, int write) {
    uint32_t mask = 1u << 6; /* REGI2C_ULP_BIT_MASK */
    volatile uint32_t *conf1 = (volatile uint32_t *)0x2010f81cu;
    volatile uint32_t *conf2 = (volatile uint32_t *)0x2010f820u;
    uint32_t sel = (*conf2 & (mask << 4)) ? 0u : 1u;
    *conf1 = (~(mask << 2)) & 0x00ffffffu;
    volatile uint32_t *ctrl = (volatile uint32_t *)(0x2010f800u + sel * 4u);
    uint32_t guard = 100000;
    while (*ctrl & (1u << 25)) {
        if (--guard == 0) return -1;
    }
    uint32_t v = 0x61u | ((uint32_t)addr << 8);
    if (write) v |= (1u << 24) | ((uint32_t)*data << 16);
    *ctrl = v;
    guard = 100000;
    while (*ctrl & (1u << 25)) {
        if (--guard == 0) return -1;
    }
    if (!write) *data = (uint8_t)((*ctrl >> 16) & 0xff);
    return 0;
}

void llgo_osal_phy_enable(void) {
    extern int ets_printf(const char *, ...);
    ets_printf("[phyen] enter\n");
    /* RF-window watchdog policy: the blob's ROM enable path re-arms the
     * HP watchdog mid-enable (observed: the old cold-boot wedge reset the
     * core before any diagnostic could land). Save the three WDT_EN bits,
     * clear them for the window, and restore them at window exit - outside
     * the window every watchdog keeps exactly the configuration its owner
     * gave it (an app's pkg/esp/wdt setup survives the BT boot). TIMG0 and
     * TIMG1 MWDTs plus the RTC(HP) WDT; no LP watchdog exists on this die
     * (no LP_WDT registers defined). */
    volatile uint32_t *w;
    uint32_t wdt_en[3];
    for (int tg = 0; tg < 2; tg++) {
        w = (volatile uint32_t *)(0x20580000u + (uint32_t)tg * 0x1000u);
        wdt_en[tg] = w[0x48u / 4u] & (1u << 31);
        w[0x64u / 4u] = 0xFFFFFFFFu;          /* WKEY unlock */
        w[0x48u / 4u] &= ~(1u << 31);         /* WDT_EN=0 */
    }
    w = (volatile uint32_t *)0x20801000u;
    wdt_en[2] = w[0x00u / 4u] & (1u << 31);
    w[0x18u / 4u] = 0xFFFFFFFFu;              /* WKEY */
    w[0x00u / 4u] &= ~(1u << 31);             /* WDT_EN=0 */
    /* The ROM's uart_rx_readbuff (the wedge frame's ra) only serves USB-OTG
     * console reads when UartDev.rcv_state (UartDev+0x18, the
     * download-protocol state machine) equals RCV_ESC_CHAR(4) - a leftover
     * from the ROM download monitor on a power cycle. Reset it to EMPTY so
     * no ROM path can sit in the RX pump while the RF enable runs. */
    volatile uint8_t *uartdev = (volatile uint8_t *)0x2f07f470u;
    uartdev[0x18u] = 0u; /* RcvMsgBuffState: EMPTY - clears BOTH usb
                          * branches: rcv_state==4 routes to
                          * usb_serial_otg_rx_one_char and ==5 to
                          * usb_serial_device_rx_one_char (the two Saved-PC
                          * evidence points) */
    /* Unconditional routing: the BT MAC (125) and BT BB (126) matrix
     * entries must exist before the RF enable regardless of anything the
     * blob asked for - the cold boot wedges when they were never routed.
     * (S31 source enum: 124=WIFI_BB, 125=BT_MAC, 126=BT_BB, 127=BT_BB_NMI.)
     * CLIC line 2/3 use the OSAL offset mapping (+0x10) from
     * llgo_bt_intr_alloc. */
    volatile uint32_t *im = (volatile uint32_t *)0x20585000u;
    im[125u] = 2u + 16u;   /* OSAL line 2 -> CLIC num 18 */
    im[126u] = 3u + 16u;   /* OSAL line 3 -> CLIC num 19 */
    /* Release analog peripheral regi2c reset (PMU_ANA_PERI_PWR_CTRL_REG:
     * RSTB_PERIF_I2C=bit31 defaults to 0/reset when pmu_init() is skipped). */
    extern void ets_delay_us(uint32_t us);
    OSAL_REG32(0x20704000u + 0x208u) &= ~(1u << 31);
    ets_delay_us(2);
    OSAL_REG32(0x20704000u + 0x208u) |= (1u << 30);
    OSAL_REG32(0x20704000u + 0x208u) |= (1u << 31);
    /* Ensure ref_160m / ref_80m / ref_20m BBPLL-derived clocks are ungated. */
    OSAL_REG32(0x20587000u + 0x180u) |= (1u << 8);
    OSAL_REG32(0x20587000u + 0x188u) |= (1u << 8) | (1u << 9);
    OSAL_REG32(0x20587000u + 0x190u) |= (1u << 8);

    /* Ensure all PHY / FE / WiFiBB / I2C_MST / LP_TIMER clocks and ICG bitmaps
     * are ungated before ROM register_chipv7_phy() touches modem registers
     * (mirrors IDF PHY_CLOCK_DEPS + PHY_CALIBRATION_CLOCK_DEPS). The ICG
     * maps and force-on bits below are the WORKING-IDF reference state read
     * back off this board (artifacts/master-idf-spp.raw REGDUMP): the IDF
     * stack drives the radio with no FORCE_ON bits at all - the BB manages
     * its own gating through the per-domain ICG maps (bt/fe=0x4, other
     * modem domains=0x6) - while the previous all-F state here overrode
     * those maps after the BT bring-up had programmed them. The BT radio
     * must see exactly the reference state, not a stronger one. */
    /* Clock state comes from llgo_osal_wifi_clock_enable (clk_conf1
     * 0x3BE7FF, LPCON 0x7, FORCE_ON 0, power_st 0x64646400 = the IDF
     * modem_clock_module_enable set); nothing is ORed on top here. */

    /* [S31-RX probe] PMU full-window dump: hp_sys[0..2] (active/modem/sleep)
     * plus the lp block head, so regulator/bias/backup state can be diffed
     * against the IDF reference state word by word. */
    {
        extern int ets_printf(const char *, ...);
        volatile uint32_t *pmu = (volatile uint32_t *)0x20704000u;
        for (uint32_t blk = 0; blk < 4; blk++) {
            uint32_t base = blk * 0x3Cu;
            const char *nm = blk == 0 ? "PMU-A" : blk == 1 ? "PMU-M" : blk == 2 ? "PMU-S" : "PMU-L";
            for (uint32_t off = 0; off < 0x3C; off += 16) {
                ets_printf("%s %03x:", nm, base + off);
                for (uint32_t k = 0; k < 16; k += 4) {
                    ets_printf(" %08x", pmu[(base + off + k) / 4u]);
                }
                ets_printf("\n");
            }
        }
    }

    ets_printf("[phyen] param_set enter\n");
    phy_init_param_set(1);
    ets_printf("[phyen] param_set done\n");
    {
        uint8_t bod = 0;
        int brc = llgo_ulp_regi2c_xfer(0x05, &bod, 0);
        ets_printf("[phyen] bod rc=%d raw=%02x thr=%u\n", brc, bod, (unsigned)(bod & 7u));
        if (brc == 0) {
            uint8_t nb = (uint8_t)((bod & ~7u) | 7u);
            llgo_ulp_regi2c_xfer(0x05, &nb, 1);
            uint8_t rb = 0;
            llgo_ulp_regi2c_xfer(0x05, &rb, 0);
            ets_printf("[phyen] bod set thr=7 -> raw=%02x thr=%u\n", rb, (unsigned)(rb & 7u));
        }
    }
    if (!s_phy_calibrated) {
        /* No NVS (P1 stubs): no stored calibration data -> full calibration,
         * exactly IDF's first-boot path. The cal record is dropped instead of
         * persisted; every boot recalibrates. */
        static esp_phy_calibration_data_t s_phy_cal_buf;
        esp_phy_calibration_data_t *cal = &s_phy_cal_buf;
        memset(cal, 0, sizeof(*cal));
        ets_printf("[phyen] cal=%p\n", (void *)cal);
        if (cal != 0) {
            /* Leaked deliberately: see the comment above. */
            s_cal_reserved = true;
            llgo_osal_read_mac(cal->mac, 0);
            /* RX discriminator: run PARTIAL calibration seeded with the RF
             * record the IDF v6.1.1 wifi/scan reference firmware wrote to the
             * phy_init partition (0xF000) - the boot that scans 9 APs on this
             * board. A warm IDF boot runs exactly this mode with this data. */
            {
                extern const unsigned char s_phy_init_flash[4096];
                memcpy(cal, s_phy_init_flash, sizeof(esp_phy_calibration_data_t) < 4096
                       ? sizeof(esp_phy_calibration_data_t) : 4096);
            }
            /* TX needs the full RF calibration: PARTIAL skips the TX-chain items and
 * leaves the radio able to receive but unable to transmit - exactly the
 * "beacons land, auth never leaves" symptom. The IDF control firmware ran
 * a FULL calibration on its first boot here and joined in 70ms. */
    {
        uint32_t c1 = OSAL_REG32(0x20109C00u + 0x14u);
        uint32_t lc = OSAL_REG32(0x2010F000u + 0x18u);
        uint32_t mc = OSAL_REG32(0x20587000u + 0x1e0u);
        uint32_t fo = OSAL_REG32(0x20109C00u + 0x08u);
        ets_printf("[phyen] clkchk conf1=%08x lpcon18=%08x mconf=%08x fo=%08x req=%d lp=%d\n",
                   (unsigned)c1, (unsigned)lc, (unsigned)mc, (unsigned)fo,
                   ((c1 & 0x38E5FFu) == 0x38E5FFu) ? 1 : 0,
                   ((lc & 7u) == 7u) ? 1 : 0);
        ets_printf("[phyen] clk2 test=%08x conf=%08x pst=%08x lpfo=%08x lppst=%08x pmu14=%08x\n",
                   (unsigned)OSAL_REG32(0x20109C00u + 0x00u),
                   (unsigned)OSAL_REG32(0x20109C00u + 0x04u),
                   (unsigned)OSAL_REG32(0x20109C00u + 0x0cu),
                   (unsigned)OSAL_REG32(0x2010F000u + 0x1cu),
                   (unsigned)OSAL_REG32(0x2010F000u + 0x20u),
                   (unsigned)OSAL_REG32(0x20704000u + 0x14u));
    }
    ets_printf("[phyen] reg_phy enter\n");
    int cal_rc = register_chipv7_phy(&phy_init_data, cal, PHY_RF_CAL_FULL);
    ets_printf("[phyen] reg_phy done rc=%d\n", cal_rc);
            /* [S31-PHYCAL probe - NOT for commit] calibration verdict + the
             * phy SRAM tables the TX path consumes: rc, the cal record's
             * head (checksum+rf results) and phy_param's head (TX power
             * tables). */
            {
                extern int ets_printf(const char *, ...);
                extern const unsigned char phy_param[];
                ets_printf("[PHYCAL] rc=%d\n", cal_rc);
                const unsigned char *c = (const unsigned char *)cal;
                for (int i = 0; i < 64; i += 16) {
                    ets_printf("[PHYCAL] cal+%02x %02x %02x %02x %02x %02x %02x %02x %02x %02x %02x %02x %02x %02x %02x %02x %02x\n", i,
                        c[i], c[i+1], c[i+2], c[i+3], c[i+4], c[i+5], c[i+6], c[i+7],
                        c[i+8], c[i+9], c[i+10], c[i+11], c[i+12], c[i+13], c[i+14], c[i+15]);
                }
                for (int i = 0; i < 128; i += 16) {
                    ets_printf("[PHYCAL] pp+%02x %02x %02x %02x %02x %02x %02x %02x %02x %02x %02x %02x %02x %02x %02x %02x %02x\n", i,
                        phy_param[i], phy_param[i+1], phy_param[i+2], phy_param[i+3],
                        phy_param[i+4], phy_param[i+5], phy_param[i+6], phy_param[i+7],
                        phy_param[i+8], phy_param[i+9], phy_param[i+10], phy_param[i+11],
                        phy_param[i+12], phy_param[i+13], phy_param[i+14], phy_param[i+15]);
                }
                /* [S31-LPCLK probe - NOT for commit] the BT scheduler paces
                 * off the LP main timer; a frozen timer hangs ble.Init's
                 * EvSync wait and silences every scheduled TX slot. */
                {
                    volatile uint32_t *rt = (volatile uint32_t *)0x20800000u;
                    rt[0x10u / 4u] = 1u << 27; /* main_timer_update */
                    unsigned l0 = rt[0x14u / 4u], h0 = rt[0x18u / 4u];
                    ets_delay_us(600000u);
                    rt[0x10u / 4u] = 1u << 27;
                    unsigned l1 = rt[0x14u / 4u], h1 = rt[0x18u / 4u];
                    ets_printf("[LPCLK] t0=%08x%08x t1=%08x%08x %s\n",
                        h0, l0, h1, l1,
                        (l1 != l0 || h1 != h0) ? "ADVANCES" : "FROZEN");
                }
                /* [S31-SYSCLK probe - NOT for commit] the SYSTIMER (XTAL/2.5
                 * = 16 MHz nominal) paces ble.Init's event waits via the
                 * runtime clock. Measure the actual rate against the
                 * CPU-referenced ets_delay_us second. */
                {
                    volatile uint32_t *clkrst = (volatile uint32_t *)0x20587120u;
                    volatile uint32_t *conf = (volatile uint32_t *)0x20399000u;
                    volatile uint32_t *op = (volatile uint32_t *)0x20399004u;
                    volatile uint32_t *lo = (volatile uint32_t *)0x20399044u;
                    uint32_t v = *clkrst;
                    v &= ~(1u << 3);
                    v |= (1u << 0) | (1u << 4);
                    *clkrst = v;
                    *conf |= (1u << 30) | (1u << 31);
                    *op = 1u << 30;
                    for (unsigned g = 0; g < 4096u && !((*op >> 29) & 1u); g++) {
                    }
                    unsigned s0 = *lo;
                    ets_delay_us(1000000u);
                    *op = 1u << 30;
                    for (unsigned g = 0; g < 4096u && !((*op >> 29) & 1u); g++) {
                    }
                    unsigned s1 = *lo;
                    ets_printf("[SYSCLK] 1s=%u ticks (16M nominal, delta=%d)\n",
                        s1 - s0, (int)(s1 - s0) - 16000000);
                }
            }
            extern void phy_version_print(void);
            phy_version_print();
        }
        s_phy_calibrated = true;
    } else {
        phy_wakeup_init();
    }
    /* Modem clock/power state is owned by llgo_osal_wifi_clock_enable
     * (the IDF modem_clock_module_enable set); phy_enable writes no clock
     * registers of its own. */
    /* The wifi-side RF calls stay out of the BT-only phy path: IDF's BTDM
     * blob calls esp_phy_enable(PHY_MODEM_BT) directly - its wifi adapter
     * wrapper (phy_wifi_enable_set + WIFI tracking) is discarded at link
     * time in the BT-only build (bt_spp_acceptor_demo.map). phy_wifi_enable
     * _set(1) configures the WIFI front end / wifi-BB domain, and without a
     * following esp_wifi bring-up the wifi-BB APB endpoint stays wedged:
     * the first wifi-AGC read (0x20107cd0, bt_agc_gain_set inside
     * bt_bb_v2_rx_set) hangs the whole HP bus. phy_param_track_tot uses the
     * BLE/I154 side, matching a BT-only session. */
    extern void phy_param_track_tot(bool en_wifi, bool en_ble_154);
    phy_param_track_tot(false, true);
    /* Wifi-side enable contract - IDF esp32s31 esp_adapter
     * esp_phy_enable_wrapper runs esp_phy_enable(PHY_MODEM_WIFI) +
     * phy_wifi_enable_set(1) + set_bb_wdg(true,false,0x18,0xaa,...). The
     * enable_set gates the PHY front end for wifi: without it the radio
     * never raises a MAC interrupt - TX and RX both silent, a full scan
     * hears zero APs (board-proven). phy_param_track_tot above tracks the
     * BLE side only for the BT session; the wifi front end needs its own
     * tracker as well. */
    {
        extern void phy_wifi_enable_set(uint8_t enable);
        extern int ets_printf(const char *, ...);
        phy_wifi_enable_set(1);
        ets_printf("[phyen] wifi_enable_set done\n");
        phy_param_track_tot(true, true);
        ets_printf("[phyen] wifi track done\n");
        set_bb_wdg(true, false, 0x18, 0xaa, false, false, false);
        ets_printf("[phyen] wdg done\n");
    }
    /* BB watchdog: IDF arms it (busy_chk 0x18/0xaa) to catch RX/TX panics
     * under coex, and its radio never sits idle enough to fill the counter.
     * The baremetal radio idles hard, the decay-to-wedge shape (radio alive
     * for the first ~12s, then scans go quiet, firmware frozen by ~23s)
     * tracks a counter filling to 0x18, so the BB watchdog stays cleared
     * until the page-scan path is proven. */
    set_bb_wdg(false, false, 0, 0, false, false, true);

    /* RF window over: put every watchdog back the way the window found it.
     * The MWDT restore carries the CONF_UPDATE latch bit so a re-armed
     * timer watchdog re-latches its stages. */
    for (int tg = 0; tg < 2; tg++) {
        w = (volatile uint32_t *)(0x20580000u + (uint32_t)tg * 0x1000u);
        w[0x64u / 4u] = 0xFFFFFFFFu;                              /* WKEY unlock */
        w[0x48u / 4u] = (w[0x48u / 4u] & ~(1u << 31)) | wdt_en[tg] | (1u << 22);
    }
    w = (volatile uint32_t *)0x20801000u;
    w[0x18u / 4u] = 0xFFFFFFFFu;                                  /* WKEY */
    w[0x00u / 4u] = (w[0x00u / 4u] & ~(1u << 31)) | wdt_en[2];
}

void llgo_osal_phy_disable(void) {
    phy_wifi_enable_set(0);
    llgo_osal_note_stub("phy_disable");
}

int llgo_osal_phy_update_country_info(const char *country) {
    (void)country;
    llgo_osal_note_stub("phy_update_country_info");
    return 1; /* IDF: true unless the power table update failed */
}

void llgo_osal_wifi_reset_mac_impl(void);  /* clocks_ll::reset_wifi_mac */

void llgo_osal_wifi_reset_mac(void) {
    llgo_osal_wifi_reset_mac_impl();
}

/* wifi_clock_enable = the IDF modem_clock_module_enable set for the
 * PHY / PHY_CALIBRATION / WIFI modules (S31):
 *   - MODEM_SYSCON.clk_conf (+0x04): |= 0x00201002 (i2c_mst_160m etc.;
 *     OR so BT-side modem_sec/ble_timer/etm bits stay);
 *   - MODEM_SYSCON.clk_conf_force_on (+0x08) = 0;
 *   - MODEM_SYSCON.clk_conf_power_st (+0x0c) = 0x64646400 (per-domain ICG
 *     map = modem_clock_domain_icg_config defaults);
 *   - MODEM_SYSCON.clk_conf1 (+0x14) = 0x3BE7FF (PHY + PHY_CALIBRATION +
 *     WIFI clock deps; IDF asserts PHY_INIT_MODEM_CLOCK_REQUIRED_BITS
 *     0x38E5FF, a subset);
 *   - MODEM_LPCON.clk_conf (+0x18) = 0x7 (wifipwr|coex|i2c_mst),
 *     force_on (+0x1c) = 0x4, power_st (+0x20) = 0x66660000.
 * Without these gates the wifi MAC block gets no clock and never asserts
 * its interrupt (the first scan attempt hung exactly there). */
#define OSAL_MODEMSYS_BASE 0x20109C00u /* MODEM_BASE(0x20100000)+0x9c00 */

/* Clock bring-up, transcribed from esp-hal esp-radio's esp32s31
 * radio_clocks (the reference that works on this chip):
 *   clocks_ll::init_clocks():
 *     HP_SYS_CLKRST.modem_conf: apb|clk|pll on, xtal off  - written TWICE,
 *       the second time also selecting modem_clk_source_sel (PLL).
 *       Bit map (soc/hp_sys_clkrst_struct.h:3580-3605):
 *         0 apb, 1 rst_en, 2 clk, 3 clk_source_sel, 4 pll, 5 xtal
 *     MODEM_SYSCON.clk_conf1: clk_wifibb_80x1_en (bit7 of 0..10 block).
 *   clocks_ll::enable_wifi(): clk_conf1 modem_syscon_clk_conf(+0x04)?
 *     -> esp-radio writes the ten clk_wifi / wifibb bits of clk_conf1(+0x14).
 *   enable_coex(): MODEM_LPCON.clk_conf(+0x18) clk_coex_en (bit1).
 * esp-radio's comment: every radio and the PHY need the modem on the PLL
 * clock and clk_wifibb_80x1_en *before their first register access*.
 */
#define OSAL_MODEM_LPCON_BASE 0x2010F000u /* MODEM_PWR_BASE(0x2010D000)+0x2000 */

void llgo_osal_wifi_clock_enable(void) {
    /* 1. Power up BBPLL (480M/160M) per IDF clk_ll_bbpll_enable() */
    extern void ets_delay_us(uint32_t us);
    OSAL_REG32(0x20704000u + 0x0f4u) |= (1u << 28) | (1u << 24); /* TIE_HIGH_XPD_BBPLL | _I2C */
    OSAL_REG32(0x20704000u + 0x0f4u) |= (1u << 20);              /* TIE_HIGH_GLOBAL_BBPLL_ICG */
    OSAL_REG32(0x20589000u + 0x000u) |= (1u << 30);              /* HP_SPLL_480M_CLK_EN */
    OSAL_REG32(0x20704000u + 0x01cu) |= (1u << 28) | (1u << 24); /* HP_ACTIVE_XPD_BBPLL | _I2C */
    ets_delay_us(100);

    /* 2. Enable ref_160m & modem root clock, then 3-step switch to PLL + XTAL */
    OSAL_REG32(0x20587000u + 0x040u) |= 1u;
    OSAL_REG32(0x20587000u + 0x180u) |= (1u << 8); /* reg_ref_160m_clk_en */
    uint32_t conf = OSAL_REG32(0x20587000u + 0x1e0u);
    conf |= (1u << 0) | (1u << 2) | (1u << 4); /* apb | clk | pll */
    conf &= ~((1u << 1) | (1u << 5));          /* rst_en=0, xtal_clk=0 */
    OSAL_REG32(0x20587000u + 0x1e0u) = conf;
    conf |= (1u << 3);                         /* modem_clk_source_sel = PLL */
    OSAL_REG32(0x20587000u + 0x1e0u) = conf;
    conf |= (1u << 5);                         /* re-enable modem_xtal_clk_en */
    OSAL_REG32(0x20587000u + 0x1e0u) = conf;

    /* The blob calls this around every radio window, so every write below
     * stores the full IDF modem_clock state (idempotent): the clk_conf1
     * 0x3BE7FF / LPCON 0x7 values must survive a re-call after
     * phy_enable has run. */
    {
        /* IDF pulses rst_wifibb before enabling the BB clocks
         * (modem_clock_wifi_bb_configure); once per boot is enough. */
        static int s_wifibb_rst_done;
        if (!s_wifibb_rst_done) {
            s_wifibb_rst_done = 1;
            OSAL_REG32(OSAL_MODEMSYS_BASE + 0x10u) |= (1u << 8);
            for (volatile int i = 0; i < 100; i++) {
            }
            OSAL_REG32(OSAL_MODEMSYS_BASE + 0x10u) &= ~(1u << 8);
        }
    }
    OSAL_REG32(OSAL_MODEMSYS_BASE + 0x00u) |= 0x3E001000u;
    OSAL_REG32(OSAL_MODEMSYS_BASE + 0x04u) |= 0x7E601002u;
    OSAL_REG32(OSAL_MODEMSYS_BASE + 0x08u) |= 0x0000001Fu;
    OSAL_REG32(OSAL_MODEMSYS_BASE + 0x0cu) = 0x64646400u;
    /* clk_conf1: IDF's PHY + PHY_CALIBRATION + WIFI clock deps
     * (0x38E5FF required bits plus wifimac/bt_apb/btbb) = 0x3BE7FF,
     * plus fe_20m/fe_40m (bits 11/12): esp-phy's esp32s31 enable_phy
     * sets the full front-end clock group (fe_apb, fe_20m, fe_40m,
     * fe_80m, fe_160m, fe_dac, fe_pwdet_adc, fe_adc) and wraps the
     * calibration in with_calibration_clocks, which also forces
     * clk_conf bit 28 (clk_modem_sec_apb_en).
     * LPCON clk_conf: wifipwr | coex | i2c_mst = 0x7. */
    OSAL_REG32(OSAL_MODEMSYS_BASE + 0x14u) = 0x003FFFFFu;
    OSAL_REG32(OSAL_MODEM_LPCON_BASE + 0x18u) = 0x0000000Fu;
    OSAL_REG32(OSAL_MODEM_LPCON_BASE + 0x1cu) = 0x00000007u;
    OSAL_REG32(OSAL_MODEM_LPCON_BASE + 0x20u) = 0x66660000u;
    /* PMU_HP_ACTIVE_ICG_MODEM_REG.DIG_ICG_MODEM_CODE (0x20704014 bits
     * 31:30) selects which bit of the clk_conf_power_st st_map applies to
     * the modem clock domains. Reset value 0 = SLEEP; the st_maps written
     * above (0x64646400) carry no SLEEP bit, so with code 0 every modem
     * clock is gated regardless of clk_conf1. IDF's pmu_init sets it to
     * ACTIVE(2) and pulses the IMM latch. */
    /* PMU registers survive soft reset; clear DIG_ICG_MODEM_CODE back to
     * SLEEP(0) so the v114 wide state is reproduced exactly (v114's PMU
     * dump had 0x20704014 = 0). */
    OSAL_REG32(0x20704000u + 0x14u) |= 0x80000000u;
    OSAL_REG32(0x20704000u + 0x104u) = (1u << 31);
}

/* wifi_reset_mac, same reference: pulse MODEM_SYSCON.modem_rst_conf
 * .rst_wifimac (bit 9, reg +0x10). */
void llgo_osal_wifi_reset_mac_impl(void) {
    extern int ets_printf(const char *, ...);
    ets_printf("[macrst] reset_wifi_mac pulse\n");
    OSAL_REG32(OSAL_MODEMSYS_BASE + 0x10u) |= (1u << 9);
    for (volatile int i = 0; i < 100; i++) {
    }
    OSAL_REG32(OSAL_MODEMSYS_BASE + 0x10u) &= ~(1u << 9);
}

void llgo_osal_wifi_clock_disable(void) {
    /* Full-power policy (see enable): never gate modem clocks per window.
     * The old partial clears switched the BB's APB/core clocks off under a
     * running controller during scan windows. */
}

void llgo_osal_wifi_rtc_enable_iso(void) {
    /* S31 IDF glue: empty function */
}

void llgo_osal_wifi_rtc_disable_iso(void) {
    /* S31 IDF glue: empty function */
}

/* _wifi_pm_sleep_lock_acquire/release: CONFIG_PM only; stubs (IDF returns
 * ESP_OK-shaped no-ops with PM off).
 */
void llgo_osal_wifi_pm_sleep_lock_acquire(void) {}
void llgo_osal_wifi_pm_sleep_lock_release(void) {}

/* ---- NVS: stubs that fail like a missing NVS partition ---- */

/* PHY calibration data is not persisted on P1: every boot recalibrates (the
 * blob treats nvs failures as "no stored data" and uses defaults). Wired to
 * the llgo NVS port only when a demo needs persisted calibration.
 */
/* The IDF adapter (esp32s31/esp_adapter.c) forwards the blob's NVS entries
 * straight to nvs_flash, so the blob sees real nvs_flash return codes:
 * ESP_OK (0) for opens/sets/commits, ESP_ERR_NVS_NOT_FOUND (0x1102) for a
 * missing key. The blob distinguishes them (config readers branch on
 * NOT_FOUND and use defaults), so the values must be exact. */
#define OSAL_NVS_OK 0
#define OSAL_NVS_NOT_FOUND 0x1102 /* ESP_ERR_NVS_NOT_FOUND */

int llgo_osal_nvs_set_i8(uint32_t h, const char *k, int8_t v) { (void)h; (void)k; (void)v; return OSAL_NVS_OK; }
int llgo_osal_nvs_get_i8(uint32_t h, const char *k, int8_t *v) { (void)h; (void)k; (void)v; return OSAL_NVS_NOT_FOUND; }
int llgo_osal_nvs_set_u8(uint32_t h, const char *k, uint8_t v) { (void)h; (void)k; (void)v; return OSAL_NVS_OK; }
int llgo_osal_nvs_get_u8(uint32_t h, const char *k, uint8_t *v) { (void)h; (void)k; (void)v; return OSAL_NVS_NOT_FOUND; }
int llgo_osal_nvs_set_u16(uint32_t h, const char *k, uint16_t v) { (void)h; (void)k; (void)v; return OSAL_NVS_OK; }
int llgo_osal_nvs_get_u16(uint32_t h, const char *k, uint16_t *v) { (void)h; (void)k; (void)v; return OSAL_NVS_NOT_FOUND; }
/* nvs_open must SUCCEED even with no storage behind it: wifi_init_process
 * aborts its attach chain (wifi_lmac_init and the scan-object setup the
 * beacon path dereferences) when wifi_nvs_init reports failure, and the
 * vendor IDF run only works because its NVS partition opens. Reads still
 * return NOT_FOUND so the blob falls back to defaults / full calibration;
 * writes succeed into the void (P1 does not persist). */
int llgo_osal_nvs_open(const char *name, unsigned int mode, uint32_t *out) {
    (void)name;
    (void)mode;
    *out = 1; /* fake handle */
    return 0;
}
void llgo_osal_nvs_close(uint32_t h) { (void)h; }
int llgo_osal_nvs_commit(uint32_t h) { (void)h; return OSAL_NVS_OK; }
int llgo_osal_nvs_set_blob(uint32_t h, const char *k, const void *v, size_t l) { (void)h; (void)k; (void)v; (void)l; return OSAL_NVS_OK; }
int llgo_osal_nvs_get_blob(uint32_t h, const char *k, void *v, size_t *l) { (void)h; (void)k; (void)v; (void)l; return OSAL_NVS_NOT_FOUND; }
int llgo_osal_nvs_erase_key(uint32_t h, const char *k) { (void)h; (void)k; return OSAL_NVS_NOT_FOUND; }

/* ---- COEX: the blob was built with CONFIG_ESP_COEX_SW_COEXIST_ENABLE=y
 * (pinned sdkconfig.h line 603), so these forward to the real libcoexist
 * scheduler instead of stubs - the wifi pm module registers ROM callbacks
 * that dereference the coex state, and stubbing init left that state NULL
 * (crash inside pm_coex_recalculate_wifi_time_slice on the first scan). */

#include "private/esp_coexist_adapter.h"
#include "private/esp_coexist_internal.h"

/* The coex os-adapter table (the ESP-IDF esp_coex_adapter.c shape, every
 * function resolved to this OSAL's primitives). llgo does not run the IDF
 * ESP_SYSTEM_INIT_FN(init_coexist) constructor that registers it, so the
 * demo's esp_wifi_init does it by hand. */
static void osal_coex_task_yield_from_isr(void) { llgo_osal_task_yield_from_isr(); }
static void *osal_coex_semphr_create(uint32_t max, uint32_t init) { return llgo_osal_semphr_create(max, init); }
static void osal_coex_semphr_delete(void *sem) { llgo_osal_semphr_delete(sem); }
/* espradio parity (ref/espradio_osi.c): _semphr_take_from_isr is a
 * non-blocking take (tick 0), _semphr_give_from_isr a real give. These coex
 * callbacks run from task context (coex scheduling), never the MAC HW ISR,
 * so the Go-backed semaphore primitives are safe here. */
static int32_t osal_coex_semphr_take_from_isr(void *sem, void *hptw) { (void)hptw; return llgo_osal_semphr_take(sem, 0); }
static int32_t osal_coex_semphr_give_from_isr(void *sem, void *hptw) { (void)hptw; return llgo_osal_semphr_give(sem); }
static int32_t osal_coex_semphr_take(void *sem, uint32_t tick) { return llgo_osal_semphr_take(sem, tick); }
static int32_t osal_coex_semphr_give(void *sem) { return llgo_osal_semphr_give(sem); }
static int osal_coex_is_in_isr(void) { return llgo_osal_is_from_isr_context(); }
static void *osal_coex_malloc_internal(size_t size) { return osal_arena_malloc(size); }
static void osal_coex_free(void *p) { osal_arena_free(p); }
static int64_t osal_coex_esp_timer_get_time(void) { return llgo_osal_esp_timer_get_time(); }
static bool osal_coex_env_is_chip(void) { return llgo_osal_env_is_chip(); }
static void osal_coex_timer_disarm(void *t) { llgo_osal_timer_disarm(t); }
static void osal_coex_timer_done(void *t) { llgo_osal_timer_done(t); }
static void osal_coex_timer_setfn(void *t, void *fn, void *arg) { llgo_osal_timer_setfn(t, fn, arg); }
static void osal_coex_timer_arm_us(void *t, uint32_t us, bool repeat) { llgo_osal_timer_arm_us(t, us, repeat ? 1 : 0); }
static int osal_coex_debug_matrix_init(int event, int signal, bool rev) { (void)event; (void)signal; (void)rev; return 0; }
static int osal_coex_xtal_freq_get(void) { return (int)rtc_clk_xtal_freq_get(); }

coex_adapter_funcs_t g_coex_adapter_funcs = {
    ._version = COEX_ADAPTER_VERSION,
    ._task_yield_from_isr = osal_coex_task_yield_from_isr,
    ._semphr_create = osal_coex_semphr_create,
    ._semphr_delete = osal_coex_semphr_delete,
    ._semphr_take_from_isr = osal_coex_semphr_take_from_isr,
    ._semphr_give_from_isr = osal_coex_semphr_give_from_isr,
    ._semphr_take = osal_coex_semphr_take,
    ._semphr_give = osal_coex_semphr_give,
    ._is_in_isr = osal_coex_is_in_isr,
    ._malloc_internal = osal_coex_malloc_internal,
    ._free = osal_coex_free,
    ._esp_timer_get_time = osal_coex_esp_timer_get_time,
    ._env_is_chip = osal_coex_env_is_chip,
    ._timer_disarm = osal_coex_timer_disarm,
    ._timer_done = osal_coex_timer_done,
    ._timer_setfn = osal_coex_timer_setfn,
    ._timer_arm_us = osal_coex_timer_arm_us,
    ._debug_matrix_init = osal_coex_debug_matrix_init,
    ._xtal_freq_get = osal_coex_xtal_freq_get,
    ._magic = COEX_ADAPTER_MAGIC,
};

extern int coex_init(void);
extern void coex_disable(void);
extern int coex_enable(void);
extern void coex_deinit(void);
extern uint32_t coex_status_get(uint8_t bitmap);
extern int coex_schm_register_callback(coex_schm_callback_type_t type, void *callback);

extern void coex_condition_set(uint32_t type, bool dissatisfy);
extern int coex_wifi_request(uint32_t event, uint32_t latency, uint32_t duration);
extern int coex_wifi_release(uint32_t event);
extern int coex_wifi_channel_set(uint8_t primary, uint8_t secondary);
extern int coex_event_duration_get(uint32_t event, uint32_t *duration);
extern int coex_pti_get(uint32_t event, uint8_t *pti);
extern void coex_schm_status_bit_clear(uint32_t type, uint32_t status);
extern void coex_schm_status_bit_set(uint32_t type, uint32_t status);
extern int coex_schm_interval_set(uint32_t interval);
extern uint32_t coex_schm_interval_get(void);
extern uint8_t coex_schm_curr_period_get(void);
extern void *coex_schm_curr_phase_get(void);
extern int coex_schm_process_restart(void);

extern int coex_register_start_cb(int (*cb)(void));
extern int coex_schm_flexible_period_set(uint8_t period);
extern uint8_t coex_schm_flexible_period_get(void);
extern void *coex_schm_get_phase_by_idx(int idx);
/* coex_condition_set / coex_configure_preemption_end_cb exist only with a
 * BT side present; the WiFi-only P1 build has no caller that observes them,
 * so they stay local no-ops. */
void coex_condition_set(uint32_t type, bool dissatisfy) { (void)type; (void)dissatisfy; }
int coex_configure_preemption_end_cb(bool is_register, int (*cb)(uint32_t)) { (void)is_register; (void)cb; return 0; }

/* IDF-parity note: the golden control firmware runs scan with the coex
 * environment completely un-armed - its ROM slots (coexist_funcs,
 * coex_schm_env_ptr, coex_env_ptr) read zero through the scan window and
 * its log never prints the coex_init version banner. Arming coex here
 * (calling coex_init()) made the schm periodic dispatch walk into the
 * BT/I154 NULL callbacks and crash the timer task. The blob skips coex
 * when these entries answer as un-armed, so mirror that. */
/* Firmware-internal schm trace: a small ring of (tag, a0, a1, ret) for
 * every schm and status entry, printed by the periodic stats
 * hook (llgo_osal_schm_trace_dump). This makes the phase rotation and the
 * callback selection visible without gdb. */
#define SCHMTRACE_N 32
static uint8_t s_schm_tag[SCHMTRACE_N];
static uint32_t s_schm_a0[SCHMTRACE_N];
static uint32_t s_schm_a1[SCHMTRACE_N];
static int32_t s_schm_ret[SCHMTRACE_N];
static volatile uint32_t s_schm_n;
void llgo_osal_schm_rec_pub(uint8_t tag, uint32_t a0, uint32_t a1, int32_t ret);
static void schm_rec(uint8_t tag, uint32_t a0, uint32_t a1, int32_t ret) {
    uint32_t i = s_schm_n % SCHMTRACE_N;
    s_schm_tag[i] = tag;
    s_schm_a0[i] = a0;
    s_schm_a1[i] = a1;
    s_schm_ret[i] = ret;
    s_schm_n++;
}
void llgo_osal_schm_rec_pub(uint8_t tag, uint32_t a0, uint32_t a1, int32_t ret) {
    schm_rec(tag, a0, a1, ret);
}

/* Fault-time read access to the callback ring: the last entry the blob
 * dispatched before a synchronous fault. */
void llgo_osal_schm_ring_get(uint32_t *out_n, uint8_t *out_tag,
                             uint32_t *out_a0, uint32_t *out_a1) {
    *out_n = s_schm_n;
    for (int i = 0; i < SCHMTRACE_N; i++) {
        out_tag[i] = s_schm_tag[i];
        out_a0[i] = s_schm_a0[i];
        out_a1[i] = s_schm_a1[i];
    }
}

/* 1 ms-granularity wdev sampler: called from the Go 1 ms tick. Records
 * (pp_wdev_funcs, its 0x4d0 field) whenever either changes, into a ring,
 * so the transient NULL window around the deinit/init rebuild is visible
 * after the fact. */
#define WDEVRING_N 64
static uint32_t s_wdev_wf[WDEVRING_N];
static uint32_t s_wdev_f4d0[WDEVRING_N];
static volatile uint32_t s_wdev_n;
static uint32_t s_wdev_last_wf;
static uint32_t s_wdev_last_f4d0 = 0xdeadbeefu;
void llgo_osal_wdev_ring_note(void) {
    llgo_osal_coextbl_note();
    volatile unsigned *pp = (volatile unsigned *)0x2f07ff48u;
    unsigned wf = *pp;
    unsigned f = 0xdeadbeefu;
    if (wf >= 0x2f000000u && wf < 0x2f080000u) {
        f = ((volatile unsigned *)wf)[0x4d0 / 4];
    }
    if (wf != s_wdev_last_wf || f != s_wdev_last_f4d0) {
        uint32_t i = s_wdev_n % WDEVRING_N;
        s_wdev_wf[i] = wf;
        s_wdev_f4d0[i] = f;
        s_wdev_n++;
        s_wdev_last_wf = wf;
        s_wdev_last_f4d0 = f;
    }
}
void llgo_osal_wdev_ring_dump(void) {
    char b[96];
    uint32_t total = s_wdev_n;
    uint32_t start = total > WDEVRING_N ? total - WDEVRING_N : 0;
    int n = snprintf(b, sizeof b, "wifi-raw: wdevring total=%u\n", (unsigned)total);
    write(1, b, (size_t)n);
    for (; start < total; start++) {
        uint32_t i = start % WDEVRING_N;
        n = snprintf(b, sizeof b, "wifi-raw:  wdevring[%u] wf=%x f4d0=%x\n",
                     (unsigned)start, (unsigned)s_wdev_wf[i],
                     (unsigned)s_wdev_f4d0[i]);
        write(1, b, (size_t)n);
    }
}

void llgo_osal_schm_trace_dump(void) {
    char b[112];
    uint32_t total = s_schm_n;
    uint32_t show = SCHMTRACE_N > 24 ? 24 : SCHMTRACE_N;
    uint32_t start = total > show ? total - show : 0;
    int n = snprintf(b, sizeof b, "wifi-raw: schm ops total=%u\n", (unsigned)total);
    write(1, b, (size_t)n);
    for (; start < total; start++) {
        uint32_t i = start % SCHMTRACE_N;
        n = snprintf(b, sizeof b, "wifi-raw:  schm[%u] t%u a0=%x a1=%x ret=%x\n",
                     (unsigned)start, s_schm_tag[i], (unsigned)s_schm_a0[i],
                     (unsigned)s_schm_a1[i], (unsigned)s_schm_ret[i]);
        write(1, b, (size_t)n);
    }
    /* live schm env: [0]=wifi cb, [1]/[2]=bt/i154, +0x10=guard/scheme */
    volatile unsigned *env = (volatile unsigned *)0x2f0006a4u;
    n = snprintf(b, sizeof b,
                 "wifi-raw:  schm_env cb0=%x cb1=%x cb2=%x f10=%x f14=%x\n",
                 (unsigned)env[0], (unsigned)env[1], (unsigned)env[2],
                 (unsigned)env[4], (unsigned)env[5]);
    write(1, b, (size_t)n);
}

int llgo_osal_coex_init(void) { return coex_init(); }
void llgo_osal_coex_deinit(void) { coex_deinit(); }
int llgo_osal_coex_enable(void) { return coex_enable(); }
void llgo_osal_coex_disable(void) { coex_disable(); }
/* With coex un-armed (IDF parity: the golden firmware never calls
 * coex_init) the schm state must report idle, or scan_op_end restarts the
 * schm cycle (pm_on_coex_schm_process_restart) and the phase rotation
 * dispatches into the static-zero BT/I154 callbacks. The libcoexist
 * forward would answer from half-initialized state here, so answer the
 * idle bitmap directly. */
uint32_t llgo_osal_coex_status_get(void) {
    uint32_t ret = coex_status_get(COEX_STATUS_GET_WIFI_BITMAP);
    schm_rec(3, COEX_STATUS_GET_WIFI_BITMAP, 0, (int32_t)ret);
    return ret;
}
void llgo_osal_coex_condition_set(uint32_t type, bool dissatisfy) { (void)type; (void)dissatisfy; }
int llgo_osal_coex_wifi_request(uint32_t event, uint32_t latency, uint32_t duration) {
    int ret = coex_wifi_request(event, latency, duration);
    schm_rec(5, event, duration, (int32_t)ret);
    return ret;
}
int llgo_osal_coex_wifi_release(uint32_t event) {
    int ret = coex_wifi_release(event);
    schm_rec(6, event, 0, (int32_t)ret);
    return ret;
}
int llgo_osal_coex_wifi_channel_set(uint8_t primary, uint8_t secondary) { return coex_wifi_channel_set(primary, secondary); }
int llgo_osal_coex_event_duration_get(uint32_t event, uint32_t *duration) { return coex_event_duration_get(event, duration); }
int llgo_osal_coex_pti_get(uint32_t event, uint8_t *pti) { return coex_pti_get(event, pti); }
void llgo_osal_coex_schm_status_bit_clear(uint32_t type, uint32_t status) { coex_schm_status_bit_clear(type, status); }
void llgo_osal_coex_schm_status_bit_set(uint32_t type, uint32_t status) { coex_schm_status_bit_set(type, status); }
int llgo_osal_coex_schm_interval_set(uint32_t interval) { return coex_schm_interval_set(interval); }
uint32_t llgo_osal_coex_schm_interval_get(void) { return coex_schm_interval_get(); }
uint8_t llgo_osal_coex_schm_curr_period_get(void) { return coex_schm_curr_period_get(); }
void *llgo_osal_coex_schm_curr_phase_get(void) { return coex_schm_curr_phase_get(); }
/* Forwarded to libcoexist now that coex_init arms it (wifi_api.c): the
 * schm callback table is populated by coex_schm_init, so the phase
 * callback registered here actually dispatches. The record-only stubs
 * this replaces left the connect scan's chm ops without a grant - each
 * op ran out to chm_end_op_timeout and the scan machine bailed. */
int llgo_osal_coex_schm_process_restart(void) {
    int ret = coex_schm_process_restart();
    schm_rec(1, 0, 0, (int32_t)ret);
    return ret;
}
int llgo_osal_coex_schm_register_cb(int kind, int (*cb)(int)) {
    int ret = coex_schm_register_callback(kind, (void *)(uintptr_t)cb);
    schm_rec(2, (uint32_t)kind, (uint32_t)(uintptr_t)cb, (int32_t)ret);
    return ret;
}
int llgo_osal_coex_register_start_cb(int (*cb)(void)) { return coex_register_start_cb(cb); }
int llgo_osal_coex_schm_flexible_period_set(uint8_t period) { return coex_schm_flexible_period_set(period); }
uint8_t llgo_osal_coex_schm_flexible_period_get(void) { return coex_schm_flexible_period_get(); }
void *llgo_osal_coex_schm_get_phase_by_idx(int idx) { return coex_schm_get_phase_by_idx(idx); }
int llgo_osal_coex_configure_preemption_end_cb(bool is_register, int (*cb)(uint32_t)) { return coex_configure_preemption_end_cb(is_register, cb); }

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

/* Hart-dispatch entries for the cross-core surface: the S31 ROM's BLE
 * controller half calls these from hart 1 (interrupt/idle context), and
 * hart 1 must never execute Go (the fiber runtime, GC and run queue are
 * single-hart). Semaphore state is already a C-side mirror array, so a
 * give from hart 1 goes straight to it; queue sends from hart 1 stage
 * into the C ISR rings the CPU0 recv already drains. */
static uint32_t c_osal_hart(void)
{
    uintptr_t m;
    __asm__ volatile("csrr %0, mhartid" : "=r"(m) :: "memory");
    return (uint32_t)m;
}

int32_t llgo_osal_semphr_give_h(void *sem)
{
    llgo_osal_csem_give((uintptr_t)sem);
    return 1;
}

int32_t llgo_osal_queue_send_h(void *q, void *item, uint32_t tick)
{
    (void)tick;
    if (c_osal_hart() == 1u) {
        extern int32_t llgo_osal_isr_ring_put(uint32_t handle, void *item, uint32_t item_size);
        return llgo_osal_isr_ring_put((uint32_t)(uintptr_t)q, item, 0);
    }
    return llgo_osal_queue_send(q, item, tick);
}

int32_t llgo_osal_queue_send_to_back_h(void *q, void *item, uint32_t tick)
{
    return llgo_osal_queue_send_h(q, item, tick);
}

int32_t llgo_osal_queue_send_to_front_h(void *q, void *item, uint32_t tick)
{
    (void)tick;
    if (c_osal_hart() == 1u) {
        /* front-of-queue order is not preserved by the staging ring; the
         * ROM controller only uses plain sends, so treat this as plain */
        extern int32_t llgo_osal_isr_ring_put(uint32_t handle, void *item, uint32_t item_size);
        return llgo_osal_isr_ring_put((uint32_t)(uintptr_t)q, item, 0);
    }
    return llgo_osal_queue_send_to_front(q, item, tick);
}

/* ---- sleep retention (S31 REGDMA): modem power management; P1 keeps the
 * modem always on, so every attach/detach reports "skipped" (the IDF
 * CONFIG_MAC_BB_PD=n branch returns 1) ---- */

void llgo_osal_regdma_link_set_write_wait_content(void *a, uint32_t b, uint32_t c) { (void)a; (void)b; (void)c; }
void *llgo_osal_sleep_retention_find_link_by_id(int id) { (void)id; return 0; }
int32_t llgo_osal_wifi_bb_sleep_retention_attach(void) { return 1; }
int32_t llgo_osal_wifi_bb_sleep_retention_detach(void) { return 1; }
int32_t llgo_osal_wifi_mac_sleep_retention_attach(void) { return 1; }
int32_t llgo_osal_wifi_mac_sleep_retention_detach(void) { return 1; }

/* ---- misc ---- */

/* lmacTxFrame reads the START wrap's RETURN as the TXOP mask seed
 * (mask = ~(all-ones << ac-width) & ret): a void stub leaves a0
 * garbage and the grant mask comes out nonsense, so nothing ever
 * radiates. The ROM semantic returns the previous stall mask. The
 * osi_funcs field is declared void(*)(void) so the value goes back
 * through a0 with inline asm. */
void llgo_osal_dport_start_wrap(void) {
	__asm__ volatile ("li\ta0, -1");
}
void llgo_osal_dport_end_wrap(void) {}

/* _wifi_disable_ac_ax: HE chips; S31 IDF glue returns false (do not
 * disable). */
bool llgo_osal_wifi_disable_ac_ax(void) { return false; }

/* ---- the table ---- */

wifi_osi_funcs_t g_wifi_osi_funcs = {
    ._version = ESP_WIFI_OS_ADAPTER_VERSION,
    ._env_is_chip = (bool (*)(void))llgo_osal_env_is_chip,
    ._set_intr = llgo_osal_set_intr,
    ._clear_intr = llgo_osal_clear_intr,
    ._set_isr = llgo_osal_set_isr,
    ._ints_on = llgo_osal_ints_on,
    ._ints_off = llgo_osal_ints_off,
    ._is_from_isr = (bool (*)(void))llgo_osal_is_from_isr_context,
    ._spin_lock_create = llgo_osal_spin_lock_create,
    ._spin_lock_delete = llgo_osal_spin_lock_delete,
    ._wifi_int_disable = llgo_osal_wifi_int_disable,
    ._wifi_int_restore = llgo_osal_wifi_int_restore,
    ._task_yield_from_isr = llgo_osal_task_yield_from_isr,
    ._semphr_create = (void *(*)(uint32_t, uint32_t))llgo_osal_semphr_create,
    ._semphr_delete = llgo_osal_semphr_delete,
    ._semphr_take = llgo_osal_semphr_take,
    ._semphr_give = llgo_osal_semphr_give_h,
    ._wifi_thread_semphr_get = (void *(*)(void))llgo_osal_wifi_thread_semphr_get,
    ._mutex_create = (void *(*)(void))llgo_osal_mutex_create,
    ._recursive_mutex_create = (void *(*)(void))llgo_osal_recursive_mutex_create,
    ._mutex_delete = llgo_osal_mutex_delete,
    ._mutex_lock = osal_mutex_lock_c,
    ._mutex_unlock = osal_mutex_unlock_c,
    ._queue_create = (void *(*)(uint32_t, uint32_t))llgo_osal_queue_create,
    ._queue_delete = llgo_osal_queue_delete,
    ._queue_send = llgo_osal_queue_send_h,
    ._queue_send_from_isr = llgo_osal_queue_send_from_isr,
    ._queue_send_to_back = llgo_osal_queue_send_to_back_h,
    ._queue_send_to_front = llgo_osal_queue_send_to_front_h,
    ._queue_recv = llgo_osal_queue_recv_wrap,
    ._queue_msg_waiting = llgo_osal_queue_msg_waiting,
    ._event_group_create = (void *(*)(void))llgo_osal_event_group_create,
    ._event_group_delete = llgo_osal_event_group_delete,
    ._event_group_set_bits = llgo_osal_event_group_set_bits,
    ._event_group_clear_bits = llgo_osal_event_group_clear_bits,
    ._event_group_wait_bits = llgo_osal_event_group_wait_bits,
    ._task_create_pinned_to_core = llgo_osal_task_create_pinned_to_core,
    ._task_create = llgo_osal_task_create,
    ._task_delete = llgo_osal_task_delete,
    ._task_delay = llgo_osal_task_delay,
    ._task_ms_to_tick = llgo_osal_task_ms_to_tick,
    ._task_get_current_task = (void *(*)(void))llgo_osal_task_get_current_task,
    ._task_get_max_priority = llgo_osal_task_get_max_priority,
    ._malloc = (void *(*)(size_t))llgo_osal_malloc,
    ._free = llgo_osal_free,
    ._event_post = (int32_t (*)(const char *, int32_t, void *, size_t, uint32_t))llgo_osal_event_post,
    ._get_free_heap_size = llgo_osal_get_free_heap_size,
    ._rand = llgo_osal_rand,
    ._dport_access_stall_other_cpu_start_wrap = llgo_osal_dport_start_wrap,
    ._dport_access_stall_other_cpu_end_wrap = llgo_osal_dport_end_wrap,
    ._wifi_pm_sleep_lock_acquire = llgo_osal_wifi_pm_sleep_lock_acquire,
    ._wifi_pm_sleep_lock_release = llgo_osal_wifi_pm_sleep_lock_release,
    ._phy_disable = llgo_osal_phy_disable,
    ._phy_enable = llgo_osal_phy_enable,
    ._phy_update_country_info = llgo_osal_phy_update_country_info,
    ._read_mac = llgo_osal_read_mac,
    ._timer_arm = osal_timer_arm_c,
    ._timer_disarm = llgo_osal_timer_disarm,
    ._timer_done = llgo_osal_timer_done,
    ._timer_setfn = llgo_osal_timer_setfn,
    ._timer_arm_us = osal_timer_arm_us_c,
    ._wifi_reset_mac = llgo_osal_wifi_reset_mac,
    ._wifi_clock_enable = llgo_osal_wifi_clock_enable,
    ._wifi_clock_disable = llgo_osal_wifi_clock_disable,
    ._wifi_rtc_enable_iso = llgo_osal_wifi_rtc_enable_iso,
    ._wifi_rtc_disable_iso = llgo_osal_wifi_rtc_disable_iso,
    ._esp_timer_get_time = llgo_osal_esp_timer_get_time,
    ._nvs_set_i8 = llgo_osal_nvs_set_i8,
    ._nvs_get_i8 = llgo_osal_nvs_get_i8,
    ._nvs_set_u8 = llgo_osal_nvs_set_u8,
    ._nvs_get_u8 = llgo_osal_nvs_get_u8,
    ._nvs_set_u16 = llgo_osal_nvs_set_u16,
    ._nvs_get_u16 = llgo_osal_nvs_get_u16,
    ._nvs_open = llgo_osal_nvs_open,
    ._nvs_close = llgo_osal_nvs_close,
    ._nvs_commit = llgo_osal_nvs_commit,
    ._nvs_set_blob = llgo_osal_nvs_set_blob,
    ._nvs_get_blob = llgo_osal_nvs_get_blob,
    ._nvs_erase_key = llgo_osal_nvs_erase_key,
    ._get_random = llgo_osal_get_random,
    ._get_time = llgo_osal_get_time,
    ._random = (unsigned long (*)(void))llgo_osal_random,
    ._slowclk_cal_get = llgo_osal_slowclk_cal_get,
    ._log_write = llgo_osal_log_write,
    ._log_writev = llgo_osal_log_writev,
    ._log_timestamp = llgo_osal_log_timestamp,
    ._malloc_internal = (void *(*)(size_t))llgo_osal_malloc_internal,
    ._realloc_internal = (void *(*)(void *, size_t))llgo_osal_realloc_internal,
    ._calloc_internal = (void *(*)(size_t, size_t))llgo_osal_calloc_internal,
    ._zalloc_internal = (void *(*)(size_t))llgo_osal_zalloc_internal,
    ._wifi_malloc = (void *(*)(size_t))llgo_osal_wifi_malloc,
    ._wifi_realloc = (void *(*)(void *, size_t))llgo_osal_wifi_realloc,
    ._wifi_calloc = (void *(*)(size_t, size_t))llgo_osal_wifi_calloc,
    ._wifi_zalloc = (void *(*)(size_t))llgo_osal_wifi_zalloc,
    ._wifi_create_queue = (void *(*)(int, int))llgo_osal_wifi_create_queue,
    ._wifi_delete_queue = llgo_osal_wifi_delete_queue,
    ._coex_init = llgo_osal_coex_init,
    ._coex_deinit = llgo_osal_coex_deinit,
    ._coex_enable = llgo_osal_coex_enable,
    ._coex_disable = llgo_osal_coex_disable,
    ._coex_status_get = llgo_osal_coex_status_get,
    ._coex_condition_set = llgo_osal_coex_condition_set,
    ._coex_wifi_request = llgo_osal_coex_wifi_request,
    ._coex_wifi_release = llgo_osal_coex_wifi_release,
    ._coex_wifi_channel_set = llgo_osal_coex_wifi_channel_set,
    ._coex_event_duration_get = llgo_osal_coex_event_duration_get,
    ._coex_pti_get = llgo_osal_coex_pti_get,
    ._coex_schm_status_bit_clear = llgo_osal_coex_schm_status_bit_clear,
    ._coex_schm_status_bit_set = llgo_osal_coex_schm_status_bit_set,
    ._coex_schm_interval_set = llgo_osal_coex_schm_interval_set,
    ._coex_schm_interval_get = llgo_osal_coex_schm_interval_get,
    ._coex_schm_curr_period_get = llgo_osal_coex_schm_curr_period_get,
    ._coex_schm_curr_phase_get = llgo_osal_coex_schm_curr_phase_get,
    ._coex_schm_process_restart = llgo_osal_coex_schm_process_restart,
    ._coex_schm_register_cb = llgo_osal_coex_schm_register_cb,
    ._coex_register_start_cb = llgo_osal_coex_register_start_cb,
    ._regdma_link_set_write_wait_content = llgo_osal_regdma_link_set_write_wait_content,
    ._sleep_retention_find_link_by_id = llgo_osal_sleep_retention_find_link_by_id,
    ._coex_schm_flexible_period_set = llgo_osal_coex_schm_flexible_period_set,
    ._coex_schm_flexible_period_get = llgo_osal_coex_schm_flexible_period_get,
    ._coex_schm_get_phase_by_idx = llgo_osal_coex_schm_get_phase_by_idx,
    ._coex_configure_preemption_end_cb = llgo_osal_coex_configure_preemption_end_cb,
#if CONFIG_SOC_WIFI_HE_SUPPORT
    ._wifi_disable_ac_ax = (bool (*)(void))llgo_osal_wifi_disable_ac_ax,
#endif
    ._wifi_bb_sleep_retention_attach = llgo_osal_wifi_bb_sleep_retention_attach,
    ._wifi_bb_sleep_retention_detach = llgo_osal_wifi_bb_sleep_retention_detach,
    ._wifi_mac_sleep_retention_attach = llgo_osal_wifi_mac_sleep_retention_attach,
    ._wifi_mac_sleep_retention_detach = llgo_osal_wifi_mac_sleep_retention_detach,
    ._magic = ESP_WIFI_OS_ADAPTER_MAGIC,
};

/* RF calibration record captured from the board phy_init partition
 * (0xF000, written by the IDF v6.1.1 wifi/scan reference firmware that
 * scans 9 APs on this board). Used to run the PHY calibration in
 * PARTIAL mode like a warm IDF boot instead of FULL field cal. */
const unsigned char s_phy_init_flash[4096] = {
    0x23, 0xa2, 0xe7, 0x18, 0x03, 0xa7, 0x07, 0x0f, 0x13, 0x05, 0x40, 0x06, 0x75, 0x8f, 0x23, 0xa8,
    0xe7, 0x0e, 0x97, 0x30, 0x7f, 0x00, 0xe7, 0x80, 0xa0, 0xc4, 0xb7, 0x47, 0x70, 0x20, 0x03, 0xa7,
    0x47, 0x18, 0xc1, 0x76, 0x55, 0x8f, 0x23, 0xa2, 0xe7, 0x18, 0x03, 0xa7, 0x07, 0x0f, 0xb7, 0x06,
    0x00, 0x10, 0x55, 0x8f, 0x23, 0xa8, 0xe7, 0x0e, 0x03, 0xa7, 0x87, 0x20, 0x93, 0x16, 0x17, 0x00,
    0x63, 0xc7, 0x06, 0x02, 0x03, 0xa7, 0x87, 0x20, 0xb7, 0x06, 0x00, 0x40, 0x37, 0x06, 0x00, 0x80,
    0x55, 0x8f, 0x23, 0xa4, 0xe7, 0x20, 0x83, 0xa6, 0x87, 0x20, 0x13, 0x47, 0xf6, 0xff, 0xf9, 0x8e,
    0x23, 0xa4, 0xd7, 0x20, 0x03, 0xa7, 0x87, 0x20, 0x51, 0x8f, 0x23, 0xa4, 0xe7, 0x20, 0xb7, 0x47,
    0x70, 0x20, 0x03, 0xa7, 0x87, 0x20, 0x63, 0x49, 0x07, 0x00, 0x03, 0xa7, 0x87, 0x20, 0xb7, 0x06,
    0x00, 0x80, 0x55, 0x8f, 0x23, 0xa4, 0xe7, 0x20, 0xb2, 0x40, 0x41, 0x01, 0x17, 0x43, 0x7f, 0x00,
    0x67, 0x00, 0x43, 0x23, 0x01, 0x11, 0x22, 0xcc, 0x37, 0xd4, 0x00, 0x2f, 0x93, 0x07, 0x44, 0x1b,
    0x06, 0xce, 0x26, 0xca, 0x4a, 0xc8, 0x4e, 0xc6, 0x83, 0xd7, 0xa7, 0x1e, 0x13, 0x04, 0x44, 0x1b,
    0x45, 0xc1, 0x85, 0x07, 0x23, 0x15, 0xf4, 0x1e, 0x03, 0x17, 0xa4, 0x1e, 0x85, 0x47, 0x63, 0x15,
    0xf7, 0x04, 0xb7, 0x14, 0x10, 0x20, 0x03, 0xa7, 0x04, 0x89, 0xfd, 0x77, 0x93, 0x89, 0xf7, 0x0f,
    0x05, 0x69, 0x93, 0x07, 0x09, 0x80, 0x33, 0x77, 0x37, 0x01, 0x5d, 0x8f, 0x05, 0x45, 0x23, 0xa8,
    0xe4, 0x88, 0x97, 0x30, 0x7f, 0x00, 0xe7, 0x80, 0xa0, 0xb7, 0x83, 0xa7, 0x04, 0x89, 0x13, 0x09,
    0x09, 0xa0, 0x05, 0x45, 0xb3, 0xf7, 0x37, 0x01, 0xb3, 0xe7, 0x27, 0x01, 0x23, 0xa8, 0xf4, 0x88,
    0x97, 0x30, 0x7f, 0x00, 0xe7, 0x80, 0xc0, 0xb5, 0x83, 0x17, 0xa4, 0x1e, 0xa1, 0xe7, 0x37, 0x14,
    0x10, 0x20, 0x83, 0x27, 0x04, 0x89, 0xfd, 0x74, 0x93, 0x84, 0xf4, 0x0f, 0xe5, 0x8f, 0x93, 0xe7,
    0x07, 0x20, 0x23, 0x28, 0xf4, 0x88, 0x05, 0x45, 0x97, 0x30, 0x7f, 0x00, 0xe7, 0x80, 0x40, 0xb3,
    0x83, 0x27, 0x04, 0x89, 0xf2, 0x40, 0x42, 0x49, 0xfd, 0x8c, 0x23, 0x28, 0x94, 0x88, 0x62, 0x44,
    0xd2, 0x44, 0xb2, 0x49, 0x05, 0x45, 0x05, 0x61, 0x17, 0x33, 0x7f, 0x00, 0x67, 0x00, 0x43, 0xb1,
    0xfd, 0x17, 0x8d, 0xb7, 0xf2, 0x40, 0x62, 0x44, 0xd2, 0x44, 0x42, 0x49, 0xb2, 0x49, 0x05, 0x61,
    0x82, 0x80, 0xb7, 0x17, 0x10, 0x20, 0x03, 0xa7, 0x87, 0xc0, 0xb7, 0x06, 0x00, 0x02, 0x55, 0x8f,
    0x23, 0xa4, 0xe7, 0xc0, 0x03, 0xa7, 0x87, 0xc0, 0xb7, 0x06, 0x00, 0x04, 0x55, 0x8f, 0x23, 0xa4,
    0xe7, 0xc0, 0x37, 0x07, 0x10, 0x20, 0x83, 0x27, 0x87, 0x44, 0x93, 0xe7, 0x37, 0x00, 0x23, 0x24,
    0xf7, 0x44, 0x82, 0x80, 0x37, 0x87, 0x10, 0x20, 0x83, 0x27, 0xc7, 0xd4, 0x05, 0x89, 0xf9, 0x9b,
    0xc9, 0x8f, 0x23, 0x26, 0xf7, 0xd4, 0x82, 0x80, 0x59, 0x15, 0x13, 0x75, 0xf5, 0x0f, 0x93, 0x07,
    0x30, 0x06, 0x63, 0xeb, 0xa7, 0x00, 0xb7, 0x87, 0x04, 0x40, 0x93, 0x87, 0x87, 0xa8, 0x06, 0x05,
    0x3e, 0x95, 0x03, 0x55, 0x05, 0x00, 0x82, 0x80, 0x01, 0x45, 0x82, 0x80, 0x13, 0x05, 0xf5, 0xf9,
    0x13, 0x75, 0xf5, 0x0f, 0xa9, 0x47, 0x63, 0xea, 0xa7, 0x00, 0xb7, 0x87, 0x04, 0x40, 0x93, 0x87,
    0xc7, 0xa5, 0x0a, 0x05, 0x3e, 0x95, 0x1c, 0x41, 0x82, 0x87, 0x01, 0x45, 0xb7, 0x06, 0x11, 0x20,
    0x83, 0xa7, 0x06, 0x82, 0x37, 0x07, 0xfc, 0xff, 0x3d, 0x07, 0xf9, 0x8f, 0x37, 0x07, 0x04, 0x00,
    0x13, 0x07, 0x07, 0xa0, 0xd9, 0x8f, 0x23, 0xa0, 0xf6, 0x82, 0x82, 0x80, 0x05, 0x45, 0xf9, 0xbf,
    0x41, 0x11, 0x85, 0x46, 0x05, 0x46, 0x85, 0x45, 0x13, 0x05, 0xb0, 0x06, 0x06, 0xc6, 0x22, 0xc4,
    0x97, 0x40, 0x7f, 0x00, 0xe7, 0x80, 0x40, 0xcf, 0x93, 0x06, 0x30, 0x07, 0x09, 0x46, 0x85, 0x45,
    0x13, 0x05, 0xb0, 0x06, 0x97, 0x40, 0x7f, 0x00, 0xe7, 0x80, 0x00, 0xce, 0x93, 0x06, 0xa0, 0x0b,
    0x0d, 0x46, 0x85, 0x45, 0x13, 0x05, 0xb0, 0x06, 0x97, 0x40, 0x7f, 0x00, 0xe7, 0x80, 0xc0, 0xcc,
    0x93, 0x06, 0x80, 0x08, 0x11, 0x46, 0x85, 0x45, 0x13, 0x05, 0xb0, 0x06, 0x97, 0x40, 0x7f, 0x00,
    0xe7, 0x80, 0x80, 0xcb, 0x93, 0x06, 0x40, 0x0f, 0x39, 0x46, 0x85, 0x45, 0x13, 0x05, 0xb0, 0x06,
    0x97, 0x40, 0x7f, 0x00, 0xe7, 0x80, 0x40, 0xca, 0x89, 0x46, 0x25, 0x46, 0x85, 0x45, 0x13, 0x05,
    0xb0, 0x06, 0x97, 0x40, 0x7f, 0x00, 0xe7, 0x80, 0x20, 0xc9, 0x93, 0x06, 0xd0, 0x0f, 0x1d, 0x46,
    0x85, 0x45, 0x13, 0x05, 0xb0, 0x06, 0x97, 0x40, 0x7f, 0x00, 0xe7, 0x80, 0xe0, 0xc7, 0x93, 0x06,
    0xf0, 0x0b, 0x21, 0x46, 0x85, 0x45, 0x13, 0x05, 0xb0, 0x06, 0x97, 0x40, 0x7f, 0x00, 0xe7, 0x80,
    0xa0, 0xc6, 0x85, 0x46, 0x15, 0x46, 0x85, 0x45, 0x13, 0x05, 0xb0, 0x06, 0x97, 0x40, 0x7f, 0x00,
    0xe7, 0x80, 0x80, 0xc5, 0xc5, 0x46, 0x19, 0x46, 0x85, 0x45, 0x13, 0x05, 0xb0, 0x06, 0x97, 0x40,
    0x7f, 0x00, 0xe7, 0x80, 0x60, 0xc4, 0x93, 0x06, 0x70, 0x0a, 0x31, 0x46, 0x85, 0x45, 0x13, 0x05,
    0xb0, 0x06, 0x97, 0x40, 0x7f, 0x00, 0xe7, 0x80, 0x20, 0xc3, 0x93, 0x06, 0x70, 0x07, 0x35, 0x46,
    0x85, 0x45, 0x13, 0x05, 0xb0, 0x06, 0x97, 0x40, 0x7f, 0x00, 0xe7, 0x80, 0xe0, 0xc1, 0xa1, 0x46,
    0x29, 0x46, 0x85, 0x45, 0x13, 0x05, 0xb0, 0x06, 0x97, 0x40, 0x7f, 0x00, 0xe7, 0x80, 0xc0, 0xc0,
    0x91, 0x46, 0x2d, 0x46, 0x85, 0x45, 0x13, 0x05, 0xb0, 0x06, 0x97, 0x40, 0x7f, 0x00, 0xe7, 0x80,
    0xa0, 0xbf, 0x93, 0x06, 0x10, 0x08, 0x3d, 0x46, 0x85, 0x45, 0x13, 0x05, 0xb0, 0x06, 0x97, 0x40,
    0x7f, 0x00, 0xe7, 0x80, 0x60, 0xbe, 0x93, 0x06, 0x80, 0x06, 0x01, 0x46, 0x85, 0x45, 0x13, 0x05,
    0x20, 0x06, 0x97, 0x40, 0x7f, 0x00, 0xe7, 0x80, 0x20, 0xbd, 0x93, 0x06, 0x80, 0x0a, 0x11, 0x46,
    0x85, 0x45, 0x13, 0x05, 0x20, 0x06, 0x37, 0xd4, 0x00, 0x2f, 0x97, 0x40, 0x7f, 0x00, 0xe7, 0x80,
    0xa0, 0xbb, 0x13, 0x04, 0x44, 0x1b, 0x83, 0x46, 0xe4, 0x18, 0x3d, 0x46, 0x85, 0x45, 0x13, 0x05,
    0x20, 0x06, 0x97, 0x40, 0x7f, 0x00, 0xe7, 0x80, 0x20, 0xba, 0x93, 0x06, 0x40, 0x04, 0x2d, 0x46,
    0x85, 0x45, 0x13, 0x05, 0x20, 0x06, 0x97, 0x40, 0x7f, 0x00, 0xe7, 0x80, 0xe0, 0xb8, 0xa1, 0x46,
    0x55, 0x46, 0x85, 0x45, 0x13, 0x05, 0x20, 0x06, 0x97, 0x40, 0x7f, 0x00, 0xe7, 0x80, 0xc0, 0xb7,
    0x81, 0x46, 0x19, 0x46, 0x85, 0x45, 0x13, 0x05, 0x30, 0x06, 0x97, 0x40, 0x7f, 0x00, 0xe7, 0x80,
    0xa0, 0xb6, 0xa9, 0x46, 0x35, 0x46, 0x85, 0x45, 0x13, 0x05, 0x20, 0x06, 0x97, 0x40, 0x7f, 0x00,
    0xe7, 0x80, 0x80, 0xb5, 0x93, 0x06, 0x70, 0x02, 0x09, 0x46, 0x85, 0x45, 0x13, 0x05, 0x70, 0x06,
    0x97, 0x40, 0x7f, 0x00, 0xe7, 0x80, 0x40, 0xb4, 0x93, 0x06, 0x00, 0x07, 0x09, 0x46, 0x81, 0x45,
    0x13, 0x05, 0x60, 0x06, 0x97, 0x40, 0x7f, 0x00, 0xe7, 0x80, 0x00, 0xb3, 0x83, 0x46, 0xe4, 0x0e,
    0x61, 0x46, 0x85, 0x45, 0x89, 0x06, 0x93, 0xf6, 0xf6, 0x0f, 0x13, 0x05, 0x70, 0x06, 0x97, 0x40,
    0x7f, 0x00, 0xe7, 0x80, 0x60, 0xb1, 0x83, 0x46, 0xe4, 0x0e, 0x22, 0x44, 0xb2, 0x40, 0x89, 0x06,
    0x93, 0xf6, 0xf6, 0x0f, 0x65, 0x46, 0x85, 0x45, 0x13, 0x05, 0x70, 0x06, 0x41, 0x01, 0x17, 0x43,
    0x7f, 0x00, 0x67, 0x00, 0x63, 0xaf, 0x41, 0x11, 0x93, 0x06, 0xf0, 0x0a, 0x01, 0x46, 0x85, 0x45,
    0x13, 0x05, 0xa0, 0x06, 0x06, 0xc6, 0x97, 0x40, 0x7f, 0x00, 0xe7, 0x80, 0xe0, 0xad, 0xb2, 0x40,
    0x93, 0x06, 0xf0, 0x07, 0x05, 0x46, 0x85, 0x45, 0x13, 0x05, 0xa0, 0x06, 0x41, 0x01, 0x17, 0x43,
    0x7f, 0x00, 0x67, 0x00, 0x63, 0xac, 0x82, 0x80, 0x82, 0x80, 0x71, 0x71, 0x59, 0x46, 0x81, 0x45,
    0x0a, 0x85, 0x06, 0xd7, 0x22, 0xd5, 0x26, 0xd3, 0x4a, 0xd1, 0x4e, 0xcf, 0x97, 0x30, 0x7f, 0x00,
    0xe7, 0x80, 0x40, 0xc7, 0x59, 0x46, 0x81, 0x45, 0x28, 0x08, 0x97, 0x30, 0x7f, 0x00, 0xe7, 0x80,
    0x60, 0xc6, 0x59, 0x46, 0x81, 0x45, 0x08, 0x18, 0x97, 0x30, 0x7f, 0x00, 0xe7, 0x80, 0x80, 0xc5,
    0x59, 0x46, 0x81, 0x45, 0xa8, 0x00, 0x97, 0x30, 0x7f, 0x00, 0xe7, 0x80, 0xa0, 0xc4, 0x59, 0x46,
    0x81, 0x45, 0x88, 0x10, 0x97, 0x30, 0x7f, 0x00, 0xe7, 0x80, 0xc0, 0xc3, 0x59, 0x46, 0x81, 0x45,
    0xa8, 0x18, 0x97, 0x30, 0x7f, 0x00, 0xe7, 0x80, 0xe0, 0xc2, 0x71, 0x3f, 0xb7, 0xc7, 0x88, 0xf4,
    0x93, 0x87, 0x37, 0xa7, 0x3e, 0xd8, 0xb7, 0x07, 0xc0, 0x01, 0x93, 0x87, 0x27, 0xd0, 0x3e, 0xda,
    0xb7, 0xa7, 0x77, 0x08, 0x93, 0x87, 0x17, 0x71, 0x3e, 0xdc, 0xb7, 0x87, 0x01, 0x68, 0x93, 0x87,
    0x47, 0x10, 0x37, 0xd4, 0x00, 0x2f, 0x13, 0x04, 0x44, 0x1b, 0x3e, 0xde, 0x93, 0x07, 0x80, 0xfa,
    0x23, 0x00, 0xf1, 0x04, 0x83, 0x47, 0xe4, 0x18, 0x99, 0x64, 0x03, 0x45, 0xd4, 0x0e, 0xa3, 0x00,
    0xf1, 0x04, 0xb7, 0x77, 0x6b, 0x6b, 0x93, 0x87, 0xb7, 0xb6, 0x3e, 0xc0, 0x3e, 0xc2, 0x3e, 0xc4,
    0xb7, 0x77, 0x6b, 0x62, 0x93, 0x87, 0xb7, 0xb6, 0x3e, 0xc6, 0xb7, 0x67, 0x62, 0x62, 0x93, 0x87,
    0x27, 0x26, 0x3e, 0xc8, 0x93, 0x87, 0x24, 0x66, 0x23, 0x1a, 0xf1, 0x00, 0xb7, 0x07, 0x04, 0x0e,
    0x93, 0x87, 0x27, 0x30, 0x3e, 0xcc, 0xb7, 0x07, 0x08, 0x05, 0x93, 0x87, 0x97, 0x70, 0x3e, 0xce,
    0xb7, 0x17, 0x0d, 0x0a, 0x93, 0x87, 0x67, 0xc0, 0x3e, 0xd0, 0xc5, 0x67, 0x93, 0x87, 0xb7, 0xf0,
    0x3e, 0xd2, 0xb7, 0x17, 0x0b, 0x0d, 0x93, 0x87, 0x47, 0xf0, 0x3e, 0xd4, 0x93, 0x07, 0x50, 0x21,
    0x23, 0x16, 0xf1, 0x02, 0x85, 0x67, 0x93, 0x87, 0x47, 0xa4, 0x23, 0x11, 0xf1, 0x04, 0x9d, 0x67,
    0xa1, 0x07, 0x09, 0x46, 0x93, 0x05, 0xc0, 0x03, 0x19, 0x05, 0x23, 0x12, 0xf1, 0x04, 0x97, 0x40,
    0x7f, 0x00, 0xe7, 0x80, 0xe0, 0x8b, 0x2a, 0x89, 0x03, 0x45, 0xd4, 0x0e, 0x09, 0x46, 0x93, 0x05,
    0xc0, 0x03, 0x19, 0x05, 0x97, 0x40, 0x7f, 0x00, 0xe7, 0x80, 0x80, 0x8a, 0xaa, 0x89, 0x03, 0x45,
    0xd4, 0x0e, 0x09, 0x46, 0x93, 0x05, 0xc0, 0x03, 0x79, 0x15, 0x97, 0x40, 0x7f, 0x00, 0xe7, 0x80,
    0x20, 0x89, 0x93, 0x07, 0x70, 0x02, 0x23, 0x0c, 0xf1, 0x06, 0x83, 0x47, 0xd4, 0x0e, 0x93, 0x84,
    0x34, 0x36, 0xa3, 0x0c, 0x31, 0x07, 0x23, 0x0e, 0xf1, 0x06, 0x83, 0x47, 0xe4, 0x0e, 0x23, 0x0d,
    0x21, 0x07, 0xa3, 0x0d, 0xa1, 0x06, 0x89, 0x07, 0x93, 0xf7, 0xf7, 0x0f, 0xa3, 0x0e, 0xf1, 0x06,
    0x23, 0x0f, 0xf1, 0x06, 0x83, 0x47, 0x04, 0x0f, 0x23, 0x1e, 0x91, 0x04, 0x13, 0x05, 0xb0, 0x06,
    0xa3, 0x0f, 0xf1, 0x06, 0x23, 0x00, 0xf1, 0x08, 0x13, 0xe7, 0x07, 0x04, 0x23, 0x01, 0xf1, 0x08,
    0x83, 0x47, 0xa4, 0x0e, 0xa3, 0x00, 0xe1, 0x08, 0x03, 0x47, 0x94, 0x0e, 0xa3, 0x02, 0xf1, 0x08,
    0x23, 0x03, 0xf1, 0x08, 0xa3, 0x04, 0xf1, 0x08, 0x23, 0x05, 0xf1, 0x08, 0xb7, 0x67, 0x67, 0x67,
    0x93, 0x87, 0x77, 0x76, 0xbe, 0xc4, 0xbe, 0xc6, 0xbe, 0xc8, 0xbe, 0xca, 0xb7, 0x67, 0x67, 0x63,
    0x93, 0x87, 0x77, 0x76, 0xbe, 0xcc, 0xb7, 0x17, 0x15, 0x16, 0x93, 0x87, 0x27, 0x40, 0xbe, 0xd0,
    0xb7, 0x27, 0x19, 0x1c, 0x93, 0x87, 0x77, 0x81, 0xbe, 0xd2, 0xb7, 0x27, 0x1f, 0x04, 0xa3, 0x01,
    0xe1, 0x08, 0x23, 0x02, 0xe1, 0x08, 0xa3, 0x03, 0xe1, 0x08, 0x23, 0x04, 0xe1, 0x08, 0x93, 0x87,
    0xd7, 0xe1, 0xbe, 0xd4, 0xb7, 0x07, 0x07, 0x0c, 0x93, 0x87, 0x57, 0x60, 0xbe, 0xd6, 0xb7, 0x17,
    0x0f, 0x06, 0x93, 0x87, 0xd7, 0xe0, 0xbe, 0xd8, 0x93, 0x07, 0x60, 0x60, 0x23, 0x1a, 0xf1, 0x06,
    0xa3, 0x05, 0x01, 0x08, 0x23, 0x16, 0x01, 0x08, 0x97, 0x40, 0x7f, 0x00, 0xe7, 0x80, 0xc0, 0x85,
    0x2a, 0x84, 0x13, 0x05, 0x20, 0x06, 0x97, 0x40, 0x7f, 0x00, 0xe7, 0x80, 0xe0, 0x84, 0x41, 0x8d,
    0x37, 0x04, 0x10, 0x00, 0x41, 0x14, 0xb7, 0x04, 0x11, 0x20, 0x61, 0x8d, 0x37, 0x04, 0x04, 0x00,
    0x03, 0xa7, 0x04, 0x82, 0x93, 0x07, 0x04, 0xff, 0x7d, 0x8d, 0xb7, 0x07, 0xfc, 0xff, 0x13, 0x89,
    0xf7, 0x00, 0x33, 0x77, 0x27, 0x01, 0x59, 0x8d, 0x23, 0xa0, 0xa4, 0x82, 0xbc, 0x18, 0x98, 0x10,
    0xb4, 0x00, 0x10, 0x18, 0x2c, 0x08, 0x0a, 0x85, 0x81, 0x48, 0x59, 0x48, 0x97, 0x40, 0x7f, 0x00,
    0xe7, 0x80, 0x80, 0x82, 0x83, 0xa7, 0x04, 0x82, 0x13, 0x04, 0x04, 0xa0, 0xb3, 0xf7, 0x27, 0x01,
    0xc1, 0x8f, 0x23, 0xa0, 0xf4, 0x82, 0x8d, 0x33, 0xba, 0x50, 0x2a, 0x54, 0x9a, 0x54, 0x0a, 0x59,
    0xfa, 0x49, 0x4d, 0x61, 0x82, 0x80, 0x82, 0x80, 0x5d, 0x71, 0x85, 0x47, 0xa2, 0xc4, 0xa6, 0xc2,
    0xca, 0xc0, 0x52, 0xdc, 0x56, 0xda, 0x2a, 0x84, 0xae, 0x84, 0x13, 0x05, 0x20, 0x06, 0x85, 0x45,
    0x32, 0x89, 0x36, 0x8a, 0x2d, 0x46, 0x99, 0x46, 0xba, 0x8a, 0x19, 0x47, 0x86, 0xc6, 0x4e, 0xde,
    0x5a, 0xd8, 0x5e, 0xd6, 0x62, 0xd4, 0x66, 0xd2, 0x6a, 0xd0, 0x6e, 0xce, 0x97, 0x40, 0x7f, 0x00,
    0xe7, 0x80, 0x40, 0xad, 0x2d, 0x46, 0x85, 0x45, 0x13, 0x05, 0x20, 0x06, 0x97, 0x30, 0x7f, 0x00,
    0xe7, 0x80, 0x00, 0x7c, 0x01, 0x46, 0x85, 0x45, 0x2a, 0x8b, 0x13, 0x05, 0x30, 0x06, 0x97, 0x30,
    0x7f, 0x00, 0xe7, 0x80, 0xe0, 0x7a, 0x93, 0x7b, 0x75, 0x0f, 0x13, 0x65, 0x85, 0x00, 0x85, 0x45,
    0x93, 0x79, 0xf5, 0x0f, 0x0d, 0x46, 0x13, 0x05, 0x70, 0x06, 0x97, 0x30, 0x7f, 0x00, 0xe7, 0x80,
    0x20, 0x79, 0xb7, 0xd7, 0x00, 0x2f, 0x83, 0xc7, 0x37, 0x36, 0x37, 0x88, 0x04, 0x40, 0x81, 0x46,
    0x8a, 0x07, 0xc9, 0x8f, 0x13, 0x75, 0xb5, 0x0f, 0x93, 0xf7, 0xf7, 0x0f, 0x22, 0x05, 0x5d, 0x8d,
    0xc2, 0x07, 0xc9, 0x8f, 0x3e, 0xc6, 0x41, 0x47, 0x93, 0x07, 0x00, 0x02, 0x01, 0x45, 0x29, 0x4e,
    0x13, 0x08, 0x08, 0xb5, 0x93, 0x0e, 0x70, 0x06, 0x0d, 0x43, 0x13, 0x0f, 0x10, 0x06, 0xa9, 0x4f,
    0x93, 0x08, 0x20, 0x06, 0xad, 0x42, 0x93, 0x05, 0x30, 0x06, 0x91, 0x43, 0x15, 0x4c, 0x99, 0x4c,
    0x09, 0x4d, 0x85, 0x4d, 0x13, 0xf6, 0xf6, 0x0f, 0x63, 0x61, 0x56, 0x03, 0xb6, 0x40, 0x26, 0x44,
    0x96, 0x44, 0x06, 0x49, 0xf2, 0x59, 0x62, 0x5a, 0xd2, 0x5a, 0x42, 0x5b, 0xb2, 0x5b, 0x22, 0x5c,
    0x92, 0x5c, 0x02, 0x5d, 0xf2, 0x4d, 0x61, 0x61, 0x82, 0x80, 0x63, 0x69, 0xce, 0x0e, 0x0a, 0x06,
    0x42, 0x96, 0x10, 0x42, 0x02, 0x86, 0x23, 0x00, 0x14, 0x01, 0x23, 0x80, 0xb4, 0x01, 0x13, 0x86,
    0x17, 0x00, 0x23, 0x00, 0xf9, 0x00, 0x93, 0x77, 0xf6, 0x0f, 0x85, 0x06, 0x65, 0xbf, 0xa3, 0x00,
    0x14, 0x01, 0xa3, 0x80, 0xa4, 0x01, 0x13, 0x86, 0x17, 0x00, 0xa3, 0x00, 0xf9, 0x00, 0xe5, 0xb7,
    0x23, 0x01, 0xb4, 0x00, 0x23, 0x81, 0x04, 0x00, 0x23, 0x01, 0xe9, 0x00, 0x13, 0x06, 0x17, 0x00,
    0x23, 0x24, 0x7a, 0x01, 0x13, 0x77, 0xf6, 0x0f, 0xc9, 0xbf, 0xa3, 0x01, 0xb4, 0x00, 0xa3, 0x81,
    0x94, 0x01, 0x13, 0x86, 0x17, 0x00, 0xa3, 0x01, 0xf9, 0x00, 0x75, 0xbf, 0x23, 0x02, 0xb4, 0x00,
    0x23, 0x82, 0x84, 0x01, 0x13, 0x86, 0x17, 0x00, 0x23, 0x02, 0xf9, 0x00, 0x6d, 0xb7, 0xa3, 0x02,
    0xb4, 0x00, 0xa3, 0x82, 0x74, 0x00, 0x13, 0x86, 0x17, 0x00, 0xa3, 0x02, 0xf9, 0x00, 0x61, 0xbf,
    0x23, 0x03, 0xb4, 0x00, 0x23, 0x83, 0x64, 0x00, 0x13, 0x86, 0x17, 0x00, 0x23, 0x03, 0xf9, 0x00,
    0x59, 0xb7, 0xa3, 0x03, 0xb4, 0x00, 0xa3, 0x83, 0x04, 0x00, 0xa3, 0x03, 0xe9, 0x00, 0x13, 0x06,
    0x17, 0x00, 0x23, 0x2e, 0x3a, 0x01, 0x79, 0xbf, 0x23, 0x04, 0x14, 0x01, 0x23, 0x84, 0x54, 0x00,
    0x23, 0x04, 0xe9, 0x00, 0x13, 0x06, 0x17, 0x00, 0x23, 0x20, 0x6a, 0x03, 0x61, 0xb7, 0xa3, 0x04,
    0xe4, 0x01, 0xa3, 0x84, 0xf4, 0x01, 0x13, 0x86, 0x17, 0x00, 0xa3, 0x04, 0xf9, 0x00, 0xa1, 0xb7,
    0x23, 0x05, 0xd4, 0x01, 0x23, 0x85, 0x64, 0x00, 0x13, 0x06, 0x15, 0x00, 0x23, 0x05, 0xa9, 0x00,
    0x32, 0x45, 0x23, 0x24, 0xaa, 0x02, 0x13, 0x75, 0xf6, 0x0f, 0x05, 0xbf, 0x33, 0x06, 0xd4, 0x00,
    0x23, 0x00, 0x06, 0x00, 0x33, 0x86, 0xd4, 0x00, 0x23, 0x00, 0x06, 0x00, 0x33, 0x06, 0xd9, 0x00,
    0x23, 0x00, 0x06, 0x00, 0x13, 0x96, 0x26, 0x00, 0x52, 0x96, 0x23, 0x20, 0x06, 0x00, 0x31, 0xb7,
    0x59, 0x71, 0x2a, 0xc6, 0x54, 0x18, 0x30, 0x10, 0x6c, 0x08, 0x08, 0x08, 0x2d, 0x47, 0x86, 0xd6,
    0xe5, 0x33, 0xb2, 0x47, 0x54, 0x18, 0x30, 0x10, 0x6c, 0x08, 0x08, 0x08, 0x2d, 0x47, 0x97, 0x30,
    0x7f, 0x00, 0xe7, 0x80, 0x20, 0x59, 0xb6, 0x50, 0x65, 0x61, 0x82, 0x80, 0x37, 0x07, 0x10, 0x20,
    0x1c, 0x57, 0xf1, 0x9b, 0x1c, 0xd7, 0x82, 0x80, 0x41, 0x11, 0x22, 0xc4, 0x37, 0x04, 0x10, 0x20,
    0x1c, 0x54, 0x06, 0xc6, 0x09, 0x45, 0xf1, 0x9b, 0x93, 0xe7, 0x27, 0x00, 0x1c, 0xd4, 0x97, 0x20,
    0x7f, 0x00, 0xe7, 0x80, 0xe0, 0x2f, 0xb7, 0xe7, 0x10, 0x20, 0x83, 0xa7, 0x07, 0x80, 0x1c, 0x58,
    0xb2, 0x40, 0x22, 0x44, 0x41, 0x01, 0x82, 0x80, 0xb7, 0xe7, 0x10, 0x20, 0x83, 0xa7, 0x07, 0x80,
    0x01, 0x45, 0xb7, 0x07, 0x10, 0x20, 0x9c, 0x5b, 0x82, 0x80, 0xb7, 0x86, 0x81, 0x20, 0x9c, 0x42,
    0x37, 0x07, 0x40, 0x00, 0x5a, 0x05, 0x79, 0x8d, 0x37, 0x07, 0xc0, 0xff, 0x7d, 0x17, 0xf9, 0x8f,
    0x5d, 0x8d, 0x88, 0xc2, 0x82, 0x80, 0x01, 0x11, 0x22, 0xcc, 0x37, 0xa4, 0x01, 0x2f, 0x13, 0x04,
    0x84, 0xed, 0x1c, 0x40, 0x06, 0xce, 0x26, 0xca, 0x2a, 0xc6, 0xc4, 0x43, 0x97, 0xb0, 0x0d, 0x11,
    0xe7, 0x80, 0x80, 0x0b, 0x18, 0x40, 0x9c, 0x44, 0xb2, 0x45, 0x08, 0x43, 0x82, 0x97, 0x2a, 0x84,
    0x01, 0x45, 0x97, 0xb0, 0x0d, 0x11, 0xe7, 0x80, 0x20, 0x0c, 0xf2, 0x40, 0x22, 0x85, 0x62, 0x44,
    0xd2, 0x44, 0x05, 0x61, 0x82, 0x80, 0x01, 0x11, 0x22, 0xcc, 0x37, 0xa4, 0x01, 0x2f, 0x13, 0x04,
    0x84, 0xed, 0x1c, 0x40, 0x06, 0xce, 0x26, 0xca, 0x2a, 0xc6, 0xc4, 0x43, 0x97, 0xb0, 0x0d, 0x11,
    0xe7, 0x80, 0x80, 0x07, 0x18, 0x40, 0xdc, 0x44, 0xb2, 0x45, 0x08, 0x43, 0x82, 0x97, 0x62, 0x44,
    0xf2, 0x40, 0xd2, 0x44, 0x01, 0x45, 0x05, 0x61, 0x17, 0xb3, 0x0d, 0x11, 0x67, 0x00, 0xc3, 0x07,
    0x93, 0x07, 0xe0, 0x03, 0x63, 0xea, 0xa7, 0x00, 0xb7, 0xa7, 0x01, 0x2f, 0x83, 0xa7, 0xc7, 0xed,
    0xaa, 0x97, 0x03, 0xc5, 0x07, 0x00, 0x82, 0x80, 0x15, 0x45, 0x82, 0x80, 0x08, 0x41, 0x13, 0x35,
    0x15, 0x00, 0x82, 0x80, 0x08, 0x45, 0x82, 0x80, 0x08, 0x41, 0x82, 0x80, 0x08, 0x41, 0x82, 0x80,
    0x41, 0x11, 0x22, 0xc4, 0x26, 0xc2, 0x06, 0xc6, 0x2a, 0x84, 0xae, 0x84, 0x11, 0xc1, 0x99, 0xe9,
    0x37, 0x75, 0x04, 0x40, 0xa6, 0x86, 0x22, 0x86, 0x93, 0x05, 0x00, 0x05, 0x13, 0x05, 0x45, 0xb9,
    0xef, 0x30, 0x2f, 0xce, 0x1c, 0x40, 0x9c, 0xc0, 0x91, 0xe3, 0x44, 0xc0, 0x1c, 0x44, 0x58, 0x44,
    0x04, 0xc0, 0x85, 0x07, 0x1c, 0xc4, 0x63, 0x73, 0xf7, 0x00, 0x5c, 0xc4, 0xb2, 0x40, 0x22, 0x44,
    0x92, 0x44, 0x41, 0x01, 0x82, 0x80, 0x41, 0x11, 0x22, 0xc4, 0x26, 0xc2, 0x06, 0xc6, 0x2a, 0x84,
    0xae, 0x84, 0x99, 0xe9, 0x37, 0x75, 0x04, 0x40, 0x81, 0x46, 0x01, 0x46, 0x93, 0x05, 0x10, 0x06,
    0x13, 0x05, 0x45, 0xb9, 0xef, 0x30, 0xef, 0xc9, 0x5c, 0x40, 0x23, 0xa0, 0x04, 0x00, 0x58, 0x44,
    0x84, 0xc3, 0x1c, 0x44, 0x44, 0xc0, 0x85, 0x07, 0x1c, 0xc4, 0x63, 0x73, 0xf7, 0x00, 0x5c, 0xc4,
    0xb2, 0x40, 0x22, 0x44, 0x92, 0x44, 0x41, 0x01, 0x82, 0x80, 0xaa, 0x87, 0x08, 0x41, 0x01, 0xc9,
    0x18, 0x41, 0x98, 0xc3, 0x11, 0xe3, 0xdc, 0xc3, 0x98, 0x47, 0x7d, 0x17, 0x98, 0xc7, 0x82, 0x80,
    0x41, 0x11, 0x22, 0xc4, 0x26, 0xc2, 0x4a, 0xc0, 0x06, 0xc6, 0x2a, 0x84, 0x2e, 0x89, 0xb2, 0x84,
    0x11, 0xc1, 0x19, 0xea, 0x37, 0x75, 0x04, 0x40, 0xa6, 0x86, 0x22, 0x86, 0x93, 0x05, 0x30, 0x0a,
    0x13, 0x05, 0x45, 0xb9, 0xef, 0x30, 0xef, 0xc3, 0x63, 0x1c, 0x09, 0x02, 0x14, 0x40, 0x63, 0x8b,
    0x96, 0x00, 0x37, 0x75, 0x04, 0x40, 0x26, 0x86, 0x93, 0x05, 0x80, 0x0a, 0x13, 0x05, 0x45, 0xb9,
    0xef, 0x30, 0x2f, 0xc2, 0x1c, 0x40, 0x9c, 0x43, 0x1c, 0xc0, 0x91, 0xe3, 0x40, 0xc0, 0x1c, 0x44,
    0xb2, 0x40, 0x92, 0x44, 0xfd, 0x17, 0x1c, 0xc4, 0x22, 0x44, 0x02, 0x49, 0x41, 0x01, 0x82, 0x80,
    0x83, 0x26, 0x09, 0x00, 0x63, 0x8b, 0x96, 0x00, 0x37, 0x75, 0x04, 0x40, 0x26, 0x86, 0x93, 0x05,
    0xc0, 0x0a, 0x13, 0x05, 0x45, 0xb9, 0xef, 0x30, 0xcf, 0xbe, 0x83, 0x27, 0x09, 0x00, 0x9c, 0x43,
    0x23, 0x20, 0xf9, 0x00, 0xe9, 0xf7, 0x23, 0x22, 0x24, 0x01, 0xd1, 0xb7, 0x41, 0x11, 0x22, 0xc4,
    0x26, 0xc2, 0x06, 0xc6, 0xaa, 0x84, 0x2e, 0x84, 0x19, 0xe9, 0x37, 0x75, 0x04, 0x40, 0x81, 0x46,
    0x01, 0x46, 0x93, 0x05, 0xb0, 0x0c, 0x13, 0x05, 0x45, 0xb9, 0xef, 0x30, 0x8f, 0xbb, 0x88, 0x40,
    0x09, 0xe9, 0xb2, 0x40, 0x01, 0x8d, 0x22, 0x44, 0x92, 0x44, 0x13, 0x35, 0x15, 0x00, 0x41, 0x01,
    0x82, 0x80, 0xe3, 0x08, 0x85, 0xfe, 0x08, 0x41, 0xe5, 0xb7, 0x41, 0x11, 0x22, 0xc4, 0x26, 0xc2,
    0x4a, 0xc0, 0x06, 0xc6, 0xaa, 0x84, 0x2e, 0x89, 0x32, 0x84, 0x19, 0xe9, 0x37, 0x75, 0x04, 0x40,
    0x81, 0x46, 0x01, 0x46, 0x93, 0x05, 0xd0, 0x0d, 0x13, 0x05, 0x45, 0xb9, 0xef, 0x30, 0x6f, 0xb7,
    0x9c, 0x40, 0x01, 0x47, 0x99, 0xe3, 0x01, 0x45, 0x31, 0xa0, 0x63, 0x9b, 0x27, 0x01, 0x05, 0x45,
    0x11, 0xc0, 0x18, 0xc0, 0xb2, 0x40, 0x22, 0x44, 0x92, 0x44, 0x02, 0x49, 0x41, 0x01, 0x82, 0x80,
    0x3e, 0x87, 0x9c, 0x43, 0xc5, 0xb7, 0x01, 0x11, 0x22, 0xcc, 0x26, 0xca, 0x06, 0xce, 0x4a, 0xc8,
    0x2a, 0x84, 0xae, 0x84, 0x11, 0xc1, 0x99, 0xe9, 0x37, 0x75, 0x04, 0x40, 0xa6, 0x86, 0x22, 0x86,
    0x93, 0x05, 0x30, 0x09, 0x13, 0x05, 0x45, 0xb9, 0xef, 0x30, 0xaf, 0xb2, 0x70, 0x00, 0xa6, 0x85,
    0x22, 0x85, 0x61, 0x37, 0x2a, 0x89, 0x09, 0xc5, 0xb2, 0x45, 0x26, 0x86, 0x22, 0x85, 0x4d, 0x3d,
    0xf2, 0x40, 0x62, 0x44, 0xd2, 0x44, 0x4a, 0x85, 0x42, 0x49, 0x05, 0x61, 0x82, 0x80, 0x41, 0x11,
    0x22, 0xc4, 0x26, 0xc2, 0x06, 0xc6, 0xaa, 0x84, 0x2e, 0x84, 0x11, 0xc1, 0x99, 0xe9, 0x37, 0x75,
    0x04, 0x40, 0x81, 0x46, 0x01, 0x46, 0x93, 0x05, 0x00, 0x11, 0x13, 0x05, 0x45, 0xb9, 0xef, 0x30,
    0x4f, 0xae, 0x1c, 0x40, 0x8d, 0xc7, 0xd8, 0x40, 0x1c, 0xc3, 0x5c, 0x40, 0x18, 0x44, 0xdc, 0xc0,
    0x9c, 0x44, 0xba, 0x97, 0x9c, 0xc4, 0x23, 0x24, 0x04, 0x00, 0x23, 0x26, 0x04, 0x00, 0x9c, 0x44,
    0xd8, 0x44, 0x23, 0x20, 0x04, 0x00, 0x40, 0xc0, 0x63, 0x73, 0xf7, 0x00, 0xdc, 0xc4, 0xb2, 0x40,
    0x22, 0x44, 0x92, 0x44, 0x41, 0x01, 0x82, 0x80, 0x41, 0x11, 0x22, 0xc4, 0x26, 0xc2, 0x4a, 0xc0,
    0x06, 0xc6, 0x2a, 0x84, 0x2e, 0x89, 0xb2, 0x84, 0x11, 0xc1, 0x19, 0xea, 0x37, 0x75, 0x04, 0x40,
    0xa6, 0x86, 0x22, 0x86, 0x93, 0x05, 0x50, 0x14, 0x13, 0x05, 0x45, 0xb9, 0xef, 0x30, 0x6f, 0xa8,
    0x63, 0x1a, 0x09, 0x00, 0x22, 0x85, 0x22, 0x44, 0xb2, 0x40, 0x02, 0x49, 0xa6, 0x85, 0x92, 0x44,
    0x41, 0x01, 0x55, 0xbb, 0x83, 0x27, 0x09, 0x00, 0x9c, 0xc0, 0x91, 0xe3, 0x44, 0xc0, 0x1c, 0x44,
    0x58, 0x44, 0x23, 0x20, 0x99, 0x00, 0x85, 0x07, 0x1c, 0xc4, 0x63, 0x73, 0xf7, 0x00, 0x5c, 0xc4,
    0xb2, 0x40, 0x22, 0x44, 0x92, 0x44, 0x02, 0x49, 0x41, 0x01, 0x82, 0x80, 0x01, 0x11, 0x2d, 0x45,
    0x06, 0xce, 0xef, 0x20, 0xdf, 0xf8, 0x11, 0xe5, 0x13, 0x05, 0xb0, 0x08, 0xef, 0x20, 0x3f, 0xf8,
    0x01, 0xcd, 0x93, 0x07, 0x05, 0x01, 0x5c, 0xc1, 0xb7, 0x07, 0x00, 0x03, 0x1c, 0xc5, 0x85, 0x45,
    0x2a, 0xc6, 0xef, 0xe0, 0xff, 0xcf, 0x32, 0x45, 0xf2, 0x40, 0x05, 0x61, 0x82, 0x80, 0x35, 0x15,
    0x82, 0x80, 0x19, 0xc1, 0x6f, 0x30, 0xef, 0x84, 0x82, 0x80, 0x19, 0xc1, 0x6f, 0x30, 0x6f, 0x84,
    0x82, 0x80, 0x37, 0xe7, 0x00, 0x2f, 0x13, 0x07, 0x47, 0x17, 0x83, 0x56, 0xa7, 0x00, 0x83, 0x57,
    0x87, 0x00, 0x03, 0x55, 0xc7, 0x03, 0xb3, 0x36, 0xd0, 0x00, 0xb3, 0x37, 0xf0, 0x00, 0x86, 0x07,
    0x8a, 0x06, 0xdd, 0x8e, 0x83, 0x57, 0x67, 0x00, 0x33, 0x35, 0xa0, 0x00, 0x12, 0x05, 0xb3, 0x37,
    0xf0, 0x00, 0xd5, 0x8f, 0x83, 0x56, 0x87, 0x03, 0xb3, 0x36, 0xd0, 0x00, 0x8e, 0x06, 0xd5, 0x8f,
    0x5d, 0x8d, 0x82, 0x80, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
    0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
    0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
    0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x01, 0x00,
    0x00, 0x00, 0x00, 0x00, 0x5b, 0x25, 0x75, 0x5d, 0x20, 0x49, 0x6e, 0x76, 0x61, 0x6c, 0x69, 0x64,
    0x20, 0x61, 0x72, 0x67, 0x75, 0x6d, 0x65, 0x6e, 0x74, 0x20, 0x66, 0x6f, 0x72, 0x20, 0x25, 0x73,
    0x0a, 0x00, 0x00, 0x00, 0x5b, 0x25, 0x75, 0x5d, 0x20, 0x43, 0x4f, 0x3a, 0x20, 0x63, 0x72, 0x65,
    0x61, 0x74, 0x65, 0x20, 0x73, 0x63, 0x68, 0x6d, 0x20, 0x73, 0x65, 0x6d, 0x61, 0x70, 0x68, 0x6f,
    0x72, 0x65, 0x20, 0x65, 0x72, 0x72, 0x6f, 0x72, 0x21, 0x0a, 0x00, 0x00, 0xb7, 0xe7, 0x00, 0x2f,
    0x83, 0xa7, 0xc7, 0x20, 0x91, 0xc3, 0x82, 0x87, 0x82, 0x80, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
    0xb0, 0x57, 0x04, 0x40, 0x5b, 0x25, 0x75, 0x5d, 0x20, 0x46, 0x61, 0x69, 0x6c, 0x65, 0x64, 0x20,
    0x74, 0x6f, 0x20, 0x61, 0x63, 0x71, 0x75, 0x69, 0x72, 0x65, 0x20, 0x74, 0x68, 0x65, 0x20, 0x67,
    0x72, 0x61, 0x6e, 0x74, 0x20, 0x66, 0x6f, 0x72, 0x20, 0x50, 0x48, 0x59, 0x20, 0x65, 0x76, 0x65,
    0x6e, 0x74, 0x0a, 0x00, 0x5b, 0x25, 0x75, 0x5d, 0x20, 0x46, 0x61, 0x69, 0x6c, 0x65, 0x64, 0x20,
    0x74, 0x6f, 0x20, 0x72, 0x65, 0x6c, 0x65, 0x61, 0x73, 0x65, 0x20, 0x74, 0x68, 0x65, 0x20, 0x67,
    0x72, 0x61, 0x6e, 0x74, 0x20, 0x66, 0x6f, 0x72, 0x20, 0x50, 0x48, 0x59, 0x20, 0x65, 0x76, 0x65,
    0x6e, 0x74, 0x0a, 0x00, 0x7d, 0x15, 0x93, 0x07, 0xf0, 0x02, 0x63, 0xea, 0xa7, 0x00, 0xb7, 0xa7,
    0x04, 0x40, 0x93, 0x87, 0x47, 0x93, 0xaa, 0x97, 0x03, 0xc5, 0x07, 0x00, 0x82, 0x80, 0x13, 0x05,
    0xf0, 0x0f, 0x82, 0x80, 0x79, 0x71, 0x26, 0xd2, 0xaa, 0x84, 0x2e, 0x85, 0x4a, 0xd0, 0x4e, 0xce,
    0x06, 0xd6, 0x22, 0xd4, 0x2e, 0x89, 0xb2, 0x89, 0x36, 0xc6, 0xe9, 0x37, 0x93, 0x07, 0xf0, 0x0f,
    0x63, 0x0e, 0xf5, 0x06, 0x91, 0x47, 0x63, 0xe5, 0x97, 0x04, 0xb7, 0xe7, 0x00, 0x2f, 0x93, 0x87,
    0x07, 0x38, 0xb3, 0x85, 0x27, 0x01, 0xb7, 0xa7, 0x04, 0x40, 0x93, 0x87, 0xc7, 0x92, 0xa6, 0x97,
    0x03, 0xc6, 0x05, 0x00, 0x32, 0x47, 0x83, 0xc5, 0x07, 0x00, 0xce, 0x86, 0x2a, 0x84, 0x97, 0x30,
    0x7f, 0x00, 0xe7, 0x80, 0x60, 0x94, 0x22, 0x85, 0x97, 0x30, 0x7f, 0x00, 0xe7, 0x80, 0x80, 0x93,
    0x01, 0x45, 0xb2, 0x50, 0x22, 0x54, 0x92, 0x54, 0x02, 0x59, 0xf2, 0x49, 0x45, 0x61, 0x82, 0x80,
    0xb7, 0x07, 0x08, 0x2f, 0x83, 0xa7, 0x87, 0xf9, 0xdc, 0x57, 0x82, 0x97, 0xaa, 0x85, 0x37, 0x66,
    0x04, 0x40, 0x37, 0xe5, 0x00, 0x2f, 0x93, 0x06, 0x00, 0x0b, 0x13, 0x06, 0x46, 0x9b, 0x13, 0x05,
    0x45, 0x3b, 0x97, 0xe0, 0x15, 0x11, 0xe7, 0x80, 0xe0, 0x16, 0x01, 0xa0, 0x13, 0x05, 0x20, 0x10,
    0xc9, 0xb7, 0x00, 0x00, 0xa8, 0x61, 0x00, 0x00, 0x20, 0x4e, 0x00, 0x00, 0x88, 0x13, 0x00, 0x00,
    0xa8, 0x61, 0x00, 0x00, 0x50, 0xc3, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
    0x00, 0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
    0x5b, 0x25, 0x75, 0x5d, 0x20, 0x43, 0x4f, 0x3a, 0x20, 0x69, 0x6e, 0x69, 0x74, 0x20, 0x63, 0x6f,
    0x65, 0x78, 0x20, 0x73, 0x63, 0x68, 0x6d, 0x20, 0x65, 0x72, 0x72, 0x6f, 0x72, 0x21, 0x0a, 0x00,
    0x0a, 0x05, 0x07, 0x07, 0x0a, 0x01, 0x01, 0x01, 0x01, 0x07, 0x03, 0x02, 0x01, 0x01, 0x01, 0x01,
    0x04, 0x09, 0x04, 0x04, 0x09, 0x04, 0x09, 0x04, 0x04, 0x05, 0x05, 0x05, 0x05, 0x04, 0x04, 0x04,
    0x04, 0x02, 0x02, 0x02, 0x0f, 0x0a, 0x04, 0x0e, 0x00, 0x0c, 0x08, 0x03, 0x01, 0x0a, 0x0a, 0x0f,
    0x0f, 0x00, 0x00, 0x00, 0x5b, 0x25, 0x75, 0x5d, 0x20, 0x25, 0x73, 0x20, 0x25, 0x75, 0x0a, 0x00,
    0x5b, 0x25, 0x75, 0x5d, 0x20, 0x43, 0x4f, 0x3a, 0x20, 0x63, 0x72, 0x65, 0x61, 0x74, 0x65, 0x20,
    0x73, 0x65, 0x6d, 0x61, 0x70, 0x68, 0x6f, 0x72, 0x65, 0x20, 0x65, 0x72, 0x72, 0x6f, 0x72, 0x21,
};

/* [S31-RX probe] phy_change_channel wrap: the per-channel retune gate.
 * The scan state machine calls this through chm_phy_change_channel on
 * every channel switch; if the count stays zero the channel write is
 * being skipped upstream, and a nonzero failure rc points inside the
 * PHY's own gating. Print rc and the current channel word so a silent
 * partial retune is visible too. */
extern int __real_phy_change_channel(uint8_t chan, uint8_t second, uint8_t mode);
unsigned llgo_chm_chan_calls;

int __wrap_phy_change_channel(uint8_t chan, uint8_t second, uint8_t mode) {
    extern int ets_printf(const char *, ...);
    llgo_chm_chan_calls++;
    int rc = __real_phy_change_channel(chan, second, mode);
    ets_printf("[chm] call n=%u chan=%u sec=%u mode=%u rc=%d\n",
        llgo_chm_chan_calls, chan, second, mode, rc);
    return rc;
}
