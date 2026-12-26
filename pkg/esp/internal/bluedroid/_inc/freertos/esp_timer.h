/* esp_timer shim: types + prototypes for the freertos_shim.c implementations
 * (osi/alarm.c is the classic user; the wall clock comes from
 * esp_misc_shims.h's esp_timer_get_time -> llgo_osal_esp_timer_us). */
#ifndef ESP_TIMER_SHIM_H
#define ESP_TIMER_SHIM_H
#include <stdint.h>
#include <stddef.h>

typedef void *esp_timer_handle_t;
typedef void (*esp_timer_cb_t)(void *arg);

typedef enum {
    ESP_TIMER_TASK,
    ESP_TIMER_ISR,
} esp_timer_dispatch_t;

typedef struct {
    esp_timer_cb_t callback;
    void *arg;
    esp_timer_dispatch_t dispatch_method;
    const char *name;
    bool skip_unhandled_events;
} esp_timer_create_args_t;

#define ESP_TIMER_TASK 0

int esp_timer_create(const esp_timer_create_args_t *args, esp_timer_handle_t *out);
int esp_timer_start_once(esp_timer_handle_t h, uint64_t timeout_us);
int esp_timer_start_periodic(esp_timer_handle_t h, uint64_t period_us);
int esp_timer_stop(esp_timer_handle_t h);
int esp_timer_delete(esp_timer_handle_t h);
int esp_timer_is_active(esp_timer_handle_t h);
int64_t esp_timer_get_time(void);

esp_err_t esp_timer_get_expiry_time(esp_timer_handle_t timer, uint64_t *expiry);

#endif
