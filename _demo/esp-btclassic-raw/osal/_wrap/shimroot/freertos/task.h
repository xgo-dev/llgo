/* FreeRTOS task.h shim - prototypes for the freertos_shim.c implementations. */
#ifndef FREERTOS_TASK_SHIM_H
#define FREERTOS_TASK_SHIM_H
#include "FreeRTOS.h"

BaseType_t xTaskCreate(TaskFunction_t fn, const char *name, uint32_t stack,
                       void *arg, UBaseType_t prio, TaskHandle_t *handle);
BaseType_t xTaskCreatePinnedToCore(TaskFunction_t fn, const char *name, uint32_t stack,
                                   void *arg, UBaseType_t prio, TaskHandle_t *handle,
                                   BaseType_t core);
void vTaskDelete(TaskHandle_t h);
void vTaskDelay(uint32_t ms);
TickType_t xTaskGetTickCount(void);
TickType_t xTaskGetTickCountFromISR(void);
TaskHandle_t xTaskGetCurrentTaskHandle(void);
void vTaskSuspend(TaskHandle_t h);
void vTaskSuspendAll(void);
BaseType_t xTaskResumeAll(void);
void vTaskPrioritySet(TaskHandle_t h, UBaseType_t prio);
UBaseType_t uxTaskPriorityGet(TaskHandle_t h);
void xTaskNotifyGive(TaskHandle_t h);
void vTaskNotifyGiveFromISR(TaskHandle_t h, BaseType_t *woken);
const char *pcTaskGetName(TaskHandle_t h);
void vTaskSetThreadLocalStoragePointerAndDelCallback(TaskHandle_t h, int idx, void *v,
                                                     void (*del)(int, void *));
UBaseType_t uxTaskGetStackHighWaterMark(TaskHandle_t h);
UBaseType_t uxQueueSpacesAvailable(QueueHandle_t q);
typedef enum { eRunning = 0, eReady, eBlocked, eSuspended, eDeleted, eInvalid } eTaskState;
eTaskState eTaskGetState(TaskHandle_t h);

#endif
