/* Host coverage harness for bluedroid/_wrap/btdm_osal_llgo.c. The file's
 * OSAL exports are Go-implemented on device; here they are small stubs that
 * record calls and can be made to fail, driving the eventq put and callout
 * delivery paths. */
#include <string.h>
#include <stdlib.h>
#include "esp_misc_shims.h"
#include "esp_compiler.h"

#include "../../bluedroid/_wrap/btdm_osal_llgo.c"
#include <stdio.h>

static int is_isr;
static int send_calls, send_front_calls, send_fail;
static int yield_calls;
static int ets_printf_calls;
static int ring_put_calls, ring_put_fail;
static int event_run_calls;
static void *event_run_arg;

int32_t llgo_osal_is_from_isr_context(void) { return is_isr; }
int32_t llgo_osal_queue_send(uintptr_t h, uintptr_t item, uint32_t tickMs) {
    (void)h; (void)item; (void)tickMs;
    send_calls++;
    return send_fail ? 0 : 1;
}
int32_t llgo_osal_queue_send_to_front(uintptr_t h, uintptr_t item, uint32_t tickMs) {
    (void)h; (void)item; (void)tickMs;
    send_front_calls++;
    return send_fail ? 0 : 1;
}
void llgo_osal_yield(void) { yield_calls++; }
void llgo_bt_ets_printf(const char *fmt, ...) { (void)fmt; ets_printf_calls++; }
int64_t llgo_osal_esp_timer_us(void) { return 0; }
int32_t llgo_osal_isr_ring_put(uint32_t handle, void *item, uint32_t item_size) {
    (void)handle; (void)item; (void)item_size;
    ring_put_calls++;
    return ring_put_fail ? -1 : 0;
}
void wr_btdm_osal_event_run(struct btdm_osal_event *ev) {
    event_run_calls++;
    event_run_arg = ev;
}

#define CHECK(cond) do { if (!(cond)) { printf("FAIL %s:%d: %s\n", __FILE__, __LINE__, #cond); return 1; } } while (0)

int main(void) {
    struct btdm_osal_eventq evq = { .eventq = (void *)0x1111 };
    struct btdm_osal_event_freertos evf = { .fn = (void (*)(struct btdm_osal_event *))0x1, .arg = NULL, .queued = false };
    struct btdm_osal_event ev = { .event = &evf };

    /* Already queued: no send, no yield. */
    evf.queued = true;
    evq_put_impl(&evq, &ev, false);
    CHECK(send_calls == 0 && send_front_calls == 0 && yield_calls == 0);
    evf.queued = false;

    /* Non-ISR back and front: both succeed and yield. */
    evq_put_impl(&evq, &ev, false);
    CHECK(evf.queued && send_calls == 1 && yield_calls == 1);
    evf.queued = false;
    evq_put_impl(&evq, &ev, true);
    CHECK(evf.queued && send_front_calls == 1 && yield_calls == 2);

    /* Non-ISR failure: prints and clears the queued flag. */
    evf.queued = false;
    send_fail = 1;
    evq_put_impl(&evq, &ev, false);
    CHECK(!evf.queued && ets_printf_calls == 1 && yield_calls == 2);
    send_fail = 0;

    /* ISR success (front and back) and failure (counted, stays queued). */
    is_isr = 1;
    evf.queued = false;
    evq_put_impl(&evq, &ev, false);
    CHECK(evf.queued && btdm_stat_isr_puts == 1 && btdm_stat_evq_put_isr_fail == 0);
    evf.queued = false;
    evq_put_impl(&evq, &ev, true);
    CHECK(evf.queued && btdm_stat_isr_puts == 2);
    evf.queued = false;
    send_fail = 1;
    evq_put_impl(&evq, &ev, false);
    CHECK(evf.queued && btdm_stat_isr_puts == 3 && btdm_stat_evq_put_isr_fail == 1);
    send_fail = 0;
    is_isr = 0;

    /* ---- callout_timer_cb ---- */
    struct llgo_callout co;
    memset(&co, 0, sizeof co);
    struct btdm_osal_event_freertos coev = { .fn = (void (*)(struct btdm_osal_event *))0x2, .arg = NULL, .queued = false };
    co.ev.event = &coev;

    /* No eventq: run the event directly. */
    callout_timer_cb(&co);
    CHECK(btdm_stat_callout_fires == 1);
    CHECK(event_run_calls == 1 && event_run_arg == &co.ev);

    /* With eventq, event has a NULL fn: counted as a drop. */
    struct btdm_osal_eventq_freertos qf = { .q = (void *)0x2222 };
    co.evq = (struct btdm_osal_eventq *)&qf;
    coev.fn = NULL;
    callout_timer_cb(&co);
    CHECK(btdm_stat_callout_fires == 2);
    CHECK(llgo_osal_null_event_drops == 1);
    CHECK(ring_put_calls == 0);

    /* Already queued event: nothing happens. */
    coev.fn = (void (*)(struct btdm_osal_event *))0x3;
    coev.queued = true;
    callout_timer_cb(&co);
    CHECK(ring_put_calls == 0 && llgo_osal_null_event_drops == 1);
    coev.queued = false;

    /* Ring put succeeds: event becomes queued. */
    callout_timer_cb(&co);
    CHECK(ring_put_calls == 1 && coev.queued);
    coev.queued = false;

    /* Ring full: queued flag is cleared so the next fire retries. */
    ring_put_fail = 1;
    callout_timer_cb(&co);
    CHECK(ring_put_calls == 2 && !coev.queued);
    ring_put_fail = 0;

    /* evtq depth accessor. */
    btdm_evtq_depth_val = 17;
    CHECK(btdm_osal_evtq_depth() == 17);

    printf("btdm_osal_test ok\n");
    return 0;
}
