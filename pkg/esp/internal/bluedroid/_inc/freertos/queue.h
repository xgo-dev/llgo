/* FreeRTOS queue.h shim - see FreeRTOS.h: the BSD list macros come from the
 * porting tree's os/queue.h (btdm_mempool.h shapes); the FreeRTOS queue API
 * prototypes cover the freertos_shim.c implementations. */
#ifndef FREERTOS_QUEUE_SHIM_H
#define FREERTOS_QUEUE_SHIM_H
#include "FreeRTOS.h"
#include "os/queue.h"

QueueHandle_t xQueueCreate(UBaseType_t len, UBaseType_t itemSize);
void vQueueDelete(QueueHandle_t q);
BaseType_t xQueueSend(QueueHandle_t q, const void *item, TickType_t ticks);
BaseType_t xQueueSendToFront(QueueHandle_t q, const void *item, TickType_t ticks);
BaseType_t xQueueSendToBack(QueueHandle_t q, const void *item, TickType_t ticks);
BaseType_t xQueueReceive(QueueHandle_t q, void *out, TickType_t ticks);
BaseType_t xQueuePeek(QueueHandle_t q, void *out, TickType_t ticks);
UBaseType_t uxQueueMessagesWaiting(QueueHandle_t q);
BaseType_t xQueueIsQueueEmptyFromISR(QueueHandle_t q);
UBaseType_t uxQueueSpacesAvailable(QueueHandle_t q);
BaseType_t xQueueSendToBackFromISR(QueueHandle_t q, const void *item, BaseType_t *woken);
BaseType_t xQueueReceiveFromISR(QueueHandle_t q, void *out, BaseType_t *woken);
UBaseType_t uxQueueMessagesWaitingFromISR(QueueHandle_t q);
BaseType_t xQueueReset(QueueHandle_t q);
BaseType_t xQueueSendToFrontFromISR(QueueHandle_t q, const void *item, BaseType_t *woken);
#ifndef errQUEUE_EMPTY
#define errQUEUE_EMPTY ((BaseType_t)0)
#endif

#endif
