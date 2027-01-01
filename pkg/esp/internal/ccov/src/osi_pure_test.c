/* Host coverage harness for _wrap/osi_pure.c (C3 queues + ets_timer slots). */
#include <stdlib.h>

struct timer_adpt;
struct ets_timer {
    struct timer_adpt *next;
    uint32_t expire;
    uint32_t period;
    void (*func)(void *priv);
    void *priv;
};

#include "../../radio/_pure/osi_pure.c"
#include <assert.h>

/* ---- platform hooks ---- */
static uint64_t now_us;
static int yields;
static void (*yield_hook)(void);
static bool in_hw_isr;

uint64_t espradio_time_us_now(void) { return now_us; }
bool espradio_in_hw_isr(void) { return in_hw_isr; }
void espradio_task_yield_go(void) {
    yields++;
    if (yield_hook) yield_hook();
    now_us += 1000;
}

static int arena_calls;
static int arena_fail_on = -1;
void *espradio_arena_alloc(size_t size) {
    arena_calls++;
    if (arena_calls == arena_fail_on) return NULL;
    return calloc(1, size ? size : 1);
}
void espradio_arena_free(void *p) { free(p); }

#define CHECK(cond) do { if (!(cond)) { printf("FAIL %s:%d: %s\n", __FILE__, __LINE__, #cond); return 1; } } while (0)

/* ---- queue tests ---- */
static espradio_queue_t *lock_q;
static void clear_q_lock(void) { lock_q->lock = 0; }
static void clear_list_lock(void) { s_queues_lock = 0; }

static int send_on_yield_calls;
static void *send_on_yield_q;
static void send_on_yield(void) {
    if (send_on_yield_calls++ == 0) {
        uint32_t item = 0x77;
        espradio_queue_send(send_on_yield_q, &item, 0);
    }
}

static int test_queue(void) {
    uint8_t item = 42, out = 0;
    uint32_t local = 0;

    /* resolve edge cases */
    CHECK(queue_resolve(NULL) == NULL);
    CHECK(queue_resolve(&local) == NULL);
    CHECK(queue_unlink(NULL) == NULL);
    CHECK(queue_unlink(&local) == NULL);

    /* create with zero len/item rounds up to 1 */
    void *h = espradio_generic_queue_create(0, 0);
    CHECK(h != NULL);
    espradio_queue_t *q = queue_resolve(h);
    CHECK(q != NULL && q->len == 1 && q->item_size == 1);
    CHECK(espradio_queue_len(h) == 0);
    CHECK(espradio_queue_msg_waiting(&local) == 0);

    /* send/recv and full queue */
    CHECK(espradio_queue_send(NULL, &item, 0) == 0);
    CHECK(espradio_queue_send(h, NULL, 0) == 0);
    CHECK(espradio_queue_send(h, &item, 0) == 1);
    uint32_t before = espradio_queue_send_full_count();
    CHECK(espradio_queue_send(h, &item, 0) == 0);
    CHECK(espradio_queue_send_full_count() == before + 1);
    CHECK(espradio_queue_len(h) == 1);
    CHECK(espradio_queue_recv(NULL, &out, 0) == 0);
    CHECK(espradio_queue_recv(h, NULL, 0) == 0);
    CHECK(espradio_queue_recv(h, &out, 0) == 1 && out == 42);

    /* non-blocking empty recv: yields when not in ISR, skips yield in ISR */
    yields = 0;
    CHECK(espradio_queue_recv(h, &out, 0) == 0);
    CHECK(yields == 1);
    in_hw_isr = true;
    yields = 0;
    CHECK(espradio_queue_recv(h, &out, 0) == 0);
    CHECK(yields == 0);
    in_hw_isr = false;

    /* send_to_back / send_to_front */
    CHECK(espradio_queue_send_to_back(h, &item, 0) == 1);
    CHECK(espradio_queue_recv(h, &out, 0) == 1);
    CHECK(espradio_queue_send_to_front(h, &item, 0) == 1);
    CHECK(espradio_queue_recv(h, &out, 0) == 1);

    /* queue_resolve with another queue ahead of it in the list */
    void *h2 = espradio_generic_queue_create(2, 4);
    CHECK(h2 != NULL);
    CHECK(queue_resolve(h) == q);
    CHECK(queue_resolve(h2) != NULL);

    /* send/recv wrap-around on a 2-slot queue */
    uint32_t a = 1, b = 2, c = 3, got = 0;
    CHECK(espradio_queue_send(h2, &a, 0) == 1);
    CHECK(espradio_queue_send(h2, &b, 0) == 1);
    CHECK(espradio_queue_recv(h2, &got, 0) == 1 && got == 1);
    CHECK(espradio_queue_send(h2, &c, 0) == 1);
    CHECK(espradio_queue_recv(h2, &got, 0) == 1 && got == 2);
    CHECK(espradio_queue_recv(h2, &got, 0) == 1 && got == 3);

    /* recv_from_isr */
    CHECK(espradio_queue_recv_from_isr(NULL, &got, NULL) == 0);
    CHECK(espradio_queue_recv_from_isr(h2, NULL, NULL) == 0);
    CHECK(espradio_queue_recv_from_isr(h2, &got, NULL) == 0);
    CHECK(espradio_queue_send(h2, &a, 0) == 1);
    CHECK(espradio_queue_recv_from_isr(h2, &got, NULL) == 1 && got == 1);

    /* blocking recv: item arrives from the yield hook */
    send_on_yield_calls = 0;
    send_on_yield_q = h;
    yield_hook = send_on_yield;
    yields = 0;
    uint8_t byte = 0;
    CHECK(espradio_queue_recv(h, &byte, 5) == 1 && byte == 0x77);
    yield_hook = NULL;

    /* blocking recv: times out when nothing arrives */
    now_us = 100000;
    yields = 0;
    CHECK(espradio_queue_recv(h, &byte, 2) == 0);
    CHECK(yields > 0);

    /* blocking recv with OSI_FUNCS_TIME_BLOCKING is capped to 10ms */
    now_us = 0;
    yields = 0;
    CHECK(espradio_queue_recv(h, &byte, OSI_FUNCS_TIME_BLOCKING) == 0);
    CHECK(yields == 10);

    /* tick > 10 also caps to 10ms */
    now_us = 0;
    yields = 0;
    CHECK(espradio_queue_recv(h, &byte, 500) == 0);
    CHECK(yields == 10);

    /* blocking recv with an item already queued does not yield */
    CHECK(espradio_queue_send(h, &item, 0) == 1);
    yields = 0;
    CHECK(espradio_queue_recv(h, &out, 5) == 1 && yields == 0);

    /* wifi_create_queue / delete_queue and internal wrappers */
    void *hw = espradio_wifi_create_queue(3, 4);
    CHECK(hw != NULL);
    CHECK(espradio_queue_send(hw, &a, 0) == 1);
    CHECK(espradio_queue_recv_from_isr(hw, &got, NULL) == 1 && got == a);
    espradio_wifi_delete_queue(hw);

    void *hi = espradio_queue_create_internal(3, 4);
    CHECK(hi != NULL);
    CHECK(espradio_queue_send(hi, &b, 0) == 1);
    CHECK(espradio_queue_recv(hi, &got, 0) == 1 && got == b);
    espradio_queue_delete_internal(hi);

    /* deleting an unknown queue is a no-op */
    espradio_generic_queue_delete(&local);
    espradio_generic_queue_delete(NULL);

    /* delete the tail then the head of the list */
    espradio_generic_queue_delete(h);
    espradio_generic_queue_delete(h2);

    /* allocation failures */
    arena_fail_on = arena_calls + 1;
    CHECK(espradio_generic_queue_create(2, 2) == NULL);
    arena_fail_on = arena_calls + 2; /* storage allocation fails */
    CHECK(espradio_generic_queue_create(2, 2) == NULL);
    arena_fail_on = -1;

    /* spin_yield direct: in ISR does not yield, otherwise yields */
    in_hw_isr = true;
    yields = 0;
    spin_yield();
    CHECK(yields == 0);
    in_hw_isr = false;
    spin_yield();
    CHECK(yields == 1);

    /* queue_resolve matches a pointer whose first word holds the queue */
    void *h3 = espradio_generic_queue_create(2, 4);
    CHECK(h3 != NULL);
    espradio_queue_t *q3 = queue_resolve(h3);
    void *holder = q3;
    CHECK(queue_resolve(&holder) == q3);

    /* lock contention paths: the yield hook releases the held lock */
    lock_q = q3;
    yield_hook = clear_q_lock;
    q3->lock = 1;
    yields = 0;
    CHECK(espradio_queue_send(h3, &a, 0) == 1);
    CHECK(yields == 1);
    yield_hook = clear_list_lock;
    s_queues_lock = 1;
    yields = 0;
    espradio_queue_t *q4 = queue_resolve(h3);
    CHECK(q4 == q3 && yields == 1);
    yield_hook = NULL;
    espradio_generic_queue_delete(h3);

    /* static create/delete wrappers */
    void *h4 = espradio_queue_create(2, 4);
    CHECK(h4 != NULL);
    espradio_queue_delete(h4);
    return 0;
}

/* ---- timer tests ---- */
static int fired;
static void *fired_arg;
static void cb1(void *arg) { fired++; fired_arg = arg; }
static void cb2(void *arg) { fired++; fired_arg = arg; }
static void cb3(void *arg) { fired++; fired_arg = arg; }

static int test_timer(void) {
    fired = 0;
    fired_arg = NULL;

    /* reset on an empty slot table */
    espradio_timer_pending_reset();
    CHECK(timer_slot_find(NULL) == -1);

    /* alloc: existing handle returns its slot; table fills at TIMER_SLOTS */
    struct ets_timer t[TIMER_SLOTS];
    memset(t, 0, sizeof(t));
    CHECK(timer_slot_alloc(&t[0]) == 0);
    CHECK(timer_slot_alloc(&t[0]) == 0);
    for (int i = 1; i < TIMER_SLOTS; i++) {
        CHECK(timer_slot_alloc(&t[i]) == i);
    }
    CHECK(timer_slot_alloc(&t[0]) == 0);
    struct ets_timer extra;
    CHECK(timer_slot_alloc(&extra) == -1);
    timer_slots_used = 0;

    /* setfn writes the ets_timer and the slot */
    espradio_timer_setfn(&t[0], cb1, (void *)0x11);
    CHECK(t[0].next == NULL && t[0].period == 0 && t[0].expire == 0);
    CHECK(t[0].func == cb1 && t[0].priv == (void *)0x11);
    int s0 = timer_slot_find(&t[0]);
    CHECK(s0 >= 0);
    CHECK(timer_slots[s0].fn == cb1 && timer_slots[s0].arg == (void *)0x11);
    CHECK(!timer_slots[s0].active && !timer_slots[s0].periodic);
    /* setfn with NULL ptimer still records a slot */
    espradio_timer_setfn(NULL, cb1, NULL);
    CHECK(timer_slot_find(NULL) >= 0);

    /* pending_reset clears the runtime fields of every used slot */
    espradio_timer_arm(&t[0], 10, true);
    espradio_timer_pending_reset();
    CHECK(!timer_slots[s0].active && !timer_slots[s0].periodic);
    CHECK(timer_slots[s0].interval_us == 0 && timer_slots[s0].deadline_us == 0);

    /* disarm unknown and known */
    espradio_timer_disarm(&extra);
    espradio_timer_setfn(&t[1], cb1, NULL);
    espradio_timer_arm(&t[1], 100, true);
    CHECK(timer_slots[timer_slot_find(&t[1])].active);
    espradio_timer_disarm(&t[1]);
    CHECK(!timer_slots[timer_slot_find(&t[1])].active);

    /* arm on unknown timer is a no-op */
    espradio_timer_arm(&extra, 10, false);
    /* arm_us on unknown timer is a no-op */
    espradio_timer_arm_us(&extra, 10, false);

    /* arm with tmout == 0 fires immediately (one-shot) */
    now_us = 5000;
    fired = 0;
    espradio_timer_arm(&t[0], 0, false);
    CHECK(fired == 1 && fired_arg == (void *)0x11);
    CHECK(!timer_slots[s0].active);

    /* arm with tmout > 0 schedules a deadline */
    now_us = 1000;
    espradio_timer_arm(&t[0], 3, true);
    CHECK(timer_slots[s0].active && timer_slots[s0].periodic);
    CHECK(timer_slots[s0].interval_us == 3000);
    CHECK(timer_slots[s0].deadline_us == 4000);

    /* timer_fire: periodic keeps active, calls fn */
    fired = 0;
    espradio_timer_fire(&t[0]);
    CHECK(fired == 1 && timer_slots[s0].active);
    /* non-periodic clears active */
    espradio_timer_arm_us(&t[0], 50, false);
    CHECK(timer_slots[s0].deadline_us == now_us + 50);
    fired = 0;
    espradio_timer_fire(&t[0]);
    CHECK(fired == 1 && !timer_slots[s0].active);
    /* inactive slot is skipped */
    fired = 0;
    espradio_timer_fire(&t[0]);
    CHECK(fired == 0);

    /* arm_us with us == 0 fires immediately */
    espradio_timer_setfn(&t[1], cb2, (void *)0x22);
    fired = 0;
    espradio_timer_arm_us(&t[1], 0, false);
    CHECK(fired == 1 && fired_arg == (void *)0x22);
    /* arm_us with us > 0 schedules */
    now_us = 2000;
    espradio_timer_arm_us(&t[1], 75, true);
    int s1 = timer_slot_find(&t[1]);
    CHECK(timer_slots[s1].active && timer_slots[s1].periodic);
    CHECK(timer_slots[s1].interval_us == 75 && timer_slots[s1].deadline_us == 2075);

    /* slot without a callback falls back to the ets_timer fields */
    espradio_timer_setfn(&t[2], NULL, NULL);
    int s2 = timer_slot_find(&t[2]);
    t[2].func = cb3;
    t[2].priv = (void *)0x33;
    espradio_timer_arm(&t[2], 10, false);
    fired = 0;
    espradio_timer_fire(&t[2]);
    CHECK(fired == 1 && fired_arg == (void *)0x33);
    CHECK(!timer_slots[s2].active);

    /* timer with no slot at all uses the ets_timer fields */
    struct ets_timer t3;
    memset(&t3, 0, sizeof(t3));
    t3.func = cb3;
    t3.priv = (void *)0x44;
    fired = 0;
    espradio_timer_fire(&t3);
    CHECK(fired == 1 && fired_arg == (void *)0x44);
    /* no slot and no ptimer: nothing to call */
    fired = 0;
    espradio_timer_fire(NULL);
    CHECK(fired == 0);

    /* done: removes a middle slot (memmove) and a trailing slot */
    CHECK(timer_slots_used >= 3);
    unsigned used_before = timer_slots_used;
    espradio_timer_done(&t[1]);
    CHECK(timer_slots_used == used_before - 1);
    espradio_timer_setfn(&t[3], cb1, NULL);
    espradio_timer_setfn(&t[4], cb1, NULL);
    espradio_timer_done(&t[4]); /* trailing slot */
    /* done on an unknown timer clears the ets_timer but keeps the table */
    struct ets_timer t4;
    t4.func = cb1;
    t4.priv = (void *)0x55;
    used_before = timer_slots_used;
    espradio_timer_done(&t4);
    CHECK(timer_slots_used == used_before);
    CHECK(t4.func == NULL && t4.priv == NULL);
    /* done with NULL handle: removes the NULL slot if present */
    espradio_timer_done(NULL);
    CHECK(timer_slot_find(NULL) == -1);

    /* ---- poll_due ---- */
    CHECK(espradio_timer_poll_due(0) == 0);
    timer_slots_used = 0;
    memset(timer_slots, 0, sizeof(timer_slots));

    /* slots with NULL ptimer / NULL func / expire == 0 are skipped */
    struct ets_timer p0, p1, p2, p3;
    memset(&p0, 0, sizeof(p0));
    memset(&p1, 0, sizeof(p1));
    memset(&p2, 0, sizeof(p2));
    memset(&p3, 0, sizeof(p3));
    espradio_timer_setfn(NULL, NULL, NULL);
    espradio_timer_setfn(&p1, NULL, NULL);
    espradio_timer_setfn(&p2, NULL, NULL);
    espradio_timer_setfn(&p3, cb3, (void *)0x66);
    /* setfn clears expire/period, so set the blob-side fields afterwards */
    p1.func = cb1; /* expire == 0 */
    p2.expire = 10; /* func == NULL */
    p3.expire = 5; /* 5 ms */
    p3.period = 2; /* periodic */

    now_us = 1000;
    fired = 0;
    CHECK(espradio_timer_poll_due(1) == 0); /* adopted, none due yet */
    CHECK(timer_slots[3].active && timer_slots[3].periodic);
    CHECK(timer_slots[3].deadline_us == 1000 + 5000);

    now_us = 6000;
    fired = 0;
    CHECK(espradio_timer_poll_due(10) == 1);
    CHECK(fired == 1 && fired_arg == (void *)0x66);
    /* periodic timer rescheduled */
    CHECK(timer_slots[3].deadline_us == 6000 + 5000);

    /* max_fire limits the number of fires per call */
    struct ets_timer p4, p5;
    memset(&p4, 0, sizeof(p4));
    memset(&p5, 0, sizeof(p5));
    espradio_timer_setfn(&p4, cb1, NULL);
    espradio_timer_setfn(&p5, cb2, NULL);
    p4.expire = 1;
    p5.expire = 1;
    now_us = 11000;
    fired = 0;
    CHECK(espradio_timer_poll_due(1) == 1);
    CHECK(fired == 1);

    /* one-shot timers re-arm from ets_timer expire once inactive */
    now_us = 12000;
    fired = 0;
    CHECK(espradio_timer_poll_due(10) >= 1);
    CHECK(fired >= 1);

    /* nothing due: poll returns 0 */
    now_us = 0;
    CHECK(espradio_timer_poll_due(10) == 0);
    return 0;
}

int main(void) {
    if (test_queue()) return 1;
    if (test_timer()) return 1;
    printf("osi_pure harness OK\n");
    return 0;
}
