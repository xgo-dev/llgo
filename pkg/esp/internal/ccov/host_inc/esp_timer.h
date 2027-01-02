/* Host-build replacement for the ESP timer header used by
 * radio/_wrap/esp_timer_shim.c. */
#pragma once
#include <stdbool.h>
#include <stdint.h>

typedef int32_t esp_err_t;
#define ESP_OK 0
#define ESP_ERR_INVALID_ARG 0x102
#define ESP_ERR_NO_MEM 0x101

typedef struct esp_timer *esp_timer_handle_t;
typedef void (*esp_timer_cb_t)(void *arg);

typedef struct {
    esp_timer_cb_t callback;
    void *arg;
} esp_timer_create_args_t;
