/* Host coverage harness for internal/nimble/_wrap/nimble_npl_llgo.c.
 * Stubs the radio interrupt, clock and task hooks with controllable state
 * so every NPL primitive's fast, timeout and wakeup paths can be driven. */
#include "../../nimble/_wrap/nimble_npl_llgo.c"
#include <stdio.h>

static int int_disables, int_restores;
static uint32_t last_int_mask;
static bool in_hw_isr, from_isr;
static uint64_t now_us;
static uint64_t yield_step_us;
static int yields;
static void *current_task;
static int crit_nest;

uint32_t espradio_c3_int_disable(void) { int_disables++; return 0x55u; }
void espradio_c3_int_restore(uint32_t prev) { int_restores++; last_int_mask = prev; }
bool espradio_in_hw_isr(void) { return in_hw_isr; }
bool espradio_is_from_isr(void) { return from_isr; }
uint64_t espradio_time_us_now(void) { return now_us; }
void *llgo_current_task(void) { return current_task; }

/* Optional hook fired from the yield stub: lets a blocking pend/get observe
 * another "task" making progress (or time passing). */
static void (*yield_hook)(void);
void espradio_task_yield_go(void) {
    yields++;
    now_us += yield_step_us;
    if (yield_hook) {
        void (*h)(void) = yield_hook;
        yield_hook = NULL;
        h();
    }
}

static int ev_calls;
static void *ev_last_arg;
static void on_event(struct ble_npl_event *ev) {
    ev_calls++;
    ev_last_arg = ev->arg;
}

#define CHECK(cond) do { if (!(cond)) { printf("FAIL %s:%d: %s\n", __FILE__, __LINE__, #cond); return 1; } } while (0)

static struct ble_npl_eventq g_evq;
static struct ble_npl_event g_yield_ev;

static struct ble_npl_mutex *hook_mu;
static struct ble_npl_sem *hook_sem;

static void put_on_yield(void) {
    ble_npl_eventq_put(&g_evq, &g_yield_ev);
}

static void release_mutex_on_yield(void) {
    hook_mu->count = 0;
    hook_mu->owner = NULL;
}

static void give_sem_on_yield(void) {
    hook_sem->count = 1;
}

int main(void) {
    /* ---- basic identity/critical ---- */
    CHECK(ble_npl_os_started());
    CHECK(ble_npl_get_current_task_id() == NULL);
    current_task = (void *)0x1234;
    CHECK(ble_npl_get_current_task_id() == (void *)0x1234);

    uint32_t ctx = ble_npl_hw_enter_critical();
    CHECK(ctx == 0x55u && int_disables == 1);
    CHECK(ble_npl_hw_is_in_critical());
    ble_npl_hw_exit_critical(ctx);
    CHECK(int_restores == 1 && last_int_mask == 0x55u);
    ble_npl_hw_exit_critical(ctx); /* unmatched exit stays clamped at 0 */
    CHECK(!ble_npl_hw_is_in_critical());
    in_hw_isr = true;
    CHECK(ble_npl_hw_is_in_critical());
    in_hw_isr = false;
    from_isr = true;
    CHECK(ble_npl_hw_is_in_critical());
    from_isr = false;

    /* ---- time ---- */
    now_us = 1234567;
    CHECK(ble_npl_time_get() == 123u);
    ble_npl_time_t ticks = 0;
    uint32_t ms = 0;
    CHECK(ble_npl_time_ms_to_ticks(11, NULL) == BLE_NPL_INVALID_PARAM);
    CHECK(ble_npl_time_ms_to_ticks(11, &ticks) == BLE_NPL_OK && ticks == 2);
    CHECK(ble_npl_time_ms_to_ticks(10, &ticks) == BLE_NPL_OK && ticks == 1);
    CHECK(ble_npl_time_ms_to_ticks(0, &ticks) == BLE_NPL_OK && ticks == 0);
    CHECK(ble_npl_time_ticks_to_ms(7, NULL) == BLE_NPL_INVALID_PARAM);
    CHECK(ble_npl_time_ticks_to_ms(7, &ms) == BLE_NPL_OK && ms == 70);
    CHECK(ble_npl_time_ms_to_ticks32(21) == 3);
    CHECK(ble_npl_time_ticks_to_ms32(4) == 40);

    /* delay loops until the clock reaches the deadline. */
    now_us = 0;
    yield_step_us = 3000;
    yields = 0;
    ble_npl_time_delay(2); /* 20 ms */
    CHECK(yields == 7); /* 0,3,6,...,21 -> 7 yields */
    yield_step_us = 0;
    yields = 0;

    /* ---- events ---- */
    ble_npl_event_init(NULL, on_event, NULL);
    struct ble_npl_event ev;
    ble_npl_event_init(&ev, on_event, (void *)0x77);
    CHECK(!ble_npl_event_is_queued(&ev));
    CHECK(!ble_npl_event_is_queued(NULL));
    CHECK(ble_npl_event_get_arg(&ev) == (void *)0x77);
    CHECK(ble_npl_event_get_arg(NULL) == NULL);
    ble_npl_event_set_arg(&ev, (void *)0x88);
    CHECK(ble_npl_event_get_arg(&ev) == (void *)0x88);
    ble_npl_event_set_arg(NULL, (void *)0x88);
    ble_npl_event_run(&ev);
    CHECK(ev_calls == 1 && ev_last_arg == (void *)0x88);
    ble_npl_event_run(NULL);
    struct ble_npl_event nofn;
    memset(&nofn, 0, sizeof nofn);
    ble_npl_event_run(&nofn);

    /* ---- event queue ---- */
    ble_npl_eventq_init(NULL);
    ble_npl_eventq_init(&g_evq);
    CHECK(ble_npl_eventq_is_empty(&g_evq));
    CHECK(ble_npl_eventq_is_empty(NULL));
    ble_npl_eventq_put(NULL, &ev);
    ble_npl_eventq_put(&g_evq, NULL);
    ble_npl_eventq_put(&g_evq, &ev);
    CHECK(!ble_npl_eventq_is_empty(&g_evq));
    CHECK(ble_npl_event_is_queued(&ev));
    ble_npl_eventq_put(&g_evq, &ev); /* already queued: ignored */
    CHECK(g_evq.head == &ev && g_evq.tail == &ev);

    struct ble_npl_event ev2;
    ble_npl_event_init(&ev2, on_event, NULL);
    ble_npl_eventq_put(&g_evq, &ev2);
    CHECK(g_evq.tail == &ev2 && ev.next == &ev2);

    /* Remove middle, then head, then tail, then non-queued/absent. */
    ble_npl_eventq_remove(&g_evq, &ev2);
    CHECK(!ble_npl_event_is_queued(&ev2));
    ble_npl_eventq_remove(&g_evq, &ev2);
    struct ble_npl_event ev3;
    ble_npl_event_init(&ev3, on_event, NULL);
    ble_npl_eventq_put(&g_evq, &ev3);
    ble_npl_eventq_remove(&g_evq, &ev); /* head */
    CHECK(g_evq.head == &ev3 && g_evq.tail == &ev3);
    ble_npl_eventq_remove(&g_evq, &ev3); /* only element */
    CHECK(ble_npl_eventq_is_empty(&g_evq));
    ble_npl_eventq_remove(NULL, &ev);
    ble_npl_eventq_remove(&g_evq, NULL);
    /* Not-queued event passed to remove is a no-op. */
    ble_npl_eventq_remove(&g_evq, &ev);

    /* get: NULL queue, immediate event, timeout 0, finite timeout,
     * FOREVER until a yield hook puts an event. */
    CHECK(ble_npl_eventq_get(NULL, 0) == NULL);
    ble_npl_eventq_put(&g_evq, &ev);
    struct ble_npl_event *got = ble_npl_eventq_get(&g_evq, 0);
    CHECK(got == &ev && !ble_npl_event_is_queued(&ev));
    CHECK(ble_npl_eventq_is_empty(&g_evq));
    CHECK(ble_npl_eventq_get(&g_evq, 0) == NULL);
    now_us = 0;
    yield_step_us = 20000; /* 2 ticks per yield */
    yields = 0;
    CHECK(ble_npl_eventq_get(&g_evq, 3) == NULL);
    CHECK(yields == 2); /* 0->2->4 ticks, reaches 3 */
    now_us = 0;
    yield_step_us = 100000;
    yields = 0;
    ble_npl_event_init(&g_yield_ev, on_event, NULL);
    yield_hook = put_on_yield;
    got = ble_npl_eventq_get(&g_evq, BLE_NPL_TIME_FOREVER);
    CHECK(got == &g_yield_ev && yields == 1);
    yield_step_us = 0;

    ble_npl_eventq_deinit(NULL);
    ble_npl_eventq_deinit(&g_evq);

    /* ---- mutex ---- */
    struct ble_npl_mutex mu;
    CHECK(ble_npl_mutex_init(NULL) == BLE_NPL_INVALID_PARAM);
    CHECK(ble_npl_mutex_init(&mu) == BLE_NPL_OK);
    CHECK(mu.count == 0 && mu.owner == NULL);
    CHECK(ble_npl_mutex_pend(NULL, 0) == BLE_NPL_INVALID_PARAM);
    current_task = (void *)0x1;
    CHECK(ble_npl_mutex_pend(&mu, 0) == BLE_NPL_OK);
    CHECK(mu.count == 1 && mu.owner == (void *)0x1);
    CHECK(ble_npl_mutex_pend(&mu, 0) == BLE_NPL_OK); /* recursive */
    CHECK(mu.count == 2);

    /* Another task sees try-lock fail, finite timeout expire, then forever
     * succeeds once the owner releases via the yield hook. */
    current_task = (void *)0x2;
    CHECK(ble_npl_mutex_pend(&mu, 0) == BLE_NPL_TIMEOUT);
    now_us = 0;
    yield_step_us = 20000;
    yields = 0;
    CHECK(ble_npl_mutex_pend(&mu, 2) == BLE_NPL_TIMEOUT);
    CHECK(yields == 1);

    now_us = 0;
    yield_step_us = 0;
    yields = 0;
    hook_mu = &mu;
    yield_hook = release_mutex_on_yield;
    CHECK(ble_npl_mutex_pend(&mu, BLE_NPL_TIME_FOREVER) == BLE_NPL_OK);
    CHECK(mu.count == 1 && mu.owner == (void *)0x2);
    CHECK(yields == 1);

    CHECK(ble_npl_mutex_release(NULL) == BLE_NPL_INVALID_PARAM);
    CHECK(ble_npl_mutex_release(&mu) == BLE_NPL_OK);
    CHECK(mu.count == 0 && mu.owner == NULL);
    CHECK(ble_npl_mutex_release(&mu) == BLE_NPL_BAD_MUTEX);
    CHECK(ble_npl_mutex_deinit(NULL) == BLE_NPL_INVALID_PARAM);
    CHECK(ble_npl_mutex_deinit(&mu) == BLE_NPL_OK);

    /* owner fallback tag when the task id is NULL */
    current_task = NULL;
    CHECK(ble_npl_mutex_pend(&mu, 0) == BLE_NPL_OK);
    CHECK(mu.owner == s_nil_owner_tag);
    CHECK(ble_npl_mutex_release(&mu) == BLE_NPL_OK);

    /* ---- semaphore ---- */
    struct ble_npl_sem sem;
    CHECK(ble_npl_sem_init(NULL, 0) == BLE_NPL_INVALID_PARAM);
    CHECK(ble_npl_sem_init(&sem, 2) == BLE_NPL_OK);
    CHECK(ble_npl_sem_get_count(&sem) == 2);
    CHECK(ble_npl_sem_get_count(NULL) == 0);
    CHECK(ble_npl_sem_pend(NULL, 0) == BLE_NPL_INVALID_PARAM);
    CHECK(ble_npl_sem_pend(&sem, 0) == BLE_NPL_OK);
    CHECK(ble_npl_sem_get_count(&sem) == 1);
    CHECK(ble_npl_sem_pend(&sem, 0) == BLE_NPL_OK);
    CHECK(ble_npl_sem_pend(&sem, 0) == BLE_NPL_TIMEOUT);

    now_us = 0;
    yield_step_us = 20000;
    yields = 0;
    CHECK(ble_npl_sem_pend(&sem, 2) == BLE_NPL_TIMEOUT);
    CHECK(yields == 1);

    now_us = 0;
    yield_step_us = 0;
    yields = 0;
    hook_sem = &sem;
    yield_hook = give_sem_on_yield;
    CHECK(ble_npl_sem_pend(&sem, BLE_NPL_TIME_FOREVER) == BLE_NPL_OK);
    CHECK(yields == 1);

    CHECK(ble_npl_sem_release(NULL) == BLE_NPL_INVALID_PARAM);
    CHECK(ble_npl_sem_release(&sem) == BLE_NPL_OK);
    CHECK(ble_npl_sem_get_count(&sem) == 1);
    CHECK(ble_npl_sem_deinit(NULL) == BLE_NPL_INVALID_PARAM);
    CHECK(ble_npl_sem_deinit(&sem) == BLE_NPL_OK);
    CHECK(ble_npl_sem_get_count(&sem) == 0);

    /* ---- callouts ---- */
    struct ble_npl_callout co, co2;
    CHECK(ble_npl_callout_init(NULL, &g_evq, on_event, NULL) == BLE_NPL_INVALID_PARAM);
    ble_npl_eventq_init(&g_evq);
    CHECK(ble_npl_callout_init(&co, &g_evq, on_event, (void *)0x99) == BLE_NPL_OK);
    CHECK(co.registered && co.evq == &g_evq && !co.active);
    /* Re-init of the same callout does not double-register. */
    CHECK(ble_npl_callout_init(&co, &g_evq, on_event, (void *)0x99) == BLE_NPL_OK);

    CHECK(ble_npl_callout_reset(NULL, 1) == BLE_NPL_INVALID_PARAM);
    CHECK(!ble_npl_callout_is_active(NULL));
    CHECK(ble_npl_callout_get_ticks(NULL) == 0);
    CHECK(ble_npl_callout_remaining_ticks(NULL, 0) == 0);
    ble_npl_callout_set_arg(NULL, NULL);
    ble_npl_callout_stop(NULL);
    ble_npl_callout_deinit(NULL);

    now_us = 0;
    CHECK(ble_npl_callout_reset(&co, 5) == BLE_NPL_OK);
    CHECK(ble_npl_callout_is_active(&co));
    CHECK(ble_npl_callout_get_ticks(&co) == 5);
    CHECK(ble_npl_callout_remaining_ticks(&co, 2) == 3);
    CHECK(ble_npl_callout_remaining_ticks(&co, 6) == 0);
    CHECK(ble_npl_callout_remaining_ticks(&co, 5) == 0);

    /* Not yet due. */
    ble_npl_callout_poll();
    CHECK(ble_npl_callout_is_active(&co));
    /* Due: queued on the eventq and deactivated. */
    now_us = 50000;
    ble_npl_callout_poll();
    CHECK(!ble_npl_callout_is_active(&co));
    CHECK(!ble_npl_eventq_is_empty(&g_evq));
    struct ble_npl_event *cev = ble_npl_eventq_get(&g_evq, 0);
    CHECK(cev == &co.ev);
    ble_npl_event_run(cev);
    CHECK(ev_calls == 2 && ev_last_arg == (void *)0x99);

    /* stop removes a queued event and deactivates. */
    now_us = 100000;
    CHECK(ble_npl_callout_reset(&co, 1) == BLE_NPL_OK);
    now_us = 200000;
    ble_npl_callout_poll();
    CHECK(!ble_npl_eventq_is_empty(&g_evq));
    ble_npl_callout_stop(&co);
    CHECK(ble_npl_eventq_is_empty(&g_evq));

    /* reset(0) with an eventq queues immediately without arming. */
    CHECK(ble_npl_callout_reset(&co, 0) == BLE_NPL_OK);
    CHECK(!ble_npl_callout_is_active(&co));
    CHECK(!ble_npl_eventq_is_empty(&g_evq));
    ble_npl_callout_stop(&co);
    CHECK(ble_npl_eventq_is_empty(&g_evq));

    /* Unregistered callout: reset re-registers it; reset(0) without evq. */
    memset(&co2, 0, sizeof co2);
    ble_npl_event_init(&co2.ev, on_event, NULL);
    CHECK(ble_npl_callout_reset(&co2, 3) == BLE_NPL_OK);
    CHECK(co2.registered && ble_npl_callout_is_active(&co2));
    co2.evq = NULL;
    CHECK(ble_npl_callout_reset(&co2, 0) == BLE_NPL_OK);
    CHECK(!ble_npl_callout_is_active(&co2));
    co2.active = 1;
    co2.expire_ticks = 0;
    now_us = 1000000;
    ble_npl_callout_poll(); /* active but no evq: deactivated, not queued */
    CHECK(!co2.active);

    /* deinit removes from the list and clears registration; deinit again is
     * harmless. */
    ble_npl_callout_deinit(&co);
    CHECK(!co.registered);
    ble_npl_callout_deinit(&co);
    ble_npl_callout_deinit(&co2);

    ble_npl_eventq_deinit(&g_evq);

    printf("nimble_npl_test ok\n");
    return 0;
}
