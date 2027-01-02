#ifndef FREERTOS_TASK_STUB_H
#define FREERTOS_TASK_STUB_H
#include "FreeRTOS.h"
TickType_t xTaskGetTickCount(void);
void vTaskDelay(TickType_t ticks);
#endif
