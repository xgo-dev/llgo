//go:build llgo && baremetal && esp32s31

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








/* The eventq is an OSAL queue carrying `struct btdm_osal_event *` values.
 * The freertos adapter stores the queue handle in place of the
 * btdm_osal_eventq's void*; we keep the same shape. */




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





/* --------------------------------------------------------------------------
 * mutex (recursive)
 * ------------------------------------------------------------------------ */





/* --------------------------------------------------------------------------
 * semaphores
 * ------------------------------------------------------------------------ */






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










/* --------------------------------------------------------------------------
 * time
 * ------------------------------------------------------------------------ */





/* --------------------------------------------------------------------------
 * hw critical
 * ------------------------------------------------------------------------ */

static uint8_t btdm_intr_nest;




/* --------------------------------------------------------------------------
 * tasks
 * ------------------------------------------------------------------------ */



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



/* --------------------------------------------------------------------------
 * malloc / free (multi-link build: mmgmt_block_* not needed)
 * ------------------------------------------------------------------------ */

/* Arena-backed: blob buffers must stay SRAM (DMA-reachable, GC-invisible) -
 * see osi_osal.c's blob allocator bridge. */
extern void *llgo_osal_malloc(size_t size);



/* --------------------------------------------------------------------------
 * efuse / rand (implemented in bt_stack.c over the OSAL entropy source)
 * ------------------------------------------------------------------------ */
int llgo_bt_read_efuse_mac(uint8_t *mac);
int llgo_bt_srand(uint32_t seed);
int llgo_bt_rand(void);


/* --------------------------------------------------------------------------
 * element mempool init (upstream btdm_osal_elem_mempool_init): the events
 * the controller allocates come out of a static pool upstream and from the
 * heap here. The queue depth still follows elem_num->evt_count so the
 * eventq sizing matches the blob's expectations.
 * ------------------------------------------------------------------------ */
static uint16_t btdm_evtq_depth_val;



uint32_t btdm_osal_evtq_depth(void) { return btdm_evtq_depth_val; }
