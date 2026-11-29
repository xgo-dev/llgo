/* FreeRTOS timers.h shim - see FreeRTOS.h. The callout path uses the OSAL
 * esp-timer-style exports, not FreeRTOS software timers. */
#ifndef FREERTOS_TIMERS_SHIM_H
#define FREERTOS_TIMERS_SHIM_H
#include "FreeRTOS.h"
typedef void *TimerHandle_t;
#endif
