/* esp_timer shim: the OSAL exports carry the wall-clock and one-shot timer
 * behavior the BT callouts need. Types only; functions resolve at link. */
#ifndef ESP_TIMER_SHIM_H
#define ESP_TIMER_SHIM_H
#include <stdint.h>
#include <stddef.h>
typedef void *esp_timer_handle_t;
typedef void (*esp_timer_cb_t)(void *arg);
typedef struct {
    esp_timer_cb_t callback;
    void *arg;
    const char *name;
} esp_timer_create_args_t;
#define ESP_TIMER_TASK 0
#endif
