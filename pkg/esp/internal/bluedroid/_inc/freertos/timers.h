/* FreeRTOS timers.h shim: the esp_timer API (what bluedroid/osi actually
 * use) lives in esp_timer.h and freertos_shim.c; only the handle type any
 * classic-tree file names is carried here. */
#ifndef FREERTOS_TIMERS_SHIM_H
#define FREERTOS_TIMERS_SHIM_H
#include "FreeRTOS.h"
typedef void *TimerHandle_t;
#endif
