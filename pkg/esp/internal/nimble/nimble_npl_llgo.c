//go:build llgo && baremetal && (esp32c3flash || esp32s3)

#if defined(__riscv) || defined(__XTENSA__)
/* Bare-metal NimBLE Porting Layer (NPL) for llgo's cooperative fiber runtime.
 *
 * Tick rate: 100 Hz (10 ms per tick, matching MYNEWT_VAL_OS_TICKS_PER_SEC=100).
 * All eventq/callout/mutex/sem primitives are interrupt-safe via C3 INTC
 * threshold masking and yield cooperatively via espradio_task_yield_go().
 */

#include <stdint.h>
#include <stdbool.h>
#include <stddef.h>
#include <string.h>

#include "nimble/nimble_npl.h"

extern uint32_t espradio_c3_int_disable(void);
extern void espradio_c3_int_restore(uint32_t prev);
extern bool espradio_in_hw_isr(void);
extern bool espradio_is_from_isr(void);
extern uint64_t espradio_time_us_now(void);
extern void espradio_task_yield_go(void);
extern void *llgo_current_task(void);
extern volatile int llgo_nimble_sleep_poll;
extern void espradio_task_delay(uint32_t ticks);

/* Wait step for the blocking NPL primitives: with controller sleep enabled
 * park the vendor task for a 4 ms slice so the scheduler can enter light
 * sleep between BLE events; otherwise yield cooperatively as before. */
static void npl_wait_slice(void) {
    if (llgo_nimble_sleep_poll) {
        espradio_task_delay(4u * 16000u); /* 4 ms on the 16 MHz tick base */
        return;
    }
    espradio_task_yield_go();
}

static volatile uint32_t s_crit_nest;
static struct ble_npl_callout *s_callouts;

bool ble_npl_os_started(void) {
    return true;
}

void *ble_npl_get_current_task_id(void) {
    return llgo_current_task();
}

/* ---- Critical sections ---- */
uint32_t ble_npl_hw_enter_critical(void) {
    uint32_t prev = espradio_c3_int_disable();
    s_crit_nest++;
    return prev;
}

void ble_npl_hw_exit_critical(uint32_t ctx) {
    if (s_crit_nest > 0u) s_crit_nest--;
    espradio_c3_int_restore(ctx);
}

bool ble_npl_hw_is_in_critical(void) {
    return s_crit_nest > 0u || espradio_in_hw_isr() || espradio_is_from_isr();
}

/* ---- Time (100 Hz ticks -> 10 ms/tick) ---- */
ble_npl_time_t ble_npl_time_get(void) {
    return (ble_npl_time_t)(espradio_time_us_now() / 10000ULL);
}

ble_npl_error_t ble_npl_time_ms_to_ticks(uint32_t ms, ble_npl_time_t *out_ticks) {
    if (!out_ticks) return BLE_NPL_INVALID_PARAM;
    *out_ticks = (ble_npl_time_t)(((uint64_t)ms + 9ULL) / 10ULL);
    return BLE_NPL_OK;
}

ble_npl_error_t ble_npl_time_ticks_to_ms(ble_npl_time_t ticks, uint32_t *out_ms) {
    if (!out_ms) return BLE_NPL_INVALID_PARAM;
    *out_ms = (uint32_t)ticks * 10u;
    return BLE_NPL_OK;
}

ble_npl_time_t ble_npl_time_ms_to_ticks32(uint32_t ms) {
    return (ble_npl_time_t)(((uint64_t)ms + 9ULL) / 10ULL);
}

uint32_t ble_npl_time_ticks_to_ms32(ble_npl_time_t ticks) {
    return (uint32_t)ticks * 10u;
}

void ble_npl_time_delay(ble_npl_time_t ticks) {
    uint64_t end = espradio_time_us_now() + (uint64_t)ticks * 10000ULL;
    while (espradio_time_us_now() < end) {
        ble_npl_callout_poll();
        npl_wait_slice();
    }
}

/* ---- Event Queue ---- */
void ble_npl_eventq_init(struct ble_npl_eventq *evq) {
    if (!evq) return;
    evq->head = NULL;
    evq->tail = NULL;
}

void ble_npl_eventq_deinit(struct ble_npl_eventq *evq) {
    if (!evq) return;
    evq->head = NULL;
    evq->tail = NULL;
}

void ble_npl_event_init(struct ble_npl_event *ev, ble_npl_event_fn *fn, void *arg) {
    if (!ev) return;
    ev->queued = 0;
    ev->fn = fn;
    ev->arg = arg;
    ev->next = NULL;
}

bool ble_npl_event_is_queued(struct ble_npl_event *ev) {
    return ev && ev->queued != 0;
}

void *ble_npl_event_get_arg(struct ble_npl_event *ev) {
    return ev ? ev->arg : NULL;
}

void ble_npl_event_set_arg(struct ble_npl_event *ev, void *arg) {
    if (ev) ev->arg = arg;
}

bool ble_npl_eventq_is_empty(struct ble_npl_eventq *evq) {
    return !evq || evq->head == NULL;
}

void ble_npl_event_run(struct ble_npl_event *ev) {
    if (ev && ev->fn) {
        ev->fn(ev);
    }
}

void ble_npl_eventq_put(struct ble_npl_eventq *evq, struct ble_npl_event *ev) {
    if (!evq || !ev) return;
    uint32_t ctx = ble_npl_hw_enter_critical();
    if (!ev->queued) {
        ev->queued = 1;
        ev->next = NULL;
        if (evq->tail) {
            evq->tail->next = ev;
        } else {
            evq->head = ev;
        }
        evq->tail = ev;
    }
    ble_npl_hw_exit_critical(ctx);
}

void ble_npl_eventq_remove(struct ble_npl_eventq *evq, struct ble_npl_event *ev) {
    if (!evq || !ev) return;
    uint32_t ctx = ble_npl_hw_enter_critical();
    if (ev->queued) {
        struct ble_npl_event *prev = NULL;
        struct ble_npl_event *cur = evq->head;
        while (cur) {
            if (cur == ev) {
                if (prev) prev->next = cur->next;
                else evq->head = cur->next;
                if (evq->tail == cur) evq->tail = prev;
                cur->next = NULL;
                cur->queued = 0;
                break;
            }
            prev = cur;
            cur = cur->next;
        }
    }
    ble_npl_hw_exit_critical(ctx);
}

struct ble_npl_event *ble_npl_eventq_get(struct ble_npl_eventq *evq, ble_npl_time_t tmo) {
    if (!evq) return NULL;
    ble_npl_time_t start = ble_npl_time_get();
    for (;;) {
        ble_npl_callout_poll();
        uint32_t ctx = ble_npl_hw_enter_critical();
        struct ble_npl_event *ev = evq->head;
        if (ev) {
            evq->head = ev->next;
            if (!evq->head) evq->tail = NULL;
            ev->next = NULL;
            ev->queued = 0;
            ble_npl_hw_exit_critical(ctx);
            return ev;
        }
        ble_npl_hw_exit_critical(ctx);

        if (tmo == 0u) return NULL;
        if (tmo != BLE_NPL_TIME_FOREVER && (ble_npl_time_t)(ble_npl_time_get() - start) >= tmo) {
            return NULL;
        }
        npl_wait_slice();
    }
}

/* ---- Recursive Mutex (identity-0 safe) ---- */
static void *const s_nil_owner_tag = (void *)(uintptr_t)1;

static void *npl_owner_id(void) {
    void *id = llgo_current_task();
    return id ? id : s_nil_owner_tag;
}

ble_npl_error_t ble_npl_mutex_init(struct ble_npl_mutex *mu) {
    if (!mu) return BLE_NPL_INVALID_PARAM;
    mu->owner = NULL;
    mu->count = 0;
    return BLE_NPL_OK;
}

ble_npl_error_t ble_npl_mutex_deinit(struct ble_npl_mutex *mu) {
    if (!mu) return BLE_NPL_INVALID_PARAM;
    mu->owner = NULL;
    mu->count = 0;
    return BLE_NPL_OK;
}

ble_npl_error_t ble_npl_mutex_pend(struct ble_npl_mutex *mu, ble_npl_time_t timeout) {
    if (!mu) return BLE_NPL_INVALID_PARAM;
    void *me = npl_owner_id();
    ble_npl_time_t start = ble_npl_time_get();
    for (;;) {
        uint32_t ctx = ble_npl_hw_enter_critical();
        if (mu->count == 0u || mu->owner == me) {
            mu->owner = me;
            mu->count++;
            ble_npl_hw_exit_critical(ctx);
            return BLE_NPL_OK;
        }
        ble_npl_hw_exit_critical(ctx);
        if (timeout == 0u) return BLE_NPL_TIMEOUT;
        if (timeout != BLE_NPL_TIME_FOREVER && (ble_npl_time_t)(ble_npl_time_get() - start) >= timeout) {
            return BLE_NPL_TIMEOUT;
        }
        npl_wait_slice();
    }
}

ble_npl_error_t ble_npl_mutex_release(struct ble_npl_mutex *mu) {
    if (!mu) return BLE_NPL_INVALID_PARAM;
    uint32_t ctx = ble_npl_hw_enter_critical();
    if (mu->count == 0u) {
        ble_npl_hw_exit_critical(ctx);
        return BLE_NPL_BAD_MUTEX;
    }
    mu->count--;
    if (mu->count == 0u) mu->owner = NULL;
    ble_npl_hw_exit_critical(ctx);
    return BLE_NPL_OK;
}

/* ---- Semaphore ---- */
ble_npl_error_t ble_npl_sem_init(struct ble_npl_sem *sem, uint16_t tokens) {
    if (!sem) return BLE_NPL_INVALID_PARAM;
    sem->count = tokens;
    return BLE_NPL_OK;
}

ble_npl_error_t ble_npl_sem_deinit(struct ble_npl_sem *sem) {
    if (!sem) return BLE_NPL_INVALID_PARAM;
    sem->count = 0;
    return BLE_NPL_OK;
}

ble_npl_error_t ble_npl_sem_pend(struct ble_npl_sem *sem, ble_npl_time_t timeout) {
    if (!sem) return BLE_NPL_INVALID_PARAM;
    ble_npl_time_t start = ble_npl_time_get();
    for (;;) {
        ble_npl_callout_poll();
        uint32_t ctx = ble_npl_hw_enter_critical();
        if (sem->count > 0u) {
            sem->count--;
            ble_npl_hw_exit_critical(ctx);
            return BLE_NPL_OK;
        }
        ble_npl_hw_exit_critical(ctx);
        if (timeout == 0u) return BLE_NPL_TIMEOUT;
        if (timeout != BLE_NPL_TIME_FOREVER && (ble_npl_time_t)(ble_npl_time_get() - start) >= timeout) {
            return BLE_NPL_TIMEOUT;
        }
        npl_wait_slice();
    }
}

ble_npl_error_t ble_npl_sem_release(struct ble_npl_sem *sem) {
    if (!sem) return BLE_NPL_INVALID_PARAM;
    uint32_t ctx = ble_npl_hw_enter_critical();
    sem->count++;
    ble_npl_hw_exit_critical(ctx);
    return BLE_NPL_OK;
}

uint16_t ble_npl_sem_get_count(struct ble_npl_sem *sem) {
    return sem ? (uint16_t)sem->count : 0u;
}

/* ---- Callout Timers ---- */
int ble_npl_callout_init(struct ble_npl_callout *co, struct ble_npl_eventq *evq,
                         ble_npl_event_fn *ev_cb, void *ev_arg) {
    if (!co) return BLE_NPL_INVALID_PARAM;
    uint32_t ctx = ble_npl_hw_enter_critical();
    ble_npl_event_init(&co->ev, ev_cb, ev_arg);
    co->evq = evq;
    co->active = 0;
    co->expire_ticks = 0;
    int found = 0;
    for (struct ble_npl_callout *p = s_callouts; p; p = p->next) {
        if (p == co) {
            found = 1;
            break;
        }
    }
    if (!found) {
        co->next = s_callouts;
        s_callouts = co;
    }
    co->registered = 1;
    ble_npl_hw_exit_critical(ctx);
    return BLE_NPL_OK;
}

void ble_npl_callout_deinit(struct ble_npl_callout *co) {
    if (!co) return;
    uint32_t ctx = ble_npl_hw_enter_critical();
    co->active = 0;
    if (co->evq) ble_npl_eventq_remove(co->evq, &co->ev);
    if (co->registered) {
        struct ble_npl_callout **pp = &s_callouts;
        while (*pp) {
            if (*pp == co) {
                *pp = co->next;
                break;
            }
            pp = &(*pp)->next;
        }
        co->next = NULL;
        co->registered = 0;
    }
    ble_npl_hw_exit_critical(ctx);
}

ble_npl_error_t ble_npl_callout_reset(struct ble_npl_callout *co, ble_npl_time_t ticks) {
    if (!co) return BLE_NPL_INVALID_PARAM;
    uint32_t ctx = ble_npl_hw_enter_critical();
    if (!co->registered) {
        co->next = s_callouts;
        s_callouts = co;
        co->registered = 1;
    }
    if (ticks == 0u) {
        co->active = 0;
        if (co->evq) ble_npl_eventq_put(co->evq, &co->ev);
    } else {
        co->expire_ticks = ble_npl_time_get() + ticks;
        co->active = 1;
    }
    ble_npl_hw_exit_critical(ctx);
    return BLE_NPL_OK;
}

void ble_npl_callout_stop(struct ble_npl_callout *co) {
    if (!co) return;
    uint32_t ctx = ble_npl_hw_enter_critical();
    co->active = 0;
    if (co->evq) ble_npl_eventq_remove(co->evq, &co->ev);
    ble_npl_hw_exit_critical(ctx);
}

bool ble_npl_callout_is_active(struct ble_npl_callout *co) {
    return co && co->active != 0;
}

ble_npl_time_t ble_npl_callout_get_ticks(struct ble_npl_callout *co) {
    return co ? co->expire_ticks : 0u;
}

ble_npl_time_t ble_npl_callout_remaining_ticks(struct ble_npl_callout *co, ble_npl_time_t now) {
    if (!co || !co->active) return 0u;
    int32_t diff = (int32_t)(co->expire_ticks - now);
    return diff > 0 ? (ble_npl_time_t)diff : 0u;
}

void ble_npl_callout_set_arg(struct ble_npl_callout *co, void *arg) {
    if (co) co->ev.arg = arg;
}

void ble_npl_callout_poll(void) {
    ble_npl_time_t now = ble_npl_time_get();
    uint32_t ctx = ble_npl_hw_enter_critical();
    for (struct ble_npl_callout *co = s_callouts; co; co = co->next) {
        if (co->active && (int32_t)(now - co->expire_ticks) >= 0) {
            co->active = 0;
            if (co->evq) {
                ble_npl_eventq_put(co->evq, &co->ev);
            }
        }
    }
    ble_npl_hw_exit_critical(ctx);
}

#endif /* __riscv */
