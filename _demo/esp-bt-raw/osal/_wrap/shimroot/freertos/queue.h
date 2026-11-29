/* FreeRTOS queue.h shim - see FreeRTOS.h. Both the FreeRTOS-shaped users
 * (btdm_osal_freertos.h: QueueHandle_t) and the BSD-queue users
 * (btdm_mempool.h: SLIST/STAILQ) include "queue.h", so this shim carries
 * both: the handle typedef plus the NimBLE porting tree's os/queue.h which
 * defines the BSD list macros. */
#ifndef FREERTOS_QUEUE_SHIM_H
#define FREERTOS_QUEUE_SHIM_H
#include "FreeRTOS.h"
typedef void *QueueHandle_t;
#include "os/queue.h"
#endif
