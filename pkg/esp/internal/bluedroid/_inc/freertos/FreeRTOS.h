/* FreeRTOS API shim for the bare-metal classic BT link.
 *
 * The vendored Bluedroid host + osi layer reach the OS through the FreeRTOS
 * API (osi/thread.c, osi/semaphore.c, osi/fixed_queue.c, btc_main.c,
 * btc_spp.c, ...). There is no FreeRTOS in this build: every primitive is a
 * real function in freertos_shim.c over the OSAL exports (the same
 * primitives the closed-source blobs reach through their own adapters).
 * The headers carry types and macros only, so the linker - not a static
 * inline - owns every OS interaction and a missing OSAL mapping fails
 * loudly at link time.
 */
#ifndef FREERTOS_SHIM_H
#define FREERTOS_SHIM_H

#include <stdint.h>
#include <stddef.h>

/* pull the real esp_attr.h: BT headers use IRAM_ATTR without including it,
 * and the link routes .iram1 into .text (no cache-disabled path), so the
 * sectioned definition is safe everywhere. */
#include "esp_attr.h"

typedef int BaseType_t;
typedef unsigned int UBaseType_t;
typedef uint32_t TickType_t;
typedef void *TaskHandle_t;
typedef void (*TaskFunction_t)(void *);

#define pdTRUE  1
#define pdFALSE 0
#define pdPASS  1
#define pdFAIL  0

/* OSAL ticks are milliseconds, so "forever" is simply the sentinel the
 * OSAL exports understand (llgo_osal_queue_recv et al). */
#define portMAX_DELAY 0xffffffffu
#define pdTICKS_TO_MS(t) ((uint32_t)(t))
#define portTICK_PERIOD_MS ((TickType_t)1) /* the OSAL tick is a millisecond */

#define configMAX_PRIORITIES 25
#define configTICK_RATE_HZ   1000
#define portNUM_PROCESSORS   1
#define tskNO_AFFINITY       0

#define taskSCHEDULER_NOT_STARTED 0
#define taskSCHEDULER_RUNNING     1

typedef void *QueueHandle_t;
typedef void *SemaphoreHandle_t;
typedef void *EventGroupHandle_t;
typedef uint32_t EventBits_t;

/* portENTER_CRITICAL_SAFE maps to the OSAL critical section (interrupt
 * disable + yield suppression), which is what the single-hart bare-metal
 * build needs; the spinlock type only carries state the OSAL keeps itself. */
typedef uint32_t portMUX_TYPE;
#define portMUX_INITIALIZER_UNLOCKED 0
extern void llgo_osal_crit_enter(void);
extern void llgo_osal_crit_exit(void);
extern int32_t llgo_osal_is_from_isr_context(void);
#define portENTER_CRITICAL_SAFE(mux) ((void)(mux), llgo_osal_crit_enter())
#define portEXIT_CRITICAL_SAFE(mux)  ((void)(mux), llgo_osal_crit_exit())
#define portENTER_CRITICAL(mux)      portENTER_CRITICAL_SAFE(mux)
#define portEXIT_CRITICAL(mux)       portEXIT_CRITICAL_SAFE(mux)
static inline int xPortInIsrContext(void) { return llgo_osal_is_from_isr_context(); }
#define portYIELD_FROM_ISR() ((void)0)

/* the shim's API headers: the vendored sources call FreeRTOS objects without
 * including their headers (the IDF include chain used to carry them), so
 * FreeRTOS.h aggregates the whole shim API surface. */
#include "task.h"
#ifndef pdMS_TO_TICKS
#define pdMS_TO_TICKS(ms) ((TickType_t)(ms))
#endif
extern void llgo_osal_crit_enter(void);
extern void llgo_osal_crit_exit(void);
#ifndef taskENTER_CRITICAL
#define taskENTER_CRITICAL(mux) do { (void)(mux); llgo_osal_crit_enter(); } while (0)
#define taskEXIT_CRITICAL(mux)  do { (void)(mux); llgo_osal_crit_exit(); } while (0)
#endif
#include "queue.h"
#include "semphr.h"
#include "event_groups.h"
#include "timers.h"
#include "ringbuf.h"

#endif /* FREERTOS_SHIM_H */
