/* FreeRTOS queue.h shim - see FreeRTOS.h. Both the FreeRTOS-shaped users
 * (osi/fixed_queue.h, btc_task.h) and the BSD-queue users (btdm_mempool.h:
 * SLIST/STAILQ) include "queue.h", so this shim carries both: the handle
 * typedef plus the porting tree's os/queue.h which defines the BSD list
 * macros. Functions are freertos_shim.c's. */
#ifndef FREERTOS_QUEUE_SHIM_H
#define FREERTOS_QUEUE_SHIM_H
#include "FreeRTOS.h"
#include "os/queue.h"
#endif
