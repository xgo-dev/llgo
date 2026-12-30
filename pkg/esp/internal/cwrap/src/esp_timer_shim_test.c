/* Host coverage harness for radio/_wrap/esp_timer_shim.c. Uses a malloc-backed
 * arena and a controllable microsecond clock; the callback address predicate
 * is overridden so both the in-range and rejected-callback paths run. */
static void on_timer2(void *arg);
#define ESPRADIO_TIMER_CB_IN_RANGE(addr) ((addr) != (uintptr_t)on_timer2)

#include "../../radio/_wrap/esp_timer_shim.c"
#include <assert.h>
#include <stdio.h>

static uint64_t now_us;
static uint64_t now_step;
static int arena_allocs;
static int arena_frees;
static int arena_fail;

uint64_t espradio_time_us_now(void) {
    uint64_t v = now_us;
    now_us += now_step;
    return v;
}

void *espradio_arena_alloc(size_t n) {
    arena_allocs++;
    if (arena_fail) return NULL;
    return calloc(1, n);
}

void espradio_arena_free(void *p) {
    (void)p;
    arena_frees++;
}

static int cb_calls;
static void *cb_last_arg;
static void on_timer(void *arg) {
    cb_calls++;
    cb_last_arg = arg;
}

static void on_timer2(void *arg) { (void)arg; cb_calls += 100; }

#define CHECK(cond) do { if (!(cond)) { printf("FAIL %s:%d: %s\n", __FILE__, __LINE__, #cond); return 1; } } while (0)

int main(void) {
    esp_timer_handle_t h = NULL, h2 = NULL, h3 = NULL;
    esp_timer_create_args_t args = { .callback = on_timer, .arg = (void *)0x1234 };

    /* ---- create ---- */
    CHECK(esp_timer_create(NULL, &h) == ESP_ERR_INVALID_ARG);
    CHECK(esp_timer_create(&args, NULL) == ESP_ERR_INVALID_ARG);
    esp_timer_create_args_t no_cb = { .callback = NULL };
    CHECK(esp_timer_create(&no_cb, &h) == ESP_ERR_INVALID_ARG);
    arena_fail = 1;
    CHECK(esp_timer_create(&args, &h) == ESP_ERR_NO_MEM);
    arena_fail = 0;
    CHECK(esp_timer_create(&args, &h) == ESP_OK);
    CHECK(h != NULL && arena_allocs == 2);
    CHECK(esp_timer_create(&args, &h2) == ESP_OK);
    esp_timer_create_args_t args2 = { .callback = on_timer2, .arg = NULL };
    CHECK(esp_timer_create(&args2, &h3) == ESP_OK);

    /* ---- start/stop/restart ---- */
    CHECK(esp_timer_start_once(NULL, 100) == ESP_ERR_INVALID_ARG);
    CHECK(esp_timer_start_periodic(NULL, 100) == ESP_ERR_INVALID_ARG);
    CHECK(esp_timer_start_periodic(h, 0) == ESP_ERR_INVALID_ARG);
    CHECK(esp_timer_restart(NULL, 100) == ESP_ERR_INVALID_ARG);
    CHECK(esp_timer_stop(NULL) == ESP_ERR_INVALID_ARG);
    CHECK(esp_timer_delete(NULL) == ESP_ERR_INVALID_ARG);
    CHECK(!esp_timer_is_active(NULL));
    CHECK(!esp_timer_is_active(h));

    now_us = 1000;
    CHECK(esp_timer_start_once(h, 500) == ESP_OK);
    CHECK(esp_timer_is_active(h));
    CHECK(esp_timer_get_time() == 1000);

    /* Zero timeout fires synchronously and leaves the timer inactive. */
    cb_calls = 0;
    CHECK(esp_timer_start_once(h2, 0) == ESP_OK);
    CHECK(cb_calls == 1 && cb_last_arg == (void *)0x1234);
    CHECK(!esp_timer_is_active(h2));

    /* Restart turns a periodic timer back into a one-shot. */
    CHECK(esp_timer_start_periodic(h2, 100) == ESP_OK);
    CHECK(esp_timer_restart(h2, 200) == ESP_OK);
    now_us = 1200;
    cb_calls = 0;
    CHECK(espradio_esp_timer_poll_due(10) == 1);
    CHECK(cb_calls == 1 && !esp_timer_is_active(h2));

    /* ---- poll_due ---- */
    CHECK(espradio_esp_timer_poll_due(0) == 0);
    CHECK(espradio_esp_timer_poll_due(-1) == 0);
    now_us = 1499;
    CHECK(espradio_esp_timer_poll_due(10) == 0);
    now_us = 1500;
    cb_calls = 0;
    CHECK(espradio_esp_timer_poll_due(10) == 1);
    CHECK(cb_calls == 1);
    CHECK(!esp_timer_is_active(h));
    CHECK(espradio_esp_timer_poll_due(10) == 0);

    /* Periodic timer re-arms and can fire multiple times in one poll. */
    now_us = 2000;
    now_step = 0;
    CHECK(esp_timer_start_periodic(h, 100) == ESP_OK);
    now_us = 2100;
    now_step = 100;
    cb_calls = 0;
    CHECK(espradio_esp_timer_poll_due(2) == 2);
    now_step = 0;
    CHECK(cb_calls == 2);
    CHECK(esp_timer_is_active(h));

    /* Stop deactivates; a timer with a NULL callback is skipped. */
    CHECK(esp_timer_stop(h) == ESP_OK);
    CHECK(!esp_timer_is_active(h));
    struct esp_timer *raw = (struct esp_timer *)h2;
    raw->callback = NULL;
    raw->active = true;
    raw->expiry_us = 0;
    CHECK(espradio_esp_timer_poll_due(10) == 0);
    raw->callback = on_timer;
    raw->active = false;
    CHECK(espradio_esp_timer_poll_due(10) == 0);

    /* Out-of-range callbacks (not in the IRAM window) are rejected and the
     * timer is deactivated instead of fired. */
    now_us = 3000;
    CHECK(esp_timer_start_once(h3, 10) == ESP_OK);
    now_us = 3100;
    cb_calls = 0;
    CHECK(espradio_esp_timer_poll_due(10) == 0);
    CHECK(cb_calls == 0 && !esp_timer_is_active(h3));

    /* max_fire caps the number of callbacks per poll. */
    now_us = 4000;
    CHECK(esp_timer_start_periodic(h, 10) == ESP_OK);
    now_us = 5000;
    cb_calls = 0;
    CHECK(espradio_esp_timer_poll_due(1) == 1);
    CHECK(cb_calls == 1);

    /* ---- delete: in list, and a node that is not in the list ---- */
    int frees_before = arena_frees;
    CHECK(esp_timer_delete(h) == ESP_OK);
    CHECK(arena_frees == frees_before + 1);
    CHECK(esp_timer_delete(h2) == ESP_OK);
    CHECK(esp_timer_delete(h3) == ESP_OK);
    struct esp_timer orphan;
    memset(&orphan, 0, sizeof orphan);
    CHECK(esp_timer_delete(&orphan) == ESP_OK);
    CHECK(arena_frees == frees_before + 4);

    printf("esp_timer_shim_test ok\n");
    return 0;
}
