/* BTDM OSAL strong overrides for the bare-metal S31 BT link.
 *
 * The closed-source BT blobs (libble_app.a controller + libbtdm_common.a
 * common) reach the OS through the wr_btdm_osal_* functions. libbtdm_common.a
 * carries weak FreeRTOS-based fallbacks (member 14.o); providing these strong
 * definitions replaces them at static-link time, exactly like the wifi demo
 * fills its wifi_osi_funcs_t table - except here the blob calls the symbols
 * directly, no runtime registration step exists.
 *
 * The NimBLE host reaches the same primitives through its NPL: the esp-idf
 * nimble_npl_os.h maps ble_npl_* inline onto btdm_osal_*, which this file's
 * btdm_osal.h maps onto wr_btdm_osal_*. One table serves both sides.
 *
 * Semantics per the upstream btdm_osal_freertos.c (pinned ad20ded62a2):
 *   - eventq: FreeRTOS queue of `struct btdm_osal_event *`; every event has a
 *     `queued` flag, put is a no-op while queued, get clears it.
 *   - mutex: recursive (xSemaphoreTakeRecursive); pend(0) is try-lock.
 *   - sem: counting (max 128 upstream; we track the caller's init token).
 *   - callout: one-shot esp_timer that puts its event into a queue (or runs
 *     the fn directly when created without a queue).
 *   - time: ticks are milliseconds in this OSAL (llgo_osal_task_ms_to_tick
 *     is identity upstream too - esp_timer path), so all conversions are
 *     1:1 and callout_reset(ticks) arms a timer for ticks milliseconds.
 *   - hw critical: OSAL crit enter/exit (interrupt disable + yield
 *     suppression counter).
 *   - task: goroutine per task via llgo_osal_task_create (the blob only
 *     checks the return and the out handle).
 *   - malloc: newlib heap (DMA-capable internal SRAM on this build).
 *
 * ISR discipline mirrors the wifi OSAL: everything callable from the blob's
 * interrupt context must not block or touch the Go scheduler. Only the
 * eventq/sem "FromISR" shapes and hw critical are documented to run there;
 * they resolve to non-blocking OSAL primitives (try-send / try-take).
 */
#include <stdint.h>
#include <stddef.h>
#include <stdbool.h>
#include <string.h>
#include <stdlib.h>

#include "btdm_osal.h"
#include "btdm_osal_freertos.h" /* struct btdm_osal_*_freertos shapes */
#include "btdm_mempool.h"
#include "btdm_user_cfg.h"

/* ---- OSAL exports (osal/exported.go, C-ABI) ---- */
extern void llgo_osal_crit_enter(void);
extern void llgo_osal_crit_exit(void);
extern int32_t llgo_osal_is_from_isr_context(void);
extern uint32_t llgo_osal_esp_timer_ms(void);
extern int64_t llgo_osal_esp_timer_us(void);
extern int32_t llgo_osal_task_create(uintptr_t fn, uintptr_t name, uint32_t stack,
                                     uintptr_t param, uint32_t prio, uintptr_t handleOut);
extern void llgo_osal_task_delete(uintptr_t h);
extern uint32_t llgo_osal_task_get_current_task(void);
extern uintptr_t llgo_osal_queue_create(uint32_t len, uint32_t itemSize);
extern void llgo_osal_queue_delete(uintptr_t h);
extern int32_t llgo_osal_queue_send(uintptr_t h, uintptr_t item, uint32_t tickMs);
extern int32_t llgo_osal_queue_send_to_front(uintptr_t h, uintptr_t item, uint32_t tickMs);
extern int32_t llgo_osal_queue_recv(uintptr_t h, uintptr_t item, uint32_t tickMs);
extern uint32_t llgo_osal_queue_msg_waiting(uintptr_t h);
extern uintptr_t llgo_osal_semphr_create(uint32_t max, uint32_t init);
extern void llgo_osal_semphr_delete(uintptr_t h);
extern int32_t llgo_osal_semphr_take(uintptr_t h, uint32_t tickMs);
extern int32_t llgo_osal_semphr_give(uintptr_t h);
extern int32_t llgo_osal_sem_count(uintptr_t h);
extern uintptr_t llgo_osal_recursive_mutex_create(void);
extern void llgo_osal_mutex_delete(uintptr_t h);
extern int32_t llgo_osal_mutex_lock(uintptr_t h, uint32_t tickMs);
extern int32_t llgo_osal_mutex_unlock(uintptr_t h);
extern uintptr_t llgo_osal_timer_alloc(uintptr_t owner);
extern void llgo_osal_timer_free(uintptr_t h);
extern void llgo_osal_timer_arm_us(uintptr_t h, uint32_t us, int32_t repeat);
extern void llgo_osal_timer_disarm(uintptr_t h);
extern void llgo_osal_timer_setfn(uintptr_t h, uintptr_t fn, uintptr_t arg);
extern void llgo_bt_ets_printf(const char *fmt, ...);

#define TIME_FOREVER 0xffffffffu /* portMAX_DELAY shape */
#define IS_ISR() (llgo_osal_is_from_isr_context() != 0)

static int evq_get_trace;

static inline void *osal_calloc(size_t n, size_t s) { return calloc(n, s); }
static inline void osal_free(void *p) { free(p); }

/* --------------------------------------------------------------------------
 * counters for the FAIL-path forensic dump (flat variables: no locking on the
 * hot path, cf. wifi OSAL's BlkStats).
 * ------------------------------------------------------------------------ */
uint32_t btdm_stat_evq_put_isr_fail;
uint32_t btdm_stat_sem_pend_isr_fail;
uint32_t btdm_stat_task_creates;
uint32_t btdm_stat_callout_fires;
uint32_t btdm_stat_callout_arms;
uint32_t btdm_stat_malloc_total;
uint32_t btdm_stat_malloc_fail;
uint32_t btdm_stat_free_total;
uint32_t btdm_stat_isr_puts;

/* --------------------------------------------------------------------------
 * OSAL event / eventq
 * ------------------------------------------------------------------------ */

/* struct btdm_osal_event_freertos (btdm_osal_freertos.h) is
 * { btdm_osal_event_fn *fn; void *arg; bool queued; }; we reuse it verbatim
 * so the blob's sizeof-based expectations (none known) stay honest. */

static inline struct btdm_osal_event_freertos *ev_impl(struct btdm_osal_event *ev) {
    return (struct btdm_osal_event_freertos *)ev->event;
}

void wr_btdm_osal_event_run(struct btdm_osal_event *ev) {
    struct btdm_osal_event_freertos *e = ev_impl(ev);
    e->fn(ev);
}

void wr_btdm_osal_event_init(struct btdm_osal_event *ev, btdm_osal_event_fn *fn, void *arg) {
    if (!ev->event) {
        ev->event = osal_calloc(1, sizeof(struct btdm_osal_event_freertos));
    }
    struct btdm_osal_event_freertos *e = ev_impl(ev);
    memset(e, 0, sizeof(*e));
    e->fn = fn;
    e->arg = arg;
}

void wr_btdm_osal_event_deinit(struct btdm_osal_event *ev) {
    if (!ev->event) return;
    osal_free(ev->event);
    ev->event = NULL;
}

void wr_btdm_osal_event_reset(struct btdm_osal_event *ev) {
    ev_impl(ev)->queued = 0;
}

bool wr_btdm_osal_event_is_queued(struct btdm_osal_event *ev) {
    return ev->event ? ev_impl(ev)->queued != 0 : false;
}

void *wr_btdm_osal_event_get_arg(struct btdm_osal_event *ev) {
    return ev_impl(ev)->arg;
}

void wr_btdm_osal_event_set_arg(struct btdm_osal_event *ev, void *arg) {
    ev_impl(ev)->arg = arg;
}

/* The eventq is an OSAL queue carrying `struct btdm_osal_event *` values.
 * The freertos adapter stores the queue handle in place of the
 * btdm_osal_eventq's void*; we keep the same shape. */

void wr_btdm_osal_eventq_init(struct btdm_osal_eventq *evq) {
    struct btdm_osal_eventq_freertos *q = (struct btdm_osal_eventq_freertos *)evq;
    if (q->q) return;
    /* Upstream depth: s_btdm_osal_evtq_deepth = elem->evt_count (ble.c's
     * osal_elem_calc: controller N + host 14). The OSAL queue holds
     * pointers: itemSize = 4. */
    extern uint32_t btdm_osal_evtq_depth(void);
    uint32_t depth = btdm_osal_evtq_depth();
    if (depth == 0) depth = 16;
    q->q = (void *)llgo_osal_queue_create(depth, 4);
}

void wr_btdm_osal_eventq_deinit(struct btdm_osal_eventq *evq) {
    struct btdm_osal_eventq_freertos *q = (struct btdm_osal_eventq_freertos *)evq;
    if (q->q) {
        llgo_osal_queue_delete((uintptr_t)q->q);
        q->q = NULL;
    }
}

struct btdm_osal_event *wr_btdm_osal_eventq_get(struct btdm_osal_eventq *evq, btdm_osal_time_t tmo) {
    struct btdm_osal_eventq_freertos *q = (struct btdm_osal_eventq_freertos *)evq;
    struct btdm_osal_event *ev = NULL;
    int32_t ok;
    if (IS_ISR()) {
        /* upstream asserts tmo==0 in ISR and does a FromISR receive */
        ok = llgo_osal_queue_recv((uintptr_t)q->q, (uintptr_t)&ev, 0);
    } else {
        uint32_t t = tmo == 0 ? 0 : tmo;
        /* portMAX_DELAY maps to the OSAL's forever sentinel */
        ok = llgo_osal_queue_recv((uintptr_t)q->q, (uintptr_t)&ev, t == TIME_FOREVER ? TIME_FOREVER : t);
    }
    if (!ok) {
        ev = NULL;
    }
    if (ev && ev_impl(ev)) {
        ev_impl(ev)->queued = false;
    }
    return ev;
}

static inline void evq_put_impl(struct btdm_osal_eventq *evq, struct btdm_osal_event *ev, bool front) {
    struct btdm_osal_eventq_freertos *q = (struct btdm_osal_eventq_freertos *)evq;
    struct btdm_osal_event_freertos *e = ev_impl(ev);
    if (e->queued) return;
    e->queued = true;
    int32_t ok;
    if (IS_ISR()) {
        /* try once; a full queue in ISR context drops (counted). The freertos
         * adapter asserts instead, but a dropped event beats a wedged CPU in
         * a cooperative runtime, and the count surfaces it. */
        ok = front ? llgo_osal_queue_send_to_front((uintptr_t)q->q, (uintptr_t)&ev, 0)
                   : llgo_osal_queue_send((uintptr_t)q->q, (uintptr_t)&ev, 0);
        if (!ok) btdm_stat_evq_put_isr_fail++;
        btdm_stat_isr_puts++;
    } else {
        ok = front ? llgo_osal_queue_send_to_front((uintptr_t)q->q, (uintptr_t)&ev, TIME_FOREVER)
                   : llgo_osal_queue_send((uintptr_t)q->q, (uintptr_t)&ev, TIME_FOREVER);
        if (ok) {
            extern void llgo_osal_yield(void);
            llgo_osal_yield();
        }
    }
    if (!ok && !IS_ISR()) {
        /* impossible upstream (portMAX_DELAY); surface loudly */
        llgo_bt_ets_printf("btdm: evq_put blocking send failed\n");
        e->queued = false;
    }
}

volatile uint32_t llgo_osal_null_event_drops;

void wr_btdm_osal_eventq_put(struct btdm_osal_eventq *evq, struct btdm_osal_event *ev) {
    /* Unregistered-callback guard: a callout armed before its event fn was
     * set posts an event whose fn is NULL; the consumer would dispatch it
     * and jump through NULL. Drop and count. */
    struct btdm_osal_event_freertos *e = ev_impl(ev);
    if (e && e->fn == NULL) {
        extern volatile uint32_t llgo_osal_null_event_drops;
        llgo_osal_null_event_drops++;
        if (llgo_osal_null_event_drops <= 4) {
            llgo_bt_ets_printf("btdm: dropped NULL-fn event\n");
        }
        return;
    }
    evq_put_impl(evq, ev, false);
}

void wr_btdm_osal_eventq_put_to_front(struct btdm_osal_eventq *evq, struct btdm_osal_event *ev) {
    evq_put_impl(evq, ev, true);
}

void wr_btdm_osal_eventq_remove(struct btdm_osal_eventq *evq, struct btdm_osal_event *ev) {
    /* upstream drains the whole queue and re-enqueues everything but ev,
     * under the ISR mutex. Same shape here; the OSAL queue drains with
     * tick 0 (try) so both task and ISR contexts are safe. */
    struct btdm_osal_eventq_freertos *q = (struct btdm_osal_eventq_freertos *)evq;
    struct btdm_osal_event_freertos *e = ev_impl(ev);
    if (!e->queued) return;
    uint32_t n = llgo_osal_queue_msg_waiting((uintptr_t)q->q);
    for (uint32_t i = 0; i < n; i++) {
        struct btdm_osal_event *tmp = NULL;
        if (!llgo_osal_queue_recv((uintptr_t)q->q, (uintptr_t)&tmp, 0)) break;
        if (tmp == ev) continue;
        if (!llgo_osal_queue_send((uintptr_t)q->q, (uintptr_t)&tmp, 0)) {
            /* re-queue full: put back the drained item set is impossible;
             * drop with a count (same trade as evq_put in ISR). */
            ev_impl(tmp)->queued = false;
            btdm_stat_evq_put_isr_fail++;
        }
    }
    e->queued = 0;
}

bool wr_btdm_osal_eventq_is_empty(struct btdm_osal_eventq *evq) {
    struct btdm_osal_eventq_freertos *q = (struct btdm_osal_eventq_freertos *)evq;
    return llgo_osal_queue_msg_waiting((uintptr_t)q->q) == 0;
}

/* --------------------------------------------------------------------------
 * mutex (recursive)
 * ------------------------------------------------------------------------ */

btdm_osal_error_t wr_btdm_osal_mutex_init(struct btdm_osal_mutex *mu) {
    struct btdm_osal_mutex_freertos *m = (struct btdm_osal_mutex_freertos *)mu;
    m->handle = (void *)llgo_osal_recursive_mutex_create();
    return m->handle ? BTDM_OSAL_OK : BTDM_OSAL_ENOMEM;
}

btdm_osal_error_t wr_btdm_osal_mutex_deinit(struct btdm_osal_mutex *mu) {
    struct btdm_osal_mutex_freertos *m = (struct btdm_osal_mutex_freertos *)mu;
    if (!m->handle) return BTDM_OSAL_INVALID_PARM;
    llgo_osal_mutex_delete((uintptr_t)m->handle);
    m->handle = NULL;
    return BTDM_OSAL_OK;
}

btdm_osal_error_t wr_btdm_osal_mutex_pend(struct btdm_osal_mutex *mu, btdm_osal_time_t timeout) {
    struct btdm_osal_mutex_freertos *m = (struct btdm_osal_mutex_freertos *)mu;
    if (!m->handle) return BTDM_OSAL_INVALID_PARM;
    if (IS_ISR()) {
        return BTDM_OSAL_ERR_IN_ISR; /* upstream asserts(0); surface instead */
    }
    int32_t ok = llgo_osal_mutex_lock((uintptr_t)m->handle, timeout);
    return ok ? BTDM_OSAL_OK : BTDM_OSAL_TIMEOUT;
}

btdm_osal_error_t wr_btdm_osal_mutex_release(struct btdm_osal_mutex *mu) {
    struct btdm_osal_mutex_freertos *m = (struct btdm_osal_mutex_freertos *)mu;
    if (!m->handle) return BTDM_OSAL_INVALID_PARM;
    if (IS_ISR()) return BTDM_OSAL_ERR_IN_ISR;
    return llgo_osal_mutex_unlock((uintptr_t)m->handle) ? BTDM_OSAL_OK : BTDM_OSAL_BAD_MUTEX;
}

/* --------------------------------------------------------------------------
 * semaphores
 * ------------------------------------------------------------------------ */

btdm_osal_error_t wr_btdm_osal_sem_init(struct btdm_osal_sem *sem, uint16_t tokens) {
    struct btdm_osal_sem_freertos *s = (struct btdm_osal_sem_freertos *)sem;
    s->handle = (void *)llgo_osal_semphr_create(128, tokens);
    return s->handle ? BTDM_OSAL_OK : BTDM_OSAL_ENOMEM;
}

btdm_osal_error_t wr_btdm_osal_sem_deinit(struct btdm_osal_sem *sem) {
    struct btdm_osal_sem_freertos *s = (struct btdm_osal_sem_freertos *)sem;
    if (!s->handle) return BTDM_OSAL_INVALID_PARM;
    llgo_osal_semphr_delete((uintptr_t)s->handle);
    s->handle = NULL;
    return BTDM_OSAL_OK;
}

btdm_osal_error_t wr_btdm_osal_sem_pend(struct btdm_osal_sem *sem, btdm_osal_time_t timeout) {
    struct btdm_osal_sem_freertos *s = (struct btdm_osal_sem_freertos *)sem;
    if (!s->handle) return BTDM_OSAL_INVALID_PARM;
    if (IS_ISR()) {
        int32_t ok = llgo_osal_semphr_take((uintptr_t)s->handle, 0);
        if (!ok) btdm_stat_sem_pend_isr_fail++;
        return ok ? BTDM_OSAL_OK : BTDM_OSAL_TIMEOUT;
    }
    return llgo_osal_semphr_take((uintptr_t)s->handle, timeout) ? BTDM_OSAL_OK : BTDM_OSAL_TIMEOUT;
}

btdm_osal_error_t wr_btdm_osal_sem_release(struct btdm_osal_sem *sem) {
    struct btdm_osal_sem_freertos *s = (struct btdm_osal_sem_freertos *)sem;
    if (!s->handle) return BTDM_OSAL_INVALID_PARM;
    return llgo_osal_semphr_give((uintptr_t)s->handle) ? BTDM_OSAL_OK : BTDM_OSAL_ERROR;
}

uint16_t wr_btdm_osal_sem_get_count(struct btdm_osal_sem *sem) {
    struct btdm_osal_sem_freertos *s = (struct btdm_osal_sem_freertos *)sem;
    return (uint16_t)llgo_osal_sem_count((uintptr_t)s->handle);
}

/* --------------------------------------------------------------------------
 * callouts: one-shot OSAL timer + eventq put (the upstream esp_timer path
 * with BTDM_OSAL_USE_ESP_TIMER=1).
 * ------------------------------------------------------------------------ */

struct btdm_osal_callout_freertos_shape {
    esp_timer_cb_t pad_keep_freertos_shape;
};

/* Upstream struct btdm_osal_callout_freertos:
 * { esp_timer_handle_t handle; struct btdm_osal_event ev; struct btdm_osal_eventq *evq; } */
struct llgo_callout {
    uintptr_t timer; /* OSAL timer handle (llgo_osal_timer_alloc) */
    struct btdm_osal_event ev;
    struct btdm_osal_eventq *evq;
};

static void callout_timer_cb(void *arg) {
    struct llgo_callout *co = (struct llgo_callout *)arg;
    btdm_stat_callout_fires++;
    if (co->evq) {
        /* The esp_timer callback runs on the runtime's timer goroutine,
         * outside the scheduling bubble the eventq's Go channel belongs to -
         * any channel operation from here panics ("channel operation from
         * outside synctest bubble"), which is exactly what happened the
         * first time a callout was actually armed (real NVS bring-up arms
         * the config periodic). Deliver through the ISR staging ring
         * instead: pure C ring on the arena, zero Go, and the consumer's
         * queue recv polls it before every park. */
        struct btdm_osal_eventq_freertos *q = (struct btdm_osal_eventq_freertos *)co->evq;
        struct btdm_osal_event *ev = &co->ev;
        struct btdm_osal_event_freertos *e = ev_impl(ev);
        if (e && e->fn == NULL) {
            extern volatile uint32_t llgo_osal_null_event_drops;
            llgo_osal_null_event_drops++;
            return;
        }
        if (e->queued) return;
        e->queued = true;
        extern int32_t llgo_osal_isr_ring_put(uint32_t handle, void *item, uint32_t item_size);
        if (llgo_osal_isr_ring_put((uint32_t)(uintptr_t)q->q, &ev, sizeof(ev)) != 0) {
            e->queued = false; /* ring full: the next fire retries */
        }
    } else {
        wr_btdm_osal_event_run(&co->ev);
    }
}

int wr_btdm_osal_callout_init(struct btdm_osal_callout *co, struct btdm_osal_eventq *evq,
                              btdm_osal_event_fn *ev_cb, void *ev_arg) {
    struct llgo_callout *c = (struct llgo_callout *)co->co;
    if (!c) {
        c = (struct llgo_callout *)osal_calloc(1, sizeof(*c));
        if (!c) return BTDM_OSAL_ENOMEM;
        co->co = c;
        c->timer = llgo_osal_timer_alloc((uintptr_t)c);
    }
    wr_btdm_osal_event_init(&c->ev, ev_cb, ev_arg);
    c->evq = evq;
    llgo_osal_timer_setfn(c->timer, (uintptr_t)callout_timer_cb, (uintptr_t)c);
    return BTDM_OSAL_OK;
}

void wr_btdm_osal_callout_deinit(struct btdm_osal_callout *co) {
    struct llgo_callout *c = (struct llgo_callout *)co->co;
    if (!c) return;
    if (c->timer) {
        llgo_osal_timer_disarm(c->timer);
        llgo_osal_timer_free(c->timer);
        c->timer = 0;
    }
    wr_btdm_osal_event_deinit(&c->ev);
    osal_free(c);
    co->co = NULL;
}

btdm_osal_error_t wr_btdm_osal_callout_reset(struct btdm_osal_callout *co, btdm_osal_time_t ticks) {
    struct llgo_callout *c = (struct llgo_callout *)co->co;
    if (!c || !c->timer) return BTDM_OSAL_INVALID_PARM;
    llgo_osal_timer_disarm(c->timer);
    if (c->evq) {
        wr_btdm_osal_eventq_remove(c->evq, &c->ev);
    }
    if (ticks == 0) ticks = 1; /* upstream xTimer path does the same */
    btdm_stat_callout_arms++;
    llgo_osal_timer_arm_us(c->timer, ticks * 1000, 0);
    return BTDM_OSAL_OK;
}

void wr_btdm_osal_callout_mem_reset(struct btdm_osal_callout *co) {
    struct llgo_callout *c = (struct llgo_callout *)co->co;
    wr_btdm_osal_event_reset(&c->ev);
}

void wr_btdm_osal_callout_stop(struct btdm_osal_callout *co) {
    struct llgo_callout *c = (struct llgo_callout *)co->co;
    if (!c) return;
    llgo_osal_timer_disarm(c->timer);
    if (c->evq) {
        wr_btdm_osal_eventq_remove(c->evq, &c->ev);
    }
}

bool wr_btdm_osal_callout_is_active(struct btdm_osal_callout *co) {
    extern int32_t llgo_osal_timer_is_active(uintptr_t h);
    struct llgo_callout *c = (struct llgo_callout *)co->co;
    return c && c->timer && llgo_osal_timer_is_active(c->timer);
}

btdm_osal_time_t wr_btdm_osal_callout_get_ticks(struct btdm_osal_callout *co) {
    extern uint32_t llgo_osal_timer_expiry_ms(uintptr_t h);
    struct llgo_callout *c = (struct llgo_callout *)co->co;
    if (!c || !c->timer) return 0;
    return llgo_osal_timer_expiry_ms(c->timer);
}

btdm_osal_time_t wr_btdm_osal_callout_remaining_ticks(struct btdm_osal_callout *co, btdm_osal_time_t now) {
    btdm_osal_time_t exp = wr_btdm_osal_callout_get_ticks(co);
    if (!exp) return 0;
    return exp > now ? exp - now : 0;
}

void wr_btdm_osal_callout_set_arg(struct btdm_osal_callout *co, void *arg) {
    struct llgo_callout *c = (struct llgo_callout *)co->co;
    wr_btdm_osal_event_set_arg(&c->ev, arg);
}

/* --------------------------------------------------------------------------
 * time
 * ------------------------------------------------------------------------ */

btdm_osal_time_t wr_btdm_osal_time_get(void) {
    return llgo_osal_esp_timer_ms();
}

btdm_osal_error_t wr_btdm_osal_time_ms_to_ticks(uint32_t ms, btdm_osal_time_t *out) {
    *out = ms;
    return 0;
}

btdm_osal_error_t wr_btdm_osal_time_ticks_to_ms(btdm_osal_time_t ticks, uint32_t *out) {
    *out = ticks;
    return 0;
}

btdm_osal_time_t wr_btdm_osal_time_ms_to_ticks32(uint32_t ms) { return ms; }
uint32_t wr_btdm_osal_time_ticks_to_ms32(btdm_osal_time_t ticks) { return ticks; }
uint32_t wr_btdm_osal_get_time_forever(void) { return TIME_FOREVER; }

/* --------------------------------------------------------------------------
 * hw critical
 * ------------------------------------------------------------------------ */

static uint8_t btdm_intr_nest;

uint32_t wr_btdm_osal_hw_enter_critical(void) {
    llgo_osal_crit_enter();
    btdm_intr_nest++;
    return 0;
}

uint8_t wr_btdm_osal_hw_is_in_critical(void) { return btdm_intr_nest; }

void wr_btdm_osal_hw_exit_critical(uint32_t ctx) {
    (void)ctx;
    btdm_intr_nest--;
    llgo_osal_crit_exit();
}

/* --------------------------------------------------------------------------
 * tasks
 * ------------------------------------------------------------------------ */

int wr_btdm_osal_task_create(btdm_osal_task_fn *fn, const char *name, uint32_t stack_size, void *arg,
                             uint32_t priority, btdm_osal_task_handle_t *task_handle, uint32_t core_id) {
    (void)core_id;
    btdm_stat_task_creates++;
    llgo_bt_ets_printf("btdm: task_create name=%s fn=%p arg=%p stack=%u prio=%u\n",
                       name ? name : "?", (void *)fn, arg, stack_size, priority);
    int rc = llgo_osal_task_create((uintptr_t)fn, (uintptr_t)name, stack_size,
                                   (uintptr_t)arg, priority, (uintptr_t)task_handle);
    if (rc != 1) {
        llgo_bt_ets_printf("btdm: task_create FAIL name=%s stack=%u\n", name ? name : "?", stack_size);
    }
    return rc == 1 ? BTDM_OSAL_OK : BTDM_OSAL_ERROR;
}

void wr_btdm_osal_task_delete(btdm_osal_task_handle_t task_handle) {
    llgo_osal_task_delete((uintptr_t)task_handle);
}

/* --------------------------------------------------------------------------
 * interrupt allocation: routed like the wifi OSAL's MAC/BB path - ROM
 * intr_matrix_set from the blob's source id onto a CLIC line, with the
 * vectored framework's wrapper entry keeping the OSAL ISR discipline.
 * Implemented in bt_stack.c (shares the ISR framework with osal_intr.c);
 * forwarders here keep the wr_ names the blob resolves.
 * ------------------------------------------------------------------------ */
int llgo_bt_intr_alloc(int src, int flags, btdm_osal_intr_fn *fn, void *arg,
                       btdm_osal_intr_handle_t *intr_handle);
int llgo_bt_intr_free(btdm_osal_intr_handle_t handle);

int wr_btdm_osal_intr_alloc(int src, int flags, btdm_osal_intr_fn *fn, void *arg,
                            btdm_osal_intr_handle_t *intr_handle) {
    return llgo_bt_intr_alloc(src, flags, fn, arg, intr_handle);
}

int wr_btdm_osal_intr_free(btdm_osal_intr_handle_t intr_handle) {
    return llgo_bt_intr_free(intr_handle);
}

/* --------------------------------------------------------------------------
 * malloc / free (multi-link build: mmgmt_block_* not needed)
 * ------------------------------------------------------------------------ */

/* Arena-backed: blob buffers must stay SRAM (DMA-reachable, GC-invisible) -
 * see osi_osal.c's blob allocator bridge. */
extern void *llgo_osal_malloc(size_t size);

void *wr_btdm_osal_malloc(uint32_t size, btdm_osal_malloc_flag_t flags) {
    (void)flags; /* no SPIRAM in this build; every cap maps to the arena */
    btdm_stat_malloc_total++;
    void *p = llgo_osal_malloc(size);
    if (!p && size > 0) {
        btdm_stat_malloc_fail++;
        llgo_bt_ets_printf("btdm: malloc FAIL size=%u total=%u\n", size, btdm_stat_malloc_total);
    }
    return p;
}

void wr_btdm_osal_free(void *ptr) {
    btdm_stat_free_total++;
    free(ptr);
}

/* --------------------------------------------------------------------------
 * efuse / rand (implemented in bt_stack.c over the OSAL entropy source)
 * ------------------------------------------------------------------------ */
int llgo_bt_read_efuse_mac(uint8_t *mac);
int llgo_bt_srand(uint32_t seed);
int llgo_bt_rand(void);

int wr_btdm_osal_read_efuse_mac(uint8_t *mac) { return llgo_bt_read_efuse_mac(mac); }
void wr_btdm_osal_srand(uint32_t seed) { llgo_bt_srand(seed); }
int wr_btdm_osal_rand(void) { return llgo_bt_rand(); }

/* --------------------------------------------------------------------------
 * element mempool init (upstream btdm_osal_elem_mempool_init): the events
 * the controller allocates come out of a static pool upstream and from the
 * heap here. The queue depth still follows elem_num->evt_count so the
 * eventq sizing matches the blob's expectations.
 * ------------------------------------------------------------------------ */
static uint16_t btdm_evtq_depth_val;

int btdm_osal_elem_mempool_init(btdm_osal_elem_num_t *elem_num) {
    btdm_evtq_depth_val = elem_num->evt_count;
    return 0;
}

void btdm_osal_elem_mempool_deinit(void) {}

uint32_t btdm_osal_evtq_depth(void) { return btdm_evtq_depth_val; }
