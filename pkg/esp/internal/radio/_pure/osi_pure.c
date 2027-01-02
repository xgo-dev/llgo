//go:build llgo && baremetal && (esp32c3flash || esp32s3)

#if defined(__riscv) || defined(__XTENSA__) || defined(ESPRADIO_HOST_TEST)
/* Pure-C slices of osi.c that run on the host.
 *
 * The C3 queue implementation and the ets_timer slot table carry no
 * hardware dependency beyond the platform time/yield hooks, which the host
 * coverage harness stubs. osi.c includes this file in place of those
 * sections so the target build compiles the same translation unit, while
 * the host coverage harness compiles this file directly.
 */
#include <stdarg.h>
#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>
#include <stdio.h>
#include <string.h>

#ifndef OSI_FUNCS_TIME_BLOCKING
#define OSI_FUNCS_TIME_BLOCKING 0xffffffffu
#endif

void espradio_task_yield_go(void);
uint64_t espradio_time_us_now(void);
bool espradio_in_hw_isr(void);
void *espradio_arena_alloc(size_t size);
void espradio_arena_free(void *p);

typedef struct espradio_queue {
    void *handle;
    uint8_t *storage;
    uint32_t len;
    uint32_t item_size;
    uint32_t read;
    uint32_t write;
    uint32_t count;
    int lock;
    struct espradio_queue *next_queue;
} espradio_queue_t;

static espradio_queue_t *s_queues_head;
static int s_queues_lock;

/* These spins must yield.
 *
 * There is one core and no preemption, so if the holder is another goroutine a
 * bare spin never terminates -- the holder can only run if we give it the CPU.
 * event_lock() below already does this; these two did not, which is the bug.
 *
 * Yielding here is safe precisely because these are our own locks around our own
 * queue bookkeeping.  It would NOT be safe inside a region the blob treats as a
 * critical section: yielding out of one of those is what let two contexts
 * re-enter the BLE controller's rw_schedule() and deliver a single ACL packet to
 * the host twice, permanently desynchronising the ATT request/response stream.
 * The distinction is whose invariant the lock protects, not the lock's shape.
 *
 * In real interrupt context there is no goroutine to yield from, so spin instead.
 * That case tests espradio_in_hw_isr() rather than the blob-facing _is_from_isr,
 * which is also true when the blob's ISR body runs on the scheduler goroutine. */
static void spin_yield(void) {
    if (espradio_in_hw_isr()) return;
    espradio_task_yield_go();
}

static void queue_list_lock(void) {
    while (__sync_lock_test_and_set(&s_queues_lock, 1)) {
        spin_yield();
    }
}

static void queue_list_unlock(void) {
    __sync_lock_release(&s_queues_lock);
}

static void queue_lock(espradio_queue_t *q) {
    while (__sync_lock_test_and_set(&q->lock, 1)) {
        spin_yield();
    }
}

static void queue_unlock(espradio_queue_t *q) {
    __sync_lock_release(&q->lock);
}

static espradio_queue_t *queue_resolve(void *ptr) {
    if (!ptr) return NULL;
    queue_list_lock();
    for (espradio_queue_t *q = s_queues_head; q; q = q->next_queue) {
        if (ptr == q || *(void **)ptr == q) {
            queue_list_unlock();
            return q;
        }
    }
    queue_list_unlock();
    return NULL;
}

static espradio_queue_t *queue_unlink(void *ptr) {
    if (!ptr) return NULL;
    queue_list_lock();
    espradio_queue_t *prev = NULL;
    for (espradio_queue_t *q = s_queues_head; q; q = q->next_queue) {
        if (ptr == q || *(void **)ptr == q) {
            if (prev) {
                prev->next_queue = q->next_queue;
            } else {
                s_queues_head = q->next_queue;
            }
            q->next_queue = NULL;
            queue_list_unlock();
            return q;
        }
        prev = q;
    }
    queue_list_unlock();
    return NULL;
}

void *espradio_generic_queue_create(uint32_t queue_len, uint32_t item_size) {
    if (queue_len < 1) queue_len = 1;
    if (item_size < 1) item_size = 1;
    espradio_queue_t *q = (espradio_queue_t *)espradio_arena_alloc(sizeof(*q));
    if (!q) {
#if ESPRADIO_OSI_DEBUG
        printf("osi: queue_create failed: alloc queue len=%lu size=%lu\n",
               (unsigned long)queue_len, (unsigned long)item_size);
#endif
        return NULL;
    }
    size_t bytes = (size_t)queue_len * (size_t)item_size;
    q->storage = (uint8_t *)espradio_arena_alloc(bytes);
    if (!q->storage) {
#if ESPRADIO_OSI_DEBUG
        printf("osi: queue_create failed: alloc storage bytes=%lu len=%lu size=%lu\n",
               (unsigned long)bytes, (unsigned long)queue_len, (unsigned long)item_size);
#endif
        espradio_arena_free(q);
        return NULL;
    }
    q->len = queue_len;
    q->item_size = item_size;
    q->read = 0;
    q->write = 0;
    q->count = 0;
    q->lock = 0;
    q->handle = q;
    queue_list_lock();
    q->next_queue = s_queues_head;
    s_queues_head = q;
    queue_list_unlock();
#if ESPRADIO_OSI_DEBUG
    printf("osi: queue_create q=%p len=%lu size=%lu\n",
           (void *)q, (unsigned long)queue_len, (unsigned long)item_size);
#endif
    return &q->handle;
}

void espradio_generic_queue_delete(void *queue) {
    espradio_queue_t *q = queue_unlink(queue);
    if (!q) return;
#if ESPRADIO_OSI_DEBUG
    printf("osi: queue_delete q=%p len=%lu size=%lu\n",
           (void *)q, (unsigned long)q->len, (unsigned long)q->item_size);
#endif
    queue_lock(q);
    espradio_arena_free(q->storage);
    q->storage = NULL;
    q->len = 0;
    q->item_size = 0;
    q->read = 0;
    q->write = 0;
    q->count = 0;
    q->handle = NULL;
    queue_unlock(q);
    espradio_arena_free(q);
}

static void *espradio_queue_create(uint32_t queue_len, uint32_t item_size) {
#if ESPRADIO_OSI_DEBUG
    printf("osi: queue_create len=%lu size=%lu\n", (unsigned long)queue_len, (unsigned long)item_size);
#endif
    return espradio_generic_queue_create(queue_len, item_size);
}

static void espradio_queue_delete(void *queue) {
#if ESPRADIO_OSI_DEBUG
    printf("osi: queue_delete %p\n", queue);
#endif
    espradio_generic_queue_delete(queue);
}

/* Counts sends rejected because the destination queue was full.  block_time_tick
 * is ignored, so a blob "blocking" send never blocks and the item is simply
 * lost; this counter is the only evidence that happened. */
static volatile uint32_t s_queue_send_full;

uint32_t espradio_queue_send_full_count(void) { return s_queue_send_full; }

int32_t espradio_queue_send(void *queue, void *item, uint32_t block_time_tick) {
    (void)block_time_tick;
    espradio_queue_t *q = queue_resolve(queue);
    if (!q || !item) return 0;
    queue_lock(q);
    if (q->count == q->len) {
        queue_unlock(q);
        s_queue_send_full++;
        return 0;
    }
    memcpy(q->storage + ((size_t)q->write * q->item_size), item, q->item_size);
    q->write++;
    if (q->write == q->len) q->write = 0;
    q->count++;
    queue_unlock(q);
    return 1;
}

static int32_t espradio_queue_send_to_back(void *queue, void *item, uint32_t block_time_tick) {
#if ESPRADIO_OSI_DEBUG
    printf("osi: queue_send_to_back q=%p tick=%lu\n", queue, (unsigned long)block_time_tick);
#endif
    return espradio_queue_send(queue, item, block_time_tick);
}

static int32_t espradio_queue_send_to_front(void *queue, void *item, uint32_t block_time_tick) {
#if ESPRADIO_OSI_DEBUG
    printf("osi: queue_send_to_front q=%p tick=%lu\n", queue, (unsigned long)block_time_tick);
#endif
    return espradio_queue_send(queue, item, block_time_tick);
}

int32_t espradio_queue_recv(void *queue, void *item, uint32_t block_time_tick) {
    espradio_queue_t *q = queue_resolve(queue);
    if (!q || !item) return 0;

    /* Cap "forever" timeout to 10ms so BLE controller task wakes periodically.
     * Without this, the task blocks indefinitely on g_rw_schd_queue and never
     * runs ke_task_schedule/btdm_rw_run to process scan scheduling. */
    uint64_t deadline = 0;
    int forever = 0;
    if (block_time_tick == OSI_FUNCS_TIME_BLOCKING || block_time_tick > 10) {
        block_time_tick = 10; /* cap to 10ms */
    }
    if (block_time_tick != 0) {
        deadline = espradio_time_us_now() + ((uint64_t)block_time_tick * 1000ULL);
    }

    for (;;) {
        queue_lock(q);
        if (q->count != 0) {
            memcpy(item, q->storage + ((size_t)q->read * q->item_size), q->item_size);
            q->read++;
            if (q->read == q->len) q->read = 0;
            q->count--;
            queue_unlock(q);
            return 1;
        }
        queue_unlock(q);

        if (block_time_tick == 0) {
            if (!espradio_in_hw_isr()) {
                espradio_task_yield_go(); /* yield on failed non-blocking recv (prevents BT task starvation) */
            }
            return 0;
        }
        if (!forever && espradio_time_us_now() >= deadline) return 0;
        if (espradio_in_hw_isr()) return 0;
        espradio_task_yield_go();
    }
}

static uint32_t espradio_queue_msg_waiting(void *queue) {
#if ESPRADIO_OSI_DEBUG
    printf("osi: queue_msg_waiting q=%p\n", (void *)queue);
#endif
    espradio_queue_t *q = queue_resolve(queue);
    if (!q) return 0;
    queue_lock(q);
    uint32_t count = q->count;
    queue_unlock(q);
    return count;
}

uint32_t espradio_queue_len(void *queue) {
    return espradio_queue_msg_waiting(queue);
}

void *espradio_wifi_create_queue(int queue_len, int item_size) {
    return espradio_generic_queue_create((uint32_t)queue_len, (uint32_t)item_size);
}

void espradio_wifi_delete_queue(void *queue) {
    espradio_generic_queue_delete(queue);
}

/* ─── BLE-accessible queue wrappers (bt_ble.c uses these) ─── */
void *espradio_queue_create_internal(uint32_t len, uint32_t item_size) {
    return espradio_generic_queue_create(len, item_size);
}
void espradio_queue_delete_internal(void *queue) {
    espradio_generic_queue_delete(queue);
}
int32_t espradio_queue_recv_from_isr(void *queue, void *item, void *hptw) {
    (void)hptw;
    espradio_queue_t *q = queue_resolve(queue);
    if (!q || !item) return 0;
    queue_lock(q);
    if (q->count != 0) {
        memcpy(item, q->storage + ((size_t)q->read * q->item_size), q->item_size);
        q->read++;
        if (q->read == q->len) q->read = 0;
        q->count--;
        queue_unlock(q);
        return 1;
    }
    queue_unlock(q);
    return 0;
}


/* On ESP32, place WiFi-only tables in DRAM1 (.wifibss) to free SRAM2. */
#if CONFIG_IDF_TARGET_ESP32
#define WIFIBSS __attribute__((section(".wifibss")))
#else
#define WIFIBSS
#endif

#define TIMER_SLOTS 32
static struct {
    void *ptimer;
    void (*fn)(void *);
    void *arg;
    bool active;
    bool periodic;
    bool pending_setfn;
    uint64_t interval_us;
    uint64_t deadline_us;
} timer_slots[TIMER_SLOTS] WIFIBSS;
static unsigned timer_slots_used;

void espradio_timer_fire(void *ptimer);

/* Reset runtime state only. The ptimer -> callback registration must
 * survive: net80211's scan timers (scan_enter_oper_channel et al.) are
 * setfn'd during esp_wifi_init and armed after esp_wifi_start, so a full
 * wipe here makes timer_arm fail ("not found") and the scan stalls on its
 * first channel until another scan_start aborts it. */
void espradio_timer_pending_reset(void) {
    for (unsigned i = 0; i < timer_slots_used; i++) {
        timer_slots[i].active = false;
        timer_slots[i].periodic = false;
        timer_slots[i].pending_setfn = false;
        timer_slots[i].interval_us = 0;
        timer_slots[i].deadline_us = 0;
    }
}

static int timer_slot_find(void *ptimer) {
    for (unsigned i = 0; i < timer_slots_used; i++)
        if (timer_slots[i].ptimer == ptimer)
            return (int)i;
    return -1;
}

static int timer_slot_alloc(void *ptimer) {
    int i = timer_slot_find(ptimer);
    if (i >= 0) return i;
    if (timer_slots_used >= TIMER_SLOTS) return -1;
    i = (int)timer_slots_used++;
    timer_slots[i].ptimer = ptimer;
    return i;
}

int espradio_timer_poll_due(int max_fire);
void espradio_task_yield_go(void);

void espradio_timer_fire(void *ptimer);

/**************************************************************************
 * Name: timer_setfn
 *
 * Description:
 *   Set timer callback and arg; store in ets_timer (blob) and in slots.
 *
 * Input Parameters:
 *   ptimer    - Timer handle
 *   pfunction - Callback
 *   parg      - Callback argument
 * 1:1 compatibility with esp-wifi timer_compat: timer_setfn only registers callback/arg
 * and clears active state; the callback executes only via timer_arm/timer_arm_us.
 *************************************************************************/
#if CONFIG_IDF_TARGET_ESP32C3
#define C3_COEX_INTC_THRESH_REG (*(volatile uint32_t *)0x600C2194u)
static inline uint32_t c3_timer_lock(void) {
    uint32_t prev = C3_COEX_INTC_THRESH_REG;
    C3_COEX_INTC_THRESH_REG = 15u;
    __asm__ volatile("fence iorw, iorw" ::: "memory");
    return prev;
}
static inline void c3_timer_unlock(uint32_t prev) {
    __asm__ volatile("fence iorw, iorw" ::: "memory");
    C3_COEX_INTC_THRESH_REG = prev;
    __asm__ volatile("fence iorw, iorw" ::: "memory");
}
#else
static inline uint32_t c3_timer_lock(void) { return 0; }
static inline void c3_timer_unlock(uint32_t prev) { (void)prev; }
#endif

static void espradio_timer_setfn(void *ptimer, void *pfunction, void *parg) {
#if ESPRADIO_OSI_DEBUG
    printf("osi: timer_setfn ptimer=%p fn=%p arg=%p\n", (void *)ptimer, (void *)pfunction, (void *)parg);
#endif
    uint32_t lk = c3_timer_lock();
    if (ptimer) {
        struct ets_timer *t = (struct ets_timer *)ptimer;
        t->next = NULL;
        t->period = 0;
        t->func = (void (*)(void *))pfunction;
        t->priv = parg;
        t->expire = 0;
    }
    int i = timer_slot_alloc(ptimer);
    if (i >= 0) {
        timer_slots[i].fn = (void (*)(void *))pfunction;
        timer_slots[i].arg = parg;
        timer_slots[i].active = false;
        timer_slots[i].periodic = false;
        timer_slots[i].pending_setfn = false;
        timer_slots[i].interval_us = 0;
        timer_slots[i].deadline_us = 0;
    }
    c3_timer_unlock(lk);
    // IDF-compatible behavior: timer_setfn only registers callback/arg.
}

static void espradio_timer_disarm(void *timer) {
    uint32_t lk = c3_timer_lock();
    int i = timer_slot_find(timer);
    if (i >= 0) {
        timer_slots[i].active = false;
        timer_slots[i].pending_setfn = false;
    }
    c3_timer_unlock(lk);
}

static void espradio_timer_done(void *ptimer) {
#if ESPRADIO_OSI_DEBUG
    printf("osi: timer_done ptimer=%p\n", (void *)ptimer);
#endif
    uint32_t lk = c3_timer_lock();
    int i = timer_slot_find(ptimer);
    if (i >= 0) {
        timer_slots[i].active = false;
        timer_slots[i].periodic = false;
        timer_slots[i].fn = NULL;
        timer_slots[i].arg = NULL;
        if ((unsigned)i + 1 < timer_slots_used) {
            memmove(&timer_slots[i], &timer_slots[i + 1], (timer_slots_used - (unsigned)i - 1) * sizeof(timer_slots[0]));
        }
        timer_slots_used--;
    }
    if (ptimer) {
        struct ets_timer *t = (struct ets_timer *)ptimer;
        t->priv = NULL;
        t->func = NULL;
    }
    c3_timer_unlock(lk);
}

/**************************************************************************
 * Name: timer_arm
 *
 * Description:
 *   Start timer (one-shot or repeat).
 *
 * Input Parameters:
 *   timer - Timer handle
 *   tmout - Timeout in ticks
 *   repeat - true if periodic
 *************************************************************************/
static void espradio_timer_arm(void *timer, uint32_t tmout, bool repeat) {
#if ESPRADIO_OSI_DEBUG
    printf("osi: timer_arm timer=%p tmout=%lu repeat=%d\n", (void *)timer, (unsigned long)tmout, (int)repeat);
#endif
    uint64_t now = espradio_time_us_now();
    uint32_t lk = c3_timer_lock();
    int i = timer_slot_find(timer);
    if (i < 0) {
        c3_timer_unlock(lk);
#if ESPRADIO_OSI_DEBUG
        printf("osi: timer_arm not found timer=%p\n", timer);
#endif
        return;
    }
    uint64_t us = (uint64_t)tmout * 1000ULL;
    if (us == 0) us = 1;
    timer_slots[i].active = true;
    timer_slots[i].periodic = repeat;
    timer_slots[i].pending_setfn = false;
    timer_slots[i].interval_us = us;
    timer_slots[i].deadline_us = now + us;
    c3_timer_unlock(lk);
    if (tmout == 0) {
        espradio_timer_fire(timer);
        return;
    }
}

void espradio_timer_fire(void *ptimer) {
#if ESPRADIO_OSI_DEBUG
    printf("osi: timer_fire begin ptimer=%p\n", (void *)ptimer);
#endif
    uint32_t lk = c3_timer_lock();
    int i = timer_slot_find(ptimer);
    void (*fn)(void *) = NULL;
    void *arg = NULL;
    if (i >= 0) {
        if (!timer_slots[i].active) {
            c3_timer_unlock(lk);
#if ESPRADIO_OSI_DEBUG
            printf("osi: timer_fire skip inactive ptimer=%p\n", (void *)ptimer);
#endif
            return;
        }
        if (!timer_slots[i].periodic) {
            timer_slots[i].active = false;
            timer_slots[i].pending_setfn = false;
        }
    }
    if (i >= 0 && timer_slots[i].fn) {
        fn = timer_slots[i].fn;
        arg = timer_slots[i].arg;
    } else if (ptimer) {
        struct ets_timer *t = (struct ets_timer *)ptimer;
        fn = t->func;
        arg = t->priv;
    }
    c3_timer_unlock(lk);
 #if ESPRADIO_OSI_DEBUG
    printf("osi: timer_fire resolved ptimer=%p slot=%d fn=%p arg=%p\n", (void *)ptimer, i, (void *)fn, arg);
 #endif
    if (fn) {
#if defined(__riscv)
        uintptr_t addr = (uintptr_t)fn;
        if (addr < 0x40000000u || addr >= 0x42800000u) {
            printf("osi: timer_fire BAD fn=%p arg=%p ptimer=%p slot=%d — skipping\n",
                   (void *)fn, arg, (void *)ptimer, i);
            return;
        }
#endif
#if ESPRADIO_OSI_DEBUG
        printf("osi: timer_fire calling fn=%p arg=%p\n", (void *)fn, arg);
#endif
        fn(arg);
#if ESPRADIO_OSI_DEBUG
        printf("osi: timer_fire returned fn=%p arg=%p\n", (void *)fn, arg);
#endif
    }
#if ESPRADIO_OSI_DEBUG
    else
        printf("osi: timer_fire no slot and no fn in ptimer\n");
    printf("osi: timer_fire end ptimer=%p\n", (void *)ptimer);
#endif
}

static void espradio_timer_arm_us(void *ptimer, uint32_t us, bool repeat) {
#if ESPRADIO_OSI_DEBUG
    printf("osi: timer_arm_us ptimer=%p us=%lu repeat=%d\n", (void *)ptimer, (unsigned long)us, (int)repeat);
#endif
    uint64_t now = espradio_time_us_now();
    uint32_t lk = c3_timer_lock();
    int i = timer_slot_find(ptimer);
    if (i < 0) {
        c3_timer_unlock(lk);
#if ESPRADIO_OSI_DEBUG
        printf("osi: timer_arm_us not found ptimer=%p\n", ptimer);
#endif
        return;
    }
    uint64_t usec = us;
    if (usec == 0) usec = 1;
    timer_slots[i].active = true;
    timer_slots[i].periodic = repeat;
    timer_slots[i].pending_setfn = false;
    timer_slots[i].interval_us = usec;
    timer_slots[i].deadline_us = now + usec;
    c3_timer_unlock(lk);
    if (us == 0) {
        espradio_timer_fire(ptimer);
        return;
    }
}

int espradio_timer_poll_due(int max_fire) {
    if (max_fire <= 0) {
        return 0;
    }
    int fired = 0;
    uint64_t now = espradio_time_us_now();
    {
        uint32_t lk = c3_timer_lock();
        for (unsigned i = 0; i < timer_slots_used; i++) {
            if (timer_slots[i].active) {
                continue;
            }
            struct ets_timer *t = (struct ets_timer *)timer_slots[i].ptimer;
            if (!t || !t->func || t->expire == 0) {
                continue;
            }
            uint64_t interval_us = (uint64_t)t->expire * 1000ULL;
            if (interval_us == 0) {
                interval_us = 1;
            }
            timer_slots[i].active = true;
            timer_slots[i].periodic = (t->period != 0);
            timer_slots[i].interval_us = interval_us;
            timer_slots[i].deadline_us = now + interval_us;
        }
        c3_timer_unlock(lk);
    }
    for (int pass = 0; pass < max_fire; pass++) {
        void *ptimer = NULL;
        uint32_t lk = c3_timer_lock();
        for (unsigned i = 0; i < timer_slots_used; i++) {
            if (timer_slots[i].active && timer_slots[i].deadline_us <= now) {
                ptimer = timer_slots[i].ptimer;
                if (timer_slots[i].periodic) {
                    timer_slots[i].deadline_us = now + timer_slots[i].interval_us;
                }
                break;
            }
        }
        c3_timer_unlock(lk);
        if (!ptimer) {
            break;
        }
        espradio_timer_fire(ptimer);
        fired++;
        now = espradio_time_us_now();
    }
#if ESPRADIO_OSI_DEBUG
    if (fired > 0) {
        printf("osi: timer_poll_due fired=%d used=%u\n", fired, timer_slots_used);
    }
#endif
    return fired;
}

#endif
