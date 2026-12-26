/* Bare-metal stand-in: esp-dl includes FreeRTOS headers unguarded, but its
 * single-core guards (CONFIG_FREERTOS_NUMBER_OF_CORES, see sdkconfig.h)
 * compile the task machinery out. These stubs only carry the type surface. */
#ifndef FREERTOS_STUB_H
#define FREERTOS_STUB_H
#include <stdint.h>
#include <stddef.h>
typedef uint32_t TickType_t;
typedef int BaseType_t;
typedef unsigned int UBaseType_t;
#define pdMS_TO_TICKS(ms) (ms)
#define portTICK_PERIOD_MS 1
#define configTICK_RATE_HZ 1000
#endif
