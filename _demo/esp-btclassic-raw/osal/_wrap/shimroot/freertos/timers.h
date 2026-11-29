/* FreeRTOS timers.h shim: only the SoftwareTimer types any classic-tree file
 * names; the esp_timer API (what bluedroid/osi actually use) lives in
 * esp_timer.h and freertos_shim.c. */
#ifndef FREERTOS_TIMERS_SHIM_H
#define FREERTOS_TIMERS_SHIM_H
#include "FreeRTOS.h"
typedef void *TimerHandle_t;
#endif
