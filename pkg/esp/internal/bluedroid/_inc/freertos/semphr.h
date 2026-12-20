/* FreeRTOS semphr.h shim - prototypes for the freertos_shim.c implementations
 * (tagged handles: FreeRTOS types semaphores and mutexes alike, this build
 * keeps distinct OSAL objects and dispatches on the tag). */
#ifndef FREERTOS_SEMPHR_SHIM_H
#define FREERTOS_SEMPHR_SHIM_H
#include "FreeRTOS.h"

typedef struct {
    void *opaque[4];
} StaticSemaphore_t;

SemaphoreHandle_t xSemaphoreCreateBinary(void);
SemaphoreHandle_t xSemaphoreCreateBinaryStatic(StaticSemaphore_t *store);
SemaphoreHandle_t xSemaphoreCreateCounting(UBaseType_t max, UBaseType_t init);
SemaphoreHandle_t xSemaphoreCreateMutex(void);
SemaphoreHandle_t xSemaphoreCreateMutexStatic(StaticSemaphore_t *store);
SemaphoreHandle_t xSemaphoreCreateRecursiveMutex(void);
SemaphoreHandle_t xSemaphoreCreateRecursiveMutexStatic(void *store);
void vSemaphoreDelete(SemaphoreHandle_t sh);
BaseType_t xSemaphoreTake(SemaphoreHandle_t sh, TickType_t ticks);
BaseType_t xSemaphoreGive(SemaphoreHandle_t sh);
BaseType_t xSemaphoreTakeRecursive(SemaphoreHandle_t sh, TickType_t ticks);
BaseType_t xSemaphoreGiveRecursive(SemaphoreHandle_t sh);

UBaseType_t uxSemaphoreGetCount(SemaphoreHandle_t s);
BaseType_t xSemaphoreGiveFromISR(SemaphoreHandle_t s, BaseType_t *woken);
BaseType_t xSemaphoreTakeFromISR(SemaphoreHandle_t s, BaseType_t *woken);

#endif
